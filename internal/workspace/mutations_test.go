package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type mutationFixture struct {
	reg        *Registry
	legacyRoot string
	rootA      string
	rootB      string
}

func newMutationFixture(t *testing.T) *mutationFixture {
	t.Helper()
	f := &mutationFixture{
		legacyRoot: t.TempDir(),
		rootA:      t.TempDir(),
		rootB:      t.TempDir(),
	}
	reg, err := NewLegacyRegistry(f.legacyRoot, "", []Seed{
		{ID: "ws-a", Label: "Alpha", Root: f.rootA, Scopes: []string{ScopeFSRead, ScopeFSWrite, ScopePTYExec}},
		{ID: "ws-b", Label: "Beta", Root: f.rootB, Scopes: []string{ScopeFSRead, ScopeFSWrite, ScopeFSDelete, ScopePTYExec}},
	}, 1000)
	if err != nil {
		t.Fatalf("NewLegacyRegistry: %v", err)
	}
	f.reg = reg
	return f
}

func (f *mutationFixture) workspace(t *testing.T, reg *Registry, id string) Workspace {
	t.Helper()
	ws, ok := reg.WorkspaceByID(id)
	if !ok {
		t.Fatalf("workspace %q not found in %+v", id, reg.Workspaces)
	}
	return ws
}

func assertUnchanged(t *testing.T, reg, before *Registry) {
	t.Helper()
	if !reflect.DeepEqual(reg, before) {
		t.Fatalf("input registry was mutated:\n got %+v\nwant %+v", reg, before)
	}
}

func requireMutationError(t *testing.T, err error, target error) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %v", target)
	}
	if !errors.Is(err, target) {
		t.Fatalf("error = %v, want errors.Is %v", err, target)
	}
}

