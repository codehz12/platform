package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validCodeServerConfig(t *testing.T) *Config {
	t.Helper()
	c := Default()
	base := t.TempDir()
	c.StateDir = filepath.Join(base, "state")
	c.RuntimeDir = filepath.Join(base, "runtime")
	c.PWAOrigin = "https://node.example"
	c.WebAppsEnabled = true
	c.DSHEnabled = false
	c.WebAppsOrigin = ""
	c.CodeServerEnabled = true
	c.CodeServerOrigin = "https://node.example:8444"
	c.CodeServerWorkspace = t.TempDir()
	return c
}

func TestLoadCodeServerConfig(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	runtime := filepath.Join(dir, "runtime")
	workspace := t.TempDir()
	path := writeConfig(t, `
pwa.origin = "https://node.example"
[listen]
addr = "127.0.0.1"
port = 8787
[state]
dir = `+quoteTOML(state)+`
[runtime]
dir = `+quoteTOML(runtime)+`
[webapps]
enabled = true
[code-server]
enabled = true
origin = "https://node.example:8444"
listen = "127.0.0.1:8791"
command = "/opt/code-server/bin/code-server"
workspace = `+quoteTOML(workspace)+`
user_data_dir = `+quoteTOML(filepath.Join(dir, "cs-user"))+`
extensions_dir = `+quoteTOML(filepath.Join(dir, "cs-ext"))+`
auth = "none"
`)
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !cfg.CodeServerEnabled || cfg.CodeServerOrigin != "https://node.example:8444" || cfg.CodeServerListen != "127.0.0.1:8791" || cfg.CodeServerWorkspace != workspace || cfg.CodeServerAuth != "none" {
		t.Fatalf("code-server config = %+v", cfg)
	}
	if cfg.CodeServerSyncProfile || cfg.CodeServerSyncExtensions || cfg.CodeServerProfileSource != "" || cfg.CodeServerExtensionsSource != "" {
		t.Fatalf("profile sync fields should default off/empty: %+v", cfg)
	}
	spec, ok := cfg.Plugins["code-server"]
	if !ok || spec.Command != "platform-code-server" || !spec.Managed || spec.Capability != "webapp.runtime.v1" {
		t.Fatalf("code-server plugin spec = %+v, ok=%v", spec, ok)
	}
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{"--mode=launch", "--command=/opt/code-server/bin/code-server", "--workspace=" + workspace, "--user-data-dir=", "--extensions-dir="} {
		if !strings.Contains(joined, want) {
			t.Errorf("code-server args %q missing %q", joined, want)
		}
	}
}

func TestValidateCodeServerConfig(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"code-server requires webapps", func(c *Config) { c.WebAppsEnabled = false }, "code-server.enabled=true requires webapps.enabled=true"},
		{"webapps requires app", func(c *Config) { c.CodeServerEnabled = false }, "requires at least one"},
		{"origin missing", func(c *Config) { c.CodeServerOrigin = "" }, "code-server.origin is required"},
		{"origin http", func(c *Config) { c.CodeServerOrigin = "http://node.example:8444" }, "code-server.origin"},
		{"origin path", func(c *Config) { c.CodeServerOrigin = "https://node.example:8444/app" }, "code-server.origin"},
		{"origin same pwa", func(c *Config) { c.CodeServerOrigin = "https://node.example" }, "code-server.origin"},
		{"origin same dsh", func(c *Config) {
			c.DSHEnabled = true
			c.WebAppsOrigin = "https://node.example:8444"
		}, "webapps.origin and code-server.origin must differ"},
		{"listen lan", func(c *Config) { c.CodeServerListen = "0.0.0.0:8791" }, "code-server.listen"},
		{"listen main", func(c *Config) { c.CodeServerListen = "127.0.0.1:8787" }, "code-server.listen"},
		{"listen same dsh", func(c *Config) {
			c.DSHEnabled = true
			c.WebAppsOrigin = "https://node.example:8443"
			c.WebAppsListen = "127.0.0.1:8791"
		}, "webapps.listen and code-server.listen must differ"},
		{"command empty", func(c *Config) { c.CodeServerCommand = "" }, "code-server.command is required"},
		{"command shell", func(c *Config) { c.CodeServerCommand = "code-server; rm -rf /" }, "code-server.command"},
		{"auth password", func(c *Config) { c.CodeServerAuth = "password" }, "code-server.auth"},
		{"workspace relative", func(c *Config) { c.CodeServerWorkspace = "relative" }, "code-server.workspace"},
		{"workspace missing", func(c *Config) { c.CodeServerWorkspace = filepath.Join(t.TempDir(), "missing") }, "code-server.workspace"},
		{"user data relative", func(c *Config) { c.CodeServerUserDataDir = "relative" }, "code-server.user_data_dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validCodeServerConfig(t)
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestCodeServerDirsRejectPersonalConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	c := validCodeServerConfig(t)
	c.CodeServerUserDataDir = filepath.Join(home, ".local", "share", "code-server")
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "personal code-server") {
		t.Fatalf("personal user-data error = %v", err)
	}
	c = validCodeServerConfig(t)
	c.CodeServerExtensionsDir = filepath.Join(home, ".config", "code-server", "extensions")
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "personal code-server") {
		t.Fatalf("personal extensions error = %v", err)
	}
}

