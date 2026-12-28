package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func envLookup(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func mkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	return path
}

func TestDefaultMatchesDocumentedValues(t *testing.T) {
	c := Default()

	// 部署配置默认值（design/plan/deployment.md §5）。
	if c.ListenAddr != "127.0.0.1" {
		t.Errorf("ListenAddr = %q, want 127.0.0.1", c.ListenAddr)
	}
	if c.ListenPort != 8787 {
		t.Errorf("ListenPort = %d, want 8787", c.ListenPort)
	}
	if c.LogLevel != "info" {
		t.Errorf("LogLevel = %q, want info", c.LogLevel)
	}
	for name, got := range map[string]string{
		"PWAOrigin":     c.PWAOrigin,
		"WebDir":        c.WebDir,
		"StateDir":      c.StateDir,
		"RuntimeDir":    c.RuntimeDir,
		"WorkspaceRoot": c.WorkspaceRoot,
	} {
		if got != "" {
			t.Errorf("%s = %q, want empty (resolved by Load/deployment)", name, got)
		}
	}

	// 协议/流/超时默认值（design/plan/server-implementation.md §5、deployment §5）。
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"Limits.MaxHeader", c.Limits.MaxHeader, 64 << 10},
		{"Limits.MaxPayload", c.Limits.MaxPayload, 64 << 10},
		{"Limits.StreamWindow", c.Limits.StreamWindow, 256 << 10},
		{"Limits.RetainBytes", c.Limits.RetainBytes, 1 << 20},
		{"Limits.HeartbeatIntervalMs", c.Limits.HeartbeatIntervalMs, 30000},
		{"Limits.HeartbeatTimeoutMs", c.Limits.HeartbeatTimeoutMs, 10000},
		{"Limits.NoAttachRetention", c.Limits.NoAttachRetention, 5 * time.Minute},
		{"Limits.ControlRequestTimeout", c.Limits.ControlRequestTimeout, 30 * time.Second},
		{"Limits.PluginApplyTimeout", c.Limits.PluginApplyTimeout, 30 * time.Second},
		{"Limits.MaxPTYInstances", c.Limits.MaxPTYInstances, 16},
		{"Timeouts.ControlRequest", c.Timeouts.ControlRequest, 30 * time.Second},
		{"Timeouts.PluginShutdown", c.Timeouts.PluginShutdown, 5 * time.Second},
		{"Timeouts.PairingCodeTTL", c.Timeouts.PairingCodeTTL, 5 * time.Minute},
		{"Timeouts.ChallengeTTL", c.Timeouts.ChallengeTTL, 2 * time.Minute},
		{"Timeouts.TokenTTL", c.Timeouts.TokenTTL, time.Hour},
		{"Timeouts.UploadIdleTTL", c.Timeouts.UploadIdleTTL, time.Hour},
	}
	for _, tc := range checks {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}

	// 未在文档中收口的资源上限/插件时间必须是正值，避免“零值即禁用”。
	positives := []struct {
		name string
		got  any
	}{
		{"Limits.MaxConnections", c.Limits.MaxConnections},
		{"Limits.MaxInflightRequests", c.Limits.MaxInflightRequests},
		{"Limits.MaxStreams", c.Limits.MaxStreams},
		{"Limits.MaxStreamBytes", c.Limits.MaxStreamBytes},
		{"Timeouts.PluginHandshake", c.Timeouts.PluginHandshake},
		{"Timeouts.PluginPing", c.Timeouts.PluginPing},
	}
	for _, tc := range positives {
		switch v := tc.got.(type) {
		case int:
			if v <= 0 {
				t.Errorf("%s = %d, want positive", tc.name, v)
			}
		case time.Duration:
			if v <= 0 {
				t.Errorf("%s = %v, want positive", tc.name, v)
			}
		default:
			t.Errorf("%s has unexpected type %T", tc.name, tc.got)
		}
	}
}

func TestDefaultPlugins(t *testing.T) {
	c := Default()
	if len(c.Plugins) != 2 {
		t.Fatalf("len(Plugins) = %d, want 2", len(c.Plugins))
	}

	want := map[string]struct {
		command    string
		capability string
	}{
		"pty": {command: "platform-pty", capability: "pty.v1"},
		"fs":  {command: "platform-fs", capability: "fs.v1"},
	}
	for id, w := range want {
		spec, ok := c.Plugins[id]
		if !ok {
			t.Errorf("missing plugin %q", id)
			continue
		}
		if spec.ID != id {
			t.Errorf("plugin %q ID = %q, want %q", id, spec.ID, id)
		}
		if spec.Command != w.command {
			t.Errorf("plugin %q Command = %q, want %q", id, spec.Command, w.command)
		}
		if spec.Capability != w.capability {
			t.Errorf("plugin %q Capability = %q, want %q", id, spec.Capability, w.capability)
		}
		if spec.Version == "" {
			t.Errorf("plugin %q Version is empty", id)
		}
	}
}

func TestDefaultReturnsIndependentPluginMaps(t *testing.T) {
	a := Default()
	b := Default()
	if len(a.Plugins) != 2 || len(b.Plugins) != 2 {
		t.Fatalf("unexpected plugin counts: %d/%d", len(a.Plugins), len(b.Plugins))
	}
	delete(a.Plugins, "pty")
	a.Plugins["custom"] = PluginSpec{ID: "custom"}
	if _, ok := b.Plugins["pty"]; !ok {
		t.Error("Default returned a shared Plugins map (delete leaked to second config)")
	}
	if _, ok := b.Plugins["custom"]; ok {
		t.Error("Default returned a shared Plugins map (insert leaked to second config)")
	}
	if _, ok := Default().Plugins["pty"]; !ok {
		t.Error("Default returned a shared Plugins map (delete leaked to a new config)")
	}
}

