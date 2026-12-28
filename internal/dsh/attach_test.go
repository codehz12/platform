package dsh

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeAttachCredentials(t *testing.T, secret []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".credentials.yaml")
	content := "version: 1\nrecords:\n  client-connection/browser-session:\n    kind: grant\n    payload:\n      version: 1\n      secret: " + base64.RawURLEncoding.EncodeToString(secret) + "\n"
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write credentials: %v", err)
	}
	return path
}

// fakeAttachDSH is a minimal DSH Web stand-in that validates the
// authority-bound signed browser cookie exactly as DSH does.
func fakeAttachDSH(t *testing.T, secret []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var authOK atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.webmanifest" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"DeepSeek Harness"}`))
			return
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		authority := strings.ToLower(r.Host)
		sum := sha256.Sum256([]byte(authority))
		name := "dsh-auth-" + base64.RawURLEncoding.EncodeToString(sum[:])
		var raw string
		for _, part := range strings.Split(r.Header.Get("Cookie"), ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, name+"=") {
				raw = strings.TrimPrefix(part, name+"=")
			}
		}
		parts := strings.Split(raw, ".")
		if len(parts) != 3 || parts[0] != "v1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(parts[1]))
		wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(parts[2]), []byte(wantSig)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var payload attachCookiePayload
		if err := json.Unmarshal(body, &payload); err != nil || payload.Version != 1 || payload.Authority != authority || payload.ExpiresAt <= time.Now().UnixMilli() {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		authOK.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!doctype html><title>DSH</title>"))
	}))
	t.Cleanup(server.Close)
	return server, &authOK
}

