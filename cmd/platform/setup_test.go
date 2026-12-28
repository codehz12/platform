package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"platform/internal/adminrpc"
	"platform/internal/config"
)

type setupTestEnv struct {
	home      string
	config    string
	workspace string
	state     string
	runtime   string
	values    map[string]string
}

func newSetupTestEnv(t *testing.T) *setupTestEnv {
	t.Helper()
	root := t.TempDir()
	env := &setupTestEnv{
		home:      filepath.Join(root, "home"),
		config:    filepath.Join(root, "home", ".config", "platform", "config.toml"),
		workspace: filepath.Join(root, "workspace"),
		state:     filepath.Join(root, ".local", "state", "platform"),
		runtime:   filepath.Join(root, "run", "platform"),
		values:    map[string]string{},
	}
	for _, dir := range []string{env.home, env.workspace, filepath.Dir(env.config)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	env.values["HOME"] = env.home
	env.values["XDG_RUNTIME_DIR"] = filepath.Join(root, "run")
	env.values["XDG_STATE_HOME"] = filepath.Join(root, ".local", "state")
	return env
}

func (e *setupTestEnv) getenv(key string) string { return e.values[key] }

func setupTestDeps(env *setupTestEnv, in string, calls *[]string) setupDeps {
	dns := `{"Self":{"DNSName":"node.tail.example."}}`
	deps := defaultSetupDeps(strings.NewReader(in), env.getenv, &bytes.Buffer{})
	deps.out = &bytes.Buffer{}
	deps.now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) }
	deps.lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	deps.runCommand = func(_ context.Context, name string, args ...string) (string, error) {
		if calls != nil {
			*calls = append(*calls, name+" "+strings.Join(args, " "))
		}
		switch name + " " + strings.Join(args, " ") {
		case "tailscale status --json":
			return dns, nil
		case "tailscale serve status":
			return "No serve config\n", nil
		case "systemctl --user daemon-reload":
			return "", nil
		case "systemctl --user enable --now platform.service":
			return "", nil
		case "systemctl --user is-active platform.service":
			return "active\n", nil
		case "tailscale serve status --json":
			return "", nil
		}
		return "", fmt.Errorf("unexpected fake command: %s %s", name, strings.Join(args, " "))
	}
	deps.adminStatus = func(context.Context, string) (adminrpc.Status, error) {
		return adminrpc.Status{}, errors.New("admin service is not running")
	}
	deps.adminPair = func(context.Context, string) (adminrpc.PairResult, error) {
		return adminrpc.PairResult{}, errors.New("admin service is not running")
	}
	return deps
}

func TestSetupNonInteractiveWritesValidConfig(t *testing.T) {
	env := newSetupTestEnv(t)
	var calls []string
	deps := setupTestDeps(env, "", &calls)
	deps.out = &bytes.Buffer{}

	args := []string{
		"--non-interactive",
		"--config", env.config,
		"--workspace", env.workspace,
		"--port", "19001",
		"--origin", "https://node.tail.example",
	}
	if err := runSetupWith(context.Background(), args, deps); err != nil {
		t.Fatalf("setup non-interactive: %v", err)
	}

	raw, err := os.ReadFile(env.config)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	cfg, err := config.Load(env.config, func(string) string { return "" })
	if err != nil {
		t.Fatalf("load written config: %v\n%s", err, raw)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("written config invalid: %v\n%s", err, raw)
	}
	if cfg.WorkspaceRoot != env.workspace || cfg.ListenPort != 19001 ||
		cfg.PWAOrigin != "https://node.tail.example" ||
		cfg.ListenAddr != "127.0.0.1" {
		t.Fatalf("written config = %+v", cfg)
	}
	if cfg.AdminMode != "owner" {
		t.Fatalf("new setup config admin mode = %q, want owner", cfg.AdminMode)
	}
	if !strings.Contains(string(raw), "[listen]") || strings.Contains(string(raw), "token") || strings.Contains(string(raw), "pairing") {
		t.Fatalf("unexpected generated config:\n%s", raw)
	}
	info, err := os.Stat(env.config)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions = %04o, want 0600", info.Mode().Perm())
	}
	out := deps.out.(*bytes.Buffer).String()
	if !strings.Contains(out, "Config written:") || !strings.Contains(out, "tailscale serve --bg") {
		t.Fatalf("setup output lacks guidance:\n%s", out)
	}
	for _, c := range calls {
		if strings.Contains(c, "serve --bg") || strings.Contains(c, "enable-linger") {
			t.Fatalf("setup unexpectedly ran unsafe/privileged command: %s", c)
		}
	}
}