func TestProtocolLimits(t *testing.T) {
	got := Default().ProtocolLimits()
	want := struct {
		maxHeader           int
		maxPayload          int
		streamWindow        int
		heartbeatIntervalMs int
		heartbeatTimeoutMs  int
	}{64 << 10, 64 << 10, 256 << 10, 30000, 10000}
	if got.MaxHeader != want.maxHeader ||
		got.MaxPayload != want.maxPayload ||
		got.StreamWindow != want.streamWindow ||
		got.HeartbeatIntervalMs != want.heartbeatIntervalMs ||
		got.HeartbeatTimeoutMs != want.heartbeatTimeoutMs {
		t.Errorf("ProtocolLimits() = %+v, want 64KiB/64KiB/256KiB/30000/10000", got)
	}
}

func TestProtocolLimitsMapsFields(t *testing.T) {
	c := Default()
	c.Limits.MaxHeader = 11
	c.Limits.MaxPayload = 22
	c.Limits.StreamWindow = 33
	c.Limits.HeartbeatIntervalMs = 44
	c.Limits.HeartbeatTimeoutMs = 55
	got := c.ProtocolLimits()
	if got.MaxHeader != 11 || got.MaxPayload != 22 || got.StreamWindow != 33 ||
		got.HeartbeatIntervalMs != 44 || got.HeartbeatTimeoutMs != 55 {
		t.Errorf("ProtocolLimits() mapping = %+v, want fields copied verbatim", got)
	}
}

func TestLoadTOMLAllKeys(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "runtime")
	webDir := mkdir(t, filepath.Join(root, "web"))
	workspace := mkdir(t, filepath.Join(root, "workspace"))

	path := writeConfig(t, fmt.Sprintf(`
listen.addr = "::1"
listen.port = 9090
pwa.origin = "https://node.tailnet.ts.net"
web.dir = %q
state.dir = %q
runtime.dir = %q
workspaceRoot = %q
log.level = "debug"
`, webDir, stateDir, runtimeDir, workspace))

	cfg, err := Load(path, envLookup(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "::1" {
		t.Errorf("ListenAddr = %q, want ::1", cfg.ListenAddr)
	}
	if cfg.ListenPort != 9090 {
		t.Errorf("ListenPort = %d, want 9090", cfg.ListenPort)
	}
	if cfg.PWAOrigin != "https://node.tailnet.ts.net" {
		t.Errorf("PWAOrigin = %q", cfg.PWAOrigin)
	}
	if cfg.WebDir != webDir {
		t.Errorf("WebDir = %q, want %q", cfg.WebDir, webDir)
	}
	if cfg.StateDir != stateDir {
		t.Errorf("StateDir = %q, want %q", cfg.StateDir, stateDir)
	}
	if cfg.RuntimeDir != runtimeDir {
		t.Errorf("RuntimeDir = %q, want %q", cfg.RuntimeDir, runtimeDir)
	}
	if cfg.WorkspaceRoot != workspace {
		t.Errorf("WorkspaceRoot = %q, want %q", cfg.WorkspaceRoot, workspace)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want debug", cfg.LogLevel)
	}

	// 内置插件、限制与超时不能被 TOML 修改。
	def := Default()
	if len(cfg.Plugins) != 2 || !reflect.DeepEqual(cfg.Plugins["pty"], def.Plugins["pty"]) || !reflect.DeepEqual(cfg.Plugins["fs"], def.Plugins["fs"]) {
		t.Errorf("Plugins = %+v, want built-in defaults unchanged", cfg.Plugins)
	}
	if cfg.Limits != def.Limits {
		t.Errorf("Limits = %+v, want default %+v", cfg.Limits, def.Limits)
	}
	if cfg.Timeouts != def.Timeouts {
		t.Errorf("Timeouts = %+v, want default %+v", cfg.Timeouts, def.Timeouts)
	}

	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate() on loaded config error = %v", err)
	}
}

