package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"platform/internal/config"
	"platform/internal/workspace"
)

func TestBuildWebappBindingsBothApps(t *testing.T) {
	cfg := &config.Config{
		WebAppsEnabled:    true,
		DSHEnabled:        true,
		WebAppsOrigin:     "https://node.example:8443",
		WebAppsListen:     "127.0.0.1:8790",
		CodeServerEnabled: true,
		CodeServerOrigin:  "https://node.example:8444",
		CodeServerListen:  "127.0.0.1:8791",
	}
	bindings := buildWebappBindings(cfg)
	if len(bindings) != 2 {
		t.Fatalf("bindings = %+v", bindings)
	}
	if bindings[0].AppID != "dsh" || bindings[0].PluginID != "dsh" || bindings[0].Origin != cfg.WebAppsOrigin || bindings[0].Listen != cfg.WebAppsListen {
		t.Fatalf("dsh binding = %+v", bindings[0])
	}
	if bindings[1].AppID != "code-server" || bindings[1].PluginID != "code-server" || bindings[1].Origin != cfg.CodeServerOrigin || bindings[1].Listen != cfg.CodeServerListen {
		t.Fatalf("code-server binding = %+v", bindings[1])
	}
	// code-server-only is valid: no DSH binding/listener.
	cfg.DSHEnabled = false
	cfg.WebAppsOrigin, cfg.WebAppsListen = "", "127.0.0.1:8790"
	bindings = buildWebappBindings(cfg)
	if len(bindings) != 1 || bindings[0].AppID != "code-server" {
		t.Fatalf("code-server-only bindings = %+v", bindings)
	}
}

func TestConfigureCodeServerPluginResolvesDefaults(t *testing.T) {
	base := t.TempDir()
	wsRoot := filepath.Join(base, "ws")
	cfg := &config.Config{
		CodeServerEnabled: true,
		CodeServerCommand: "/opt/code-server",
		StateDir:          filepath.Join(base, "state"),
		Plugins: map[string]config.PluginSpec{
			"code-server": {ID: "code-server", Command: "platform-code-server", Managed: true},
		},
	}
	reg := &workspace.Registry{
		SchemaVersion:      workspace.SchemaVersion,
		Revision:           1,
		DefaultWorkspaceID: "ws-default",
		Workspaces: []workspace.Workspace{
			{ID: "ws-default", HostRoot: wsRoot, Enabled: true},
		},
	}
	configureCodeServerPlugin(cfg, reg, nil)
	spec := cfg.Plugins["code-server"]
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"--mode=launch",
		"--command=/opt/code-server",
		"--workspace=" + wsRoot,
		"--user-data-dir=" + filepath.Join(cfg.StateDir, "code-server", "user-data"),
		"--extensions-dir=" + filepath.Join(cfg.StateDir, "code-server", "extensions"),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("code-server args %q missing %q", joined, want)
		}
	}
	// Wave 16 sync is a strict no-op when both switches are false: wiring must
	// not create data directories before code-server itself starts.
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "code-server")); !os.IsNotExist(err) {
		t.Errorf("disabled sync created code-server data dir: err=%v", err)
	}
}

func TestConfigureCodeServerPluginSyncsProfileAndExtensions(t *testing.T) {
	base := t.TempDir()
	wsRoot := filepath.Join(base, "ws")
	profileSource := filepath.Join(base, "desktop-user")
	extensionsSource := filepath.Join(base, "desktop-extensions")
	for _, d := range []string{wsRoot, profileSource, extensionsSource} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(profileSource, "settings.json"), []byte(`{"from":"desktop"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	extDir := filepath.Join(extensionsSource, "ext-a")
	if err := os.MkdirAll(extDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "package.json"), []byte(`{"name":"ext-a"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		CodeServerEnabled:          true,
		CodeServerCommand:          "/opt/code-server",
		CodeServerWorkspace:        wsRoot,
		StateDir:                   filepath.Join(base, "state"),
		CodeServerSyncProfile:      true,
		CodeServerProfileSource:    profileSource,
		CodeServerSyncExtensions:   true,
		CodeServerExtensionsSource: extensionsSource,
		Plugins: map[string]config.PluginSpec{
			"code-server": {ID: "code-server", Command: "platform-code-server", Managed: true},
		},
	}
	configureCodeServerPlugin(cfg, nil, nil)

	userDataDir := filepath.Join(cfg.StateDir, "code-server", "user-data")
	extensionsDir := filepath.Join(cfg.StateDir, "code-server", "extensions")
	data, err := os.ReadFile(filepath.Join(userDataDir, "User", "settings.json"))
	if err != nil {
		t.Fatalf("synced settings.json: %v", err)
	}
	if string(data) != `{"from":"desktop"}` {
		t.Fatalf("synced settings.json = %q", data)
	}
	if _, err := os.Stat(filepath.Join(extensionsDir, "ext-a", "package.json")); err != nil {
		t.Fatalf("synced extension: %v", err)
	}
	spec := cfg.Plugins["code-server"]
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"--mode=launch",
		"--command=/opt/code-server",
		"--workspace=" + wsRoot,
		"--user-data-dir=" + userDataDir,
		"--extensions-dir=" + extensionsDir,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("code-server args %q missing %q", joined, want)
		}
	}
}

func TestConfigureCodeServerPluginSyncFailureWarnsAndContinues(t *testing.T) {
	base := t.TempDir()
	cfg := &config.Config{
		CodeServerEnabled:       true,
		CodeServerCommand:       "/opt/code-server",
		CodeServerWorkspace:     filepath.Join(base, "ws"),
		StateDir:                filepath.Join(base, "state"),
		CodeServerSyncProfile:   true,
		CodeServerProfileSource: filepath.Join(base, "missing-desktop-user"),
		Plugins: map[string]config.PluginSpec{
			"code-server": {ID: "code-server", Command: "platform-code-server", Managed: true},
		},
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	configureCodeServerPlugin(cfg, nil, logger)

	spec := cfg.Plugins["code-server"]
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"--mode=launch",
		"--command=/opt/code-server",
		"--user-data-dir=" + filepath.Join(cfg.StateDir, "code-server", "user-data"),
		"--extensions-dir=" + filepath.Join(cfg.StateDir, "code-server", "extensions"),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("code-server args %q missing %q", joined, want)
		}
	}
	logged := buf.String()
	if !strings.Contains(logged, "code-server profile sync failed; continuing startup") {
		t.Errorf("missing sync warning log: %q", logged)
	}
	if strings.Contains(logged, "missing-desktop-user") {
		t.Errorf("sync warning unexpectedly includes source path: %q", logged)
	}
}