func TestCreateWorkspace(t *testing.T) {
	t.Run("defaults_grants_default_and_cleans", func(t *testing.T) {
		f := newMutationFixture(t)
		before := f.reg.Clone()
		newRoot := t.TempDir()
		out, err := CreateWorkspace(f.reg, Seed{ID: "ws-new", Label: "  New workspace  ", Root: newRoot + string(os.PathSeparator)}, 2000)
		if err != nil {
			t.Fatalf("CreateWorkspace: %v", err)
		}
		if out.Revision != f.reg.Revision+1 {
			t.Fatalf("revision = %d, want %d", out.Revision, f.reg.Revision+1)
		}
		if out.DefaultWorkspaceID != LegacyWorkspaceID {
			t.Fatalf("default = %q, want existing default %q", out.DefaultWorkspaceID, LegacyWorkspaceID)
		}
		ws := f.workspace(t, out, "ws-new")
		if ws.Label != "New workspace" || ws.HostRoot != filepath.Clean(newRoot) ||
			!reflect.DeepEqual(ws.Scopes, []string{ScopeFSRead}) || !ws.Enabled || ws.Legacy ||
			ws.CreatedAtMs != 2000 || ws.UpdatedAtMs != 2000 {
			t.Fatalf("created workspace = %+v", ws)
		}
		if got := out.PluginGrants["fs"]["ws-new"]; !reflect.DeepEqual(got, []string{ScopeFSRead}) {
			t.Fatalf("new fs grant = %v", got)
		}
		if _, ok := out.PluginGrants["pty"]["ws-new"]; ok {
			t.Fatalf("default fs.read seed unexpectedly got pty grant: %v", out.PluginGrants["pty"])
		}
		assertUnchanged(t, f.reg, before)
	})

	t.Run("canonical_scopes_and_grants", func(t *testing.T) {
		f := newMutationFixture(t)
		root := t.TempDir()
		out, err := CreateWorkspace(f.reg, Seed{
			ID: "ws-mixed", Label: "Mixed", Root: root, Scopes: []string{ScopePTYExec, ScopeFSWrite, ScopeFSRead},
		}, 2000)
		if err != nil {
			t.Fatalf("CreateWorkspace: %v", err)
		}
		ws := f.workspace(t, out, "ws-mixed")
		if !reflect.DeepEqual(ws.Scopes, []string{ScopeFSRead, ScopeFSWrite, ScopePTYExec}) {
			t.Fatalf("scopes = %v", ws.Scopes)
		}
		if got := out.PluginGrants["fs"]["ws-mixed"]; !reflect.DeepEqual(got, []string{ScopeFSRead, ScopeFSWrite}) {
			t.Fatalf("fs grant = %v", got)
		}
		if got := out.PluginGrants["pty"]["ws-mixed"]; !reflect.DeepEqual(got, []string{ScopePTYExec}) {
			t.Fatalf("pty grant = %v", got)
		}
	})

	t.Run("empty_registry_becomes_default_and_initializes_maps", func(t *testing.T) {
		root := t.TempDir()
		empty := &Registry{SchemaVersion: SchemaVersion, Revision: 7}
		if err := empty.Validate(); err != nil {
			t.Fatalf("empty registry invalid: %v", err)
		}
		out, err := CreateWorkspace(empty, Seed{ID: "ws-first", Label: "First", Root: root}, 2000)
		if err != nil {
			t.Fatalf("CreateWorkspace: %v", err)
		}
		if out.DefaultWorkspaceID != "ws-first" {
			t.Fatalf("default = %q, want ws-first", out.DefaultWorkspaceID)
		}
		if out.Revision != 8 {
			t.Fatalf("revision = %d, want 8", out.Revision)
		}
		if out.PluginGrants == nil || out.PluginGrants["fs"] == nil || out.PluginGrants["pty"] == nil {
			t.Fatalf("plugin grants maps not initialized: %+v", out.PluginGrants)
		}
		if got := out.PluginGrants["fs"]["ws-first"]; !reflect.DeepEqual(got, []string{ScopeFSRead}) {
			t.Fatalf("fs grant = %v", got)
		}
		if empty.PluginGrants != nil || len(empty.Workspaces) != 0 || empty.DefaultWorkspaceID != "" || empty.Revision != 7 {
			t.Fatalf("empty input mutated: %+v", empty)
		}
	})

	t.Run("errors", func(t *testing.T) {
		f := newMutationFixture(t)
		fileRoot := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(fileRoot, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(t.TempDir(), "missing")
		cases := []struct {
			name string
			now  int64
			seed Seed
			want error
		}{
			{"bad time", 0, Seed{ID: "ws-ok", Label: "OK", Root: t.TempDir()}, ErrInvalid},
			{"bad id", 10, Seed{ID: "ws-Bad", Label: "OK", Root: t.TempDir()}, ErrInvalid},
			{"duplicate id", 10, Seed{ID: "ws-a", Label: "OK", Root: t.TempDir()}, ErrConflict},
			{"empty label", 10, Seed{ID: "ws-ok", Label: "   ", Root: t.TempDir()}, ErrInvalid},
			{"long label", 10, Seed{ID: "ws-ok", Label: strings.Repeat("a", maxLabelRunes+1), Root: t.TempDir()}, ErrInvalid},
			{"invalid utf8 label", 10, Seed{ID: "ws-ok", Label: string([]byte{0xff}), Root: t.TempDir()}, ErrInvalid},
			{"relative root", 10, Seed{ID: "ws-ok", Label: "OK", Root: "relative/path"}, ErrInvalid},
			{"nul root", 10, Seed{ID: "ws-ok", Label: "OK", Root: t.TempDir() + "\x00"}, ErrInvalid},
			{"missing root", 10, Seed{ID: "ws-ok", Label: "OK", Root: missing}, ErrInvalid},
			{"file root", 10, Seed{ID: "ws-ok", Label: "OK", Root: fileRoot}, ErrInvalid},
			{"duplicate root", 10, Seed{ID: "ws-ok", Label: "OK", Root: t.TempDir()}, ErrConflict},
			{"unknown scope", 10, Seed{ID: "ws-ok", Label: "OK", Root: t.TempDir(), Scopes: []string{"fs.exec"}}, ErrInvalid},
			{"duplicate scope", 10, Seed{ID: "ws-ok", Label: "OK", Root: t.TempDir(), Scopes: []string{ScopeFSRead, ScopeFSRead}}, ErrInvalid},
		}
		// Make the duplicate-root case use an existing workspace root.
		for i := range cases {
			if cases[i].name == "duplicate root" {
				cases[i].seed.Root = f.reg.Workspaces[0].HostRoot
			}
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := f.reg.Clone()
				out, err := CreateWorkspace(f.reg, tc.seed, tc.now)
				if out != nil {
					t.Fatalf("CreateWorkspace returned non-nil on error: %+v", out)
				}
				requireMutationError(t, err, tc.want)
				assertUnchanged(t, f.reg, before)
			})
		}
	})
}

