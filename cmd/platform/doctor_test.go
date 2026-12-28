package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"platform/internal/adminrpc"
	"platform/internal/config"
)

type doctorTestEnv struct {
	root      string
	home      string
	release   string
	exe       string
	config    string
	workspace string
	state     string
	runtime   string
	unit      string
	socket    string
	values    map[string]string
}

func newDoctorTestEnv(t *testing.T, port int, withUnit, withServe bool) *doctorTestEnv {
	t.Helper()
	root := t.TempDir()
	e := &doctorTestEnv{
		root:      root,
		home:      filepath.Join(root, "home"),
		release:   filepath.Join(root, "release"),
		exe:       filepath.Join(root, "release", "bin", "platform"),
		config:    filepath.Join(root, "home", ".config", "platform", "config.toml"),
		workspace: filepath.Join(root, "workspace"),
		state:     filepath.Join(root, ".local", "state", "platform"),
		runtime:   filepath.Join(root, "run", "platform"),
		unit:      filepath.Join(root, "home", ".config", "systemd", "user", "platform.service"),
		socket:    filepath.Join(root, "run", "platform", "admin.sock"),
		values:    map[string]string{},
	}
	e.values["HOME"] = e.home
	e.values["XDG_RUNTIME_DIR"] = filepath.Join(root, "run")
	e.values["XDG_STATE_HOME"] = filepath.Join(root, ".local", "state")
	for _, dir := range []string{
		filepath.Join(e.release, "bin"), filepath.Join(e.release, "web"),
		e.workspace, e.state, e.runtime, filepath.Dir(e.unit),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Release web assets and executable must exist; doctor only inspects them.
	if err := os.WriteFile(filepath.Join(e.release, "web", "index.html"), []byte("<!doctype html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A real regular file is enough to make the unit check pass.
	if wireless := withUnit; wireless {
		if err := os.WriteFile(e.unit, []byte("[Service]\nExecStart=true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.WorkspaceRoot = e.workspace
	cfg.PWAOrigin = "https://node.tail.example"
	cfg.ListenAddr = "127.0.0.1"
	cfg.ListenPort = port
	cfg.StateDir = e.state
	cfg.RuntimeDir = e.runtime
	cfg.LogLevel = "info"
	raw := []byte("workspaceRoot = \"" + e.workspace + "\"\n" +
		"[listen]\naddr = \"127.0.0.1\"\nport = " + itoa(port) + "\n" +
		"[pwa]\norigin = \"https://node.tail.example\"\n" +
		"[state]\ndir = \"" + e.state + "\"\n" +
		"[runtime]\ndir = \"" + e.runtime + "\"\n" +
		"[log]\nlevel = \"info\"\n")
	if err := os.MkdirAll(filepath.Dir(e.config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if withServe {
		// not represented in config; faked runner checks it
	}
	_ = cfg
	return e
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func (e *doctorTestEnv) getenv(key string) string { return e.values[key] }

func doctorTestDeps(env *doctorTestEnv, withServe bool, status adminrpc.Status, statusErr error) doctorDeps {
	deps := defaultDoctorDeps(env.getenv)
	deps.executable = func() (string, error) { return env.exe, nil }
	deps.lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	deps.runCommand = func(_ context.Context, name string, args ...string) (string, error) {
		key := name + " " + strings.Join(args, " ")
		switch key {
		case "systemctl --user is-active platform.service":
			return "active\n", nil
		case "tailscale status --json":
			return `{"Self":{"DNSName":"node.tail.example."}}`, nil
		case "tailscale serve status":
			if withServe {
				return "https://node.tail.example (tailnet only)\n|-- / proxy http://127.0.0.1:19000\n", nil
			}
			return "No serve config\n", nil
		}
		return "", errors.New("unexpected command: " + key)
	}
	deps.adminStatus = func(context.Context, string) (adminrpc.Status, error) {
		return status, statusErr
	}
	return deps
}

func healthyStatus() adminrpc.Status {
	return adminrpc.Status{
		Ready: true, SessionID: "s-test", Capabilities: []string{"pty.v1", "fs.v1"},
		Plugins: []adminrpc.PluginStatus{
			{PluginID: "pty", Healthy: true, Capabilities: []string{"pty.v1"}},
			{PluginID: "fs", Healthy: true, Capabilities: []string{"fs.v1"}},
		},
	}
}

func TestDoctorAllOKAndJSON(t *testing.T) {
	env := newDoctorTestEnv(t, 19000, true, true)
	ln, err := net.Listen("unix", env.socket)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()
	if err := os.Chmod(env.socket, 0o600); err != nil {
		t.Fatal(err)
	}
	deps := doctorTestDeps(env, true, healthyStatus(), nil)
	var out bytes.Buffer
	err = runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out)
	if err != nil {
		t.Fatalf("doctor all-ok: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "[FAIL]") {
		t.Fatalf("all-ok output has failure:\n%s", out.String())
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(out.String()), &report); err == nil {
		t.Fatalf("text mode unexpectedly valid JSON? %v", report)
	}

	// JSON mode with warnings still returns structured checks.
	jenv := newDoctorTestEnv(t, 19000, false, false)
	jdeps := doctorTestDeps(jenv, false, healthyStatus(), errors.New("admin service is not running"))
	// No socket means admin-status is not called; systemd/unit/admin/serve are warnings.
	var jout bytes.Buffer
	err = runDoctorWith(context.Background(), []string{"--config", jenv.config, "--json"}, jdeps, "", &jout)
	if err != nil {
		// There may be no hard failures in this scenario; if any arise, keep the
		// JSON parse assertion below honest by only accepting nil here.
		t.Fatalf("doctor json with warnings returned error: %v\n%s", err, jout.String())
	}
	var parsed doctorReport
	if err := json.Unmarshal(jout.Bytes(), &parsed); err != nil {
		t.Fatalf("doctor --json output is not JSON: %v\n%s", err, jout.String())
	}
	if !parsed.OK || len(parsed.Checks) == 0 {
		t.Fatalf("doctor JSON = %+v", parsed)
	}
}

func TestDoctorReportsFailuresAndStrictWarnings(t *testing.T) {
	env := newDoctorTestEnv(t, 19000, true, true)
	ln, err := net.Listen("unix", env.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(env.socket, 0o644); err != nil {
		t.Fatal(err)
	}
	deps := doctorTestDeps(env, true, healthyStatus(), nil)
	var out bytes.Buffer
	err = runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out)
	if err == nil || !strings.Contains(out.String(), "[FAIL] admin socket") {
		t.Fatalf("doctor wrong socket perms error = %v, output:\n%s", err, out.String())
	}

	// Bad plugin state is a fail (and no socket problem when using all-ok env).
	env2 := newDoctorTestEnv(t, 19000, true, true)
	ln2, err := net.Listen("unix", env2.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	_ = os.Chmod(env2.socket, 0o600)
	bad := healthyStatus()
	bad.Plugins[0].Healthy = false
	bad.Plugins[0].Failed = true
	var out2 bytes.Buffer
	err = runDoctorWith(context.Background(), []string{"--config", env2.config}, doctorTestDeps(env2, true, bad, nil), "", &out2)
	if err == nil || !strings.Contains(out2.String(), "[FAIL] plugins") {
		t.Fatalf("doctor unhealthy plugins error = %v, output:\n%s", err, out2.String())
	}

	// Missing Serve is warning-only; --strict turns it into failure.
	env3 := newDoctorTestEnv(t, 19000, false, false)
	ln3, err := net.Listen("unix", env3.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln3.Close()
	_ = os.Chmod(env3.socket, 0o600)
	deps3 := doctorTestDeps(env3, false, healthyStatus(), nil)
	var out3 bytes.Buffer
	if err := runDoctorWith(context.Background(), []string{"--config", env3.config}, deps3, "", &out3); err != nil {
		t.Fatalf("doctor warning-only should succeed: %v\n%s", err, out3.String())
	}
	var out4 bytes.Buffer
	if err := runDoctorWith(context.Background(), []string{"--config", env3.config, "--strict"}, doctorTestDeps(env3, false, healthyStatus(), nil), "", &out4); err == nil {
		t.Fatalf("doctor --strict should fail on warnings:\n%s", out4.String())
	}
}

func appendDoctorConfig(t *testing.T, env *doctorTestEnv, extra string) {
	t.Helper()
	f, err := os.OpenFile(env.config, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(extra); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func doctorCheckByName(t *testing.T, report doctorReport, name string) doctorCheck {
	t.Helper()
	for _, c := range report.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("doctor report has no check %q: %+v", name, report.Checks)
	return doctorCheck{}
}

func TestDoctorHosttermDiagnostics(t *testing.T) {
	t.Run("disabled warns with enable action", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
			t.Fatalf("doctor with warnings returned error: %v\n%s", err, out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[warn] hostterm:") ||
			!strings.Contains(text, "platform setup --force --hostterm") ||
			!strings.Contains(text, "[hostterm] enabled = true") {
			t.Fatalf("disabled hostterm diagnostic missing warn/action:\n%s", text)
		}
	})

	t.Run("enabled with tmux available is ok", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		appendDoctorConfig(t, env, "\n[hostterm]\nenabled = true\nsources = [\"tmux\"]\n")
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		deps.lookPath = func(name string) (string, error) {
			if name == "tmux" {
				return "/usr/bin/tmux", nil
			}
			return "", errors.New("not found")
		}
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
			t.Fatalf("doctor with available tmux: %v\n%s", err, out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[ok] hostterm: enabled: available sources tmux") ||
			!strings.Contains(text, "no kill") {
			t.Fatalf("available hostterm diagnostic missing ok message:\n%s", text)
		}
	})

	t.Run("enabled with no mux executable fails", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		appendDoctorConfig(t, env, "\n[hostterm]\nenabled = true\nsources = [\"tmux\", \"screen\"]\n")
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		deps.lookPath = func(name string) (string, error) { return "", errors.New("not found") }
		var out bytes.Buffer
		err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out)
		if err == nil {
			t.Fatalf("doctor with no mux executable should fail:\n%s", out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[FAIL] hostterm:") ||
			!strings.Contains(text, "hostterm.v1 will not be advertised") {
			t.Fatalf("missing-mux hostterm diagnostic not clear:\n%s", text)
		}
	})
}

func TestDoctorPluginReposDiagnostics(t *testing.T) {
	t.Run("default official repository reports ok", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
			t.Fatalf("doctor with defaults returned error: %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "[ok] plugin repos: 1 configured: platform") {
			t.Fatalf("missing default plugin repo diagnostic:\n%s", out.String())
		}
	})

	t.Run("configured reports repoIds only", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		const indexURL = "https://plugins.example.test/index.json"
		const publicKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		appendDoctorConfig(t, env, "\n[[pluginRepos]]\nrepoId = \"curated\"\nindexUrl = \""+indexURL+"\"\npublicKeys = [\""+publicKey+"\"]\n")
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
			t.Fatalf("doctor with configured repo: %v\n%s", err, out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[ok] plugin repos: 1 configured: curated") {
			t.Fatalf("configured plugin repos diagnostic missing ok:\n%s", text)
		}
		if strings.Contains(text, indexURL) || strings.Contains(text, publicKey) {
			t.Fatalf("doctor leaked repo URL/public key:\n%s", text)
		}
	})
}

func TestDoctorPluginStoreDiagnostics(t *testing.T) {
	writeCatalog := func(t *testing.T, env *doctorTestEnv, content string) {
		t.Helper()
		store := filepath.Join(env.state, "plugin-store")
		if err := os.MkdirAll(store, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(store, "catalog.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("absent is ok not created yet", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
			t.Fatalf("doctor without plugin-store: %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "[ok] plugin store:") ||
			!strings.Contains(out.String(), "not created yet") {
			t.Fatalf("missing plugin-store absent diagnostic:\n%s", out.String())
		}
	})

	t.Run("valid catalog is ok", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		writeCatalog(t, env, `{"schemaVersion":1,"plugins":{}}`)
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
			t.Fatalf("doctor with valid catalog: %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "[ok] plugin store:") ||
			!strings.Contains(out.String(), "schemaVersion=1") ||
			!strings.Contains(out.String(), "no repair or reset") {
			t.Fatalf("missing valid plugin-store diagnostic:\n%s", out.String())
		}
	})

	t.Run("corrupt catalog fails closed without reset", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		writeCatalog(t, env, `{"schemaVersion":1,"plugins":`)
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out)
		if err == nil {
			t.Fatalf("doctor with corrupt catalog should fail:\n%s", out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[FAIL] plugin store:") ||
			!strings.Contains(text, "corrupt") ||
			!strings.Contains(text, "fail closed") ||
			!strings.Contains(text, "Do not delete/reset") {
			t.Fatalf("corrupt plugin-store diagnostic not clear:\n%s", text)
		}
	})

	t.Run("packages without catalog fails closed", func(t *testing.T) {
		env := newDoctorTestEnv(t, 19000, false, false)
		pkgDir := filepath.Join(env.state, "plugin-store", "packages", "dev.example.echo")
		if err := os.MkdirAll(pkgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
		var out bytes.Buffer
		err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out)
		if err == nil {
			t.Fatalf("doctor with packages but no catalog should fail:\n%s", out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[FAIL] plugin store:") ||
			!strings.Contains(text, "missing while") ||
			!strings.Contains(text, "fail closed") {
			t.Fatalf("missing-catalog diagnostic not clear:\n%s", text)
		}
	})
}

func TestDoctorNewDiagnosticsJSONStaysValid(t *testing.T) {
	env := newDoctorTestEnv(t, 19000, false, false)
	appendDoctorConfig(t, env, "\n[hostterm]\nenabled = true\nsources = [\"tmux\"]\n\n[[pluginRepos]]\nrepoId = \"curated\"\nindexUrl = \"https://plugins.example.test/index.json\"\npublicKeys = [\"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\"]\n")
	store := filepath.Join(env.state, "plugin-store")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "catalog.json"), []byte(`{"schemaVersion":1,"plugins":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
	deps.lookPath = func(name string) (string, error) {
		if name == "tmux" {
			return "/usr/bin/tmux", nil
		}
		return "", errors.New("not found")
	}
	var out bytes.Buffer
	if err := runDoctorWith(context.Background(), []string{"--config", env.config, "--json"}, deps, "", &out); err != nil {
		t.Fatalf("doctor --json with new checks: %v\n%s", err, out.String())
	}
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("doctor --json output invalid: %v\n%s", err, out.String())
	}
	if !report.OK {
		t.Fatalf("doctor --json report not ok: %+v", report)
	}
	for name, want := range map[string]string{
		"hostterm":     "ok",
		"plugin repos": "ok",
		"plugin store": "ok",
	} {
		check := doctorCheckByName(t, report, name)
		if check.Status != want {
			t.Fatalf("check %q status = %q, want %q (%s)", name, check.Status, want, check.Message)
		}
	}
	if strings.Contains(out.String(), "plugins.example.test") ||
		strings.Contains(out.String(), "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=") {
		t.Fatalf("doctor JSON leaked repo URL/public key:\n%s", out.String())
	}
}

func TestDoctorPluginStoreWrongShapeFails(t *testing.T) {
	env := newDoctorTestEnv(t, 19000, false, false)
	store := filepath.Join(env.state, "plugin-store")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "catalog.json"), []byte(`{"schemaVersion":1,"plugins":{"bad":{"enabled":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := doctorTestDeps(env, false, healthyStatus(), errors.New("admin service is not running"))
	var out bytes.Buffer
	err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out)
	if err == nil || !strings.Contains(out.String(), "[FAIL] plugin store:") ||
		!strings.Contains(out.String(), "incomplete plugin entry") {
		t.Fatalf("doctor wrong-shape catalog error = %v, output:\n%s", err, out.String())
	}
}

func TestDoctorDisplaysOwnerAccessMode(t *testing.T) {
	env := newDoctorTestEnv(t, 19000, true, true)
	raw, err := os.ReadFile(env.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.config, append(raw, []byte("\n[admin]\nmode = \"owner\"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", env.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(env.socket, 0o600); err != nil {
		t.Fatal(err)
	}
	deps := doctorTestDeps(env, true, healthyStatus(), nil)
	var out bytes.Buffer
	if err := runDoctorWith(context.Background(), []string{"--config", env.config}, deps, "", &out); err != nil {
		t.Fatalf("doctor owner: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "accessMode=owner") {
		t.Fatalf("doctor owner output lacks accessMode owner:\n%s", out.String())
	}
}
