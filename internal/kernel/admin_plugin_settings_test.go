package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"platform/internal/auditlog"
	"platform/internal/pluginsettings"
)

func attachPluginSettings(t *testing.T, f *adminTestFixture) (*pluginsettings.Store, string) {
	t.Helper()
	path := filepath.Join(f.stateDir, "plugin-settings.json")
	store, err := pluginsettings.Open(path, f.cfg)
	if err != nil {
		t.Fatalf("pluginsettings.Open: %v", err)
	}
	f.k.deps.PluginSettings = store
	return store, path
}

func pluginSettingsDirs(t *testing.T) (profile, extensions string) {
	t.Helper()
	profile = t.TempDir()
	extensions = t.TempDir()
	return profile, extensions
}

func pluginSettingsPayload(workspace, profile, extensions string, hosttermEnabled bool, sources []string) map[string]any {
	return map[string]any{
		"settings": map[string]any{
			"hostterm": map[string]any{
				"enabled": hosttermEnabled,
				"sources": sources,
			},
			"codeServer": map[string]any{
				"workspace":        workspace,
				"syncProfile":      false,
				"syncExtensions":   false,
				"profileSource":    profile,
				"extensionsSource": extensions,
			},
		},
	}
}

type pluginSettingsResultShape struct {
	Settings struct {
		Hostterm struct {
			Enabled bool     `json:"enabled"`
			Sources []string `json:"sources"`
		} `json:"hostterm"`
		CodeServer struct {
			Workspace        string `json:"workspace"`
			SyncProfile      bool   `json:"syncProfile"`
			SyncExtensions   bool   `json:"syncExtensions"`
			ProfileSource    string `json:"profileSource"`
			ExtensionsSource string `json:"extensionsSource"`
		} `json:"codeServer"`
	} `json:"settings"`
	RestartRequired bool `json:"restartRequired"`
}

func decodePluginSettingsResult(t *testing.T, result map[string]any) pluginSettingsResultShape {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var out pluginSettingsResultShape
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode result: %v (%s)", err, raw)
	}
	return out
}

func pluginSettingsAuditCount(t *testing.T, k *Kernel, op string) (okCount, failCount int) {
	t.Helper()
	events := k.deps.Audit.List(200)
	for _, ev := range events {
		if ev.Op != op {
			continue
		}
		if ev.Ok {
			okCount++
		} else {
			failCount++
		}
	}
	return okCount, failCount
}

func TestAdminPluginSettingsGetUpdateResetLocal(t *testing.T) {
	f := newAdminTestFixture(t, false)
	f.cfg.CodeServerCommand = "secret-command-marker"
	f.cfg.CodeServerUserDataDir = filepath.Join(t.TempDir(), "secret-user-data")
	f.cfg.DSHSecretFile = filepath.Join(t.TempDir(), "secret-credentials.yaml")
	_, path := attachPluginSettings(t, f)
	profile, extensions := pluginSettingsDirs(t)
	ctx := context.Background()

	base, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.get", nil)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	baseShape := decodePluginSettingsResult(t, base)
	if !baseShape.RestartRequired {
		t.Fatal("get restartRequired = false, want true")
	}
	if baseShape.Settings.Hostterm.Enabled != false ||
		!reflect.DeepEqual(baseShape.Settings.Hostterm.Sources, []string{"tmux", "screen"}) ||
		baseShape.Settings.CodeServer.Workspace != "" ||
		baseShape.Settings.CodeServer.SyncProfile ||
		baseShape.Settings.CodeServer.SyncExtensions ||
		baseShape.Settings.CodeServer.ProfileSource != "" ||
		baseShape.Settings.CodeServer.ExtensionsSource != "" {
		t.Fatalf("unexpected base settings: %+v", baseShape.Settings)
	}
	raw, _ := json.Marshal(base)
	for _, secret := range []string{"secret-command-marker", "secret-user-data", "secret-credentials.yaml", f.stateDir, f.rootA} {
		if bytesContains(raw, secret) {
			t.Fatalf("get response leaked %q: %s", secret, raw)
		}
	}

	updateParams := pluginSettingsPayload(f.rootA, profile, extensions, true, []string{"screen"})
	updated, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, updateParams))
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	updateShape := decodePluginSettingsResult(t, updated)
	if !updateShape.RestartRequired {
		t.Fatal("update restartRequired = false, want true")
	}
	if !updateShape.Settings.Hostterm.Enabled ||
		!reflect.DeepEqual(updateShape.Settings.Hostterm.Sources, []string{"screen"}) ||
		updateShape.Settings.CodeServer.Workspace != f.rootA ||
		updateShape.Settings.CodeServer.ProfileSource != profile ||
		updateShape.Settings.CodeServer.ExtensionsSource != extensions {
		t.Fatalf("unexpected updated settings: %+v", updateShape.Settings)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("overlay not persisted: %v", err)
	}
	// The live config is only changed at restart.
	if f.cfg.HosttermEnabled || f.cfg.CodeServerWorkspace != "" {
		t.Fatalf("admin update mutated live cfg: %+v", f.cfg)
	}

	gotUpdated, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.get", adminParams(t, map[string]any{}))
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if gotShape := decodePluginSettingsResult(t, gotUpdated); !reflect.DeepEqual(gotShape, updateShape) {
		t.Fatalf("get after update = %+v, want %+v", gotShape, updateShape)
	}

	reset, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.reset", adminParams(t, map[string]any{}))
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	resetShape := decodePluginSettingsResult(t, reset)
	if !resetShape.RestartRequired || resetShape.Settings.Hostterm.Enabled ||
		!reflect.DeepEqual(resetShape.Settings.Hostterm.Sources, []string{"tmux", "screen"}) ||
		resetShape.Settings.CodeServer.Workspace != "" ||
		resetShape.Settings.CodeServer.SyncProfile ||
		resetShape.Settings.CodeServer.SyncExtensions {
		t.Fatalf("unexpected reset settings: %+v", resetShape)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reset did not remove overlay: %v", err)
	}
}

