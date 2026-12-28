package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/session"
	"platform/internal/store"
	"platform/internal/workspace"
)

type bootstrapFixture struct {
	stateDir string
	runtime  string
	root     string
	cfg      *config.Config
	st       *store.Store
	log      *slog.Logger
}

func newBootstrapFixture(t *testing.T) *bootstrapFixture {
	t.Helper()
	base := t.TempDir()
	f := &bootstrapFixture{
		stateDir: filepath.Join(base, "state"),
		runtime:  filepath.Join(base, "runtime"),
		root:     filepath.Join(base, "workspace"),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := os.MkdirAll(f.root, 0o700); err != nil {
		t.Fatal(err)
	}
	f.cfg = config.Default()
	f.cfg.StateDir = f.stateDir
	f.cfg.RuntimeDir = f.runtime
	f.cfg.WorkspaceRoot = f.root
	f.st = store.New(f.stateDir, f.runtime)
	if err := f.st.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.st.Unlock()
		_ = f.st.Close()
	})
	return f
}

func writeP0State(t *testing.T, stateDir, id, root string, created int64) []byte {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(map[string]any{
		"schemaVersion": 1,
		"session": map[string]any{
			"sessionId":     id,
			"workspaceRoot": root,
			"createdAtMs":   created,
			"schemaVersion": 1,
		},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBootstrapFreshLegacyAndSeeds(t *testing.T) {
	t.Run("legacy_workspace_root", func(t *testing.T) {
		f := newBootstrapFixture(t)
		res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
		if err != nil {
			t.Fatalf("bootstrapState: %v", err)
		}
		if len(res.workspaces.Workspaces) != 1 {
			t.Fatalf("workspaces = %+v", res.workspaces.Workspaces)
		}
		ws := res.workspaces.Workspaces[0]
		if ws.ID != workspace.LegacyWorkspaceID || ws.HostRoot != filepath.Clean(f.root) || !ws.Legacy {
			t.Fatalf("legacy workspace = %+v", ws)
		}
		if res.workspaces.DefaultWorkspaceID != workspace.LegacyWorkspaceID {
			t.Fatalf("default = %q", res.workspaces.DefaultWorkspaceID)
		}
		// Registry, devices and v2 state exist; state has no workspaceRoot.
		if _, err := workspace.Load(filepath.Join(f.stateDir, "workspaces.json")); err != nil {
			t.Fatalf("workspaces.json: %v", err)
		}
		if _, err := f.st.LoadDevices(); err != nil {
			t.Fatalf("devices: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		sess, _ := doc["session"].(map[string]any)
		if doc["schemaVersion"] != float64(2) || sess["schemaVersion"] != float64(2) || sess["sessionId"] != res.sess.ID {
			t.Fatalf("state v2 = %s", raw)
		}
		if _, ok := sess["workspaceRoot"]; ok {
			t.Fatalf("v2 state must not contain workspaceRoot: %s", raw)
		}
	})

	t.Run("seeds_ignore_legacy_root", func(t *testing.T) {
		f := newBootstrapFixture(t)
		missingLegacy := filepath.Join(t.TempDir(), "stale-legacy")
		f.cfg.WorkspaceRoot = missingLegacy
		rootB := filepath.Join(t.TempDir(), "b")
		if err := os.MkdirAll(rootB, 0o700); err != nil {
			t.Fatal(err)
		}
		f.cfg.Workspaces = []config.WorkspaceSeed{
			{WorkspaceID: "ws-a", Label: "A", Root: f.root, Scopes: []string{"fs.read", "fs.write"}},
			{WorkspaceID: "ws-b", Label: "B", Root: rootB},
		}
		res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
		if err != nil {
			t.Fatalf("bootstrapState: %v", err)
		}
		if len(res.workspaces.Workspaces) != 2 || res.workspaces.Workspaces[0].ID != "ws-a" || res.workspaces.Workspaces[1].ID != "ws-b" {
			t.Fatalf("seed workspaces = %+v", res.workspaces.Workspaces)
		}
		if _, ok := res.workspaces.WorkspaceByID(workspace.LegacyWorkspaceID); ok {
			t.Fatal("seeds present: workspaceRoot must be ignored and no ws-legacy created")
		}
		if res.workspaces.DefaultWorkspaceID != "ws-a" {
			t.Fatalf("default = %q", res.workspaces.DefaultWorkspaceID)
		}
		if got := res.workspaces.EffectiveScopes("fs", "ws-b"); len(got) != 1 || got[0] != workspace.ScopeFSRead {
			t.Fatalf("ws-b fs scopes = %v", got)
		}
	})

	t.Run("empty_registry_when_no_seeds", func(t *testing.T) {
		f := newBootstrapFixture(t)
		f.cfg.WorkspaceRoot = ""
		res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
		if err != nil {
			t.Fatalf("bootstrapState: %v", err)
		}
		if len(res.workspaces.Workspaces) != 0 || res.workspaces.DefaultWorkspaceID != "" {
			t.Fatalf("empty registry = %+v", res.workspaces)
		}
	})

	t.Run("missing_seed_root_rejected_before_writes", func(t *testing.T) {
		f := newBootstrapFixture(t)
		f.cfg.Workspaces = []config.WorkspaceSeed{
			{WorkspaceID: "ws-missing", Label: "Missing", Root: filepath.Join(t.TempDir(), "absent")},
		}
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("bootstrapState succeeded with missing seed root")
		}
		if _, err := os.Stat(filepath.Join(f.stateDir, "workspaces.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("registry should not be written on validation failure: %v", err)
		}
	})
}

func TestBootstrapMigratesStateV1(t *testing.T) {
	f := newBootstrapFixture(t)
	raw := writeP0State(t, f.stateDir, "s-p0", f.root, 1766000000123)
	if err := f.st.SaveDevices([]auth.Device{}); err != nil {
		t.Fatal(err)
	}
	res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
	if err != nil {
		t.Fatalf("bootstrapState: %v", err)
	}
	if res.sess.ID != "s-p0" || res.sess.CreatedAtMs != 1766000000123 || res.sess.SchemaVersion != 2 {
		t.Fatalf("migrated session = %+v", res.sess)
	}
	state, err := f.st.LoadState()
	if err != nil || state.SchemaVersion != 2 || state.Session.ID != "s-p0" {
		t.Fatalf("LoadState after migration = %+v, %v", state, err)
	}
	matches, err := filepath.Glob(filepath.Join(f.stateDir, "state.json.v1.bak.*"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("backup files = %v, %v", matches, err)
	}
	bak, err := os.ReadFile(matches[0])
	if err != nil || string(bak) != string(raw) {
		t.Fatalf("backup differs from byte-exact v1 state: %v", err)
	}
	info, err := os.Stat(matches[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %v, %v", info, err)
	}
	ws, ok := res.workspaces.WorkspaceByID(workspace.LegacyWorkspaceID)
	if !ok || ws.HostRoot != filepath.Clean(f.root) {
		t.Fatalf("migrated registry = %+v", res.workspaces.Workspaces)
	}
}

func TestBootstrapV1ResumeAndRejections(t *testing.T) {
	t.Run("registry_already_written_resume", func(t *testing.T) {
		f := newBootstrapFixture(t)
		writeP0State(t, f.stateDir, "s-resume", f.root, 100)
		if err := f.st.SaveDevices([]auth.Device{}); err != nil {
			t.Fatal(err)
		}
		reg, err := workspace.NewLegacyRegistry(f.root, "Workspace", nil, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		// Register a second workspace to prove resume does not rebuild the registry.
		other := filepath.Join(t.TempDir(), "other")
		if err := os.MkdirAll(other, 0o700); err != nil {
			t.Fatal(err)
		}
		reg.Workspaces = append(reg.Workspaces, workspace.Workspace{
			ID: "ws-other", Label: "Other", HostRoot: other,
			Scopes: []string{workspace.ScopeFSRead}, Enabled: true,
			CreatedAtMs: 2, UpdatedAtMs: 2,
		})
		if err := reg.Validate(); err != nil {
			t.Fatal(err)
		}
		regPath := filepath.Join(f.stateDir, "workspaces.json")
		if err := workspace.Save(regPath, reg); err != nil {
			t.Fatal(err)
		}
		f.cfg.Workspaces = []config.WorkspaceSeed{{WorkspaceID: "ws-config-ignored", Label: "Ignored", Root: other}}
		res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
		if err != nil {
			t.Fatalf("resume migration: %v", err)
		}
		if len(res.workspaces.Workspaces) != 2 {
			t.Fatalf("resume rebuilt registry: %+v", res.workspaces.Workspaces)
		}
		if _, ok := res.workspaces.WorkspaceByID("ws-other"); !ok {
			t.Fatalf("resume lost ws-other: %+v", res.workspaces.Workspaces)
		}
	})

	t.Run("registry_root_mismatch_rejected_preserves_state", func(t *testing.T) {
		f := newBootstrapFixture(t)
		raw := writeP0State(t, f.stateDir, "s-p0", f.root, 100)
		if err := f.st.SaveDevices([]auth.Device{}); err != nil {
			t.Fatal(err)
		}
		reg, err := workspace.NewLegacyRegistry(filepath.Join(t.TempDir(), "other"), "Workspace", nil, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := workspace.Save(filepath.Join(f.stateDir, "workspaces.json"), reg); err != nil {
			t.Fatal(err)
		}
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("mismatched registry root accepted")
		}
		got, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
		if err != nil || string(got) != string(raw) {
			t.Fatalf("state.json v1 modified on rejected migration: %v", err)
		}
		if matches, _ := filepath.Glob(filepath.Join(f.stateDir, "state.json.v1.bak.*")); len(matches) != 0 {
			t.Fatalf("backup created on rejected migration: %v", matches)
		}
	})

	t.Run("v1_missing_devices_rejected", func(t *testing.T) {
		f := newBootstrapFixture(t)
		raw := writeP0State(t, f.stateDir, "s-p0", f.root, 100)
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("v1 without devices accepted")
		}
		got, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
		if err != nil || string(got) != string(raw) {
			t.Fatalf("state.json modified: %v", err)
		}
	})

	t.Run("v1_missing_root_rejected", func(t *testing.T) {
		f := newBootstrapFixture(t)
		missing := filepath.Join(t.TempDir(), "gone")
		raw := writeP0State(t, f.stateDir, "s-p0", missing, 100)
		if err := f.st.SaveDevices([]auth.Device{}); err != nil {
			t.Fatal(err)
		}
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("v1 with missing root accepted")
		}
		got, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
		if err != nil || string(got) != string(raw) {
			t.Fatalf("state.json modified: %v", err)
		}
	})
}

func TestBootstrapV2RejectionsAndResume(t *testing.T) {
	seedV2 := func(t *testing.T, root string) (*bootstrapFixture, *workspace.Registry) {
		t.Helper()
		f := newBootstrapFixture(t)
		reg, err := workspace.NewLegacyRegistry(root, "Workspace", nil, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := workspace.Save(filepath.Join(f.stateDir, "workspaces.json"), reg); err != nil {
			t.Fatal(err)
		}
		if err := f.st.SaveDevices([]auth.Device{}); err != nil {
			t.Fatal(err)
		}
		sessions := session.NewManager(f.st)
		if _, err := sessions.LoadOrCreate(context.Background()); err != nil {
			t.Fatal(err)
		}
		return f, reg
	}

	t.Run("v2_missing_registry_rejected", func(t *testing.T) {
		f := newBootstrapFixture(t)
		if err := f.st.SaveDevices([]auth.Device{}); err != nil {
			t.Fatal(err)
		}
		if _, err := session.NewManager(f.st).LoadOrCreate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("v2 without workspaces.json accepted")
		}
	})

	t.Run("corrupt_registry_rejected_preserves_file", func(t *testing.T) {
		f, _ := seedV2(t, t.TempDir())
		regPath := filepath.Join(f.stateDir, "workspaces.json")
		bad := []byte("{not json")
		if err := os.WriteFile(regPath, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("corrupt registry accepted")
		}
		got, err := os.ReadFile(regPath)
		if err != nil || string(got) != string(bad) {
			t.Fatalf("corrupt registry modified: %v", err)
		}
	})

	t.Run("v2_existing_loads", func(t *testing.T) {
		root := t.TempDir()
		f, reg := seedV2(t, root)
		f.cfg.WorkspaceRoot = filepath.Join(t.TempDir(), "stale-config-root")
		res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
		if err != nil {
			t.Fatalf("v2 load: %v", err)
		}
		if res.sess.SchemaVersion != 2 || res.workspaces.Revision != reg.Revision {
			t.Fatalf("v2 result = %+v", res)
		}
	})

	t.Run("state_missing_registry_prefix_resumes", func(t *testing.T) {
		f := newBootstrapFixture(t)
		reg, err := workspace.NewLegacyRegistry(f.root, "Workspace", nil, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := workspace.Save(filepath.Join(f.stateDir, "workspaces.json"), reg); err != nil {
			t.Fatal(err)
		}
		res, err := bootstrapState(context.Background(), f.cfg, f.st, f.log)
		if err != nil {
			t.Fatalf("resume prefix: %v", err)
		}
		if res.sess.ID == "" {
			t.Fatal("resumed session has no id")
		}
		if _, err := f.st.LoadDevices(); err != nil {
			t.Fatalf("devices not initialized on resume: %v", err)
		}
		if _, err := f.st.LoadState(); err != nil {
			t.Fatalf("state not initialized on resume: %v", err)
		}
	})

	t.Run("state_missing_with_nonempty_devices_rejected", func(t *testing.T) {
		f := newBootstrapFixture(t)
		reg, err := workspace.NewLegacyRegistry(f.root, "Workspace", nil, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := workspace.Save(filepath.Join(f.stateDir, "workspaces.json"), reg); err != nil {
			t.Fatal(err)
		}
		// A real-looking device without state is an inconsistent P0 directory.
		device := auth.Device{DeviceID: "d-1", Name: "n", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 1}
		if err := f.st.SaveDevices([]auth.Device{device}); err != nil {
			t.Fatal(err)
		}
		if _, err := bootstrapState(context.Background(), f.cfg, f.st, f.log); err == nil {
			t.Fatal("state missing with non-empty devices accepted")
		}
	})
}