func TestUpdateWorkspace(t *testing.T) {
	t.Run("label_scopes_root_and_timestamp", func(t *testing.T) {
		f := newMutationFixture(t)
		before := f.reg.Clone()
		newRoot := t.TempDir()
		label := "  Alpha 2  "
		scopes := []string{ScopePTYExec, ScopeFSDelete, ScopeFSWrite}
		out, err := UpdateWorkspace(f.reg, "ws-a", WorkspaceUpdate{
			Label: &label, Scopes: &scopes, HostRoot: &newRoot,
		}, 3000)
		if err != nil {
			t.Fatalf("UpdateWorkspace: %v", err)
		}
		ws := f.workspace(t, out, "ws-a")
		if ws.Label != "Alpha 2" || ws.HostRoot != filepath.Clean(newRoot) ||
			!reflect.DeepEqual(ws.Scopes, []string{ScopeFSWrite, ScopeFSDelete, ScopePTYExec}) ||
			ws.CreatedAtMs != 1000 || ws.UpdatedAtMs != 3000 {
			t.Fatalf("updated workspace = %+v", ws)
		}
		if out.Revision != f.reg.Revision+1 || out.DefaultWorkspaceID != LegacyWorkspaceID {
			t.Fatalf("header = rev %d default %q", out.Revision, out.DefaultWorkspaceID)
		}
		// Grants stay unchanged; removed workspace scopes only shrink the
		// effective intersection at runtime.
		if got := out.PluginGrants["fs"]["ws-a"]; !reflect.DeepEqual(got, []string{ScopeFSRead, ScopeFSWrite}) {
			t.Fatalf("fs grant changed: %v", got)
		}
		if got := out.PluginGrants["pty"]["ws-a"]; !reflect.DeepEqual(got, []string{ScopePTYExec}) {
			t.Fatalf("pty grant changed: %v", got)
		}
		if got := out.EffectiveScopes("fs", "ws-a"); !reflect.DeepEqual(got, []string{ScopeFSWrite}) {
			t.Fatalf("effective fs scopes = %v", got)
		}
		assertUnchanged(t, f.reg, before)
	})

	t.Run("enabled_toggle_and_default_conflict", func(t *testing.T) {
		f := newMutationFixture(t)
		off := false
		on := true
		out, err := UpdateWorkspace(f.reg, "ws-b", WorkspaceUpdate{Enabled: &off}, 3000)
		if err != nil {
			t.Fatalf("disable non-default: %v", err)
		}
		if f.workspace(t, out, "ws-b").Enabled || out.DefaultWorkspaceID != LegacyWorkspaceID {
			t.Fatalf("disable non-default result: enabled=%v default=%q", f.workspace(t, out, "ws-b").Enabled, out.DefaultWorkspaceID)
		}
		out, err = UpdateWorkspace(out, "ws-b", WorkspaceUpdate{Enabled: &on}, 4000)
		if err != nil {
			t.Fatalf("re-enable non-default: %v", err)
		}
		if !f.workspace(t, out, "ws-b").Enabled || f.workspace(t, out, "ws-b").UpdatedAtMs != 4000 {
			t.Fatalf("re-enabled workspace = %+v", f.workspace(t, out, "ws-b"))
		}

		before := f.reg.Clone()
		if got, err := UpdateWorkspace(f.reg, LegacyWorkspaceID, WorkspaceUpdate{Enabled: &off}, 3000); got != nil {
			t.Fatalf("conflicting update returned registry: %+v", got)
		} else {
			requireMutationError(t, err, ErrConflict)
		}
		assertUnchanged(t, f.reg, before)

		// Disable every non-default workspace, then the only enabled default.
		out, err = UpdateWorkspace(f.reg, "ws-a", WorkspaceUpdate{Enabled: &off}, 3000)
		if err != nil {
			t.Fatal(err)
		}
		out, err = UpdateWorkspace(out, "ws-b", WorkspaceUpdate{Enabled: &off}, 4000)
		if err != nil {
			t.Fatal(err)
		}
		out, err = UpdateWorkspace(out, LegacyWorkspaceID, WorkspaceUpdate{Enabled: &off}, 5000)
		if err != nil {
			t.Fatalf("disable only enabled default: %v", err)
		}
		if out.DefaultWorkspaceID != "" || f.workspace(t, out, LegacyWorkspaceID).Enabled {
			t.Fatalf("all-disabled result query = default %q legacy enabled %v", out.DefaultWorkspaceID, f.workspace(t, out, LegacyWorkspaceID).Enabled)
		}
		if f.workspace(t, out, LegacyWorkspaceID).UpdatedAtMs != 5000 {
			t.Fatalf("legacy updatedAt = %d", f.workspace(t, out, LegacyWorkspaceID).UpdatedAtMs)
		}
		// Enabling when no enabled workspace exists must establish a default.
		out, err = UpdateWorkspace(out, "ws-a", WorkspaceUpdate{Enabled: &on}, 6000)
		if err != nil {
			t.Fatalf("enable after all-disabled: %v", err)
		}
		if out.DefaultWorkspaceID != "ws-a" || !f.workspace(t, out, "ws-a").Enabled ||
			f.workspace(t, out, "ws-a").UpdatedAtMs != 6000 {
			t.Fatalf("enable from empty = default %q ws %+v", out.DefaultWorkspaceID, f.workspace(t, out, "ws-a"))
		}
	})

	t.Run("noop_and_same_normalized_values", func(t *testing.T) {
		f := newMutationFixture(t)
		before := f.reg.Clone()
		label := "Alpha"
		out, err := UpdateWorkspace(f.reg, "ws-a", WorkspaceUpdate{Label: &label}, 9000)
		if err != nil {
			t.Fatalf("same-label update: %v", err)
		}
		if out.Revision != f.reg.Revision+1 {
			t.Fatalf("revision = %d, want %d", out.Revision, f.reg.Revision+1)
		}
		if got := f.workspace(t, out, "ws-a"); got.UpdatedAtMs != 1000 || got.Label != "Alpha" {
			t.Fatalf("same-value update changed content/timestamp: %+v", got)
		}
		assertUnchanged(t, f.reg, before)

		// Reordering scopes to their canonical order is not a content change.
		scopes := []string{ScopeFSRead, ScopeFSWrite, ScopePTYExec}
		out, err = UpdateWorkspace(f.reg, "ws-a", WorkspaceUpdate{Scopes: &scopes}, 9100)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.workspace(t, out, "ws-a"); got.UpdatedAtMs != 1000 {
			t.Fatalf("canonical-order same scopes changed updatedAt: %+v", got)
		}
	})

	t.Run("errors", func(t *testing.T) {
		f := newMutationFixture(t)
		fileRoot := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(fileRoot, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		missingRoot := filepath.Join(t.TempDir(), "missing")
		label := "Valid"
		badLabel := "   "
		badScopes := []string{"fs.exec"}
		dupScopes := []string{ScopeFSRead, ScopeFSRead}
		sameRootAsB := f.reg.Workspaces[2].HostRoot
		cases := []struct {
			name   string
			id     string
			now    int64
			update WorkspaceUpdate
			want   error
		}{
			{"unknown workspace", "ws-nope", 10, WorkspaceUpdate{Label: &label}, ErrWorkspaceNotFound},
			{"no fields", "ws-a", 10, WorkspaceUpdate{}, ErrInvalid},
			{"bad time", "ws-a", 0, WorkspaceUpdate{Label: &label}, ErrInvalid},
			{"bad label", "ws-a", 10, WorkspaceUpdate{Label: &badLabel}, ErrInvalid},
			{"bad scopes", "ws-a", 10, WorkspaceUpdate{Scopes: &badScopes}, ErrInvalid},
			{"duplicate scopes", "ws-a", 10, WorkspaceUpdate{Scopes: &dupScopes}, ErrInvalid},
			{"duplicate root", "ws-a", 10, WorkspaceUpdate{HostRoot: &sameRootAsB}, ErrConflict},
			{"missing root", "ws-a", 10, WorkspaceUpdate{HostRoot: &missingRoot}, ErrInvalid},
			{"file root", "ws-a", 10, WorkspaceUpdate{HostRoot: &fileRoot}, ErrInvalid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := f.reg.Clone()
				out, err := UpdateWorkspace(f.reg, tc.id, tc.update, tc.now)
				if out != nil {
					t.Fatalf("UpdateWorkspace returned non-nil on error: %+v", out)
				}
				requireMutationError(t, err, tc.want)
				assertUnchanged(t, f.reg, before)
			})
		}
		// Disabled workspace cannot be set as default.
		off := false
		disabled, err := UpdateWorkspace(f.reg, "ws-b", WorkspaceUpdate{Enabled: &off}, 10)
		if err != nil {
			t.Fatal(err)
		}
		before := disabled.Clone()
		if out, err := SetDefaultWorkspace(disabled, "ws-b", 20); out != nil {
			t.Fatalf("SetDefault disabled returned registry: %+v", out)
		} else {
			requireMutationError(t, err, ErrInvalid)
		}
		assertUnchanged(t, disabled, before)
	})
}