func TestAdminPluginSettingsStrictParams(t *testing.T) {
	f := newAdminTestFixture(t, false)
	_, path := attachPluginSettings(t, f)
	profile, extensions := pluginSettingsDirs(t)
	ctx := context.Background()

	validSettings := func() map[string]any {
		p := pluginSettingsPayload(f.rootA, profile, extensions, false, []string{"tmux"})
		return p["settings"].(map[string]any)
	}
	noField := func(section, field string) map[string]any {
		settings := validSettings()
		delete(settings[section].(map[string]any), field)
		return map[string]any{"settings": settings}
	}
	wrongType := func(section, field string, value any) map[string]any {
		settings := validSettings()
		settings[section].(map[string]any)[field] = value
		return map[string]any{"settings": settings}
	}
	cases := []struct {
		name   string
		params map[string]any
	}{
		{"missing settings", map[string]any{}},
		{"null settings", map[string]any{"settings": nil}},
		{"settings wrong type", map[string]any{"settings": "nope"}},
		{"missing hostterm", map[string]any{"settings": func() map[string]any {
			s := validSettings()
			delete(s, "hostterm")
			return s
		}()}},
		{"missing codeServer", map[string]any{"settings": func() map[string]any {
			s := validSettings()
			delete(s, "codeServer")
			return s
		}()}},
		{"missing hostterm.enabled", noField("hostterm", "enabled")},
		{"missing hostterm.sources", noField("hostterm", "sources")},
		{"missing codeServer.workspace", noField("codeServer", "workspace")},
		{"missing codeServer.syncProfile", noField("codeServer", "syncProfile")},
		{"missing codeServer.syncExtensions", noField("codeServer", "syncExtensions")},
		{"missing codeServer.profileSource", noField("codeServer", "profileSource")},
		{"missing codeServer.extensionsSource", noField("codeServer", "extensionsSource")},
		{"unknown top-level field", map[string]any{"settings": validSettings(), "extra": true}},
		{"unknown hostterm field", map[string]any{"settings": func() map[string]any {
			s := validSettings()
			s["hostterm"].(map[string]any)["extra"] = true
			return s
		}()}},
		{"unknown codeServer field", map[string]any{"settings": func() map[string]any {
			s := validSettings()
			s["codeServer"].(map[string]any)["command"] = "secret-command"
			return s
		}()}},
		{"hostterm.enabled wrong type", wrongType("hostterm", "enabled", "yes")},
		{"hostterm.sources wrong type", wrongType("hostterm", "sources", "tmux")},
		{"hostterm.sources wrong element", wrongType("hostterm", "sources", []any{"tmux", 7})},
		{"hostterm.sources null", wrongType("hostterm", "sources", nil)},
		{"codeServer.workspace wrong type", wrongType("codeServer", "workspace", false)},
		{"codeServer.syncProfile wrong type", wrongType("codeServer", "syncProfile", "yes")},
		{"codeServer.profileSource wrong type", wrongType("codeServer", "profileSource", []string{"x"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, tc.params))
			if code := adminCode(t, err); code != "admin.invalid_request" {
				t.Fatalf("update code = %q, want admin.invalid_request", code)
			}
		})
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid params wrote overlay: %v", err)
	}

	// get/reset accept only an empty object.
	for _, op := range []string{"pluginSettings.get", "pluginSettings.reset"} {
		if _, err := f.k.AdminCall(ctx, localAdminActor(), op, adminParams(t, map[string]any{"unexpected": true})); adminCode(t, err) != "admin.invalid_request" {
			t.Fatalf("%s with unknown param did not return admin.invalid_request", op)
		}
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.get", adminParams(t, []any{"not", "object"})); adminCode(t, err) != "admin.invalid_request" {
		t.Fatal("get with non-object params did not return admin.invalid_request")
	}

	// Validation failures use admin.invalid_request and leave no overlay.
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"unsupported source", func(s map[string]any) {
			s["hostterm"].(map[string]any)["sources"] = []string{"zellij"}
		}},
		{"empty sources", func(s map[string]any) {
			s["hostterm"].(map[string]any)["sources"] = []string{}
		}},
		{"missing workspace directory", func(s map[string]any) {
			s["codeServer"].(map[string]any)["workspace"] = filepath.Join(f.stateDir, "missing")
		}},
		{"syncProfile without source", func(s map[string]any) {
			c := s["codeServer"].(map[string]any)
			c["syncProfile"] = true
			c["profileSource"] = ""
		}},
		{"syncExtensions without source", func(s map[string]any) {
			c := s["codeServer"].(map[string]any)
			c["syncExtensions"] = true
			c["extensionsSource"] = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := validSettings()
			tc.edit(settings)
			_, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, map[string]any{"settings": settings}))
			if code := adminCode(t, err); code != "admin.invalid_request" {
				t.Fatalf("update code = %q, want admin.invalid_request", code)
			}
		})
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid settings wrote overlay: %v", err)
	}

	// Valid update, then a rejected reset must not remove the existing overlay.
	full := map[string]any{"settings": validSettings()}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, full)); err != nil {
		t.Fatalf("valid update: %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.reset", adminParams(t, map[string]any{"unexpected": true})); adminCode(t, err) != "admin.invalid_request" {
		t.Fatal("reset with unknown param did not return admin.invalid_request")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("rejected reset removed overlay: %v", err)
	}
}