func TestSetupExistingConfigRequiresForceAndBacksUp(t *testing.T) {
	env := newSetupTestEnv(t)
	original := "workspaceRoot = \"/old\"\n"
	if err := os.WriteFile(env.config, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	baseArgs := []string{
		"--non-interactive",
		"--config", env.config,
		"--workspace", env.workspace,
		"--port", "19002",
		"--origin", "https://node.tail.example",
	}

	// Without --force: refuse to overwrite.
	deps := setupTestDeps(env, "", nil)
	err := runSetupWith(context.Background(), baseArgs, deps)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("setup without --force error = %v, want --force hint", err)
	}
	if raw, _ := os.ReadFile(env.config); string(raw) != original {
		t.Fatalf("config modified without --force: %q", raw)
	}

	// With --force: valid replacement plus 0600 backup containing old bytes.
	forceArgs := append(append([]string(nil), baseArgs...), "--force")
	deps = setupTestDeps(env, "", nil)
	if err := runSetupWith(context.Background(), forceArgs, deps); err != nil {
		t.Fatalf("setup --force: %v", err)
	}
	backups, _ := filepath.Glob(env.config + ".bak.*")
	if len(backups) != 1 {
		t.Fatalf("backup count = %d, want 1: %v", len(backups), backups)
	}
	if raw, _ := os.ReadFile(backups[0]); string(raw) != original {
		t.Fatalf("backup content = %q, want original", raw)
	}
	info, _ := os.Stat(backups[0])
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions = %04o, want 0600", info.Mode().Perm())
	}
}

func TestSetupInteractiveUsesDefaultsAndCreatesNothingUnexpected(t *testing.T) {
	env := newSetupTestEnv(t)
	// Default workspace is $HOME/workspace; make it exist so no creation prompt.
	defaultWS := filepath.Join(env.home, "workspace")
	if err := os.MkdirAll(defaultWS, 0o700); err != nil {
		t.Fatal(err)
	}
	deps := setupTestDeps(env, "\n\n\n", nil)
	if err := runSetupWith(context.Background(), []string{"--config", env.config}, deps); err != nil {
		t.Fatalf("interactive setup: %v", err)
	}
	cfg, err := config.Load(env.config, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkspaceRoot != defaultWS || cfg.ListenPort != 8787 || cfg.PWAOrigin != "https://node.tail.example" {
		t.Fatalf("interactive defaults produced %+v", cfg)
	}
	out := deps.out.(*bytes.Buffer).String()
	if !strings.Contains(out, "Workspace directory") || !strings.Contains(out, "PWA HTTPS origin") {
		t.Fatalf("interactive setup did not prompt:\n%s", out)
	}
}

func TestSetupMissingWorkspaceInteractiveCanDeclineCreate(t *testing.T) {
	env := newSetupTestEnv(t)
	missing := filepath.Join(env.home, "missing-ws")
	deps := setupTestDeps(env, missing+"\nn\n", nil)
	err := runSetupWith(context.Background(), []string{"--config", env.config}, deps)
	if err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("setup error = %v, want workspace error", err)
	}
	if _, statErr := os.Stat(env.config); !os.IsNotExist(statErr) {
		t.Fatalf("config unexpectedly written after declining workspace create")
	}
}