func TestRemoveWorkspace(t *testing.T) {
	f := newMutationFixture(t)
	before := f.reg.Clone()
	out, err := RemoveWorkspace(f.reg, "ws-a", 2000)
	if err != nil {
		t.Fatalf("RemoveWorkspace: %v", err)
	}
	if out.Revision != f.reg.Revision+1 || len(out.Workspaces) != 2 || out.DefaultWorkspaceID != LegacyWorkspaceID {
		t.Fatalf("remove header = rev %d workspaces %d default %q", out.Revision, len(out.Workspaces), out.DefaultWorkspaceID)
	}
	if _, ok := out.WorkspaceByID("ws-a"); ok {
		t.Fatal("ws-a still present")
	}
	for _, pluginID := range []string{"fs", "pty"} {
		if _, ok := out.PluginGrants[pluginID]["ws-a"]; ok {
			t.Fatalf("pluginGrants[%s][ws-a] not cleaned: %v", pluginID, out.PluginGrants[pluginID])
		}
		if _, ok := out.PluginGrants[pluginID]["ws-b"]; !ok {
			t.Fatalf("pluginGrants[%s][ws-b] lost: %v", pluginID, out.PluginGrants[pluginID])
		}
		if _, ok := out.PluginGrants[pluginID][LegacyWorkspaceID]; !ok {
			t.Fatalf("pluginGrants[%s][legacy] lost: %v", pluginID, out.PluginGrants[pluginID])
		}
	}
	assertUnchanged(t, f.reg, before)

	// Removing the default while another enabled workspace exists is a conflict.
	before = f.reg.Clone()
	if got, err := RemoveWorkspace(f.reg, LegacyWorkspaceID, 3000); got != nil {
		t.Fatalf("conflicting remove returned registry: %+v", got)
	} else {
		requireMutationError(t, err, ErrConflict)
	}
	assertUnchanged(t, f.reg, before)

	// Unknown id and bad timestamp.
	if got, err := RemoveWorkspace(f.reg, "ws-nope", 10); got != nil {
		t.Fatalf("unknown remove returned registry: %+v", got)
	} else {
		requireMutationError(t, err, ErrWorkspaceNotFound)
	}
	if got, err := RemoveWorkspace(f.reg, "ws-a", 0); got != nil {
		t.Fatalf("bad-time remove returned registry: %+v", got)
	} else {
		requireMutationError(t, err, ErrInvalid)
	}

	// Last enabled default may be removed; default clears and other workspaces stay.
	off := false
	disabled, err := UpdateWorkspace(f.reg, "ws-a", WorkspaceUpdate{Enabled: &off}, 3000)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err = UpdateWorkspace(disabled, "ws-b", WorkspaceUpdate{Enabled: &off}, 4000)
	if err != nil {
		t.Fatal(err)
	}
	before = disabled.Clone()
	out, err = RemoveWorkspace(disabled, LegacyWorkspaceID, 5000)
	if err != nil {
		t.Fatalf("remove last enabled default: %v", err)
	}
	if out.DefaultWorkspaceID != "" || len(out.Workspaces) != 2 {
		t.Fatalf("remove last default result = default %q workspaces %+v", out.DefaultWorkspaceID, out.Workspaces)
	}
	if _, ok := out.WorkspaceByID(LegacyWorkspaceID); ok {
		t.Fatal("legacy still present")
	}
	assertUnchanged(t, disabled, before)

	// A disabled non-default workspace can be removed without touching default.
	before = out.Clone()
	removed, err := RemoveWorkspace(out, "ws-a", 6000)
	if err != nil {
		t.Fatalf("remove disabled non-default: %v", err)
	}
	if removed.DefaultWorkspaceID != "" || len(removed.Workspaces) != 1 || removed.Workspaces[0].ID != "ws-b" {
		t.Fatalf("remove disabled non-default result = %+v", removed)
	}
	assertUnchanged(t, out, before)
}

