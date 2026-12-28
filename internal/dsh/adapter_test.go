package dsh

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHelperDSHProcess is a fake `dsh --profile web` process used by tests.
// The wrapper script sets PLATFORM_DSH_HELPER=1 and re-executes this test
// binary with -test.run=^TestHelperDSHProcess$.
func TestHelperDSHProcess(t *testing.T) {
	if os.Getenv("PLATFORM_DSH_HELPER") != "1" {
		t.Skip("fake DSH process helper only")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper listen:", err)
		os.Exit(2)
	}
	const token = "test-launch-token"
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.URL.Query().Get("token") == token {
			http.SetCookie(w, &http.Cookie{Name: "dsh_session", Value: "ok", Path: "/", HttpOnly: true})
			w.Header().Set("Location", "/")
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		if r.URL.Path == "/" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.NotFound(w, r)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	fmt.Printf("dsh web: http://%s/?token=%s\n", ln.Addr().String(), token)
	for {
		time.Sleep(time.Hour)
	}
}

func fakeDSHCommand(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-dsh")
	// Single-quote the binary path for /bin/sh.
	quoted := "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
	body := "#!/bin/sh\nPLATFORM_DSH_HELPER=1 exec " + quoted + " -test.run=^TestHelperDSHProcess$ --\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestAdapterStartExchangeAndStop(t *testing.T) {
	home := filepath.Join(t.TempDir(), "dsh-home")
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a, err := New(Options{Command: fakeDSHCommand(t), Home: home, Logger: logger, StartupTimeout: 10 * time.Second, StopTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = a.Stop(context.Background()) }()
	if !a.Ready() {
		t.Fatal("adapter not ready after successful launch")
	}
	u := a.UpstreamURL()
	if u == nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatalf("upstream = %v", u)
	}
	if got := a.CookieHeader(); got != "dsh_session=ok" {
		t.Fatalf("CookieHeader = %q", got)
	}
	a.mu.Lock()
	cmd := a.cmd
	a.mu.Unlock()
	if cmd == nil || cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pdeathsig != syscall.SIGTERM {
		t.Fatalf("launch SysProcAttr = %+v, want Setpgid + Pdeathsig SIGTERM", cmd)
	}
	if strings.Contains(logs.String(), "test-launch-token") || strings.Contains(logs.String(), "dsh_session=ok") {
		t.Fatalf("logs leaked launch token or DSH cookie:\n%s", logs.String())
	}
	info, err := os.Stat(home)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("home mode = %v, err=%v", info, err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-a.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done not closed after Stop")
	}
	if a.Ready() {
		t.Fatal("Ready true after Stop")
	}
}

func TestAdapterStartFailure(t *testing.T) {
	a, err := New(Options{Command: filepath.Join(t.TempDir(), "does-not-exist"), Home: filepath.Join(t.TempDir(), "home")})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded for missing command")
	}
	if a.Ready() {
		t.Fatal("Ready true after failed start")
	}
}

func TestParseLaunchLineAndSanitize(t *testing.T) {
	u, token, ok := parseLaunchLine("dsh web: http://127.0.0.1:37951/?token=abc_DEF-123")
	if !ok || token != "abc_DEF-123" || u == nil || u.Host != "127.0.0.1:37951" {
		t.Fatalf("parseLaunchLine = %v %q %v", u, token, ok)
	}
	for _, bad := range []string{
		"dsh web: http://example.com:1/?token=x",
		"dsh web: https://127.0.0.1:1/?token=x",
		"dsh web: http://127.0.0.1:1/other?token=x",
		"unrelated",
	} {
		if _, _, ok := parseLaunchLine(bad); ok {
			t.Fatalf("unexpectedly parsed %q", bad)
		}
	}
	line := "dsh web: http://127.0.0.1:1/?token=secret&x=1"
	if got := sanitizeLine(line); strings.Contains(got, "secret") || !strings.Contains(got, "token=<redacted>") {
		t.Fatalf("sanitizeLine = %q", got)
	}
}
