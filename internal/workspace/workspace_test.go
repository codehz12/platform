package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mustSeedRegistry(t *testing.T) *Registry {
	t.Helper()
	reg, err := NewLegacyRegistry("/home/u/workspace", "Workspace", []Seed{
		{ID: "ws-home", Label: "Home", Root: "/home/u"},
		{ID: "ws-readonly", Label: "Read only", Root: "/srv/readonly", Scopes: []string{ScopeFSRead, ScopeFSWrite}},
	}, 1766000000000)
	if err != nil {
		t.Fatalf("NewLegacyRegistry: %v", err)
	}
	return reg
}

func TestNewLegacyRegistryLegacyAndSeeds(t *testing.T) {
	reg := mustSeedRegistry(t)
	if reg.SchemaVersion != SchemaVersion || reg.Revision != 1 || reg.DefaultWorkspaceID != LegacyWorkspaceID {
		t.Fatalf("header = %+v", reg)
	}
	if len(reg.Workspaces) != 3 {
		t.Fatalf("workspaces = %d, want 3", len(reg.Workspaces))
	}
	if got := reg.Workspaces[0]; got.ID != LegacyWorkspaceID || got.Label != "Workspace" ||
		got.HostRoot != "/home/u/workspace" || got.Enabled != true || !got.Legacy ||
		!reflect.DeepEqual(got.Scopes, []string{ScopeFSRead, ScopeFSWrite, ScopeFSDelete, ScopePTYExec}) ||
		got.CreatedAtMs != 1766000000000 || got.UpdatedAtMs != 1766000000000 {
		t.Fatalf("legacy workspace = %+v", got)
	}
	if got := reg.Workspaces[1]; got.ID != "ws-home" || got.Label != "Home" ||
		got.HostRoot != "/home/u" || got.Legacy || !reflect.DeepEqual(got.Scopes, []string{ScopeFSRead}) {
		t.Fatalf("home workspace = %+v", got)
	}
	if got := reg.Workspaces[2]; got.ID != "ws-readonly" ||
		!reflect.DeepEqual(got.Scopes, []string{ScopeFSRead, ScopeFSWrite}) {
		t.Fatalf("readonly workspace = %+v", got)
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Builtin grants are initialized as workspace.scopes ∩ plugin scope sets.
	if got := reg.PluginGrants["fs"][LegacyWorkspaceID]; !reflect.DeepEqual(got, []string{ScopeFSRead, ScopeFSWrite, ScopeFSDelete}) {
		t.Fatalf("legacy fs grant = %v", got)
	}
	if got := reg.PluginGrants["pty"][LegacyWorkspaceID]; !reflect.DeepEqual(got, []string{ScopePTYExec}) {
		t.Fatalf("legacy pty grant = %v", got)
	}
	if got := reg.PluginGrants["fs"]["ws-home"]; !reflect.DeepEqual(got, []string{ScopeFSRead}) {
		t.Fatalf("home fs grant = %v", got)
	}
	if _, ok := reg.PluginGrants["pty"]["ws-home"]; ok {
		t.Fatalf("home pty grant unexpectedly present: %v", reg.PluginGrants["pty"])
	}
	if got := reg.PluginGrants["fs"]["ws-readonly"]; !reflect.DeepEqual(got, []string{ScopeFSRead, ScopeFSWrite}) {
		t.Fatalf("readonly fs grant = %v", got)
	}
}

func TestNewLegacyRegistryWithoutLegacyAndEmpty(t *testing.T) {
	t.Run("seeds_default_first", func(t *testing.T) {
		reg, err := NewLegacyRegistry("", "ignored", []Seed{
			{ID: "ws-b", Label: "B", Root: "/srv/b/", Scopes: []string{ScopePTYExec}},
			{ID: "ws-a", Label: "A", Root: "/srv/a"},
		}, 10)
		if err != nil {
			t.Fatal(err)
		}
		if reg.DefaultWorkspaceID != "ws-b" || len(reg.Workspaces) != 2 {
			t.Fatalf("registry = %+v", reg)
		}
		if reg.Workspaces[0].HostRoot != "/srv/b" || reg.Workspaces[0].Legacy {
			t.Fatalf("seed = %+v", reg.Workspaces[0])
		}
		if got := reg.PluginGrants["pty"]["ws-b"]; !reflect.DeepEqual(got, []string{ScopePTYExec}) {
			t.Fatalf("phase pty grant = %v", got)
		}
		if _, ok := reg.PluginGrants["fs"]["ws-b"]; ok {
			t.Fatalf("pty-only seed got fs grant: %v", reg.PluginGrants["fs"])
		}
	})
	t.Run("empty", func(t *testing.T) {
		reg, err := NewLegacyRegistry("", "", nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(reg.Workspaces) != 0 || reg.DefaultWorkspaceID != "" || reg.Revision != 1 {
			t.Fatalf("empty registry = %+v", reg)
		}
		if err := reg.Validate(); err != nil {
			t.Fatalf("empty Validate: %v", err)
		}
	})
	t.Run("legacy_label_default_trimmed", func(t *testing.T) {
		reg, err := NewLegacyRegistry("/srv/w", "   ", nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if reg.Workspaces[0].Label != "Workspace" {
			t.Fatalf("label = %q", reg.Workspaces[0].Label)
		}
	})
}

func TestNewLegacyRegistryRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name string
		seed []Seed
		root string
		now  int64
	}{
		{"bad time", nil, "/srv/w", 0},
		{"relative legacy", nil, "relative", 1},
		{"duplicate id", []Seed{{ID: "ws-x", Label: "X", Root: "/x"}, {ID: "ws-x", Label: "Y", Root: "/y"}}, "", 1},
		{"duplicate root", []Seed{{ID: "ws-x", Label: "X", Root: "/x"}, {ID: "ws-y", Label: "Y", Root: "/x/"}}, "", 1},
		{"legacy id collision", []Seed{{ID: LegacyWorkspaceID, Label: "X", Root: "/x"}}, "/w", 1},
		{"empty label", []Seed{{ID: "ws-x", Label: " ", Root: "/x"}}, "", 1},
		{"bad id", []Seed{{ID: "x", Label: "X", Root: "/x"}}, "", 1},
		{"bad scope", []Seed{{ID: "ws-x", Label: "X", Root: "/x", Scopes: []string{"fs.exec"}}}, "", 1},
		{"duplicate scope", []Seed{{ID: "ws-x", Label: "X", Root: "/x", Scopes: []string{ScopeFSRead, ScopeFSRead}}}, "", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewLegacyRegistry(tc.root, "", tc.seed, tc.now); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestValidateStructuralFailures(t *testing.T) {
	base := func(t *testing.T) *Registry { return mustSeedRegistry(t) }
	type mutate func(*Registry)
	cases := []struct {
		name string
		mut  mutate
		want string
	}{
		{"nil registry", nil, "nil registry"},
		{"schema", func(r *Registry) { r.SchemaVersion = 2 }, "schemaVersion"},
		{"bad id", func(r *Registry) { r.Workspaces[0].ID = "bad" }, "workspaceId"},
		{"duplicate id", func(r *Registry) { r.Workspaces[1].ID = LegacyWorkspaceID }, "duplicates"},
		{"empty label", func(r *Registry) { r.Workspaces[0].Label = " " }, "label"},
		{"long label", func(r *Registry) { r.Workspaces[0].Label = strings.Repeat("a", maxLabelRunes+1) }, "too long"},
		{"relative root", func(r *Registry) { r.Workspaces[0].HostRoot = "relative" }, "absolute"},
		{"unclean root", func(r *Registry) { r.Workspaces[0].HostRoot = "/home/u/../u/w" }, "clean"},
		{"nul root", func(r *Registry) { r.Workspaces[0].HostRoot = "/home/\x00w" }, "NUL"},
		{"empty root", func(r *Registry) { r.Workspaces[0].HostRoot = "" }, "empty"},
		{"duplicate root", func(r *Registry) { r.Workspaces[1].HostRoot = r.Workspaces[0].HostRoot }, "duplicates"},
		{"unknown scope", func(r *Registry) { r.Workspaces[0].Scopes = []string{"root"} }, "unknown scope"},
		{"duplicate scope", func(r *Registry) { r.Workspaces[0].Scopes = []string{ScopeFSRead, ScopeFSRead} }, "duplicate scope"},
		{"zero created", func(r *Registry) { r.Workspaces[0].CreatedAtMs = 0 }, "createdAtMs"},
		{"zero updated", func(r *Registry) { r.Workspaces[0].UpdatedAtMs = -1 }, "updatedAtMs"},
		{"default empty", func(r *Registry) { r.DefaultWorkspaceID = "" }, "defaultWorkspaceId"},
		{"default missing", func(r *Registry) { r.DefaultWorkspaceID = "ws-unknown" }, "defaultWorkspaceId"},
		{"default disabled", func(r *Registry) {
			for i := range r.Workspaces {
				if r.Workspaces[i].ID == LegacyWorkspaceID {
					r.Workspaces[i].Enabled = false
				}
			}
		}, "defaultWorkspaceId"},
		{"no enabled nonempty default", func(r *Registry) {
			for i := range r.Workspaces {
				r.Workspaces[i].Enabled = false
			}
		}, "defaultWorkspaceId"},
		{"grants empty plugin", func(r *Registry) { r.PluginGrants[""] = map[string][]string{"ws-home": {ScopeFSRead}} }, "pluginId"},
		{"grants empty workspace", func(r *Registry) { r.PluginGrants["fs"][""] = []string{ScopeFSRead} }, "workspaceId"},
		{"grants unknown scope", func(r *Registry) { r.PluginGrants["fs"]["ws-home"] = []string{"nope"} }, "unknown scope"},
		{"grants duplicate scope", func(r *Registry) { r.PluginGrants["fs"]["ws-home"] = []string{ScopeFSRead, ScopeFSRead} }, "duplicate scope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mut == nil {
				if err := Validate(nil); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Validate(nil) = %v, want %q", err, tc.want)
				}
				return
			}
			reg := base(t)
			tc.mut(reg)
			err := reg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidateAcceptsDisabledAndEmptyGrantEdgeCases(t *testing.T) {
	reg := mustSeedRegistry(t)
	// All disabled with an empty default is valid.
	for i := range reg.Workspaces {
		reg.Workspaces[i].Enabled = false
	}
	reg.DefaultWorkspaceID = ""
	if err := reg.Validate(); err != nil {
		t.Fatalf("all-disabled Validate: %v", err)
	}
	// Grant entries for a removed workspace/scope and unknown plugins remain
	// structurally valid; intersection is evaluated at runtime.
	reg.PluginGrants["removed.plugin"] = map[string][]string{"ws-gone": {ScopeFSRead, ScopePTYExec}}
	reg.PluginGrants["fs"]["ws-gone"] = []string{ScopeFSWrite}
	reg.Workspaces[0].Scopes = []string{}
	if err := reg.Validate(); err != nil {
		t.Fatalf("removed grant/empty scopes Validate: %v", err)
	}
}

func TestEffectiveScopesWorkspaceByIDAndClone(t *testing.T) {
	reg := mustSeedRegistry(t)
	reg.PluginGrants["custom"] = map[string][]string{
		"ws-home": {ScopeFSWrite, ScopePTYExec, ScopeFSRead},
	}
	if got := reg.EffectiveScopes("fs", LegacyWorkspaceID); !reflect.DeepEqual(got, []string{ScopeFSRead, ScopeFSWrite, ScopeFSDelete}) {
		t.Fatalf("fs legacy effective = %v", got)
	}
	if got := reg.EffectiveScopes("custom", "ws-home"); !reflect.DeepEqual(got, []string{ScopeFSRead}) {
		t.Fatalf("custom home effective = %v (intersection with workspace read-only)", got)
	}
	if got := reg.EffectiveScopes("fs", "ws-home"); !reflect.DeepEqual(got, []string{ScopeFSRead}) {
		t.Fatalf("fs home effective = %v", got)
	}
	for _, tc := range []struct{ plugin, workspace string }{
		{"missing", "ws-home"}, {"fs", "ws-missing"}, {"pty", "ws-home"},
	} {
		got := reg.EffectiveScopes(tc.plugin, tc.workspace)
		if got == nil || len(got) != 0 {
			t.Fatalf("EffectiveScopes(%s,%s) = %#v, want non-nil empty", tc.plugin, tc.workspace, got)
		}
	}
	ws, ok := reg.WorkspaceByID("ws-home")
	if !ok || ws.ID != "ws-home" {
		t.Fatalf("WorkspaceByID = %+v, %v", ws, ok)
	}
	ws.Scopes[0] = "mutated"
	again, _ := reg.WorkspaceByID("ws-home")
	if again.Scopes[0] != ScopeFSRead {
		t.Fatalf("WorkspaceByID returned shared scope slice: %v", again.Scopes)
	}
	if _, ok := reg.WorkspaceByID("missing"); ok {
		t.Fatal("missing workspace reported present")
	}

	clone := reg.Clone()
	clone.Workspaces[0].Scopes[0] = "x"
	clone.PluginGrants["fs"]["ws-home"][0] = "x"
	if reg.Workspaces[0].Scopes[0] != ScopeFSRead || reg.PluginGrants["fs"]["ws-home"][0] != ScopeFSRead {
		t.Fatal("Clone shares mutable backing storage")
	}
	if (*Registry)(nil).Clone() != nil {
		t.Fatal("nil Clone should be nil")
	}
}

func TestProbeState(t *testing.T) {
	root := t.TempDir()
	if got := ProbeState(root); got != StateAvailable {
		t.Fatalf("existing directory state = %q", got)
	}
	if got := ProbeState(filepath.Join(root, "missing")); got != StateMissing {
		t.Fatalf("missing state = %q", got)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ProbeState(file); got != StateInaccessible {
		t.Fatalf("file state = %q", got)
	}
	if got := ProbeState(""); got != StateInaccessible {
		t.Fatalf("empty state = %q", got)
	}
	if got := ProbeState("relative"); got != StateInaccessible {
		t.Fatalf("relative state = %q", got)
	}
	if os.Geteuid() != 0 {
		locked := filepath.Join(root, "locked")
		if err := os.Mkdir(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		if got := ProbeState(locked); got != StateInaccessible {
			t.Fatalf("unreadable directory state = %q", got)
		}
	}
}

func TestErrNotFoundIsSentinel(t *testing.T) {
	if !errors.Is(ErrNotFound, ErrNotFound) {
		t.Fatal("sentinel broken")
	}
}
