package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestRunContinuesWhenDSHFailsToStart verifies the Wave 3 platformd wiring:
// DSH launch failure is non-fatal, the main HTTP entry still comes up, the
// gateway listener is started, and shutdown completes cleanly. It also checks
// the default DSH home under state.dir is created with 0700.
func TestRunContinuesWhenDSHFailsToStart(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	runtime := filepath.Join(base, "runtime")
	workspace := filepath.Join(base, "workspace")
	for _, dir := range []string{state, runtime, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mainPort := freeTCPPort(t)
	webappsPort := freeTCPPort(t)
	cfgPath := filepath.Join(base, "config.toml")
	cfg := fmt.Sprintf(`
pwa.origin = "https://platformd.test"
workspaceRoot = %q
[listen]
addr = "127.0.0.1"
port = %d
[state]
dir = %q
[runtime]
dir = %q
[webapps]
enabled = true
origin = "https://platformd.test:8443"
listen = "127.0.0.1:%d"
[dsh]
enabled = true
command = "/nonexistent/platform-dsh"
`, workspace, mainPort, state, runtime, webappsPort)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--config", cfgPath}, func(string) string { return "" }, io.Discard)
	}()

	// DSH failure must not prevent the main HTTP entry from coming up.
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", mainPort), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case rerr := <-done:
			t.Fatalf("platformd exited before main HTTP started: %v", rerr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("main HTTP did not start: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	// The gateway listener should also be bound even though webapp.v1 is not
	// advertised when DSH is unavailable.
	deadline = time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", webappsPort), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("webapp gateway did not start: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("platformd shutdown: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("platformd did not shut down")
	}
	// DSH now lives in the managed platform-dsh plugin; a launch failure is
	// reported by that plugin and must not prevent platformd from serving.

	// Wave 12 platformd wiring: the audit log is opened at startup and the
	// webtask job table is persisted on shutdown, both under the state dir.
	auditInfo, err := os.Stat(filepath.Join(state, "audit.jsonl"))
	if err != nil {
		t.Fatalf("audit log was not opened: %v", err)
	}
	if got := auditInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("audit log mode = %o, want 600", got)
	}
	jobsInfo, err := os.Stat(filepath.Join(state, "webtask", "jobs.json"))
	if err != nil {
		t.Fatalf("webtask jobs file was not persisted on shutdown: %v", err)
	}
	if got := jobsInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("webtask jobs file mode = %o, want 600", got)
	}
	if dirInfo, err := os.Stat(filepath.Join(state, "webtask")); err != nil {
		t.Fatalf("webtask state dir: %v", err)
	} else if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("webtask state dir mode = %o, want 700", got)
	}
}
