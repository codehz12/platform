package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validWebAppsConfig(t *testing.T) *Config {
	t.Helper()
	c := Default()
	base := t.TempDir()
	c.StateDir = filepath.Join(base, "state")
	c.RuntimeDir = filepath.Join(base, "runtime")
	c.PWAOrigin = "https://node.example"
	c.WebAppsEnabled = true
	c.WebAppsOrigin = "https://node.example:8443"
	c.WebAppsListen = "127.0.0.1:8790"
	c.DSHEnabled = true
	return c
}

func TestLoadWebAppsAndDSHConfig(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	runtime := filepath.Join(dir, "runtime")
	home := filepath.Join(dir, "dsh")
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
origin = "https://node.example:8443"
listen = "127.0.0.1:8790"
[dsh]
enabled = true
command = "/opt/dsh/bin/dsh"
home = `+quoteTOML(home)+`
`)
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !cfg.WebAppsEnabled || cfg.WebAppsOrigin != "https://node.example:8443" || cfg.WebAppsListen != "127.0.0.1:8790" {
		t.Fatalf("webapps config = %+v", cfg)
	}
	if !cfg.DSHEnabled || cfg.DSHCommand != "/opt/dsh/bin/dsh" || cfg.DSHHome != home {
		t.Fatalf("dsh config = %+v", cfg)
	}
}

func TestLoadAndValidateDSHAttachConfig(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	runtime := filepath.Join(dir, "runtime")
	secret := filepath.Join(dir, "dsh-home", ".credentials.yaml")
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
origin = "https://node.example:8443"
listen = "127.0.0.1:8790"
[dsh]
enabled = true
attach = "http://127.0.0.1:3080"
secret_file = `+quoteTOML(secret)+`
`)
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.DSHAttach != "http://127.0.0.1:3080" || cfg.DSHSecretFile != secret {
		t.Fatalf("attach config = %+v", cfg)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"attach non-loopback", func(c *Config) { c.DSHAttach = "http://192.168.1.4:3080" }, "dsh.attach"},
		{"attach https", func(c *Config) { c.DSHAttach = "https://127.0.0.1:3080" }, "dsh.attach"},
		{"attach path", func(c *Config) { c.DSHAttach = "http://127.0.0.1:3080/root" }, "dsh.attach"},
		{"attach missing secret", func(c *Config) { c.DSHSecretFile = "" }, "dsh.secret_file is required"},
		{"secret relative", func(c *Config) { c.DSHSecretFile = "relative/.credentials.yaml" }, "dsh.secret_file"},
		{"secret without attach", func(c *Config) { c.DSHAttach = ""; c.DSHCommand = "dsh" }, "dsh.secret_file is only valid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validWebAppsConfig(t)
			c.DSHAttach = "http://127.0.0.1:3080"
			c.DSHSecretFile = "/home/user/.dsh/.credentials.yaml"
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func quoteTOML(s string) string {
	// tests only use simple absolute paths without quotes; still emit JSON-ish
	// quoted TOML safely.
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}

func TestValidateWebAppsAndDSH(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"webapps requires at least one app", func(c *Config) { c.DSHEnabled = false }, "requires at least one of dsh.enabled or code-server.enabled"},
		{"dsh requires webapps", func(c *Config) {
			c.WebAppsEnabled = false
			c.DSHEnabled = true
		}, "dsh.enabled=true requires webapps.enabled=true"},
		{"http origin", func(c *Config) { c.WebAppsOrigin = "http://node.example:8443" }, "webapps.origin"},
		{"origin path", func(c *Config) { c.WebAppsOrigin = "https://node.example:8443/app" }, "webapps.origin"},
		{"origin userinfo", func(c *Config) { c.WebAppsOrigin = "https://u@node.example:8443" }, "webapps.origin"},
		{"origin different hostname", func(c *Config) { c.WebAppsOrigin = "https://other.example:8443" }, "same hostname"},
		{"origin same as pwa", func(c *Config) { c.PWAOrigin = "https://node.example:8443" }, "webapps.origin"},
		{"listen lan", func(c *Config) { c.WebAppsListen = "0.0.0.0:8790" }, "webapps.listen"},
		{"listen main port", func(c *Config) { c.WebAppsListen = "127.0.0.1:8787" }, "webapps.listen"},
		{"command shell metachar", func(c *Config) { c.DSHCommand = "dsh; rm -rf /" }, "dsh.command"},
		{"command relative path", func(c *Config) { c.DSHCommand = "bin/dsh" }, "dsh.command"},
		{"home relative", func(c *Config) { c.DSHHome = "relative/dsh" }, "dsh.home"},
		{"home personal dsh", func(c *Config) {
			if h := os.Getenv("HOME"); h != "" {
				c.DSHHome = filepath.Join(h, ".dsh")
			} else {
				c.DSHHome = "/nonexistent/.dsh"
			}
		}, "personal ~/.dsh"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validWebAppsConfig(t)
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %v, want substring %q", err, tc.want)
			}
		})
	}

	if err := validWebAppsConfig(t).Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	// Defaults / disabled preserve P0/P1 config behavior.
	d := Default()
	if d.WebAppsEnabled || d.DSHEnabled || d.WebAppsListen != "127.0.0.1:8790" || d.DSHCommand != "dsh" {
		t.Fatalf("defaults = %+v", d)
	}
	disabled := validWebAppsConfig(t)
	disabled.WebAppsEnabled = false
	disabled.DSHEnabled = false
	if err := disabled.Validate(); err != nil {
		t.Fatalf("disabled config: %v", err)
	}
	// DSH home may be absent; validate must not create directories.
	home := filepath.Join(t.TempDir(), "not-created")
	c := validWebAppsConfig(t)
	c.DSHHome = home
	if err := c.Validate(); err != nil {
		t.Fatalf("home absent: %v", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("Validate created DSH home: %v", err)
	}
}
