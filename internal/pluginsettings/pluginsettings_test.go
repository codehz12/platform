package pluginsettings

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"platform/internal/config"
)

type testEnv struct {
	base          string
	stateDir      string
	runtimeDir    string
	workspaceDir  string
	profileDir    string
	extensionsDir string
	cfg           *config.Config
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	base := t.TempDir()
	e := &testEnv{
		base:          base,
		stateDir:      filepath.Join(base, "state"),
		runtimeDir:    filepath.Join(base, "runtime"),
		workspaceDir:  filepath.Join(base, "workspace"),
		profileDir:    filepath.Join(base, "profile"),
		extensionsDir: filepath.Join(base, "extensions"),
	}
	for _, dir := range []string{e.workspaceDir, e.profileDir, e.extensionsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.cfg = e.newConfig()
	return e
}

func (e *testEnv) newConfig() *config.Config {
	cfg := config.Default()
	cfg.StateDir = e.stateDir
	cfg.RuntimeDir = e.runtimeDir
	cfg.PWAOrigin = "https://plugins.test"
	cfg.WorkspaceRoot = e.workspaceDir
	return cfg
}

func (e *testEnv) overlayPath() string {
	return filepath.Join(e.stateDir, "plugin-settings.json")
}

func (e *testEnv) validSettings() Settings {
	return Settings{
		Hostterm: HosttermSettings{
			Enabled: true,
			Sources: []string{"tmux", "screen"},
		},
		CodeServer: CodeServerSettings{
			Workspace:        e.workspaceDir,
			SyncProfile:      true,
			ProfileSource:    e.profileDir,
			SyncExtensions:   true,
			ExtensionsSource: e.extensionsDir,
		},
	}
}

func writeRawOverlay(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRejectsInvalidArguments(t *testing.T) {
	e := newTestEnv(t)
	if _, err := Open(e.overlayPath(), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Open(nil cfg) = %v, want ErrInvalid", err)
	}
	if _, err := Open("", e.cfg); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Open(empty path) = %v, want ErrInvalid", err)
	}
}

func TestOpenMissingOverlayIsNoopAndCreatesNothing(t *testing.T) {
	e := newTestEnv(t)
	before := settingsFromConfig(e.cfg)
	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := os.Stat(e.overlayPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("overlay was created: %v", err)
	}
	if _, err := os.Stat(e.stateDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("state dir was created on read: %v", err)
	}
	if got := store.Get(); !reflect.DeepEqual(got, before) {
		t.Fatalf("Get = %+v, want base %+v", got, before)
	}
	if e.cfg.HosttermEnabled || e.cfg.CodeServerSyncProfile || e.cfg.CodeServerWorkspace != "" {
		t.Fatalf("cfg changed without overlay: %+v", e.cfg)
	}
}

func TestOpenAppliesOverlayAndRetainsBaseSnapshot(t *testing.T) {
	e := newTestEnv(t)
	before := settingsFromConfig(e.cfg)
	want := e.validSettings()
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	writeRawOverlay(t, e.overlayPath(), string(raw))

	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !e.cfg.HosttermEnabled || !reflect.DeepEqual(e.cfg.HosttermSources, want.Hostterm.Sources) {
		t.Fatalf("hostterm overlay not applied: %+v", e.cfg)
	}
	if e.cfg.CodeServerWorkspace != want.CodeServer.Workspace ||
		e.cfg.CodeServerSyncProfile != want.CodeServer.SyncProfile ||
		e.cfg.CodeServerProfileSource != want.CodeServer.ProfileSource ||
		e.cfg.CodeServerSyncExtensions != want.CodeServer.SyncExtensions ||
		e.cfg.CodeServerExtensionsSource != want.CodeServer.ExtensionsSource {
		t.Fatalf("code-server overlay not applied: %+v", e.cfg)
	}
	spec, ok := e.cfg.Plugins["hostterm"]
	if !ok || spec.Capability != "hostterm.v1" || len(spec.Args) != 2 || spec.Args[0] != "--sources" || spec.Args[1] != "tmux,screen" {
		t.Fatalf("hostterm plugin spec not rebuilt from overlay: %+v", spec)
	}
	if got := store.Get(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Get = %+v, want %+v", got, want)
	}

	// The base snapshot must not alias the caller's live cfg. Mutating cfg
	// after Open must not change what Reset falls back to.
	e.cfg.HosttermEnabled = false
	e.cfg.HosttermSources = []string{"tmux"}
	e.cfg.CodeServerWorkspace = filepath.Join(e.base, "mutated")
	gotBase, err := store.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if !reflect.DeepEqual(gotBase, before) {
		t.Fatalf("Reset = %+v, want original base %+v", gotBase, before)
	}
}

func TestOpenPartialOverlayMergesBase(t *testing.T) {
	e := newTestEnv(t)
	// Make the base carry non-zero values for fields the partial overlay omits.
	e.cfg.CodeServerWorkspace = e.workspaceDir
	e.cfg.CodeServerProfileSource = e.profileDir
	before := settingsFromConfig(e.cfg)
	writeRawOverlay(t, e.overlayPath(), `{
		"hostterm": {"enabled": true},
		"codeServer": {"syncProfile": true}
	}`)

	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !e.cfg.HosttermEnabled {
		t.Fatal("hostterm.enabled overlay not applied")
	}
	if !reflect.DeepEqual(e.cfg.HosttermSources, before.Hostterm.Sources) {
		t.Fatalf("hostterm sources = %v, want base %v", e.cfg.HosttermSources, before.Hostterm.Sources)
	}
	if !e.cfg.CodeServerSyncProfile || e.cfg.CodeServerProfileSource != e.profileDir ||
		e.cfg.CodeServerWorkspace != e.workspaceDir {
		t.Fatalf("partial code-server overlay merged incorrectly: %+v", e.cfg)
	}
	want := before
	want.Hostterm.Enabled = true
	want.CodeServer.SyncProfile = true
	if got := store.Get(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Get = %+v, want %+v", got, want)
	}
}

func TestUpdateWritesAtomicOverlayAndSimulatesRestart(t *testing.T) {
	e := newTestEnv(t)
	// Non-allowlisted fields containing sensitive-looking values must never
	// appear in the overlay file.
	e.cfg.CodeServerCommand = "secret-command-value"
	e.cfg.CodeServerUserDataDir = filepath.Join(e.base, "secret-user-data")
	e.cfg.DSHAttach = "http://127.0.0.1:9999"
	e.cfg.DSHSecretFile = filepath.Join(e.base, "secret-credentials.yaml")
	before := settingsFromConfig(e.cfg)

	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	want := e.validSettings()
	got, err := store.Update(want)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Update = %+v, want %+v", got, want)
	}
	// Update does not mutate the caller's live cfg before restart.
	if !reflect.DeepEqual(settingsFromConfig(e.cfg), before) {
		t.Fatalf("Update mutated live cfg: %+v", settingsFromConfig(e.cfg))
	}

	info, err := os.Stat(e.overlayPath())
	if err != nil {
		t.Fatalf("stat overlay: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("overlay mode = %o, want 0600", got)
	}
	dirInfo, err := os.Stat(e.stateDir)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("state dir mode = %o, want 0700", got)
	}
	entries, err := os.ReadDir(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "plugin-settings.json" {
		t.Fatalf("unexpected files after atomic write: %v", entries)
	}

	raw, err := os.ReadFile(e.overlayPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-command-value", "secret-user-data", "secret-credentials.yaml", "127.0.0.1:9999"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("overlay leaked non-allowlisted value %q: %s", secret, raw)
		}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("overlay is not JSON: %v", err)
	}
	if len(top) != 2 || top["hostterm"] == nil || top["codeServer"] == nil {
		t.Fatalf("overlay top-level keys = %v, want only hostterm and codeServer", top)
	}

	// A fresh config (simulated restart) picks up the persisted overlay.
	fresh := e.newConfig()
	freshStore, err := Open(e.overlayPath(), fresh)
	if err != nil {
		t.Fatalf("Open after restart: %v", err)
	}
	if fresh.CodeServerWorkspace != want.CodeServer.Workspace ||
		!fresh.HosttermEnabled || !fresh.CodeServerSyncProfile || !fresh.CodeServerSyncExtensions {
		t.Fatalf("restart did not apply overlay: %+v", fresh)
	}
	if got := freshStore.Get(); !reflect.DeepEqual(got, want) {
		t.Fatalf("restart Get = %+v, want %+v", got, want)
	}
}