func TestSetupStartServiceUsesSystemctlAndShowsStatus(t *testing.T) {
	env := newSetupTestEnv(t)
	unitDir := filepath.Join(env.home, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(unitDir, "platform.service")
	if err := os.WriteFile(unit, []byte("[Service]\nExecStart=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	deps := setupTestDeps(env, "", &calls)
	deps.adminStatus = func(context.Context, string) (adminrpc.Status, error) {
		return adminrpc.Status{
			Ready: true, SessionID: "s-test", Capabilities: []string{"pty.v1", "fs.v1"},
			Plugins: []adminrpc.PluginStatus{
				{PluginID: "pty", Healthy: true, Capabilities: []string{"pty.v1"}},
				{PluginID: "fs", Healthy: true, Capabilities: []string{"fs.v1"}},
			},
		}, nil
	}
	args := []string{
		"--non-interactive", "--start-service",
		"--config", env.config, "--workspace", env.workspace,
		"--port", "19003", "--origin", "https://node.tail.example",
	}
	if err := runSetupWith(context.Background(), args, deps); err != nil {
		t.Fatalf("setup --start-service: %v", err)
	}
	joined := strings.Join(calls, "\n")
	if !strings.Contains(joined, "systemctl --user daemon-reload") ||
		!strings.Contains(joined, "systemctl --user enable --now platform.service") {
		t.Fatalf("systemctl calls = %v", calls)
	}
	out := deps.out.(*bytes.Buffer).String()
	if !strings.Contains(out, "Service status: ready=true session=s-test") {
		t.Fatalf("setup output missing status:\n%s", out)
	}
	if strings.Contains(out, "pairing code:") {
		t.Fatalf("non-interactive setup unexpectedly generated a pairing code")
	}
}

func TestSetupConfigRoundTripsWorkspaceSeedsAndHostterm(t *testing.T) {
	env := newSetupTestEnv(t)
	base := t.TempDir()
	rootA := filepath.Join(base, "a")
	rootB := filepath.Join(base, "b")
	for _, dir := range []string{rootA, rootB} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.PWAOrigin = "https://node.tail.example"
	cfg.StateDir = env.state
	cfg.RuntimeDir = env.runtime
	cfg.WorkspaceRoot = env.workspace
	cfg.HosttermEnabled = true
	cfg.HosttermSources = []string{"tmux"}
	cfg.AdminRemote = true
	cfg.WebAppsEnabled = true
	cfg.WebAppsOrigin = "https://node.tail.example:8443"
	cfg.WebAppsListen = "127.0.0.1:8790"
	cfg.DSHEnabled = true
	cfg.DSHCommand = "/opt/dsh/bin/dsh"
	cfg.DSHHome = "/tmp/platform-dsh-home"
	cfg.CodeServerEnabled = true
	cfg.CodeServerOrigin = "https://node.tail.example:8444"
	cfg.CodeServerListen = "127.0.0.1:8791"
	cfg.CodeServerCommand = "/opt/code-server/bin/code-server"
	cfg.CodeServerWorkspace = rootA
	cfg.CodeServerUserDataDir = filepath.Join(base, "cs-user")
	cfg.CodeServerExtensionsDir = filepath.Join(base, "cs-ext")
	profileSource := filepath.Join(base, "vscode-user")
	extensionsSource := filepath.Join(base, "vscode-extensions")
	for _, dir := range []string{profileSource, extensionsSource} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg.CodeServerSyncProfile = true
	cfg.CodeServerProfileSource = profileSource
	cfg.CodeServerSyncExtensions = true
	cfg.CodeServerExtensionsSource = extensionsSource
	cfg.Workspaces = []config.WorkspaceSeed{
		{WorkspaceID: "ws-a", Label: "A", Root: rootA, Scopes: []string{"fs.read", "fs.write"}},
		{WorkspaceID: "ws-b", Label: "B", Root: rootB},
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PluginRepos = []config.PluginRepo{{
		RepoID:     "curated",
		IndexURL:   "https://plugins.example.test/index.json",
		PublicKeys: []string{base64.StdEncoding.EncodeToString(pub)},
	}}
	data, err := encodeSetupConfig(cfg)
	if err != nil {
		t.Fatalf("encodeSetupConfig: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v\n%s", err, data)
	}
	if err := loaded.Validate(); err != nil {
		t.Fatalf("Validate: %v\n%s", err, data)
	}
	if !loaded.HosttermEnabled || len(loaded.HosttermSources) != 1 || loaded.HosttermSources[0] != "tmux" {
		t.Fatalf("hostterm not preserved: %+v", loaded)
	}
	if !loaded.WebAppsEnabled || loaded.WebAppsOrigin != "https://node.tail.example:8443" || loaded.WebAppsListen != "127.0.0.1:8790" ||
		!loaded.DSHEnabled || loaded.DSHCommand != "/opt/dsh/bin/dsh" || loaded.DSHHome != "/tmp/platform-dsh-home" {
		t.Fatalf("webapps/dsh not preserved: %+v", loaded)
	}
	if !loaded.CodeServerEnabled || loaded.CodeServerOrigin != "https://node.tail.example:8444" || loaded.CodeServerListen != "127.0.0.1:8791" ||
		loaded.CodeServerCommand != "/opt/code-server/bin/code-server" || loaded.CodeServerWorkspace != rootA ||
		loaded.CodeServerUserDataDir != filepath.Join(base, "cs-user") || loaded.CodeServerExtensionsDir != filepath.Join(base, "cs-ext") {
		t.Fatalf("code-server not preserved: %+v", loaded)
	}
	if !loaded.CodeServerSyncProfile || loaded.CodeServerProfileSource != profileSource ||
		!loaded.CodeServerSyncExtensions || loaded.CodeServerExtensionsSource != extensionsSource {
		t.Fatalf("code-server profile sync not preserved: %+v", loaded)
	}
	if !loaded.AdminRemote {
		t.Fatalf("admin.remote not preserved: %+v", loaded)
	}
	if len(loaded.PluginRepos) != 1 || loaded.PluginRepos[0].RepoID != "curated" ||
		loaded.PluginRepos[0].IndexURL != "https://plugins.example.test/index.json" ||
		len(loaded.PluginRepos[0].PublicKeys) != 1 {
		t.Fatalf("plugin repos not preserved: %+v", loaded.PluginRepos)
	}
	if len(loaded.Workspaces) != 2 || loaded.Workspaces[0].WorkspaceID != "ws-a" ||
		loaded.Workspaces[0].Root != rootA || len(loaded.Workspaces[0].Scopes) != 2 ||
		loaded.Workspaces[1].WorkspaceID != "ws-b" || loaded.Workspaces[1].Root != rootB {
		t.Fatalf("workspace seeds not preserved: %+v", loaded.Workspaces)
	}
}

func TestSetupHosttermFlagsEnableDiscovery(t *testing.T) {
	env := newSetupTestEnv(t)
	deps := setupTestDeps(env, "", nil)
	args := []string{
		"--non-interactive",
		"--config", env.config,
		"--workspace", env.workspace,
		"--port", "19004",
		"--origin", "https://node.tail.example",
		"--hostterm-sources", "tmux",
	}
	if err := runSetupWith(context.Background(), args, deps); err != nil {
		t.Fatalf("setup --hostterm-sources: %v", err)
	}
	cfg, err := config.Load(env.config, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HosttermEnabled || len(cfg.HosttermSources) != 1 || cfg.HosttermSources[0] != "tmux" {
		t.Fatalf("hostterm not enabled by flags: %+v", cfg.HosttermSources)
	}
	out := deps.out.(*bytes.Buffer).String()
	if !strings.Contains(out, "Host mux discovery enabled") {
		t.Fatalf("setup output lacks hostterm guidance:\n%s", out)
	}
}

func TestSetupInteractiveCanEnableHostterm(t *testing.T) {
	env := newSetupTestEnv(t)
	defaultWS := filepath.Join(env.home, "workspace")
	if err := os.MkdirAll(defaultWS, 0o700); err != nil {
		t.Fatal(err)
	}
	deps := setupTestDeps(env, "\n\n\ny\n", nil)
	if err := runSetupWith(context.Background(), []string{"--config", env.config}, deps); err != nil {
		t.Fatalf("interactive setup: %v", err)
	}
	cfg, err := config.Load(env.config, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HosttermEnabled || len(cfg.HosttermSources) == 0 {
		t.Fatalf("interactive hostterm prompt did not enable discovery: %+v", cfg.HosttermSources)
	}
	out := deps.out.(*bytes.Buffer).String()
	if !strings.Contains(out, "Host mux discovery enabled") {
		t.Fatalf("interactive setup output lacks hostterm guidance:\n%s", out)
	}
}

func TestSetupExistingConfigWithoutModeStaysManaged(t *testing.T) {
	env := newSetupTestEnv(t)
	raw := "workspaceRoot = " + `"` + env.workspace + `"` + "\n" +
		"[listen]\naddr = \"127.0.0.1\"\nport = 19010\n" +
		"[pwa]\norigin = \"https://node.tail.example\"\n" +
		"[state]\ndir = " + `"` + env.state + `"` + "\n" +
		"[runtime]\ndir = " + `"` + env.runtime + `"` + "\n" +
		"[log]\nlevel = \"info\"\n"
	if err := os.WriteFile(env.config, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := setupTestDeps(env, "", nil)
	err := runSetupWith(context.Background(), []string{
		"--non-interactive", "--force", "--config", env.config,
		"--workspace", env.workspace, "--port", "19010", "--origin", "https://node.tail.example",
	}, deps)
	if err != nil {
		t.Fatalf("setup existing managed: %v", err)
	}
	cfg, err := config.Load(env.config, func(string) string { return "" })
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.AdminMode != "managed" {
		t.Fatalf("existing omitted mode became %q, want managed", cfg.AdminMode)
	}
}

func TestSetupExistingOwnerModeIsPreserved(t *testing.T) {
	env := newSetupTestEnv(t)
	raw := "workspaceRoot = " + `"` + env.workspace + `"` + "\n" +
		"[listen]\naddr = \"127.0.0.1\"\nport = 19011\n" +
		"[pwa]\norigin = \"https://node.tail.example\"\n" +
		"[admin]\nmode = \"owner\"\n" +
		"[state]\ndir = " + `"` + env.state + `"` + "\n" +
		"[runtime]\ndir = " + `"` + env.runtime + `"` + "\n" +
		"[log]\nlevel = \"info\"\n"
	if err := os.WriteFile(env.config, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := setupTestDeps(env, "", nil)
	if err := runSetupWith(context.Background(), []string{
		"--non-interactive", "--force", "--config", env.config,
		"--workspace", env.workspace, "--port", "19011", "--origin", "https://node.tail.example",
	}, deps); err != nil {
		t.Fatalf("setup existing owner: %v", err)
	}
	cfg, err := config.Load(env.config, func(string) string { return "" })
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.AdminMode != "owner" {
		t.Fatalf("existing owner mode became %q", cfg.AdminMode)
	}
}