func TestSetDefaultWorkspace(t *testing.T) {
	f := newMutationFixture(t)
	before := f.reg.Clone()
	out, err := SetDefaultWorkspace(f.reg, "ws-a", 2000)
	if err != nil {
		t.Fatalf("SetDefaultWorkspace: %v", err)
	}
	if out.DefaultWorkspaceID != "ws-a" || out.Revision != f.reg.Revision+1 {
		t.Fatalf("default set result = default %q rev %d", out.DefaultWorkspaceID, out.Revision)
	}
	for i := range out.Workspaces {
		if !reflect.DeepEqual(out.Workspaces[i], f.reg.Workspaces[i]) {
			t.Fatalf("workspace timestamps changed: got %+v want %+v", out.Workspaces[i], f.reg.Workspaces[i])
		}
	}
	assertUnchanged(t, f.reg, before)

	// Setting the already-current default is a successful call and commits a
	// new revision, without changing timestamps.
	before = out.Clone()
	same, err := SetDefaultWorkspace(out, "ws-a", 3000)
	if err != nil {
		t.Fatalf("SetDefaultWorkspace same: %v", err)
	}
	if same.DefaultWorkspaceID != "ws-a" || same.Revision != out.Revision+1 {
		t.Fatalf("same-default result = default %q rev %d", same.DefaultWorkspaceID, same.Revision)
	}
	assertUnchanged(t, out, before)

	if got, err := SetDefaultWorkspace(f.reg, "ws-nope", 10); got != nil {
		t.Fatalf("unknown SetDefault returned registry: %+v", got)
	} else {
		requireMutationError(t, err, ErrWorkspaceNotFound)
	}
	if got, err := SetDefaultWorkspace(f.reg, "ws-a", 0); got != nil {
		t.Fatalf("bad-time SetDefault returned registry: %+v", got)
	} else {
		requireMutationError(t, err, ErrInvalid)
	}
}