func TestUpdateRejectsInvalidSettingsWithoutMutatingOverlay(t *testing.T) {
	e := newTestEnv(t)
	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	valid := e.validSettings()
	if _, err := store.Update(valid); err != nil {
		t.Fatalf("initial Update: %v", err)
	}
	rawBefore, err := os.ReadFile(e.overlayPath())
	if err != nil {
		t.Fatal(err)
	}
	notDir := filepath.Join(e.base, "not-a-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(e.base, "missing-dir")

	cases := []struct {
		name   string
		mutate func(*Settings)
	}{
		{"empty sources", func(s *Settings) { s.Hostterm.Sources = nil }},
		{"unsupported source", func(s *Settings) { s.Hostterm.Sources = []string{"tmux", "zellij"} }},
		{"relative workspace", func(s *Settings) { s.CodeServer.Workspace = "relative/workspace" }},
		{"missing workspace", func(s *Settings) { s.CodeServer.Workspace = missing }},
		{"workspace is file", func(s *Settings) { s.CodeServer.Workspace = notDir }},
		{"profile required", func(s *Settings) {
			s.CodeServer.SyncProfile = true
			s.CodeServer.ProfileSource = ""
		}},
		{"profile missing", func(s *Settings) {
			s.CodeServer.SyncProfile = true
			s.CodeServer.ProfileSource = missing
		}},
		{"profile is file", func(s *Settings) {
			s.CodeServer.SyncProfile = true
			s.CodeServer.ProfileSource = notDir
		}},
		{"extensions required", func(s *Settings) {
			s.CodeServer.SyncExtensions = true
			s.CodeServer.ExtensionsSource = ""
		}},
		{"extensions missing", func(s *Settings) {
			s.CodeServer.SyncExtensions = true
			s.CodeServer.ExtensionsSource = missing
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := cloneSettings(valid)
			tc.mutate(&settings)
			if _, err := store.Update(settings); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Update error = %v, want ErrInvalid", err)
			}
			if got := store.Get(); !reflect.DeepEqual(got, valid) {
				t.Fatalf("Get changed after rejected update: %+v", got)
			}
			rawAfter, err := os.ReadFile(e.overlayPath())
			if err != nil {
				t.Fatal(err)
			}
			if string(rawAfter) != string(rawBefore) {
				t.Fatalf("overlay changed after rejected update:\nbefore=%s\nafter=%s", rawBefore, rawAfter)
			}
		})
	}
}

