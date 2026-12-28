package codeserver

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildArgsAndEnvAreFixedAndIsolated(t *testing.T) {
	opts := Options{Workspace: "/ws", UserDataDir: "/data/user", ExtensionsDir: "/data/ext", ConfigFile: "/data/config.yaml"}
	args := buildArgs(4321, opts)
	got := strings.Join(args, " ")
	for _, want := range []string{"--bind-addr 127.0.0.1:4321", "--auth none", "--disable-telemetry", "--disable-update-check", "--disable-proxy", "--user-data-dir /data/user", "--extensions-dir /data/ext", "--config /data/config.yaml", "/ws"} {
		if !strings.Contains(got, want) {
			t.Fatalf("args %q missing %q", got, want)
		}
	}
	for _, forbidden := range []string{"--trusted-origins", "--abs-proxy-base-path", "--cert", "--cert-key", "--enable-proposed-api"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("args unexpectedly contain %q: %q", forbidden, got)
		}
	}
	env := strings.Join(minimalEnv("/data/user", "/data/config.yaml"), "\n")
	if !strings.Contains(env, "HOME=/data/user") || !strings.Contains(env, "CODE_SERVER_CONFIG=/data/config.yaml") {
		t.Fatalf("minimal env = %q", env)
	}
	for _, forbidden := range []string{"PASSWORD=", "HASHED_PASSWORD=", "SSH_AUTH_SOCK=", "GITHUB_TOKEN="} {
		if strings.Contains(env, forbidden) {
			t.Fatalf("env unexpectedly contains %q", forbidden)
		}
	}
}

func TestHealthzAcceptsExpiredAndAlive(t *testing.T) {
	for _, status := range []string{"expired", "alive"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"status":%q}`, status)
		}))
		port := serverPort(t, srv.URL)
		a := &Adapter{}
		if err := a.healthz(port); err != nil {
			t.Errorf("healthz(%s): %v", status, err)
		}
		srv.Close()
	}
}

func TestHealthzRejectsMalformedAndBadStatus(t *testing.T) {
	for _, body := range []string{`{"status":"booting"}`, `not-json`, ``} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		a := &Adapter{}
		if err := a.healthz(serverPort(t, srv.URL)); err == nil {
			t.Errorf("healthz accepted body %q", body)
		}
		srv.Close()
	}
}

func TestRootAcceptsAuthNoneRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/?folder=/ws", http.StatusFound)
	}))
	defer srv.Close()
	a := &Adapter{}
	if err := a.rootOK(serverPort(t, srv.URL)); err != nil {
		t.Fatalf("rootOK: %v", err)
	}
}

func serverPort(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	port, err := net.LookupPort("tcp", u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestAdapterStartsFakeCodeServerAndStopsProcessGroup(t *testing.T) {
	script, marker := fakeCodeServer(t, 0)
	workspace := t.TempDir()
	userData := filepath.Join(t.TempDir(), "user-data")
	extensions := filepath.Join(t.TempDir(), "extensions")
	config := filepath.Join(t.TempDir(), "config.yaml")
	a, err := New(Options{Command: script, Workspace: workspace, UserDataDir: userData, ExtensionsDir: extensions, ConfigFile: config, StartupTimeout: 10 * time.Second, StopTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if a.URL() == nil {
		t.Fatal("URL is nil after Start")
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	got := string(data)
	for _, want := range []string{"--auth\nnone", "--disable-proxy", "--config\n" + config, "--user-data-dir\n" + userData, "--extensions-dir\n" + extensions, workspace} {
		if !strings.Contains(got, want) {
			t.Errorf("fake code-server args missing %q in %q", want, got)
		}
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("Done not closed after Stop")
	}
	if _, err := os.Stat(config); err != nil {
		t.Fatalf("config not created: %v", err)
	}
}

func TestAdapterPostStartHealthFailureClosesDone(t *testing.T) {
	script, _ := fakeCodeServer(t, 2)
	workspace := t.TempDir()
	a, err := New(Options{Command: script, Workspace: workspace, UserDataDir: filepath.Join(t.TempDir(), "u"), ExtensionsDir: filepath.Join(t.TempDir(), "e"), ConfigFile: filepath.Join(t.TempDir(), "c.yaml"), StartupTimeout: 5 * time.Second, StopTimeout: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.healthInterval = 10 * time.Millisecond
	a.healthLimit = 2
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-a.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Done did not close after post-start health failure")
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after health failure: %v", err)
	}
	select {
	case <-a.procDone:
	default:
		t.Fatal("process not reaped after Stop following health failure")
	}
}

func TestAdapterRejectsMissingWorkspace(t *testing.T) {
	_, err := New(Options{Command: "code-server", Workspace: filepath.Join(t.TempDir(), "missing"), UserDataDir: t.TempDir(), ExtensionsDir: t.TempDir(), ConfigFile: filepath.Join(t.TempDir(), "c.yaml")})
	if err == nil {
		t.Fatal("New accepted missing workspace")
	}
}

// fakeCodeServer writes a tiny Python HTTP server to a temp script and returns
// its path plus a marker file that records the argv it received.
func fakeCodeServer(t *testing.T, failAfter int) (string, string) {
	t.Helper()
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("python3 unavailable for fake code-server")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-code-server")
	marker := filepath.Join(dir, "argv.txt")
	body := `#!/bin/sh
printf '%s\n' "$@" > __MARKER__
port=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--bind-addr" ]; then port="${arg##*:}"; fi
  prev="$arg"
done
exec python3 - "$port" <<'PY'
import http.server, json, sys
port = int(sys.argv[1])
fail_after = __FAIL_AFTER__
count = [0]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            count[0] += 1
            if fail_after and count[0] > fail_after:
                self.send_response(503); self.end_headers(); return
            body = json.dumps({"status":"expired"}).encode()
            self.send_response(200); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body); return
        if self.path == "/":
            self.send_response(302); self.send_header("Location", "/?folder=/ws"); self.end_headers(); return
        self.send_response(404); self.end_headers()
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
PY
`
	body = strings.ReplaceAll(body, "__MARKER__", marker)
	body = strings.ReplaceAll(body, "__FAIL_AFTER__", fmt.Sprintf("%d", failAfter))
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, marker
}