func TestSetPluginGrants(t *testing.T) {
	f := newMutationFixture(t)
	before := f.reg.Clone()
	out, err := SetPluginGrants(f.reg, "fs", "ws-a", []string{ScopeFSWrite}, 2000)
	if err != nil {
		t.Fatalf("SetPluginGrants: %v", err)
	}
	if got := out.PluginGrants["fs"]["ws-a"]; !reflect.DeepEqual(got, []string{ScopeFSWrite}) {
		t.Fatalf("fs grant = %v", got)
	}
	if got := out.EffectiveScopes("fs", "ws-a"); !reflect.DeepEqual(got, []string{ScopeFSWrite}) {
		t.Fatalf("effective fs scopes = %v", got)
	}
	if got := out.PluginGrants["pty"]["ws-a"]; !reflect.DeepEqual(got, []string{ScopePTYExec}) {
		t.Fatalf("other plugin grant changed: %v", got)
	}
	if out.Revision != f.reg.Revision+1 {
		t.Fatalf("revision = %d, want %d", out.Revision, f.reg.Revision+1)
	}
	assertUnchanged(t, f.reg, before)

	// New plugin map and canonical order.
	before = out.Clone()
	out2, err := SetPluginGrants(out, "ext", "ws-a", []string{ScopePTYExec, ScopeFSRead, ScopeFSWrite}, 3000)
	if err != nil {
		t.Fatalf("SetPluginGrants ext: %v", err)
	}
	if got := out2.PluginGrants["ext"]["ws-a"]; !reflect.DeepEqual(got, []string{ScopeFSRead, ScopeFSWrite, ScopePTYExec}) {
		t.Fatalf("ext grant = %v", got)
	}
	if out2.Revision != out.Revision+1 {
		t.Fatalf("ext revision = %d", out2.Revision)
	}
	assertUnchanged(t, out, before)

	// Empty grant is allowed and stored as a non-nil empty slice.
	empty, err := SetPluginGrants(out, "fs", "ws-b", []string{}, 3000)
	if err != nil {
		t.Fatalf("SetPluginGrants empty: %v", err)
	}
	grant := empty.PluginGrants["fs"]["ws-b"]
	if grant == nil || len(grant) != 0 {
		t.Fatalf("empty grant = %#v, want non-nil empty slice", grant)
	}
	if got := empty.EffectiveScopes("fs", "ws-b"); len(got) != 0 {
		t.Fatalf("effective after empty grant = %v", got)
	}

	// Nil PluginGrants map gets initialized without mutating the input.
	root := t.TempDir()
	noGrants := &Registry{
		SchemaVersion: SchemaVersion, Revision: 5, DefaultWorkspaceID: "ws-a",
		Workspaces: []Workspace{{
			ID: "ws-a", Label: "A", HostRoot: root, Scopes: []string{ScopeFSRead},
			Enabled: true, CreatedAtMs: 1, UpdatedAtMs: 1,
		}},
	}
	if err := noGrants.Validate(); err != nil {
		t.Fatalf("noGrants invalid: %v", err)
	}
	initialized, err := SetPluginGrants(noGrants, "fs", "ws-a", nil, 10)
	if err != nil {
		t.Fatalf("SetPluginGrants nil map: %v", err)
	}
	if noGrants.PluginGrants != nil {
		t.Fatalf("input PluginGrants mutated: %+v", noGrants.PluginGrants)
	}
	if got := initialized.PluginGrants["fs"]["ws-a"]; got == nil || len(got) != 0 {
		t.Fatalf("initialized grant = %#v", got)
	}

	cases := []struct {
		name      string
		pluginID  string
		workspace string
		scopes    []string
		now       int64
		want      error
	}{
		{"empty plugin", "  ", "ws-a", []string{ScopeFSRead}, 10, ErrInvalid},
		{"unknown workspace", "fs", "ws-nope", []string{ScopeFSRead}, 10, ErrWorkspaceNotFound},
		{"unknown scope", "fs", "ws-a", []string{"fs.exec"}, 10, ErrInvalid},
		{"duplicate scope", "fs", "ws-a", []string{ScopeFSRead, ScopeFSRead}, 10, ErrInvalid},
		{"not workspace subset", "fs", "ws-a", []string{ScopeFSDelete}, 10, ErrInvalid},
		{"bad time", "fs", "ws-a", []string{ScopeFSRead}, 0, ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := f.reg.Clone()
			out, err := SetPluginGrants(f.reg, tc.pluginID, tc.workspace, tc.scopes, tc.now)
			if out != nil {
				t.Fatalf("SetPluginGrants returned non-nil on error: %+v", out)
			}
			requireMutationError(t, err, tc.want)
			assertUnchanged(t, f.reg, before)
		})
	}
}