func TestUpdateReusesConfigValidatePathConditions(t *testing.T) {
	e := newTestEnv(t)
	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	valid := e.validSettings()

	t.Run("profile source overlaps user-data target", func(t *testing.T) {
		target := filepath.Join(e.stateDir, "code-server", "user-data")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		settings := cloneSettings(valid)
		settings.CodeServer.SyncProfile = true
		settings.CodeServer.ProfileSource = target
		if _, err := store.Update(settings); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Update overlap error = %v, want ErrInvalid", err)
		}
	})

	t.Run("extensions source overlaps extensions target", func(t *testing.T) {
		target := filepath.Join(e.stateDir, "code-server", "extensions")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		settings := cloneSettings(valid)
		settings.CodeServer.SyncExtensions = true
		settings.CodeServer.ExtensionsSource = target
		if _, err := store.Update(settings); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Update overlap error = %v, want ErrInvalid", err)
		}
	})

	t.Run("personal code-server dir", func(t *testing.T) {
		home := filepath.Join(e.base, "home")
		personal := filepath.Join(home, ".config", "code-server")
		if err := os.MkdirAll(personal, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		settings := cloneSettings(valid)
		settings.CodeServer.SyncProfile = true
		settings.CodeServer.ProfileSource = personal
		if _, err := store.Update(settings); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Update personal path error = %v, want ErrInvalid", err)
		}
	})

	if got := store.Get(); !reflect.DeepEqual(got, settingsFromConfig(e.cfg)) {
		t.Fatalf("rejected updates changed effective settings: %+v", got)
	}
	if _, err := os.Stat(e.overlayPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("rejected updates wrote overlay: %v", err)
	}
}