func TestExistingDSHConfigRemainsValid(t *testing.T) {
	c := validWebAppsConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatalf("existing DSH config: %v", err)
	}
	if _, ok := c.Plugins["code-server"]; ok {
		t.Fatal("code-server plugin spec added while disabled")
	}
}

func TestCodeServerWorkspaceMustBeExistingDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := validCodeServerConfig(t)
	c.CodeServerWorkspace = file
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "existing absolute directory") {
		t.Fatalf("file workspace error = %v", err)
	}
}

func TestLoadCodeServerProfileSyncConfig(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	runtime := filepath.Join(dir, "runtime")
	workspace := t.TempDir()
	profileSource := filepath.Join(dir, "vscode-user")
	extensionsSource := filepath.Join(dir, "vscode-extensions")
	for _, d := range []string{profileSource, extensionsSource} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := writeConfig(t, `
pwa.origin = "https://node.example"
[listen]
addr = "127.0.0.1"
port = 8787
[state]
dir = `+quoteTOML(state)+`
[runtime]
dir = `+quoteTOML(runtime)+`
[webapps]
enabled = true
[code-server]
enabled = true
origin = "https://node.example:8444"
listen = "127.0.0.1:8791"
command = "/opt/code-server/bin/code-server"
workspace = `+quoteTOML(workspace)+`
user_data_dir = `+quoteTOML(filepath.Join(dir, "cs-user"))+`
extensions_dir = `+quoteTOML(filepath.Join(dir, "cs-ext"))+`
sync_profile = true
profile_source = `+quoteTOML(profileSource)+`
sync_extensions = true
extensions_source = `+quoteTOML(extensionsSource)+`
auth = "none"
`)
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !cfg.CodeServerSyncProfile || cfg.CodeServerProfileSource != profileSource || !cfg.CodeServerSyncExtensions || cfg.CodeServerExtensionsSource != extensionsSource {
		t.Fatalf("profile sync config not loaded: %+v", cfg)
	}
	spec, ok := cfg.Plugins["code-server"]
	if !ok {
		t.Fatal("code-server plugin spec missing")
	}
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{"--mode=launch", "--command=/opt/code-server/bin/code-server", "--workspace=" + workspace, "--user-data-dir=", "--extensions-dir="} {
		if !strings.Contains(joined, want) {
			t.Errorf("code-server args %q missing %q", joined, want)
		}
	}
}

