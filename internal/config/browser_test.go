package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBrowserConfigRegistersManagedBuiltin(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	runtime := filepath.Join(dir, "runtime")
	path := writeConfig(t, `
pwa.origin = "https://node.example"
[state]
dir = `+quoteTOML(state)+`
[runtime]
dir = `+quoteTOML(runtime)+`
[browser]
enabled = true
command = "$HOME/ubuntu_go/chromium-1260/chrome-linux64/chrome"
`)
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !cfg.BrowserEnabled || !strings.HasSuffix(cfg.BrowserCommand, "/chrome") {
		t.Fatalf("browser config = %+v", cfg)
	}
	spec, ok := cfg.Plugins["browser"]
	if !ok || spec.Command != "platform-browser" || !spec.Managed || spec.Capability != "browser.v1" || spec.RestartPolicy != "never" {
		t.Fatalf("browser plugin spec = %+v, ok=%v", spec, ok)
	}
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{"--command=$HOME/ubuntu_go/chromium-1260/chrome-linux64/chrome", "--profile-dir=" + filepath.Join(state, "browser", "profiles")} {
		if !strings.Contains(joined, want) {
			t.Errorf("browser args %q missing %q", joined, want)
		}
	}
}

func TestBrowserDisabledByDefaultAndRequiresCommand(t *testing.T) {
	c := Default()
	if c.BrowserEnabled || c.Plugins["browser"].Command != "" {
		t.Fatalf("browser defaults = %+v", c)
	}
	if err := c.Validate(); err == nil {
		// pwa.origin etc. may fail for other reasons; test browser validation directly.
	}
	c.BrowserEnabled = true
	c.BrowserCommand = "  "
	if err := validateBrowser(c); err == nil {
		t.Fatal("empty browser command accepted")
	}
	c.BrowserCommand = "chromium"
	if err := validateBrowser(c); err != nil {
		t.Fatalf("valid browser command rejected: %v", err)
	}
}