func TestOpenRejectsCorruptOrInvalidOverlay(t *testing.T) {
	cases := []struct {
		name string
		data func(*testEnv) string
	}{
		{"empty file", func(*testEnv) string { return "" }},
		{"malformed json", func(*testEnv) string { return `{"hostterm":` }},
		{"not an object", func(*testEnv) string { return `[]` }},
		{"unknown top-level field", func(*testEnv) string {
			return `{"hostterm":{"enabled":true},"secret-marker":"do-not-echo"}`
		}},
		{"unknown nested field", func(*testEnv) string {
			return `{"codeServer":{"workspace":"","command":"secret-command"}}`
		}},
		{"hostterm wrong type", func(*testEnv) string { return `{"hostterm":{"enabled":"yes"}}` }},
		{"hostterm null", func(*testEnv) string { return `{"hostterm":null}` }},
		{"sources null", func(*testEnv) string { return `{"hostterm":{"sources":null}}` }},
		{"sources wrong element type", func(*testEnv) string { return `{"hostterm":{"sources":["tmux",3]}}` }},
		{"unsupported source", func(*testEnv) string { return `{"hostterm":{"sources":["bad"]}}` }},
		{"empty sources", func(*testEnv) string { return `{"hostterm":{"sources":[]}}` }},
		{"nonexistent workspace", func(e *testEnv) string {
			raw, _ := json.Marshal(map[string]any{
				"codeServer": map[string]any{"workspace": filepath.Join(e.base, "missing-workspace")},
			})
			return string(raw)
		}},
		{"relative workspace", func(*testEnv) string {
			return `{"codeServer":{"workspace":"relative/workspace"}}`
		}},
		{"sync profile without source", func(*testEnv) string {
			return `{"codeServer":{"syncProfile":true}}`
		}},
		{"sync extensions without source", func(*testEnv) string {
			return `{"codeServer":{"syncExtensions":true}}`
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			path := e.overlayPath()
			writeRawOverlay(t, path, tc.data(e))
			before := settingsFromConfig(e.cfg)
			if _, err := Open(path, e.cfg); err == nil {
				t.Fatal("Open succeeded, want error")
			} else if !errors.Is(err, ErrInvalid) {
				t.Fatalf("Open error = %v, want ErrInvalid", err)
			} else {
				msg := err.Error()
				for _, leaked := range []string{e.stateDir, path, filepath.Join(e.base, "missing-workspace"), "secret-marker", "secret-command", "do-not-echo"} {
					if strings.Contains(msg, leaked) {
						t.Fatalf("Open error leaked %q: %v", leaked, err)
					}
				}
			}
			if got := settingsFromConfig(e.cfg); !reflect.DeepEqual(got, before) {
				t.Fatalf("failed Open mutated cfg: %+v", got)
			}
		})
	}
}

func TestResetDeletesOverlayAndRestoresBaseAcrossRestart(t *testing.T) {
	e := newTestEnv(t)
	store, err := Open(e.overlayPath(), e.cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	base := store.Get()
	updated, err := store.Update(e.validSettings())
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err := store.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if !reflect.DeepEqual(got, base) {
		t.Fatalf("Reset = %+v, want base %+v", got, base)
	}
	if _, err := os.Stat(e.overlayPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("overlay still exists after reset: %v", err)
	}
	// Reset is idempotent.
	if got, err := store.Reset(); err != nil || !reflect.DeepEqual(got, base) {
		t.Fatalf("second Reset = %+v, %v", got, err)
	}

	// Persist an update, restart, then reset through the restarted store.
	if _, err := store.Update(e.validSettings()); err != nil {
		t.Fatalf("Update before restart: %v", err)
	}
	restartedCfg := e.newConfig()
	restarted, err := Open(e.overlayPath(), restartedCfg)
	if err != nil {
		t.Fatalf("Open restart: %v", err)
	}
	if got := restarted.Get(); !reflect.DeepEqual(got, updated) {
		t.Fatalf("restarted Get = %+v, want %+v", got, updated)
	}
	if got, err := restarted.Reset(); err != nil || !reflect.DeepEqual(got, base) {
		t.Fatalf("Reset after restart = %+v, %v", got, err)
	}
	freshCfg := e.newConfig()
	fresh, err := Open(e.overlayPath(), freshCfg)
	if err != nil {
		t.Fatalf("Open after reset: %v", err)
	}
	if got := fresh.Get(); !reflect.DeepEqual(got, base) {
		t.Fatalf("Get after reset+restart = %+v, want base %+v", got, base)
	}
	if freshCfg.HosttermEnabled || freshCfg.CodeServerSyncProfile || freshCfg.CodeServerWorkspace != "" {
		t.Fatalf("reset+restart did not restore base cfg: %+v", freshCfg)
	}
}

func TestOpenRejectsSymlinkOverlay(t *testing.T) {
	e := newTestEnv(t)
	if err := os.MkdirAll(e.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(e.base, "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, e.overlayPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(e.overlayPath(), e.cfg); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Open symlink error = %v, want ErrUnavailable", err)
	}
}