func TestValidateCodeServerProfileSyncSources(t *testing.T) {
	base := t.TempDir()
	profileDir := filepath.Join(base, "profile")
	extensionsDir := filepath.Join(base, "extensions")
	for _, d := range []string{profileDir, extensionsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"sync profile requires source", func(c *Config) { c.CodeServerSyncProfile = true }, "code-server.profile_source is required when code-server.sync_profile=true"},
		{"sync profile relative", func(c *Config) {
			c.CodeServerSyncProfile = true
			c.CodeServerProfileSource = "relative/user"
		}, "code-server.profile_source must be an absolute path"},
		{"sync profile missing", func(c *Config) {
			c.CodeServerSyncProfile = true
			c.CodeServerProfileSource = filepath.Join(base, "missing")
		}, "code-server.profile_source must be an existing absolute directory"},
		{"sync profile is file", func(c *Config) {
			c.CodeServerSyncProfile = true
			c.CodeServerProfileSource = file
		}, "code-server.profile_source must be an existing absolute directory"},
		{"sync profile personal", func(c *Config) {
			c.CodeServerSyncProfile = true
			c.CodeServerProfileSource = filepath.Join(home, ".config", "code-server", "User")
		}, "code-server.profile_source must not point at or inside user personal code-server data/config"},
		{"sync profile overlaps target", func(c *Config) {
			c.CodeServerSyncProfile = true
			c.CodeServerUserDataDir = profileDir
			c.CodeServerProfileSource = profileDir
		}, "code-server.profile_source must not overlap code-server.user_data_dir"},
		{"profile source NUL", func(c *Config) {
			c.CodeServerProfileSource = filepath.Join(base, "nul") + "\x00"
		}, "code-server.profile_source must not contain a NUL byte"},
		{"profile source invalid while sync off", func(c *Config) {
			c.CodeServerProfileSource = "relative/user"
		}, "code-server.profile_source must be an absolute path"},
		{"sync extensions requires source", func(c *Config) { c.CodeServerSyncExtensions = true }, "code-server.extensions_source is required when code-server.sync_extensions=true"},
		{"sync extensions relative", func(c *Config) {
			c.CodeServerSyncExtensions = true
			c.CodeServerExtensionsSource = "relative/extensions"
		}, "code-server.extensions_source must be an absolute path"},
		{"sync extensions missing", func(c *Config) {
			c.CodeServerSyncExtensions = true
			c.CodeServerExtensionsSource = filepath.Join(base, "missing-ext")
		}, "code-server.extensions_source must be an existing absolute directory"},
		{"sync extensions personal", func(c *Config) {
			c.CodeServerSyncExtensions = true
			c.CodeServerExtensionsSource = filepath.Join(home, ".local", "share", "code-server", "extensions")
		}, "code-server.extensions_source must not point at or inside user personal code-server data/config"},
		{"sync extensions overlaps target", func(c *Config) {
			c.CodeServerSyncExtensions = true
			c.CodeServerExtensionsDir = extensionsDir
			c.CodeServerExtensionsSource = extensionsDir
		}, "code-server.extensions_source must not overlap code-server.extensions_dir"},
		{"profile source default target overlap", func(c *Config) {
			c.CodeServerSyncProfile = true
			c.CodeServerProfileSource = filepath.Join(c.StateDir, "code-server", "user-data", "User")
			if err := os.MkdirAll(c.CodeServerProfileSource, 0o700); err != nil {
				t.Fatal(err)
			}
		}, "code-server.profile_source must not overlap code-server.user_data_dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validCodeServerConfig(t)
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidateCodeServerProfileSyncAcceptsDesktopDirs(t *testing.T) {
	c := validCodeServerConfig(t)
	c.CodeServerSyncProfile = true
	c.CodeServerProfileSource = filepath.Join(t.TempDir(), "Code", "User")
	c.CodeServerSyncExtensions = true
	c.CodeServerExtensionsSource = filepath.Join(t.TempDir(), ".vscode", "extensions")
	for _, d := range []string{c.CodeServerProfileSource, c.CodeServerExtensionsSource} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate valid desktop sources: %v", err)
	}
}

func TestValidateCodeServerProfileSyncRejectsSymlinkAliasOfTarget(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "cs-user-data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "profile-alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	c := validCodeServerConfig(t)
	c.CodeServerSyncProfile = true
	c.CodeServerUserDataDir = target
	c.CodeServerProfileSource = alias
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "must not overlap") {
		t.Fatalf("symlink alias of target error = %v, want overlap rejection", err)
	}
}