func TestAdminPluginSettingsUnavailableWithoutStore(t *testing.T) {
	f := newAdminTestFixture(t, false)
	profile, extensions := pluginSettingsDirs(t)
	ctx := context.Background()
	calls := []struct {
		op     string
		params map[string]any
	}{
		{"pluginSettings.get", map[string]any{}},
		{"pluginSettings.update", pluginSettingsPayload(f.rootA, profile, extensions, true, []string{"tmux"})},
		{"pluginSettings.reset", map[string]any{}},
	}
	for _, tc := range calls {
		_, err := f.k.AdminCall(ctx, localAdminActor(), tc.op, adminParams(t, tc.params))
		if code := adminCode(t, err); code != "unavailable" {
			t.Fatalf("%s code = %q, want unavailable", tc.op, code)
		}
	}
}

func TestAdminPluginSettingsPolicy(t *testing.T) {
	ctx := context.Background()
	profile, extensions := pluginSettingsDirs(t)
	updateParams := pluginSettingsPayload("", profile, extensions, false, []string{"tmux"})
	// Use an empty workspace so the same payload is valid for fixtures whose
	// root differs; profile/extensions directories are shared read-only paths.
	ops := []struct {
		op     string
		params map[string]any
	}{
		{"pluginSettings.get", map[string]any{}},
		{"pluginSettings.update", updateParams},
		{"pluginSettings.reset", map[string]any{}},
	}

	t.Run("managed remote", func(t *testing.T) {
		f := newAdminTestFixture(t, true)
		attachPluginSettings(t, f)
		for _, tc := range ops {
			_, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), tc.op, adminParams(t, tc.params))
			if code := adminCode(t, err); code != "admin.local_only" {
				t.Fatalf("%s code = %q, want admin.local_only", tc.op, code)
			}
		}
		// Operator remote is denied before the local-only policy.
		if _, err := f.k.AdminCall(ctx, remoteAdminActor("operator"), "pluginSettings.get", nil); adminCode(t, err) != "permission.denied" {
			t.Fatal("managed remote operator was not denied permission")
		}
	})

	t.Run("owner remote", func(t *testing.T) {
		f := newAdminTestFixture(t, false) // owner mode ignores admin.remote
		f.cfg.AdminMode = "owner"
		attachPluginSettings(t, f)
		if _, err := f.k.AdminCall(ctx, remoteAdminActor("operator"), "pluginSettings.get", adminParams(t, map[string]any{})); err != nil {
			t.Fatalf("owner remote get: %v", err)
		}
		if _, err := f.k.AdminCall(ctx, remoteAdminActor("operator"), "pluginSettings.update", adminParams(t, updateParams)); err != nil {
			t.Fatalf("owner remote update: %v", err)
		}
		if _, err := f.k.AdminCall(ctx, remoteAdminActor("operator"), "pluginSettings.reset", adminParams(t, map[string]any{})); err != nil {
			t.Fatalf("owner remote reset: %v", err)
		}
	})

	t.Run("local allowed in managed and remote-disabled mode", func(t *testing.T) {
		f := newAdminTestFixture(t, false)
		attachPluginSettings(t, f)
		if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.get", nil); err != nil {
			t.Fatalf("local get: %v", err)
		}
		if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, updateParams)); err != nil {
			t.Fatalf("local update: %v", err)
		}
		if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.reset", nil); err != nil {
			t.Fatalf("local reset: %v", err)
		}
	})
}

