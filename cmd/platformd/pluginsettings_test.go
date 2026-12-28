package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writePluginSettingsTestConfig(t *testing.T, path, stateDir, runtimeDir, workspaceDir string, extra string) {
	t.Helper()
	cfg := `pwa.origin = "https://platformd.test"
workspaceRoot = ` + quoteTOML(workspaceDir) + `
[state]
dir = ` + quoteTOML(stateDir) + `
[runtime]
dir = ` + quoteTOML(runtimeDir) + `
` + extra
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func quoteTOML(s string) string {
	// All test paths are simple temporary-directory paths, but quote them anyway.
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestLoadConfigWithPluginSettingsAppliesOverlay(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	workspaceDir := filepath.Join(base, "workspace")
	for _, dir := range []string{stateDir, workspaceDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(base, "config.toml")
	writePluginSettingsTestConfig(t, cfgPath, stateDir, runtimeDir, workspaceDir, "")
	overlayPath := filepath.Join(stateDir, "plugin-settings.json")
	if err := os.WriteFile(overlayPath, []byte(`{
		"hostterm": {"enabled": true, "sources": ["screen"]}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, store, err := loadConfigWithPluginSettings(cfgPath, func(string) string { return "" })
	if err != nil {
		t.Fatalf("loadConfigWithPluginSettings: %v", err)
	}
	if store == nil {
		t.Fatal("expected a plugin-settings store")
	}
	if !cfg.HosttermEnabled || !reflect.DeepEqual(cfg.HosttermSources, []string{"screen"}) {
		t.Fatalf("overlay not applied before Validate: %+v", cfg)
	}
	spec, ok := cfg.Plugins["hostterm"]
	if !ok || spec.Capability != "hostterm.v1" || len(spec.Args) != 2 || spec.Args[1] != "screen" {
		t.Fatalf("hostterm plugin spec not derived from overlay: %+v", spec)
	}
	got := store.Get()
	if !got.Hostterm.Enabled || !reflect.DeepEqual(got.Hostterm.Sources, []string{"screen"}) {
		t.Fatalf("store effective settings = %+v", got)
	}
}

func TestLoadConfigWithPluginSettingsRejectsCorruptOverlay(t *testing.T) {
	cases := []struct {
		name    string
		overlay string
	}{
		{"malformed json", `{"hostterm":`},
		{"unknown field", `{"hostterm":{"enabled":true},"secret-marker":"value"}`},
		{"invalid merged config", `{"hostterm":{"enabled":true,"sources":["zellij"]}}`},
		{"invalid code-server source", `{"codeServer":{"syncProfile":true,"profileSource":""}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			stateDir := filepath.Join(base, "state")
			runtimeDir := filepath.Join(base, "runtime")
			workspaceDir := filepath.Join(base, "workspace")
			for _, dir := range []string{stateDir, workspaceDir} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cfgPath := filepath.Join(base, "config.toml")
			writePluginSettingsTestConfig(t, cfgPath, stateDir, runtimeDir, workspaceDir, "")
			overlayPath := filepath.Join(stateDir, "plugin-settings.json")
			if err := os.WriteFile(overlayPath, []byte(tc.overlay), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, store, err := loadConfigWithPluginSettings(cfgPath, func(string) string { return "" })
			if err == nil {
				t.Fatal("loadConfigWithPluginSettings succeeded, want error")
			}
			if cfg != nil || store != nil {
				t.Fatalf("partial result on overlay failure: cfg=%v store=%v", cfg, store)
			}
			if !strings.Contains(err.Error(), "load plugin settings") {
				t.Fatalf("error = %v, want load plugin settings context", err)
			}
			for _, leak := range []string{overlayPath, stateDir, "secret-marker", "zellij"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("startup error leaked %q: %v", leak, err)
				}
			}
		})
	}
}

func TestLoadConfigWithPluginSettingsReadDoesNotCreateStateDir(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "missing-state")
	runtimeDir := filepath.Join(base, "runtime")
	workspaceDir := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(base, "config.toml")
	writePluginSettingsTestConfig(t, cfgPath, stateDir, runtimeDir, workspaceDir, "")
	cfg, store, err := loadConfigWithPluginSettings(cfgPath, func(string) string { return "" })
	if err != nil {
		t.Fatalf("loadConfigWithPluginSettings: %v", err)
	}
	if store == nil {
		t.Fatal("expected store even when overlay file is missing")
	}
	if cfg.HosttermEnabled {
		t.Fatalf("base hostterm unexpectedly enabled: %+v", cfg)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read-only startup created state dir: %v", err)
	}
}

func TestLoadConfigWithPluginSettingsStillValidatesBaseConfig(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	workspaceDir := filepath.Join(base, "workspace")
	for _, dir := range []string{stateDir, workspaceDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(base, "config.toml")
	writePluginSettingsTestConfig(t, cfgPath, stateDir, runtimeDir, workspaceDir, "")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Remove the required pwa.origin to ensure Validate still runs after the
	// overlay step.
	line := `pwa.origin = "https://platformd.test"` + "\n"
	if !strings.Contains(string(data), line) {
		t.Fatalf("test config missing pwa.origin line: %s", data)
	}
	if err := os.WriteFile(cfgPath, []byte(strings.Replace(string(data), line, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, store, err := loadConfigWithPluginSettings(cfgPath, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "validate config") {
		t.Fatalf("error = %v, want validate config", err)
	}
	if cfg != nil || store != nil {
		t.Fatalf("partial result on validation failure: cfg=%v store=%v", cfg, store)
	}
}
