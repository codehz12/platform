package adminrpc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"platform/pkg/rpc"
)

type socketBackend struct {
	mu       sync.Mutex
	pair     PairResult
	devices  []DeviceInfo
	revoked  []string
	status   Status
	listArgs []bool
}

func (b *socketBackend) Pair(context.Context) (PairResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pair, nil
}

func (b *socketBackend) ListDevices(_ context.Context, includeRevoked bool) ([]DeviceInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listArgs = append(b.listArgs, includeRevoked)
	return b.devices, nil
}

func (b *socketBackend) RevokeDevice(_ context.Context, deviceID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revoked = append(b.revoked, deviceID)
	return nil
}

func (b *socketBackend) Status(context.Context) (Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status, nil
}

func waitForSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("admin socket %s did not appear", path)
}

func TestAdminUnixSocketRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "admin.sock")
	backend := &socketBackend{
		pair:    PairResult{Code: "code-1", URL: "https://platform.example/#pair=code-1", ExpiresAtMs: 99},
		devices: []DeviceInfo{{DeviceID: "dev-1", Name: "tablet", CreatedAtMs: 7}},
		status:  Status{Ready: true, SessionID: "s-1", Capabilities: []string{"pty.v1", "fs.v1"}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer(sock, backend)
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()
	waitForSocket(t, sock)

	info, err := os.Lstat(sock)
	if err != nil {
		t.Fatalf("lstat socket: %v", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("mode = %v, want unix socket", info.Mode())
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("socket permissions = %04o, want 0600", got)
	}

	client := NewClient(sock)
	defer client.Close()
	if res, err := client.Pair(ctx); err != nil || res.Code != "code-1" {
		t.Fatalf("Pair = %+v, %v", res, err)
	}
	devices, err := client.ListDevices(ctx, true)
	if err != nil || len(devices) != 1 || devices[0].DeviceID != "dev-1" {
		t.Fatalf("ListDevices = %+v, %v", devices, err)
	}
	if err := client.RevokeDevice(ctx, "dev-1"); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	st, err := client.Status(ctx)
	if err != nil || !st.Ready || st.SessionID != "s-1" {
		t.Fatalf("Status = %+v, %v", st, err)
	}

	backend.mu.Lock()
	if len(backend.revoked) != 1 || backend.revoked[0] != "dev-1" {
		t.Fatalf("revoked calls = %v", backend.revoked)
	}
	if len(backend.listArgs) != 1 || !backend.listArgs[0] {
		t.Fatalf("list args = %v", backend.listArgs)
	}
	backend.mu.Unlock()

	if err := client.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("server Close: %v", err)
	}
	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after Close")
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("admin socket not removed: err=%v", err)
	}
}

func TestAdminClientMissingSocket(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "missing.sock"))
	defer client.Close()
	_, err := client.Status(context.Background())
	var re *rpc.Error
	if !errors.As(err, &re) {
		t.Fatalf("error = %v (%T), want *rpc.Error", err, err)
	}
	if re.Code != "unavailable" {
		t.Fatalf("code = %q, want unavailable", re.Code)
	}
}

func TestAdminListenRefusesNonSocketPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "admin.sock")
	if err := os.WriteFile(sock, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(sock, &socketBackend{})
	if err := srv.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded with non-socket path")
	}
	data, err := os.ReadFile(sock)
	if err != nil || string(data) != "keep" {
		t.Fatalf("existing non-socket file was modified: %q, %v", data, err)
	}
}
