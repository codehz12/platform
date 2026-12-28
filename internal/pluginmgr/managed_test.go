package pluginmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type managedRuntime struct {
	enabled map[string]bool
	calls   []string
	fail    bool
}

func (r *managedRuntime) Reconcile(context.Context, []RuntimeSpec) error { return nil }
func (r *managedRuntime) SetBuiltinEnabled(_ context.Context, id string, enabled bool) error {
	r.calls = append(r.calls, id+":"+map[bool]string{true: "enable", false: "disable"}[enabled])
	if r.fail {
		return errors.New("runtime failure")
	}
	if r.enabled == nil {
		r.enabled = make(map[string]bool)
	}
	r.enabled[id] = enabled
	return nil
}

func TestManagedBuiltinStateEnableDisableAndPersistence(t *testing.T) {
	rt := &managedRuntime{}
	builtins := []BuiltinInfo{{
		ID: "dsh", Version: "0.2.0", Capabilities: []string{"webapp.runtime.v1"},
		HostAPI: []string{"host.webapp.register", "host.webapp.unregister"}, Managed: true,
	}}
	m, stateDir := newTestManager(t, newMemFetcher(), nil, builtins, rt, nil)
	list := m.List()
	if len(list) != 1 || !list[0].Builtin || !list[0].Managed || !list[0].Enabled || list[0].ActiveVersion != "0.2.0" {
		t.Fatalf("initial managed List = %+v", list)
	}
	if states := m.ManagedBuiltinStates(); states["dsh"] != true {
		t.Fatalf("initial ManagedBuiltinStates = %+v", states)
	}

	op, err := m.Disable(context.Background(), DisableRequest{PluginID: "dsh"})
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if final, err := m.WaitOperation(context.Background(), op.ID); err != nil || final.State != StateSucceeded || final.Op != "disable" {
		t.Fatalf("disable operation = %+v, %v", final, err)
	}
	if len(rt.calls) != 1 || rt.calls[0] != "dsh:disable" {
		t.Fatalf("runtime calls = %+v", rt.calls)
	}
	if list = m.List(); len(list) != 1 || list[0].Enabled {
		t.Fatalf("List after disable = %+v", list)
	}
	statePath := filepath.Join(stateDir, "plugin-store", "builtin-state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil || !containsString(string(raw), `"dsh"`) || !containsString(string(raw), `"enabled": false`) {
		t.Fatalf("builtin-state.json = %q, %v", raw, err)
	}

	op, err = m.Enable(context.Background(), EnableRequest{PluginID: "dsh"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if final, err := m.WaitOperation(context.Background(), op.ID); err != nil || final.State != StateSucceeded {
		t.Fatalf("enable operation = %+v, %v", final, err)
	}
	if list = m.List(); len(list) != 1 || !list[0].Enabled {
		t.Fatalf("List after enable = %+v", list)
	}
	if len(rt.calls) != 2 || rt.calls[1] != "dsh:enable" {
		t.Fatalf("runtime calls = %+v", rt.calls)
	}

	// A failed runtime transition keeps the persisted state unchanged.
	rt.fail = true
	op, err = m.Disable(context.Background(), DisableRequest{PluginID: "dsh"})
	if err != nil {
		t.Fatalf("Disable setup: %v", err)
	}
	if final, err := m.WaitOperation(context.Background(), op.ID); err == nil || final.State != StateFailed {
		t.Fatalf("failed disable = %+v, %v", final, err)
	}
	if list = m.List(); len(list) != 1 || !list[0].Enabled {
		t.Fatalf("failed disable changed List = %+v", list)
	}

	// Non-managed builtins remain read-only.
	plain := []BuiltinInfo{{ID: "pty", Version: "1.1.0", Capabilities: []string{"pty.v1"}}}
	pm, _ := newTestManager(t, newMemFetcher(), nil, plain, rt, nil)
	if _, err := pm.Disable(context.Background(), DisableRequest{PluginID: "pty"}); err == nil {
		t.Fatal("non-managed builtin disable accepted")
	}
}

func TestManagedBuiltinMultipleWebappProviders(t *testing.T) {
	rt := &managedRuntime{}
	builtins := []BuiltinInfo{
		{ID: "dsh", Version: "0.2.0", Capabilities: []string{"webapp.runtime.v1"}, Managed: true},
		{ID: "code-server", Version: "0.1.0", Capabilities: []string{"webapp.runtime.v1"}, Managed: true},
	}
	m, _ := newTestManager(t, newMemFetcher(), nil, builtins, rt, nil)
	list := m.List()
	if len(list) != 2 {
		t.Fatalf("List = %+v", list)
	}
	ids := map[string]bool{}
	for _, p := range list {
		ids[p.PluginID] = true
		if !p.Managed || !p.Enabled || !p.Builtin {
			t.Fatalf("managed builtin = %+v", p)
		}
	}
	if !ids["dsh"] || !ids["code-server"] {
		t.Fatalf("List ids = %v", ids)
	}
	if states := m.ManagedBuiltinStates(); !states["dsh"] || !states["code-server"] {
		t.Fatalf("ManagedBuiltinStates = %+v", states)
	}
}

func TestManagedBuiltinCorruptStateFailsClosed(t *testing.T) {
	stateDir := t.TempDir()
	store := filepath.Join(stateDir, "plugin-store")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "builtin-state.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := New(Options{
		StateDir: stateDir,
		Builtins: []BuiltinInfo{{ID: "dsh", Version: "0.2.0", Capabilities: []string{"webapp.runtime.v1"}, Managed: true}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := m.Init(context.Background()); err == nil {
		t.Fatal("Init accepted corrupt builtin-state.json")
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