func TestMutationSaveLoadRoundTrip(t *testing.T) {
	f := newMutationFixture(t)
	reg := f.reg
	newRoot := t.TempDir()
	out, err := CreateWorkspace(reg, Seed{ID: "ws-new", Label: "New", Root: newRoot, Scopes: []string{ScopeFSRead, ScopeFSWrite, ScopePTYExec}}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	label := "Beta renamed"
	out, err = UpdateWorkspace(out, "ws-b", WorkspaceUpdate{Label: &label}, 3000)
	if err != nil {
		t.Fatal(err)
	}
	out, err = RemoveWorkspace(out, "ws-a", 4000)
	if err != nil {
		t.Fatal(err)
	}
	out, err = SetDefaultWorkspace(out, "ws-b", 5000)
	if err != nil {
		t.Fatal(err)
	}
	out, err = SetPluginGrants(out, "ext", "ws-b", []string{ScopeFSRead, ScopeFSWrite}, 6000)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "workspaces.json")
	if err := Save(path, out); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(loaded, out) {
		t.Fatalf("round-trip mismatch:\n got %+v\nwant %+v", loaded, out)
	}
	if loaded.Revision != reg.Revision+5 || loaded.DefaultWorkspaceID != "ws-b" {
		t.Fatalf("round-trip header = revision %d default %q", loaded.Revision, loaded.DefaultWorkspaceID)
	}
	if _, ok := loaded.PluginGrants["ext"]["ws-b"]; !ok {
		t.Fatalf("ext grant missing after round-trip: %+v", loaded.PluginGrants["ext"])
	}
}