func TestAdminPluginSettingsAuditAndLogsContainNoValues(t *testing.T) {
	f := newAdminTestFixture(t, true)
	f.cfg.CodeServerCommand = "secret-command-marker"
	f.cfg.CodeServerUserDataDir = filepath.Join(t.TempDir(), "secret-user-data")
	f.cfg.DSHSecretFile = filepath.Join(t.TempDir(), "secret-credentials.yaml")
	auditLog, err := auditlog.Open(filepath.Join(f.stateDir, "audit.jsonl"), auditlog.Options{Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })
	f.k.deps.Audit = auditLog
	_, overlayPath := attachPluginSettings(t, f)
	profile, extensions := pluginSettingsDirs(t)
	ctx := context.Background()

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// Read-only get creates no audit event.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.get", nil); err != nil {
		t.Fatalf("get: %v", err)
	}
	if ok, fail := pluginSettingsAuditCount(t, f.k, "pluginSettings.get"); ok+fail != 0 {
		t.Fatalf("get created audit events: ok=%d fail=%d", ok, fail)
	}

	// Local validation failure and success are both audited.
	invalid := pluginSettingsPayload(f.rootA, profile, extensions, true, []string{"bogus"})
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, invalid)); adminCode(t, err) != "admin.invalid_request" {
		t.Fatal("invalid update did not return admin.invalid_request")
	}
	if ok, fail := pluginSettingsAuditCount(t, f.k, "pluginSettings.update"); ok != 0 || fail != 1 {
		t.Fatalf("invalid update audit counts: ok=%d fail=%d", ok, fail)
	}
	valid := pluginSettingsPayload(f.rootA, profile, extensions, true, []string{"tmux"})
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, valid)); err != nil {
		t.Fatalf("valid update: %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.reset", adminParams(t, map[string]any{})); err != nil {
		t.Fatalf("reset: %v", err)
	}
	// Even an injected target-key-like field on a malformed request must not be
	// projected into audit/log fields for pluginSettings ops.
	injected := map[string]any{"settings": valid["settings"]}
	injected["workspaceId"] = "/secret/injected/path"
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "pluginSettings.update", adminParams(t, injected)); adminCode(t, err) != "admin.invalid_request" {
		t.Fatal("injected update did not return admin.invalid_request")
	}
	// Managed remote denial is a mutating attempt and is audited as local_only.
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "pluginSettings.update", adminParams(t, valid)); adminCode(t, err) != "admin.local_only" {
		t.Fatal("managed remote update did not return admin.local_only")
	}

	if ok, fail := pluginSettingsAuditCount(t, f.k, "pluginSettings.update"); ok != 1 || fail != 3 {
		t.Fatalf("update audit counts: ok=%d fail=%d, want 1/3", ok, fail)
	}
	if ok, fail := pluginSettingsAuditCount(t, f.k, "pluginSettings.reset"); ok != 1 || fail != 0 {
		t.Fatalf("reset audit counts: ok=%d fail=%d, want 1/0", ok, fail)
	}

	list, err := f.k.AdminCall(ctx, localAdminActor(), "audit.list", adminParams(t, map[string]any{"limit": 50}))
	if err != nil {
		t.Fatalf("audit.list: %v", err)
	}
	listRaw, _ := json.Marshal(list)
	fileRaw, err := os.ReadFile(filepath.Join(f.stateDir, "audit.jsonl"))
	if err != nil {
		t.Fatalf("read audit file: %v", err)
	}
	leaks := []string{
		f.rootA, profile, extensions, f.stateDir, overlayPath, "/secret/injected/path",
		"tmux", "screen", "secret-command-marker", "secret-user-data", "secret-credentials.yaml",
	}
	for _, haystack := range []string{string(listRaw), string(fileRaw), logBuf.String()} {
		for _, leaked := range leaks {
			if strings.Contains(haystack, leaked) {
				t.Fatalf("audit/log leaked %q:\n%s", leaked, haystack)
			}
		}
	}
	if !strings.Contains(logBuf.String(), "op=pluginSettings.update") ||
		!strings.Contains(logBuf.String(), "op=pluginSettings.reset") {
		t.Fatalf("expected pluginSettings audit log lines, got:\n%s", logBuf.String())
	}
}