func TestLoadTOMLTableForm(t *testing.T) {
	workspace := mkdir(t, filepath.Join(t.TempDir(), "workspace"))
	path := writeConfig(t, fmt.Sprintf(`
workspaceRoot = %q

[listen]
addr = "127.0.0.1"
port = 8787

[pwa]
origin = "https://table.tailnet.ts.net"

[web]
dir = "/tmp/web"

[state]
dir = "/tmp/state"

[runtime]
dir = "/tmp/runtime"

[log]
level = "warn"
`, workspace))

	cfg, err := Load(path, envLookup(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1" || cfg.ListenPort != 8787 {
		t.Errorf("listen = %q:%d", cfg.ListenAddr, cfg.ListenPort)
	}
	if cfg.PWAOrigin != "https://table.tailnet.ts.net" {
		t.Errorf("PWAOrigin = %q", cfg.PWAOrigin)
	}
	if cfg.WebDir != "/tmp/web" || cfg.StateDir != "/tmp/state" || cfg.RuntimeDir != "/tmp/runtime" {
		t.Errorf("dirs = web:%q state:%q runtime:%q", cfg.WebDir, cfg.StateDir, cfg.RuntimeDir)
	}
	if cfg.WorkspaceRoot != workspace {
		t.Errorf("WorkspaceRoot = %q, want %q", cfg.WorkspaceRoot, workspace)
	}
	if cfg.LogLevel != "warn" {
		t.Errorf("LogLevel = %q, want warn", cfg.LogLevel)
	}
}

func TestLoadEnvironmentOverridesFile(t *testing.T) {
	path := writeConfig(t, `
listen.addr = "127.0.0.2"
listen.port = 1111
pwa.origin = "https://file.tailnet.ts.net"
web.dir = "/file/web"
state.dir = "/file/state"
runtime.dir = "/file/runtime"
workspaceRoot = "/file/workspace"
log.level = "warn"
`)
	env := envLookup(map[string]string{
		"PLATFORM_LISTEN_ADDR":    "::1",
		"PLATFORM_LISTEN_PORT":    "2222",
		"PLATFORM_PWA_ORIGIN":     "https://env.tailnet.ts.net",
		"PLATFORM_WEB_DIR":        "/env/web",
		"PLATFORM_STATE_DIR":      "/env/state",
		"PLATFORM_RUNTIME_DIR":    "/env/runtime",
		"PLATFORM_WORKSPACE_ROOT": "/env/workspace",
		"PLATFORM_LOG_LEVEL":      "error",
	})

	cfg, err := Load(path, env)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "::1" || cfg.ListenPort != 2222 {
		t.Errorf("listen = %q:%d, want ::1:2222", cfg.ListenAddr, cfg.ListenPort)
	}
	if cfg.PWAOrigin != "https://env.tailnet.ts.net" {
		t.Errorf("PWAOrigin = %q", cfg.PWAOrigin)
	}
	if cfg.WebDir != "/env/web" || cfg.StateDir != "/env/state" ||
		cfg.RuntimeDir != "/env/runtime" || cfg.WorkspaceRoot != "/env/workspace" {
		t.Errorf("dirs not overridden: web:%q state:%q runtime:%q workspace:%q",
			cfg.WebDir, cfg.StateDir, cfg.RuntimeDir, cfg.WorkspaceRoot)
	}
	if cfg.LogLevel != "error" {
		t.Errorf("LogLevel = %q, want error", cfg.LogLevel)
	}
}

func TestLoadPriorityDefaultsFileEnv(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	run := filepath.Join(root, "run")
	baseEnv := map[string]string{
		"HOME":               home,
		"XDG_RUNTIME_DIR":    run,
		"XDG_STATE_HOME":     "",
		"PLATFORM_LOG_LEVEL": "",
	}

	// 1. 只有内置默认值（含目录默认值）。
	cfg, err := Load("", envLookup(baseEnv))
	if err != nil {
		t.Fatalf("Load(defaults) error = %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1" || cfg.ListenPort != 8787 || cfg.LogLevel != "info" {
		t.Errorf("defaults = %q:%d %q", cfg.ListenAddr, cfg.ListenPort, cfg.LogLevel)
	}
	wantState := filepath.Join(home, ".local", "state", "platform")
	wantRuntime := filepath.Join(run, "platform")
	if cfg.StateDir != wantState || cfg.RuntimeDir != wantRuntime {
		t.Errorf("default dirs = %q/%q, want %q/%q", cfg.StateDir, cfg.RuntimeDir, wantState, wantRuntime)
	}
	if cfg.PWAOrigin != "" || cfg.WorkspaceRoot != "" || cfg.WebDir != "" {
		t.Errorf("unexpected defaults: origin=%q workspace=%q web=%q", cfg.PWAOrigin, cfg.WorkspaceRoot, cfg.WebDir)
	}

	// 2. 配置文件覆盖默认值。
	path := writeConfig(t, `
listen.port = 9000
pwa.origin = "https://file.tailnet.ts.net"
state.dir = "/file/state"
`)
	cfg, err = Load(path, envLookup(baseEnv))
	if err != nil {
		t.Fatalf("Load(file) error = %v", err)
	}
	if cfg.ListenPort != 9000 || cfg.PWAOrigin != "https://file.tailnet.ts.net" || cfg.StateDir != "/file/state" {
		t.Errorf("file override failed: port=%d origin=%q state=%q", cfg.ListenPort, cfg.PWAOrigin, cfg.StateDir)
	}
	if cfg.RuntimeDir != wantRuntime {
		t.Errorf("RuntimeDir = %q, want derived default %q", cfg.RuntimeDir, wantRuntime)
	}
	if cfg.ListenAddr != "127.0.0.1" || cfg.LogLevel != "info" {
		t.Errorf("defaults outside file overridden unexpectedly: %q %q", cfg.ListenAddr, cfg.LogLevel)
	}

	// 3. 环境变量覆盖配置文件。
	withEnv := map[string]string{
		"HOME":                 home,
		"XDG_RUNTIME_DIR":      run,
		"PLATFORM_LISTEN_PORT": "9001",
		"PLATFORM_PWA_ORIGIN":  "https://env.tailnet.ts.net",
		"PLATFORM_STATE_DIR":   "/env/state",
	}
	cfg, err = Load(path, envLookup(withEnv))
	if err != nil {
		t.Fatalf("Load(file+env) error = %v", err)
	}
	if cfg.ListenPort != 9001 || cfg.PWAOrigin != "https://env.tailnet.ts.net" || cfg.StateDir != "/env/state" {
		t.Errorf("env override failed: port=%d origin=%q state=%q", cfg.ListenPort, cfg.PWAOrigin, cfg.StateDir)
	}
	if cfg.RuntimeDir != wantRuntime {
		t.Errorf("RuntimeDir = %q, want derived default %q", cfg.RuntimeDir, wantRuntime)
	}
}

func TestLoadDirectoryDefaults(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	run := filepath.Join(root, "run")
	xdgState := filepath.Join(root, "xdg-state")

	t.Run("home_and_runtime", func(t *testing.T) {
		cfg, err := Load("", envLookup(map[string]string{
			"HOME":            home,
			"XDG_RUNTIME_DIR": run,
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if want := filepath.Join(home, ".local", "state", "platform"); cfg.StateDir != want {
			t.Errorf("StateDir = %q, want %q", cfg.StateDir, want)
		}
		if want := filepath.Join(run, "platform"); cfg.RuntimeDir != want {
			t.Errorf("RuntimeDir = %q, want %q", cfg.RuntimeDir, want)
		}
	})

	t.Run("xdg_state_home_wins_over_home", func(t *testing.T) {
		cfg, err := Load("", envLookup(map[string]string{
			"HOME":            home,
			"XDG_STATE_HOME":  xdgState,
			"XDG_RUNTIME_DIR": run,
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if want := filepath.Join(xdgState, "platform"); cfg.StateDir != want {
			t.Errorf("StateDir = %q, want %q", cfg.StateDir, want)
		}
	})

	t.Run("missing_env_leaves_empty", func(t *testing.T) {
		cfg, err := Load("", envLookup(nil))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.StateDir != "" || cfg.RuntimeDir != "" {
			t.Errorf("dirs = %q/%q, want empty", cfg.StateDir, cfg.RuntimeDir)
		}
		if err := cfg.Validate(); err == nil {
			t.Fatal("Validate() = nil, want errors for missing pwa.origin/state.dir/runtime.dir")
		} else {
			for _, want := range []string{"pwa.origin", "state.dir", "runtime.dir"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() error = %q, want it to mention %q", err, want)
				}
			}
		}
	})

	t.Run("file_state_dir_overrides_derived_default", func(t *testing.T) {
		path := writeConfig(t, `state.dir = "/file/state"`)
		cfg, err := Load(path, envLookup(map[string]string{
			"HOME":            home,
			"XDG_RUNTIME_DIR": run,
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.StateDir != "/file/state" {
			t.Errorf("StateDir = %q, want /file/state", cfg.StateDir)
		}
		if want := filepath.Join(run, "platform"); cfg.RuntimeDir != want {
			t.Errorf("RuntimeDir = %q, want %q", cfg.RuntimeDir, want)
		}
	})

	t.Run("explicit_empty_file_value_is_kept", func(t *testing.T) {
		path := writeConfig(t, "state.dir = \"\"\n")
		cfg, err := Load(path, envLookup(map[string]string{
			"HOME":            home,
			"XDG_RUNTIME_DIR": run,
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.StateDir != "" {
			t.Errorf("StateDir = %q, want explicit empty value preserved", cfg.StateDir)
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "state.dir") {
			t.Errorf("Validate() = %v, want state.dir error", err)
		}
	})

	t.Run("empty_platform_env_does_not_override", func(t *testing.T) {
		cfg, err := Load("", envLookup(map[string]string{
			"HOME":                 home,
			"XDG_RUNTIME_DIR":      run,
			"PLATFORM_STATE_DIR":   "",
			"PLATFORM_RUNTIME_DIR": "",
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if want := filepath.Join(home, ".local", "state", "platform"); cfg.StateDir != want {
			t.Errorf("StateDir = %q, want %q", cfg.StateDir, want)
		}
		if want := filepath.Join(run, "platform"); cfg.RuntimeDir != want {
			t.Errorf("RuntimeDir = %q, want %q", cfg.RuntimeDir, want)
		}
	})
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantKey string
	}{
		{"unknown_nested_listen", "listen.addr = \"127.0.0.1\"\nlisten.extra = 1\n", "listen.extra"},
		{"unknown_top_level", "unknownOption = 1\n", "unknownOption"},
		{"unknown_plugins_table", "[plugins.pty]\ncommand = \"evil\"\n", "plugins"},
		{"unknown_limits_table", "limits.maxHeader = 1\n", "limits"},
		{"unknown_timeouts_table", "[timeouts]\ncontrolRequest = \"1s\"\n", "timeouts"},
		{"unknown_nested_log", "[log]\nlevel = \"info\"\nextra = true\n", "log.extra"},
		{"unknown_nested_web", "[web]\ndir = \"/tmp\"\nindexFile = \"x\"\n", "web.indexFile"},
		{"unknown_nested_pwa", "[pwa]\norigin = \"https://x.ts.net\"\nhost = \"y\"\n", "pwa.host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.content), envLookup(nil))
			if err == nil {
				t.Fatalf("Load() = (%+v, nil), want unknown-key error", cfg)
			}
			if cfg != nil {
				t.Errorf("Load() config = %+v, want nil on error", cfg)
			}
			if !strings.Contains(err.Error(), "unknown key") {
				t.Errorf("Load() error = %q, want mention of unknown key", err)
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Errorf("Load() error = %q, want it to mention %q", err, tc.wantKey)
			}
		})
	}
}

func TestLoadBadTOMLAndFileErrors(t *testing.T) {
	t.Run("syntax_error", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "listen.addr = \n"), envLookup(nil))
		if err == nil || cfg != nil {
			t.Fatalf("Load() = (%+v, %v), want (nil, error)", cfg, err)
		}
		if !strings.Contains(err.Error(), "config:") {
			t.Errorf("Load() error = %q, want config: prefix", err)
		}
	})

	t.Run("duplicate_key", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "listen.port = 1\nlisten.port = 2\n"), envLookup(nil))
		if err == nil || cfg != nil {
			t.Fatalf("Load() = (%+v, %v), want (nil, error)", cfg, err)
		}
	})

	t.Run("type_mismatch_table", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "listen = \"nope\"\n"), envLookup(nil))
		if err == nil || cfg != nil {
			t.Fatalf("Load() = (%+v, %v), want (nil, error)", cfg, err)
		}
	})

	t.Run("missing_file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.toml")
		cfg, err := Load(missing, envLookup(nil))
		if err == nil || cfg != nil {
			t.Fatalf("Load(missing) = (%+v, %v), want (nil, error)", cfg, err)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Load(missing) error = %v, want os.ErrNotExist in chain", err)
		}
	})

	t.Run("path_is_directory", func(t *testing.T) {
		cfg, err := Load(t.TempDir(), envLookup(nil))
		if err == nil || cfg != nil {
			t.Fatalf("Load(dir) = (%+v, %v), want (nil, error)", cfg, err)
		}
	})
}

func TestLoadRejectsWrongTOMLTypes(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"port_boolean", "listen.port = true\n"},
		{"port_string", "listen.port = \"8787\"\n"},
		{"port_float", "listen.port = 8787.5\n"},
		{"addr_integer", "listen.addr = 123\n"},
		{"log_boolean", "log.level = false\n"},
		{"origin_integer", "pwa.origin = 42\n"},
		{"workspace_boolean", "workspaceRoot = true\n"},
		{"state_boolean", "state.dir = false\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.content), envLookup(nil))
			if err == nil || cfg != nil {
				t.Fatalf("Load() = (%+v, %v), want (nil, error)", cfg, err)
			}
		})
	}
}

func TestLoadEnvironmentPortParsing(t *testing.T) {
	t.Run("valid_port", func(t *testing.T) {
		cfg, err := Load("", envLookup(map[string]string{
			"PLATFORM_LISTEN_PORT": " 9443 ",
		}))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.ListenPort != 9443 {
			t.Errorf("ListenPort = %d, want 9443", cfg.ListenPort)
		}
	})

	t.Run("non_integer_port", func(t *testing.T) {
		cfg, err := Load("", envLookup(map[string]string{
			"PLATFORM_LISTEN_PORT": "not-a-port",
		}))
		if err == nil || cfg != nil {
			t.Fatalf("Load() = (%+v, %v), want (nil, error)", cfg, err)
		}
		if !strings.Contains(err.Error(), "PLATFORM_LISTEN_PORT") {
			t.Errorf("Load() error = %q, want PLATFORM_LISTEN_PORT mentioned", err)
		}
	})

	t.Run("out_of_range_is_left_for_validate", func(t *testing.T) {
		root := t.TempDir()
		cfg, err := Load("", envLookup(map[string]string{
			"PLATFORM_LISTEN_PORT": "70000",
			"PLATFORM_PWA_ORIGIN":  "https://node.tailnet.ts.net",
			"PLATFORM_STATE_DIR":   filepath.Join(root, "state"),
			"PLATFORM_RUNTIME_DIR": filepath.Join(root, "runtime"),
		}))
		if err != nil {
			t.Fatalf("Load() should not validate range automatically: %v", err)
		}
		if cfg.ListenPort != 70000 {
			t.Errorf("ListenPort = %d, want 70000", cfg.ListenPort)
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "listen.port") {
			t.Errorf("Validate() = %v, want listen.port range error", err)
		}
	})
}

func TestLoadNilGetenvUsesOSEnvironment(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PLATFORM_LISTEN_ADDR", "127.0.0.9")
	t.Setenv("PLATFORM_LISTEN_PORT", "9999")
	t.Setenv("PLATFORM_PWA_ORIGIN", "https://os.tailnet.ts.net")
	t.Setenv("PLATFORM_WEB_DIR", filepath.Join(root, "web"))
	t.Setenv("PLATFORM_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("PLATFORM_RUNTIME_DIR", filepath.Join(root, "runtime"))
	t.Setenv("PLATFORM_WORKSPACE_ROOT", filepath.Join(root, "workspace"))
	t.Setenv("PLATFORM_LOG_LEVEL", "error")

	cfg, err := Load("", nil)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "127.0.0.9" || cfg.ListenPort != 9999 {
		t.Errorf("listen = %q:%d, want 127.0.0.9:9999", cfg.ListenAddr, cfg.ListenPort)
	}
	if cfg.PWAOrigin != "https://os.tailnet.ts.net" || cfg.LogLevel != "error" {
		t.Errorf("origin=%q log=%q", cfg.PWAOrigin, cfg.LogLevel)
	}
	if cfg.WebDir != filepath.Join(root, "web") ||
		cfg.StateDir != filepath.Join(root, "state") ||
		cfg.RuntimeDir != filepath.Join(root, "runtime") ||
		cfg.WorkspaceRoot != filepath.Join(root, "workspace") {
		t.Errorf("dirs not read from OS env: %q %q %q %q",
			cfg.WebDir, cfg.StateDir, cfg.RuntimeDir, cfg.WorkspaceRoot)
	}
}

func TestLoadDoesNotValidate(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
listen.addr = "0.0.0.0"
listen.port = 0
pwa.origin = "http://bad"
log.level = "verbose"
`), envLookup(nil))
	if err != nil {
		t.Fatalf("Load() should only load, got error = %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0" || cfg.ListenPort != 0 || cfg.PWAOrigin != "http://bad" || cfg.LogLevel != "verbose" {
		t.Errorf("loaded values = %+v", cfg)
	}
	err = cfg.Validate()
	if err == nil {
		t.Fatal("Validate() = nil, want error for invalid loaded values")
	}
	for _, want := range []string{"listen.addr", "listen.port", "pwa.origin", "log.level"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() error = %q, want it to mention %q", err, want)
		}
	}
}

func validConfig(t *testing.T) *Config {
	t.Helper()
	root := t.TempDir()
	web := mkdir(t, filepath.Join(root, "web"))
	workspace := mkdir(t, filepath.Join(root, "workspace"))
	c := Default()
	c.PWAOrigin = "https://node.tailnet.ts.net"
	c.WebDir = web
	c.StateDir = filepath.Join(root, "state")
	c.RuntimeDir = filepath.Join(root, "runtime")
	c.WorkspaceRoot = workspace
	return c
}

func TestValidateAcceptsValidConfig(t *testing.T) {
	c := validConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	// 已存在的状态/运行目录也合法。
	if err := os.MkdirAll(c.StateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.MkdirAll(c.RuntimeDir, 0o700); err != nil {
		t.Fatalf("mkdir runtime: %v", err)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() with existing dirs error = %v", err)
	}
}

func TestValidateAggregatesErrors(t *testing.T) {
	c := validConfig(t)
	c.ListenAddr = "0.0.0.0"
	c.PWAOrigin = "http://node.tailnet.ts.net"
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate() = nil, want errors")
	}
	for _, want := range []string{"listen.addr", "pwa.origin"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() error = %q, want it to mention %q", err, want)
		}
	}
}

func TestValidateNilConfig(t *testing.T) {
	var c *Config
	if err := c.Validate(); err == nil {
		t.Fatal("Validate(nil) = nil, want error")
	}
}

func TestValidateListenAddr(t *testing.T) {
	base := validConfig(t)
	cases := []struct {
		addr string
		ok   bool
	}{
		{"127.0.0.1", true},
		{"127.0.0.2", true},
		{"::1", true},
		{"0:0:0:0:0:0:0:1", true},
		{"localhost", true},
		{"", false},
		{"0.0.0.0", false},
		{"::", false},
		{"192.168.1.10", false},
		{"10.0.0.5", false},
		{"8.8.8.8", false},
		{"::ffff:192.168.1.10", false},
		{"fe80::1", false},
		{"localhost:8787", false},
		{"127.0.0.1:8787", false},
		{"[::1]", false},
		{"example.com", false},
		{"0.0.0.0:8787", false},
	}
	for _, tc := range cases {
		t.Run(tc.addr, func(t *testing.T) {
			c := *base
			c.ListenAddr = tc.addr
			err := c.Validate()
			if tc.ok && err != nil {
				t.Errorf("Validate() with ListenAddr %q error = %v, want nil", tc.addr, err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "listen.addr")) {
				t.Errorf("Validate() with ListenAddr %q error = %v, want listen.addr error", tc.addr, err)
			}
		})
	}
}

func TestValidateListenPort(t *testing.T) {
	base := validConfig(t)
	cases := []struct {
		port int
		ok   bool
	}{
		{1, true},
		{8787, true},
		{65535, true},
		{0, false},
		{-1, false},
		{65536, false},
		{99999, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("port_%d", tc.port), func(t *testing.T) {
			c := *base
			c.ListenPort = tc.port
			err := c.Validate()
			if tc.ok && err != nil {
				t.Errorf("Validate() with port %d error = %v, want nil", tc.port, err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "listen.port")) {
				t.Errorf("Validate() with port %d error = %v, want listen.port error", tc.port, err)
			}
		})
	}
}

func TestValidatePWAOrigin(t *testing.T) {
	base := validConfig(t)
	cases := []struct {
		name   string
		origin string
		ok     bool
	}{
		{"simple", "https://node.tailnet.ts.net", true},
		{"with_port", "https://node.tailnet.ts.net:8443", true},
		{"ipv6_with_port", "https://[::1]:8443", true},
		{"uppercase_scheme", "HTTPS://node.tailnet.ts.net", true},
		{"empty", "", false},
		{"http", "http://node.tailnet.ts.net", false},
		{"ftp", "ftp://node.tailnet.ts.net", false},
		{"no_scheme", "node.tailnet.ts.net", false},
		{"trailing_slash", "https://node.tailnet.ts.net/", false},
		{"double_slash", "https://node.tailnet.ts.net//", false},
		{"path", "https://node.tailnet.ts.net/app", false},
		{"query", "https://node.tailnet.ts.net?x=1", false},
		{"empty_query", "https://node.tailnet.ts.net?", false},
		{"fragment", "https://node.tailnet.ts.net#frag", false},
		{"empty_fragment", "https://node.tailnet.ts.net#", false},
		{"no_host", "https://", false},
		{"only_path", "https:///app", false},
		{"opaque", "https:node.tailnet.ts.net", false},
		{"userinfo", "https://user:pass@node.tailnet.ts.net", false},
		{"empty_port", "https://node.tailnet.ts.net:", false},
		{"zero_port", "https://node.tailnet.ts.net:0", false},
		{"too_large_port", "https://node.tailnet.ts.net:65536", false},
		{"non_numeric_port", "https://node.tailnet.ts.net:https", false},
		{"leading_space", " https://node.tailnet.ts.net", false},
		{"trailing_space", "https://node.tailnet.ts.net ", false},
		{"backslash", "https://node.tailnet.ts.net\\evil", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := *base
			c.PWAOrigin = tc.origin
			err := c.Validate()
			if tc.ok && err != nil {
				t.Errorf("Validate() with origin %q error = %v, want nil", tc.origin, err)
			}
			if !tc.ok {
				if err == nil || !strings.Contains(err.Error(), "pwa.origin") {
					t.Errorf("Validate() with origin %q error = %v, want pwa.origin error", tc.origin, err)
				}
			}
		})
	}
}

func TestValidateLogLevel(t *testing.T) {
	base := validConfig(t)
	cases := []struct {
		level string
		ok    bool
	}{
		{"debug", true},
		{"info", true},
		{"warn", true},
		{"warning", true},
		{"error", true},
		{"INFO", true},
		{" debug ", true},
		{"", false},
		{"verbose", false},
		{"trace", false},
		{"fatal", false},
		{"critical", false},
		{"infoo", false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("level_%q", tc.level), func(t *testing.T) {
			c := *base
			c.LogLevel = tc.level
			err := c.Validate()
			if tc.ok && err != nil {
				t.Errorf("Validate() with LogLevel %q error = %v, want nil", tc.level, err)
			}
			if !tc.ok {
				if err == nil || !strings.Contains(err.Error(), "log.level") {
					t.Errorf("Validate() with LogLevel %q error = %v, want log.level error", tc.level, err)
				}
			}
		})
	}
}

func TestValidateStateAndRuntimeDirs(t *testing.T) {
	t.Run("state_empty", func(t *testing.T) {
		c := validConfig(t)
		c.StateDir = ""
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "state.dir") {
			t.Errorf("Validate() = %v, want state.dir error", err)
		}
	})
	t.Run("runtime_empty", func(t *testing.T) {
		c := validConfig(t)
		c.RuntimeDir = ""
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "runtime.dir") {
			t.Errorf("Validate() = %v, want runtime.dir error", err)
		}
	})
	t.Run("state_relative", func(t *testing.T) {
		c := validConfig(t)
		c.StateDir = "relative/state"
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "state.dir") {
			t.Errorf("Validate() = %v, want state.dir error", err)
		}
	})
	t.Run("runtime_relative", func(t *testing.T) {
		c := validConfig(t)
		c.RuntimeDir = "relative/runtime"
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "runtime.dir") {
			t.Errorf("Validate() = %v, want runtime.dir error", err)
		}
	})
	t.Run("state_is_file", func(t *testing.T) {
		c := validConfig(t)
		file := filepath.Join(t.TempDir(), "state-file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.StateDir = file
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "state.dir") {
			t.Errorf("Validate() = %v, want state.dir error", err)
		}
	})
	t.Run("runtime_is_file", func(t *testing.T) {
		c := validConfig(t)
		file := filepath.Join(t.TempDir(), "runtime-file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.RuntimeDir = file
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "runtime.dir") {
			t.Errorf("Validate() = %v, want runtime.dir error", err)
		}
	})
	t.Run("same_path", func(t *testing.T) {
		c := validConfig(t)
		dir := t.TempDir()
		c.StateDir = dir
		c.RuntimeDir = dir
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "different") {
			t.Errorf("Validate() = %v, want different-directories error", err)
		}
	})
	t.Run("same_path_trailing_slash", func(t *testing.T) {
		c := validConfig(t)
		dir := t.TempDir()
		c.StateDir = dir
		c.RuntimeDir = dir + "/"
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "different") {
			t.Errorf("Validate() = %v, want different-directories error", err)
		}
	})
	t.Run("validate_does_not_create_missing_dirs", func(t *testing.T) {
		c := validConfig(t)
		state := filepath.Join(t.TempDir(), "missing-parent", "state")
		runtime := filepath.Join(t.TempDir(), "missing-parent", "runtime")
		c.StateDir = state
		c.RuntimeDir = runtime
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil for not-yet-existing absolute dirs", err)
		}
		if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("state.dir was created or stat failed unexpectedly: %v", err)
		}
		if _, err := os.Stat(runtime); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("runtime.dir was created or stat failed unexpectedly: %v", err)
		}
	})
}

func TestValidateWebDir(t *testing.T) {
	t.Run("empty_allowed", func(t *testing.T) {
		c := validConfig(t)
		c.WebDir = ""
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil for empty web.dir", err)
		}
	})
	t.Run("existing_dir", func(t *testing.T) {
		c := validConfig(t)
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil", err)
		}
	})
	t.Run("missing_dir", func(t *testing.T) {
		c := validConfig(t)
		missing := filepath.Join(t.TempDir(), "no-web")
		c.WebDir = missing
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "web.dir") {
			t.Errorf("Validate() = %v, want web.dir error", err)
		}
		if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("web.dir was created unexpectedly: %v", err)
		}
	})
	t.Run("path_is_file", func(t *testing.T) {
		c := validConfig(t)
		file := filepath.Join(t.TempDir(), "web-file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.WebDir = file
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "web.dir") {
			t.Errorf("Validate() = %v, want web.dir error", err)
		}
	})
}

func TestValidateWorkspaceRoot(t *testing.T) {
	t.Run("empty_allowed", func(t *testing.T) {
		c := validConfig(t)
		c.WorkspaceRoot = ""
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil for empty workspaceRoot", err)
		}
	})
	t.Run("existing_dir", func(t *testing.T) {
		c := validConfig(t)
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil", err)
		}
	})
	t.Run("relative", func(t *testing.T) {
		c := validConfig(t)
		c.WorkspaceRoot = "relative/workspace"
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "workspaceRoot") || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("Validate() = %v, want workspaceRoot absolute-path error", err)
		}
	})
	t.Run("legacy_root_existence_checked_at_migration", func(t *testing.T) {
		// P1 ignores workspaceRoot once workspaces.json exists; config.Validate
		// is structural only and bootstrap/migration checks the directory.
		c := validConfig(t)
		missing := filepath.Join(t.TempDir(), "no-workspace")
		c.WorkspaceRoot = missing
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil (existence is a runtime migration check)", err)
		}
		if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("workspaceRoot was created unexpectedly: %v", err)
		}
		c = validConfig(t)
		file := filepath.Join(t.TempDir(), "workspace-file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.WorkspaceRoot = file
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil for structurally valid legacy root", err)
		}
	})
}

func TestValidatePlugins(t *testing.T) {
	t.Run("default_ok", func(t *testing.T) {
		c := validConfig(t)
		if err := c.Validate(); err != nil {
			t.Errorf("Validate() = %v, want nil", err)
		}
	})
	t.Run("nil_map", func(t *testing.T) {
		c := validConfig(t)
		c.Plugins = nil
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "plugins") {
			t.Errorf("Validate() = %v, want plugins error", err)
		}
		for _, id := range []string{"pty", "fs"} {
			if !strings.Contains(err.Error(), id) {
				t.Errorf("Validate() error = %q, want missing %q mentioned", err, id)
			}
		}
	})
	t.Run("missing_pty", func(t *testing.T) {
		c := validConfig(t)
		delete(c.Plugins, "pty")
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "pty") {
			t.Errorf("Validate() = %v, want missing pty error", err)
		}
	})
	t.Run("missing_fs", func(t *testing.T) {
		c := validConfig(t)
		delete(c.Plugins, "fs")
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "fs") {
			t.Errorf("Validate() = %v, want missing fs error", err)
		}
	})
	t.Run("empty_map", func(t *testing.T) {
		c := validConfig(t)
		c.Plugins = map[string]PluginSpec{}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "plugins") {
			t.Errorf("Validate() = %v, want plugins error", err)
		}
	})
}

func TestLoadHosttermOptionalPlugin(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "runtime")
	workspace := mkdir(t, filepath.Join(root, "workspace"))
	path := writeConfig(t, fmt.Sprintf(`
pwa.origin = "https://node.tailnet.ts.net"
state.dir = %q
runtime.dir = %q
workspaceRoot = %q
[hostterm]
enabled = true
sources = ["screen"]
`, stateDir, runtimeDir, workspace))

	cfg, err := Load(path, envLookup(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.HosttermEnabled || len(cfg.HosttermSources) != 1 || cfg.HosttermSources[0] != "screen" {
		t.Fatalf("hostterm config = enabled:%v sources:%v", cfg.HosttermEnabled, cfg.HosttermSources)
	}
	spec, ok := cfg.Plugins["hostterm"]
	if !ok {
		t.Fatal("enabled hostterm plugin spec is missing from Load result")
	}
	if spec.ID != "hostterm" || spec.Command != "platform-hostterm" || spec.Capability != "hostterm.v1" ||
		!reflect.DeepEqual(spec.Args, []string{"--sources", "screen"}) {
		t.Fatalf("hostterm spec = %+v", spec)
	}
	if _, ok := cfg.Plugins["pty"]; !ok {
		t.Fatal("pty built-in missing")
	}
	if _, ok := cfg.Plugins["fs"]; !ok {
		t.Fatal("fs built-in missing")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	// Default/disabled config does not advertise or launch hostterm.
	def := Default()
	if def.HosttermEnabled {
		t.Fatal("hostterm must be disabled by default")
	}
	if _, ok := def.Plugins["hostterm"]; ok {
		t.Fatal("disabled hostterm must not have a default plugin spec")
	}
	disabled, err := Load(writeConfig(t, fmt.Sprintf(`
pwa.origin = "https://node.tailnet.ts.net"
state.dir = %q
runtime.dir = %q
workspaceRoot = %q
`, stateDir, runtimeDir, workspace)), envLookup(nil))
	if err != nil {
		t.Fatalf("Load(disabled) error = %v", err)
	}
	if _, ok := disabled.Plugins["hostterm"]; ok || disabled.HosttermEnabled {
		t.Fatalf("disabled hostterm unexpectedly enabled: %+v", disabled.Plugins["hostterm"])
	}
}

func TestValidateHosttermSources(t *testing.T) {
	c := validConfig(t)
	c.HosttermSources = nil
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "hostterm.sources") {
		t.Fatalf("nil sources Validate() = %v, want hostterm.sources error", err)
	}
	c = validConfig(t)
	c.HosttermSources = []string{"tmux", "kitty"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "kitty") {
		t.Fatalf("unknown source Validate() = %v, want source error", err)
	}
	c = validConfig(t)
	c.HosttermEnabled = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "hostterm plugin declaration") {
		t.Fatalf("enabled without spec Validate() = %v, want declaration error", err)
	}
}

func TestLoadWorkspaceSeeds(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "runtime")
	webDir := mkdir(t, filepath.Join(root, "web"))
	rootA := mkdir(t, filepath.Join(root, "a"))
	rootB := mkdir(t, filepath.Join(root, "b"))
	path := writeConfig(t, fmt.Sprintf(`
pwa.origin = "https://node.tailnet.ts.net"
web.dir = %q
state.dir = %q
runtime.dir = %q

[[workspaces]]
workspaceId = "ws-legacy"
label = "Workspace"
root = %q
scopes = ["fs.read", "pty.exec"]

[[workspaces]]
workspaceId = "ws-b"
label = "B"
root = %q
`, webDir, stateDir, runtimeDir, rootA, rootB))

	cfg, err := Load(path, envLookup(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.Workspaces) != 2 {
		t.Fatalf("Workspaces = %+v", cfg.Workspaces)
	}
	if cfg.Workspaces[0].WorkspaceID != "ws-legacy" || cfg.Workspaces[0].Root != rootA ||
		!reflect.DeepEqual(cfg.Workspaces[0].Scopes, []string{"fs.read", "pty.exec"}) {
		t.Fatalf("seed 0 = %+v", cfg.Workspaces[0])
	}
	if cfg.Workspaces[1].WorkspaceID != "ws-b" || cfg.Workspaces[1].Label != "B" ||
		cfg.Workspaces[1].Root != rootB || len(cfg.Workspaces[1].Scopes) != 0 {
		t.Fatalf("seed 1 = %+v", cfg.Workspaces[1])
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestValidateWorkspaceSeeds(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	valid := func() *Config {
		c := validConfig(t)
		c.Workspaces = []WorkspaceSeed{
			{WorkspaceID: "ws-a", Label: "A", Root: rootA, Scopes: []string{"fs.read"}},
			{WorkspaceID: "ws-b", Label: "B", Root: rootB},
		}
		return c
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("valid seeds rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"missing_id", func(c *Config) { c.Workspaces[0].WorkspaceID = "" }, "workspaceId"},
		{"bad_id", func(c *Config) { c.Workspaces[0].WorkspaceID = "ws-A" }, "workspaceId"},
		{"dup_id", func(c *Config) { c.Workspaces[1].WorkspaceID = "ws-a" }, "duplicated"},
		{"missing_label", func(c *Config) { c.Workspaces[0].Label = "" }, "label"},
		{"relative_root", func(c *Config) { c.Workspaces[0].Root = "relative/root" }, "absolute"},
		{"dup_root", func(c *Config) { c.Workspaces[1].Root = rootA }, "duplicates"},
		{"bad_scope", func(c *Config) { c.Workspaces[0].Scopes = []string{"fs.exec"} }, "unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := valid()
			tc.mutate(c)
			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestLoadAdminRemote(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "runtime")
	webDir := mkdir(t, filepath.Join(root, "web"))
	workspace := mkdir(t, filepath.Join(root, "workspace"))
	path := writeConfig(t, fmt.Sprintf(`
pwa.origin = "https://node.tailnet.ts.net"
web.dir = %q
state.dir = %q
runtime.dir = %q
workspaceRoot = %q

[admin]
remote = true
`, webDir, stateDir, runtimeDir, workspace))
	cfg, err := Load(path, envLookup(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.AdminRemote {
		t.Fatal("AdminRemote = false, want true")
	}
	if def := Default(); def.AdminRemote {
		t.Fatal("AdminRemote must default to false")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestLoadAndValidatePluginRepos(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	validKey := base64.StdEncoding.EncodeToString(pub)
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "runtime")
	webDir := mkdir(t, filepath.Join(root, "web"))
	workspace := mkdir(t, filepath.Join(root, "workspace"))
	path := writeConfig(t, fmt.Sprintf(`
pwa.origin = "https://node.tailnet.ts.net"
web.dir = %q
state.dir = %q
runtime.dir = %q
workspaceRoot = %q

[[pluginRepos]]
repoId = "curated"
indexUrl = "https://plugins.example.test/index.json"
publicKeys = [%q]
`, webDir, stateDir, runtimeDir, workspace, validKey))
	cfg, err := Load(path, envLookup(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.PluginRepos) != 1 || cfg.PluginRepos[0].RepoID != "curated" ||
		cfg.PluginRepos[0].IndexURL != "https://plugins.example.test/index.json" ||
		len(cfg.PluginRepos[0].PublicKeys) != 1 || cfg.PluginRepos[0].PublicKeys[0] != validKey {
		t.Fatalf("PluginRepos = %+v", cfg.PluginRepos)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	base := func() *Config {
		c := validConfig(t)
		c.PluginRepos = []PluginRepo{{RepoID: "curated", IndexURL: "https://plugins.example.test/index.json", PublicKeys: []string{validKey}}}
		return c
	}
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"empty_id", func(c *Config) { c.PluginRepos[0].RepoID = "" }, "repoId"},
		{"dup_id", func(c *Config) { c.PluginRepos = append(c.PluginRepos, c.PluginRepos[0]) }, "duplicated"},
		{"http_url", func(c *Config) { c.PluginRepos[0].IndexURL = "http://plugins.example.test/index.json" }, "https"},
		{"userinfo", func(c *Config) { c.PluginRepos[0].IndexURL = "https://user:pass@plugins.example.test/index.json" }, "https"},
		{"no_keys", func(c *Config) { c.PluginRepos[0].PublicKeys = nil }, "publicKeys"},
		{"bad_key", func(c *Config) { c.PluginRepos[0].PublicKeys = []string{"not-a-key"} }, "publicKeys"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.mut(c)
			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}