func TestAttachUsesExistingDSHWithoutLaunchingOrStopping(t *testing.T) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i + 7)
	}
	server, authOK := fakeAttachDSH(t, secret)
	credPath := writeAttachCredentials(t, secret, 0o600)

	a, err := New(Options{Attach: server.URL, SecretFile: credPath, StartupTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("New attach: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start attach: %v", err)
	}
	if !a.Ready() {
		t.Fatal("attach adapter not ready")
	}
	if got := a.UpstreamURL(); got == nil || got.String() != server.URL {
		t.Fatalf("UpstreamURL = %v, want %s", got, server.URL)
	}
	cookie := a.CookieHeader()
	if !strings.Contains(cookie, "dsh-auth-") || strings.Contains(cookie, "dsh-auth-;") {
		t.Fatalf("CookieHeader = %q, want dsh-auth cookie", cookie)
	}
	if authOK.Load() < 1 {
		t.Fatal("fake DSH did not validate startup cookie")
	}
	// Stop must only detach; the pre-existing DSH process/server stays alive.
	if err := a.Stop(context.Background()); err != nil {
		t.Fatalf("Stop attach: %v", err)
	}
	if a.Ready() {
		t.Fatal("attach adapter still ready after Stop")
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("Done not closed after Stop")
	}
	resp, err := http.Get(server.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatalf("existing DSH was stopped: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("existing DSH status = %d", resp.StatusCode)
	}
}

func TestAttachRejectsWrongSecret(t *testing.T) {
	server, _ := fakeAttachDSH(t, []byte(strings.Repeat("a", 32)))
	credPath := writeAttachCredentials(t, []byte(strings.Repeat("b", 32)), 0o600)
	a, err := New(Options{Attach: server.URL, SecretFile: credPath, StartupTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("New attach: %v", err)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Fatal("Start attach with wrong secret succeeded")
	}
	if a.Ready() {
		t.Fatal("wrong secret adapter is ready")
	}
}

func TestAttachRejectsInsecureSecretFile(t *testing.T) {
	secret := make([]byte, 32)
	server, _ := fakeAttachDSH(t, secret)
	credPath := writeAttachCredentials(t, secret, 0o644)
	a, err := New(Options{Attach: server.URL, SecretFile: credPath, StartupTimeout: time.Second})
	if err != nil {
		t.Fatalf("New attach: %v", err)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Fatal("Start attach with group/world-readable secret succeeded")
	}
}

func TestNewAttachValidation(t *testing.T) {
	credPath := filepath.Join(t.TempDir(), ".credentials.yaml")
	for _, tc := range []Options{
		{Attach: "http://192.168.1.10:3080", SecretFile: credPath},
		{Attach: "https://127.0.0.1:3080", SecretFile: credPath},
		{Attach: "http://127.0.0.1:3080/path", SecretFile: credPath},
		{Attach: "http://127.0.0.1:3080", SecretFile: "relative/.credentials.yaml"},
	} {
		if _, err := New(tc); err == nil {
			t.Fatalf("New(%+v) succeeded, want validation error", tc)
		}
	}
}

type rotatingAttachState struct {
	mu     sync.Mutex
	secret []byte
	down   bool
	authOK atomic.Int32
}

func newRotatingAttachDSH(t *testing.T, secret []byte) (*httptest.Server, *rotatingAttachState) {
	t.Helper()
	st := &rotatingAttachState{secret: append([]byte(nil), secret...)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		down := st.down
		current := append([]byte(nil), st.secret...)
		st.mu.Unlock()
		if down {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/manifest.webmanifest" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"DeepSeek Harness"}`))
			return
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		authority := strings.ToLower(r.Host)
		sum := sha256.Sum256([]byte(authority))
		name := "dsh-auth-" + base64.RawURLEncoding.EncodeToString(sum[:])
		var raw string
		for _, part := range strings.Split(r.Header.Get("Cookie"), ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, name+"=") {
				raw = strings.TrimPrefix(part, name+"=")
			}
		}
		parts := strings.Split(raw, ".")
		if len(parts) != 3 || parts[0] != "v1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mac := hmac.New(sha256.New, current)
		_, _ = mac.Write([]byte(parts[1]))
		wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(parts[2]), []byte(wantSig)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var payload attachCookiePayload
		if err := json.Unmarshal(body, &payload); err != nil || payload.Version != 1 || payload.Authority != authority || payload.ExpiresAt <= time.Now().UnixMilli() {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		st.authOK.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!doctype html><title>DSH</title>"))
	}))
	t.Cleanup(server.Close)
	return server, st
}

func waitAttachState(t *testing.T, a *Adapter, wantReady bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if a.Ready() == wantReady {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("attach Ready = %v, want %v", a.Ready(), wantReady)
}

func TestAttachRecoversFromOutageWithoutClosingDone(t *testing.T) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(31 - i)
	}
	server, state := newRotatingAttachDSH(t, secret)
	credPath := writeAttachCredentials(t, secret, 0o600)
	a, err := New(Options{Attach: server.URL, SecretFile: credPath, StartupTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("New attach: %v", err)
	}
	a.attachPollInterval = 10 * time.Millisecond
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start attach: %v", err)
	}
	defer func() { _ = a.Stop(context.Background()) }()
	if !a.Ready() {
		t.Fatal("attach not ready initially")
	}
	state.mu.Lock()
	state.down = true
	state.mu.Unlock()
	waitAttachState(t, a, false)
	if a.Err() == nil {
		t.Fatal("transient outage did not set a diagnostic error")
	}
	select {
	case <-a.Done():
		t.Fatal("Done closed on a transient health outage")
	default:
	}
	state.mu.Lock()
	state.down = false
	state.mu.Unlock()
	waitAttachState(t, a, true)
	if a.Err() != nil {
		t.Fatalf("Err after recovery = %v", a.Err())
	}
	select {
	case <-a.Done():
		t.Fatal("Done closed after recovery")
	default:
	}
}

func TestAttachRecoversAfterSecretRotation(t *testing.T) {
	oldSecret := make([]byte, 32)
	newSecret := make([]byte, 32)
	for i := range oldSecret {
		oldSecret[i] = byte(i + 1)
		newSecret[i] = byte(i + 101)
	}
	server, state := newRotatingAttachDSH(t, oldSecret)
	credPath := writeAttachCredentials(t, oldSecret, 0o600)
	a, err := New(Options{Attach: server.URL, SecretFile: credPath, StartupTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("New attach: %v", err)
	}
	a.attachPollInterval = 10 * time.Millisecond
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start attach: %v", err)
	}
	defer func() { _ = a.Stop(context.Background()) }()
	// The existing server restarts with a new browser-session signing secret;
	// the old cookie is now rejected, and the credentials file is updated.
	state.mu.Lock()
	state.down = true
	state.mu.Unlock()
	waitAttachState(t, a, false)
	state.mu.Lock()
	state.secret = append([]byte(nil), newSecret...)
	state.down = false
	state.mu.Unlock()
	if err := os.WriteFile(credPath, []byte("version: 1\nrecords:\n  client-connection/browser-session:\n    kind: grant\n    payload:\n      version: 1\n      secret: "+base64.RawURLEncoding.EncodeToString(newSecret)+"\n"), 0o600); err != nil {
		t.Fatalf("rotate credentials: %v", err)
	}
	waitAttachState(t, a, true)
	select {
	case <-a.Done():
		t.Fatal("Done closed after secret rotation recovery")
	default:
	}
}
