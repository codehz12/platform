package pluginmgr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInstallEnableDisableListAndSpecs(t *testing.T) {
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	spec := newPackageSpec("dev.example.foo", "1.0.0", "foo.v1")
	ip := indexPluginForSpecs(t, fetcher, repo, "dev.example.foo", "Foo", spec)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	rt := &fakeRuntime{}
	builtins := []BuiltinInfo{{ID: "pty", Version: "1.1.0", Capabilities: []string{"pty.v1"}}}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, builtins, rt, nil)

	// Builtins are always listed read-only.
	initial := m.List()
	if len(initial) != 1 || !initial[0].Builtin || initial[0].PluginID != "pty" || !initial[0].Enabled || initial[0].ActiveVersion != "1.1.0" {
		t.Fatalf("initial List = %+v", initial)
	}
	if specs := m.SpecsForEnabled(); len(specs) != 0 {
		t.Fatalf("builtins must not produce external runtime specs: %+v", specs)
	}

	op, err := m.Install(context.Background(), installRequest("curated", "dev.example.foo", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if op.ID == "" || !strings.HasPrefix(op.ID, "op-") || op.State != StateQueued || op.Op != "install" {
		t.Fatalf("initial operation = %+v", op)
	}
	installOpID := op.ID
	final, err := m.WaitOperation(context.Background(), op.ID)
	if err != nil {
		t.Fatalf("WaitOperation: %v", err)
	}
	if final.State != StateSucceeded || final.ErrorCode != "" || final.FinishedAtMs == 0 || final.CreatedAtMs == 0 {
		t.Fatalf("final operation = %+v", final)
	}
	if got, ok := m.Operation(context.Background(), op.ID); !ok || got.State != StateSucceeded {
		t.Fatalf("Operation lookup = %+v, %v", got, ok)
	}

	specs := rt.lastSpecs()
	if len(specs) != 1 {
		t.Fatalf("runtime specs = %+v", specs)
	}
	s := specs[0]
	wantDir := filepath.Join(stateDir, "plugin-store", "packages", "dev.example.foo", "1.0.0")
	if s.ID != "dev.example.foo" || s.Version != "1.0.0" || s.Command != filepath.Join(wantDir, "bin", "plugin") ||
		len(s.Args) != 1 || s.Args[0] != "--selftest" || s.Env["PLUGIN_TEST"] != "1" ||
		len(s.Capabilities) != 1 || s.Capabilities[0] != "foo.v1" || len(s.HostAPI) != 1 || s.HostAPI[0] != "session.get" || s.WorkDir != "" {
		t.Fatalf("runtime spec = %+v", s)
	}
	if got := m.SpecsForEnabled(); len(got) != 1 || got[0].ID != s.ID || got[0].Command != s.Command {
		t.Fatalf("SpecsForEnabled = %+v", got)
	}
	list := m.List()
	if len(list) != 2 || list[0].PluginID != "dev.example.foo" || list[1].PluginID != "pty" {
		t.Fatalf("List = %+v", list)
	}
	ext := list[0]
	if ext.Builtin || !ext.Enabled || ext.ActiveVersion != "1.0.0" || ext.PreviousVersion != "" || len(ext.Versions) != 1 {
		t.Fatalf("external List entry = %+v", ext)
	}
	if ext.Versions[0].SourceRepoID != "curated" || ext.Versions[0].SHA256 == "" || ext.Versions[0].Size == 0 || ext.Versions[0].InstalledAtMs == 0 || ext.Versions[0].ServerAPI != ">=1 <2" || len(ext.Versions[0].Capabilities) != 1 {
		t.Fatalf("installed version = %+v", ext.Versions[0])
	}
	// Store permissions: catalog 0600; command 0755; non-executable 0644; dirs private.
	storeRoot := filepath.Join(stateDir, "plugin-store")
	for _, tc := range []struct {
		path string
		mode os.FileMode
		dir  bool
	}{
		{filepath.Join(storeRoot, "catalog.json"), 0o600, false},
		{filepath.Join(storeRoot, "packages"), 0o700, true},
		{filepath.Join(storeRoot, "packages", "dev.example.foo"), 0o700, true},
		{filepath.Join(storeRoot, "packages", "dev.example.foo", "1.0.0"), 0o700, true},
		{filepath.Join(wantDir, "bin", "plugin"), 0o755, false},
		{filepath.Join(wantDir, "manifest.json"), 0o644, false},
	} {
		info, err := os.Lstat(tc.path)
		if err != nil {
			t.Fatalf("lstat %s: %v", tc.path, err)
		}
		if info.IsDir() != tc.dir || info.Mode().Perm() != tc.mode {
			t.Errorf("%s: dir=%v mode=%04o, want dir=%v mode=%04o", tc.path, info.IsDir(), info.Mode().Perm(), tc.dir, tc.mode)
		}
	}
	rawCatalog, err := os.ReadFile(filepath.Join(storeRoot, "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catDoc map[string]any
	if err := json.Unmarshal(rawCatalog, &catDoc); err != nil || catDoc["schemaVersion"] != float64(1) {
		t.Fatalf("catalog document = %s, err=%v", rawCatalog, err)
	}

	// Disable removes the runtime spec but keeps versions/package.
	callsBefore := rt.callCount()
	op, err = m.Disable(context.Background(), DisableRequest{PluginID: "dev.example.foo"})
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, err := m.WaitOperation(context.Background(), op.ID); err != nil {
		t.Fatalf("Disable wait: %v", err)
	}
	if rt.callCount() != callsBefore+1 || len(rt.lastSpecs()) != 0 {
		t.Fatalf("disable runtime calls=%d last=%+v", rt.callCount(), rt.lastSpecs())
	}
	list = m.List()
	if list[0].Enabled || list[0].ActiveVersion != "1.0.0" || len(list[0].Versions) != 1 {
		t.Fatalf("list after disable = %+v", list[0])
	}
	if _, err := os.Stat(filepath.Join(wantDir, "bin", "plugin")); err != nil {
		t.Fatalf("disable removed package files: %v", err)
	}
	// Disabling again is a no-op success (no runtime reconcile).
	callsBefore = rt.callCount()
	op, err = m.Disable(context.Background(), DisableRequest{PluginID: "dev.example.foo"})
	if err != nil {
		t.Fatalf("Disable again: %v", err)
	}
	if _, err := m.WaitOperation(context.Background(), op.ID); err != nil {
		t.Fatalf("Disable again wait: %v", err)
	}
	if rt.callCount() != callsBefore {
		t.Fatalf("no-op disable reconciled runtime")
	}

	// Enable without version resumes active version.
	op, err = m.Enable(context.Background(), EnableRequest{PluginID: "dev.example.foo"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	final, err = m.WaitOperation(context.Background(), op.ID)
	if err != nil {
		t.Fatalf("Enable wait: %v", err)
	}
	if final.Version != "1.0.0" {
		t.Fatalf("enable operation version = %q", final.Version)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].ID != "dev.example.foo" {
		t.Fatalf("enable specs = %+v", specs)
	}
	// Enabling same active version is a no-op.
	callsBefore = rt.callCount()
	op, err = m.Enable(context.Background(), EnableRequest{PluginID: "dev.example.foo", Version: "1.0.0"})
	if err != nil {
		t.Fatalf("Enable again: %v", err)
	}
	if _, err := m.WaitOperation(context.Background(), op.ID); err != nil {
		t.Fatalf("Enable again wait: %v", err)
	}
	if rt.callCount() != callsBefore {
		t.Fatalf("no-op enable reconciled runtime")
	}

	// Rollback with no previous version fails as a failed operation.
	op, err = m.Rollback(context.Background(), RollbackRequest{PluginID: "dev.example.foo"})
	if err != nil {
		t.Fatalf("Rollback accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeVersionNotFound)

	// Unknown operation IDs.
	if _, ok := m.Operation(context.Background(), "op-missing"); ok {
		t.Fatal("unknown operation found")
	}
	if _, err := m.WaitOperation(context.Background(), "op-missing"); ErrorCode(err) != CodeOperationNotFound {
		t.Fatalf("WaitOperation unknown = %v", err)
	}
	jobs := m.Jobs()
	if len(jobs) < 5 || jobs[0].ID != installOpID || jobs[len(jobs)-1].ID == "" {
		t.Fatalf("Jobs = %+v", jobs)
	}
}

func TestInstallDisabledIncompatibleAndZeroCapabilities(t *testing.T) {
	ctx := context.Background()
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	incompat := newPackageSpec("dev.example.incompat", "1.0.0", "incompat.v1")
	incompat.manifest["serverApi"] = ">=2 <3"
	zero := newPackageSpec("dev.example.zero", "1.0.0")
	ip1 := indexPluginForSpecs(t, fetcher, repo, "dev.example.incompat", "Incompat", incompat)
	ip2 := indexPluginForSpecs(t, fetcher, repo, "dev.example.zero", "Zero", zero)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip1, ip2}})
	rt := &fakeRuntime{}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)

	// Default enable=true rejects incompatible packages clearly, without storing.
	op, err := m.Install(ctx, installRequest("curated", "dev.example.incompat", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install incompat accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeIncompatible)
	if len(m.List()) != 0 || rt.callCount() != 0 {
		t.Fatalf("incompatible package stored or reconciled: list=%+v calls=%d", m.List(), rt.callCount())
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.incompat")); !os.IsNotExist(err) {
		t.Fatalf("incompatible package directory exists: %v", err)
	}
	// Explicit enable=false stores it disabled, no runtime spec.
	disabled := false
	op, err = m.Install(ctx, installRequest("curated", "dev.example.incompat", "1.0.0", &disabled))
	if err != nil {
		t.Fatalf("Install incompat disabled: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Install incompat disabled wait: %v", err)
	}
	if len(rt.lastSpecs()) != 0 {
		t.Fatalf("disabled incompatible install produced runtime specs: %+v", rt.lastSpecs())
	}
	list := m.List()
	if len(list) != 1 || list[0].Enabled || list[0].PluginID != "dev.example.incompat" {
		t.Fatalf("list = %+v", list)
	}
	// Enable of incompatible installed version fails and leaves it disabled.
	op, err = m.Enable(ctx, EnableRequest{PluginID: "dev.example.incompat"})
	if err != nil {
		t.Fatalf("Enable incompat accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeIncompatible)
	if list := m.List(); len(list) != 1 || list[0].Enabled {
		t.Fatalf("incompatible enable changed catalog: %+v", list)
	}

	// Zero-capability manifest is valid but cannot be enabled; enable=false install succeeds.
	op, err = m.Install(ctx, installRequest("curated", "dev.example.zero", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install zero accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeInvalidManifest)
	op, err = m.Install(ctx, installRequest("curated", "dev.example.zero", "1.0.0", &disabled))
	if err != nil {
		t.Fatalf("Install zero disabled: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Install zero disabled wait: %v", err)
	}
	op, err = m.Enable(ctx, EnableRequest{PluginID: "dev.example.zero"})
	if err != nil {
		t.Fatalf("Enable zero accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeInvalidManifest)
}

func TestUpdateRollbackAndReconcileFailures(t *testing.T) {
	ctx := context.Background()
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	s100 := newPackageSpec("dev.example.upd", "1.0.0", "upd.v1")
	s110 := newPackageSpec("dev.example.upd", "1.1.0", "upd.v1")
	s200 := newPackageSpec("dev.example.upd", "2.0.0", "upd.v1")
	s200.manifest["serverApi"] = ">=2 <3"
	ip := indexPluginForSpecs(t, fetcher, repo, "dev.example.upd", "Upd", s100, s110, s200)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	rt := &fakeRuntime{}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)

	installPlugin(t, m, installRequest("curated", "dev.example.upd", "1.0.0", nil))
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.0.0" {
		t.Fatalf("after install specs = %+v", specs)
	}

	// Update without version selects the highest compatible version (skips 2.0.0).
	op, err := m.Update(ctx, UpdateRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	final, err := m.WaitOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("Update wait: %v", err)
	}
	if final.Version != "1.1.0" || final.Phase != PhaseReconcile {
		t.Fatalf("update operation = %+v", final)
	}
	entry := m.List()[0]
	if entry.ActiveVersion != "1.1.0" || entry.PreviousVersion != "1.0.0" || len(entry.Versions) != 2 || !entry.Enabled {
		t.Fatalf("after update = %+v", entry)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.1.0" {
		t.Fatalf("after update specs = %+v", specs)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.upd", "1.0.0", "bin", "plugin")); err != nil {
		t.Fatalf("previous version not retained: %v", err)
	}
	// Explicit incompatible version is refused and leaves state unchanged.
	op, err = m.Update(ctx, UpdateRequest{PluginID: "dev.example.upd", Version: "2.0.0"})
	if err != nil {
		t.Fatalf("Update 2.0.0 accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeIncompatible)
	if entry := m.List()[0]; entry.ActiveVersion != "1.1.0" {
		t.Fatalf("incompatible update changed active: %+v", entry)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.upd", "2.0.0")); !os.IsNotExist(err) {
		t.Fatalf("incompatible version package exists: %v", err)
	}

	// Rollback empty uses previousVersion.
	op, err = m.Rollback(ctx, RollbackRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Rollback wait: %v", err)
	}
	entry = m.List()[0]
	if entry.ActiveVersion != "1.0.0" || entry.PreviousVersion != "1.1.0" || len(entry.Versions) != 2 {
		t.Fatalf("after rollback = %+v", entry)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.0.0" {
		t.Fatalf("after rollback specs = %+v", specs)
	}

	// Updating to an already installed version switches without another index fetch.
	requestsBefore := len(fetcher.requested())
	op, err = m.Update(ctx, UpdateRequest{PluginID: "dev.example.upd", Version: "1.1.0"})
	if err != nil {
		t.Fatalf("Update installed: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Update installed wait: %v", err)
	}
	if len(fetcher.requested()) != requestsBefore {
		t.Fatalf("switching to an installed version fetched repository unexpectedly: %v", fetcher.requested()[requestsBefore:])
	}
	if entry := m.List()[0]; entry.ActiveVersion != "1.1.0" || entry.PreviousVersion != "1.0.0" {
		t.Fatalf("after installed switch = %+v", entry)
	}

	// Publish 1.2.0, then fail reconcile once while updating to it.
	s120 := newPackageSpec("dev.example.upd", "1.2.0", "upd.v1")
	ip = indexPluginForSpecs(t, fetcher, repo, "dev.example.upd", "Upd", s100, s110, s120, s200)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	rt.failNextCalls(1)
	op, err = m.Update(ctx, UpdateRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Update 1.2.0 accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeCapabilityUnavailable)
	entry = m.List()[0]
	if entry.ActiveVersion != "1.1.0" || entry.PreviousVersion != "1.0.0" || len(entry.Versions) != 2 {
		t.Fatalf("failed update did not restore catalog: %+v", entry)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.upd", "1.2.0")); !os.IsNotExist(err) {
		t.Fatalf("failed update left new package dir: %v", err)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.1.0" {
		t.Fatalf("failed update did not restore old runtime spec: %+v", specs)
	}

	// Disable fails reconcile -> remains enabled and runtime restored.
	rt.failNextCalls(1)
	op, err = m.Disable(ctx, DisableRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Disable accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeCapabilityUnavailable)
	if entry := m.List()[0]; !entry.Enabled {
		t.Fatalf("failed disable changed catalog: %+v", entry)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.1.0" {
		t.Fatalf("failed disable runtime restore = %+v", specs)
	}
	// Successful disable, then update while disabled installs without reconcile.
	op, err = m.Disable(ctx, DisableRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Disable wait: %v", err)
	}
	if specs := rt.lastSpecs(); len(specs) != 0 {
		t.Fatalf("disabled plugin still present in runtime: %+v", specs)
	}
	callsBefore := rt.callCount()
	op, err = m.Update(ctx, UpdateRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Update disabled: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Update disabled wait: %v", err)
	}
	if rt.callCount() != callsBefore {
		t.Fatalf("disabled update reconciled runtime unexpectedly")
	}
	entry = m.List()[0]
	if entry.Enabled || entry.ActiveVersion != "1.2.0" || entry.PreviousVersion != "1.1.0" || len(entry.Versions) != 3 {
		t.Fatalf("disabled update state = %+v", entry)
	}

	// Enable succeeds and loads 1.2.0; remove fails once then succeeds.
	op, err = m.Enable(ctx, EnableRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Enable wait: %v", err)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.2.0" {
		t.Fatalf("enabled update specs = %+v", specs)
	}
	rt.failNextCalls(1)
	op, err = m.Remove(ctx, RemoveRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Remove accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeCapabilityUnavailable)
	if len(m.List()) != 1 || m.List()[0].PluginID != "dev.example.upd" || !m.List()[0].Enabled {
		t.Fatalf("failed remove changed catalog: %+v", m.List())
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.upd", "1.0.0")); err != nil {
		t.Fatalf("failed remove lost package: %v", err)
	}
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].Version != "1.2.0" {
		t.Fatalf("failed remove runtime restore = %+v", specs)
	}
	op, err = m.Remove(ctx, RemoveRequest{PluginID: "dev.example.upd"})
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Remove wait: %v", err)
	}
	if len(m.List()) != 0 || len(m.SpecsForEnabled()) != 0 {
		t.Fatalf("remove left plugin: list=%+v specs=%+v", m.List(), m.SpecsForEnabled())
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.upd")); !os.IsNotExist(err) {
		t.Fatalf("remove left package directory: %v", err)
	}
	if specs := rt.lastSpecs(); len(specs) != 0 {
		t.Fatalf("remove runtime specs = %+v", specs)
	}
}

func TestInstallRuntimeFailureRollsBackNewPlugin(t *testing.T) {
	ctx := context.Background()
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	spec := newPackageSpec("dev.example.fail", "1.0.0", "fail.v1")
	ip := indexPluginForSpecs(t, fetcher, repo, "dev.example.fail", "Fail", spec)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	rt := &fakeRuntime{}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)
	rt.failNextCalls(1)
	op, err := m.Install(ctx, installRequest("curated", "dev.example.fail", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeCapabilityUnavailable)
	if len(m.List()) != 0 || len(m.SpecsForEnabled()) != 0 {
		t.Fatalf("failed install left plugin: %+v", m.List())
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.fail")); !os.IsNotExist(err) {
		t.Fatalf("failed install left package dir: %v", err)
	}
	if specs := rt.lastSpecs(); len(specs) != 0 {
		t.Fatalf("failed install runtime restore specs = %+v", specs)
	}
	// The catalog on disk is a valid empty catalog after rollback.
	cat, err := loadCatalogFile(filepath.Join(stateDir, "plugin-store", "catalog.json"))
	if err != nil || len(cat.Plugins) != 0 {
		t.Fatalf("catalog after failed install = %+v, %v", cat, err)
	}
}

func TestInstallConflictsBuiltinsAndReadonly(t *testing.T) {
	ctx := context.Background()
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	sa := newPackageSpec("dev.example.a", "1.0.0", "a.v1")
	sb := newPackageSpec("dev.example.b", "1.0.0", "a.v1")
	sc := newPackageSpec("dev.example.c", "1.0.0", "pty.v1")
	sd := newPackageSpec("dev.example.d", "1.0.0", "d.v1", "d.v2")
	ipa := indexPluginForSpecs(t, fetcher, repo, "dev.example.a", "A", sa)
	ipb := indexPluginForSpecs(t, fetcher, repo, "dev.example.b", "B", sb)
	ipc := indexPluginForSpecs(t, fetcher, repo, "dev.example.c", "C", sc)
	ipd := indexPluginForSpecs(t, fetcher, repo, "dev.example.d", "D", sd)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ipa, ipb, ipc, ipd}})
	rt := &fakeRuntime{}
	builtins := []BuiltinInfo{{ID: "pty", Version: "1.1.0", Capabilities: []string{"pty.v1"}}}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, builtins, rt, nil)

	installPlugin(t, m, installRequest("curated", "dev.example.a", "1.0.0", nil))
	if specs := rt.lastSpecs(); len(specs) != 1 || specs[0].ID != "dev.example.a" {
		t.Fatalf("specs after A = %+v", specs)
	}

	// Enabled capability conflict is a failed operation and leaves no files.
	op, err := m.Install(ctx, installRequest("curated", "dev.example.b", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install B accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeCapabilityConflict)
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.b")); !os.IsNotExist(err) {
		t.Fatalf("conflicting install left package: %v", err)
	}

	// Disabled install is allowed; enabling conflicts until A is removed.
	disabled := false
	installPlugin(t, m, installRequest("curated", "dev.example.b", "1.0.0", &disabled))
	if len(rt.lastSpecs()) != 1 || rt.lastSpecs()[0].ID != "dev.example.a" {
		t.Fatalf("disabled B altered runtime: %+v", rt.lastSpecs())
	}
	op, err = m.Enable(ctx, EnableRequest{PluginID: "dev.example.b"})
	if err != nil {
		t.Fatalf("Enable B accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeCapabilityConflict)
	if list := m.List(); list[0].PluginID != "dev.example.a" || list[1].PluginID != "dev.example.b" || list[1].Enabled {
		t.Fatalf("list after failed enable = %+v", list)
	}

	// Capability overlapping a builtin is rejected even when installing disabled.
	for _, enable := range []*bool{nil, &disabled} {
		op, err = m.Install(ctx, installRequest("curated", "dev.example.c", "1.0.0", enable))
		if err != nil {
			t.Fatalf("Install C accepted: %v", err)
		}
		expectOpCode(t, m, op, err, CodeCapabilityConflict)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "packages", "dev.example.c")); !os.IsNotExist(err) {
		t.Fatalf("builtin-conflict install left package: %v", err)
	}

	// Builtin IDs are read-only for every mutation (synchronous invalid_request).
	builtinMutations := [](func() (Operation, error)){
		func() (Operation, error) { return m.Install(ctx, installRequest("curated", "pty", "1.0.0", nil)) },
		func() (Operation, error) { return m.Update(ctx, UpdateRequest{PluginID: "pty"}) },
		func() (Operation, error) { return m.Enable(ctx, EnableRequest{PluginID: "pty"}) },
		func() (Operation, error) { return m.Disable(ctx, DisableRequest{PluginID: "pty"}) },
		func() (Operation, error) { return m.Remove(ctx, RemoveRequest{PluginID: "pty"}) },
		func() (Operation, error) { return m.Rollback(ctx, RollbackRequest{PluginID: "pty"}) },
	}
	for i, fn := range builtinMutations {
		_, err := fn()
		if ErrorCode(err) != CodeInvalidRequest {
			t.Errorf("builtin mutation %d error = %v, want invalid_request", i, err)
		}
	}
	// Installing an already-installed plugin is a failed operation.
	op, err = m.Install(ctx, installRequest("curated", "dev.example.a", "1.0.0", nil))
	if err != nil {
		t.Fatalf("duplicate Install accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeAlreadyInstalled)

	// Multi-capability plugin exposes all capabilities.
	installPlugin(t, m, installRequest("curated", "dev.example.d", "1.0.0", nil))
	var specD *RuntimeSpec
	for _, s := range rt.lastSpecs() {
		if s.ID == "dev.example.d" {
			copy := s
			specD = &copy
		}
	}
	if specD == nil || len(specD.Capabilities) != 2 {
		t.Fatalf("multi-capability spec missing: %+v", rt.lastSpecs())
	}

	// Removing A permits enabling B; runtime reflects the provider switch.
	op, err = m.Remove(ctx, RemoveRequest{PluginID: "dev.example.a"})
	if err != nil {
		t.Fatalf("Remove A: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Remove A wait: %v", err)
	}
	op, err = m.Enable(ctx, EnableRequest{PluginID: "dev.example.b"})
	if err != nil {
		t.Fatalf("Enable B after remove: %v", err)
	}
	if _, err := m.WaitOperation(ctx, op.ID); err != nil {
		t.Fatalf("Enable B wait: %v", err)
	}
	ids := map[string]bool{}
	for _, s := range rt.lastSpecs() {
		ids[s.ID] = true
	}
	if ids["dev.example.a"] || !ids["dev.example.b"] || !ids["dev.example.d"] {
		t.Fatalf("runtime providers after switch = %+v", rt.lastSpecs())
	}
}

func TestInstallIntegrityAndValidationFailures(t *testing.T) {
	ctx := context.Background()
	baseFixture := func(t *testing.T) (*memFetcher, *testRepo, *packageSpec, indexVersion, *fakeRuntime, *Manager, string) {
		t.Helper()
		fetcher := newMemFetcher()
		repo := newTestRepo(t, fetcher, "curated")
		spec := newPackageSpec("dev.example.pkg", "1.0.0", "pkg.v1")
		iv, data := indexVersionForSpec(t, fetcher, repo, spec, nil)
		_ = data
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		rt := &fakeRuntime{}
		m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)
		return fetcher, repo, spec, iv, rt, m, stateDir
	}
	runExpectedFailure := func(t *testing.T, m *Manager, want string) {
		t.Helper()
		op, err := m.Install(ctx, installRequest("curated", "dev.example.pkg", "1.0.0", nil))
		if err != nil {
			t.Fatalf("Install rejected synchronously: %v", err)
		}
		expectOpCode(t, m, op, err, want)
		if len(m.List()) != 0 || len(m.SpecsForEnabled()) != 0 {
			t.Fatalf("failed install left catalog/specs: %+v %+v", m.List(), m.SpecsForEnabled())
		}
		if _, err := os.Stat(filepath.Join(m.stateDir, "plugin-store", "packages", "dev.example.pkg")); !os.IsNotExist(err) {
			t.Fatalf("failed install left package dir: %v", err)
		}
	}

	t.Run("hash_mismatch", func(t *testing.T) {
		fetcher, repo, _, iv, _, m, _ := baseFixture(t)
		data, _ := fetcher.data[iv.Package.URL]
		bad := append([]byte(nil), data...)
		bad[len(bad)-1] ^= 0xff
		fetcher.set(iv.Package.URL, bad)
		_ = repo
		runExpectedFailure(t, m, CodeHashMismatch)
	})
	t.Run("size_mismatch", func(t *testing.T) {
		fetcher, repo, _, iv, _, m, _ := baseFixture(t)
		iv.Package.Size++
		spec := newPackageSpec("dev.example.pkg", "1.0.0", "pkg.v1")
		_ = spec
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		_ = fetcher
		runExpectedFailure(t, m, CodeHashMismatch)
	})
	t.Run("manifest_version_mismatch", func(t *testing.T) {
		_, repo, _, iv, _, m, _ := baseFixture(t)
		iv.Version = "1.0.1"
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		op, err := m.Install(ctx, installRequest("curated", "dev.example.pkg", "1.0.1", nil))
		if err != nil {
			t.Fatalf("Install accepted: %v", err)
		}
		expectOpCode(t, m, op, err, CodeInvalidManifest)
	})
	t.Run("manifest_capability_mismatch", func(t *testing.T) {
		_, repo, _, iv, _, m, _ := baseFixture(t)
		iv.Capabilities = append(iv.Capabilities, "pkg.v2")
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		runExpectedFailure(t, m, CodeInvalidManifest)
	})
	t.Run("manifest_hostapi_mismatch", func(t *testing.T) {
		_, repo, _, iv, _, m, _ := baseFixture(t)
		iv.HostAPI = []string{"streams"}
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		runExpectedFailure(t, m, CodeInvalidManifest)
	})
	t.Run("manifest_permissions_mismatch", func(t *testing.T) {
		_, repo, _, iv, _, m, _ := baseFixture(t)
		iv.Permissions = json.RawMessage(`{"filesystem":["workspace"]}`)
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		runExpectedFailure(t, m, CodeInvalidManifest)
	})
	t.Run("download_failure", func(t *testing.T) {
		fetcher, _, _, iv, _, m, _ := baseFixture(t)
		fetcher.setErr(iv.Package.URL, errors.New("network"))
		runExpectedFailure(t, m, CodeDownloadFailed)
	})
	t.Run("extra_top_level_file", func(t *testing.T) {
		fetcher := newMemFetcher()
		repo := newTestRepo(t, fetcher, "curated")
		spec := newPackageSpec("dev.example.pkg", "1.0.0", "pkg.v1")
		spec.add("resources/data.bin", 0o644, []byte("x"))
		iv, _ := indexVersionForSpec(t, fetcher, repo, spec, nil)
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		rt := &fakeRuntime{}
		m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)
		runExpectedFailure(t, m, CodeInvalidPackage)
	})
	t.Run("command_not_executable", func(t *testing.T) {
		fetcher := newMemFetcher()
		repo := newTestRepo(t, fetcher, "curated")
		spec := newPackageSpec("dev.example.pkg", "1.0.0", "pkg.v1")
		spec.entries[0].Mode = 0o644
		iv, _ := indexVersionForSpec(t, fetcher, repo, spec, nil)
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, &fakeRuntime{}, nil)
		runExpectedFailure(t, m, CodeInvalidPackage)
	})
	t.Run("command_missing", func(t *testing.T) {
		fetcher := newMemFetcher()
		repo := newTestRepo(t, fetcher, "curated")
		spec := newPackageSpec("dev.example.pkg", "1.0.0", "pkg.v1")
		spec.entries = nil
		iv, _ := indexVersionForSpec(t, fetcher, repo, spec, nil)
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, &fakeRuntime{}, nil)
		runExpectedFailure(t, m, CodeInvalidManifest)
	})
	t.Run("relative_package_url", func(t *testing.T) {
		fetcher := newMemFetcher()
		repo := newTestRepo(t, fetcher, "curated")
		spec := newPackageSpec("dev.example.pkg", "1.0.0", "pkg.v1")
		iv, data := indexVersionForSpec(t, fetcher, repo, spec, nil)
		iv.Package.URL = "pkg/relative.tgz"
		resolved := "https://repo.test/curated/pkg/relative.tgz"
		fetcher.set(resolved, data)
		repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{{ID: "dev.example.pkg", Name: "Pkg", Versions: []indexVersion{iv}}}})
		m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, &fakeRuntime{}, nil)
		installPlugin(t, m, installRequest("curated", "dev.example.pkg", "1.0.0", nil))
		for _, req := range fetcher.requested() {
			if req == resolved {
				return
			}
		}
		t.Fatalf("relative package URL not resolved to %s: requests=%v", resolved, fetcher.requested())
	})
}

func TestInstallRequestValidationAndUnknownTargets(t *testing.T) {
	ctx := context.Background()
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	repo.publishDoc(t, indexDoc{})
	m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, &fakeRuntime{}, nil)

	// Synchronous request-shape errors create no operation.
	if op, err := m.Install(ctx, InstallRequest{RepoID: "", PluginID: "x", Version: "1.0.0"}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("empty repo install = %+v, %v", op, err)
	}
	if op, err := m.Install(ctx, InstallRequest{RepoID: "curated", PluginID: "bad/id", Version: "1.0.0"}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("bad plugin id install = %+v, %v", op, err)
	}
	if op, err := m.Install(ctx, InstallRequest{RepoID: "curated", PluginID: "x", Version: "bad"}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("bad version install = %+v, %v", op, err)
	}
	if op, err := m.Install(ctx, InstallRequest{RepoID: "curated", PluginID: "x", Version: ""}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("empty version install = %+v, %v", op, err)
	}
	if op, err := m.Update(ctx, UpdateRequest{PluginID: "bad/id", Version: "1.0.0"}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("bad update = %+v, %v", op, err)
	}
	if op, err := m.Enable(ctx, EnableRequest{PluginID: "x", Version: "bad"}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("bad enable = %+v, %v", op, err)
	}
	if op, err := m.Rollback(ctx, RollbackRequest{PluginID: "x", Version: "bad"}); ErrorCode(err) != CodeInvalidRequest || op.ID != "" {
		t.Errorf("bad rollback = %+v, %v", op, err)
	}
	if jobs := m.Jobs(); len(jobs) != 0 {
		t.Fatalf("synchronous validation created operations: %+v", jobs)
	}
	// Operation-level not-found errors.
	op, err := m.Install(ctx, installRequest("missing", "dev.example.x", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install unknown repo accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeNotFound)
	op, err = m.Install(ctx, installRequest("curated", "dev.example.x", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install missing plugin accepted: %v", err)
	}
	expectOpCode(t, m, op, err, CodeNotFound)
	for name, fn := range map[string]func() (Operation, error){
		"update":  func() (Operation, error) { return m.Update(ctx, UpdateRequest{PluginID: "dev.example.x"}) },
		"enable":  func() (Operation, error) { return m.Enable(ctx, EnableRequest{PluginID: "dev.example.x"}) },
		"disable": func() (Operation, error) { return m.Disable(ctx, DisableRequest{PluginID: "dev.example.x"}) },
		"remove":  func() (Operation, error) { return m.Remove(ctx, RemoveRequest{PluginID: "dev.example.x"}) },
		"rollback": func() (Operation, error) {
			return m.Rollback(ctx, RollbackRequest{PluginID: "dev.example.x"})
		},
	} {
		op, err := fn()
		if err != nil {
			t.Errorf("%s not-installed accepted: %v", name, err)
			continue
		}
		expectOpCode(t, m, op, err, CodeNotInstalled)
	}
}

func TestInitCatalogValidationStagingAndCorruption(t *testing.T) {
	ctx := context.Background()
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	spec := newPackageSpec("dev.example.reload", "1.0.0", "reload.v1")
	ip := indexPluginForSpecs(t, fetcher, repo, "dev.example.reload", "Reload", spec)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	rt := &fakeRuntime{}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)
	installPlugin(t, m, installRequest("curated", "dev.example.reload", "1.0.0", nil))
	catalogPath := filepath.Join(stateDir, "plugin-store", "catalog.json")
	packageDir := filepath.Join(stateDir, "plugin-store", "packages", "dev.example.reload", "1.0.0")
	originalCatalog, err := os.ReadFile(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	newManagerForState := func() (*Manager, error) {
		nm, err := New(Options{StateDir: stateDir, Repos: []RepoConfig{repo.config}, Runtime: &fakeRuntime{}, Fetch: fetcher})
		if err != nil {
			return nil, err
		}
		if err := nm.Init(ctx); err != nil {
			return nm, err
		}
		return nm, nil
	}

	// Staging is cleared at Init and existing installed state loads cleanly.
	junk := filepath.Join(stateDir, "plugin-store", "staging", "junk", "nested")
	if err := os.MkdirAll(junk, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(junk, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	nm, err := newManagerForState()
	if err != nil {
		t.Fatalf("re-init valid store: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "plugin-store", "staging", "junk")); !os.IsNotExist(err) {
		t.Fatalf("staging was not cleaned at Init: %v", err)
	}
	if list := nm.List(); len(list) != 1 || list[0].PluginID != "dev.example.reload" || !list[0].Enabled {
		t.Fatalf("re-inited List = %+v", list)
	}
	_ = nm.Close(ctx)

	// Corrupt catalog is rejected and preserved byte-for-byte.
	bad := []byte("{not json")
	if err := os.WriteFile(catalogPath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newManagerForState(); err == nil {
		t.Fatal("corrupt catalog accepted")
	}
	if got, _ := os.ReadFile(catalogPath); string(got) != string(bad) {
		t.Fatalf("corrupt catalog was modified: %q", got)
	}
	// Unknown schema is rejected and preserved.
	unknown := []byte(`{"schemaVersion":2,"plugins":{}}`)
	if err := os.WriteFile(catalogPath, unknown, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newManagerForState(); err == nil {
		t.Fatal("unknown catalog schema accepted")
	}
	if got, _ := os.ReadFile(catalogPath); string(got) != string(unknown) {
		t.Fatalf("unknown-schema catalog was modified: %q", got)
	}
	// Restore original; missing active package directory is rejected.
	if err := os.WriteFile(catalogPath, originalCatalog, 0o600); err != nil {
		t.Fatal(err)
	}
	origManifest, err := os.ReadFile(filepath.Join(packageDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(packageDir); err != nil {
		t.Fatal(err)
	}
	if _, err := newManagerForState(); err == nil {
		t.Fatal("catalog with missing package version accepted")
	}
	if got, _ := os.ReadFile(catalogPath); string(got) != string(originalCatalog) {
		t.Fatalf("catalog with missing package was modified")
	}
	// Restore package, then tamper with its manifest; Init detects mismatch.
	if err := os.MkdirAll(packageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "manifest.json"), origManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(packageDir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "bin", "plugin"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := newManagerForState(); err != nil {
		t.Fatalf("restored package rejected: %v", err)
	}
	tampered := []byte(`{"manifestVersion":1,"id":"dev.example.reload","name":"Changed","version":"1.0.0","serverApi":">=1 <2","capabilities":["reload.v1"],"hostApi":["session.get"],"permissions":{},"runtime":{"type":"process","command":"bin/plugin"}}`)
	if err := os.WriteFile(filepath.Join(packageDir, "manifest.json"), tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newManagerForState(); err == nil {
		t.Fatal("tampered package manifest accepted")
	}
	// Restore manifest; remove catalog while packages exist -> fail closed.
	if err := os.WriteFile(filepath.Join(packageDir, "manifest.json"), origManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(catalogPath); err != nil {
		t.Fatal(err)
	}
	if _, err := newManagerForState(); err == nil {
		t.Fatal("missing catalog with existing packages accepted")
	}
	if _, err := os.Stat(catalogPath); !os.IsNotExist(err) {
		t.Fatalf("Init recreated catalog on inconsistent store: %v", err)
	}
}

func TestConcurrentMutationRejectedAndOperationPolling(t *testing.T) {
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	spec := newPackageSpec("dev.example.slow", "1.0.0", "slow.v1")
	ip := indexPluginForSpecs(t, fetcher, repo, "dev.example.slow", "Slow", spec)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	fetcher.mu.Lock()
	fetcher.onFetch = func(url string) {
		if strings.HasSuffix(url, ".tgz") {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
	}
	fetcher.mu.Unlock()
	rt := &fakeRuntime{}
	m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)

	opCh := make(chan Operation, 1)
	errCh := make(chan error, 1)
	go func() {
		op, err := m.Install(context.Background(), installRequest("curated", "dev.example.slow", "1.0.0", nil))
		opCh <- op
		errCh <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("package download did not start")
	}
	op := <-opCh
	if err := <-errCh; err != nil {
		t.Fatalf("blocked Install acceptance error: %v", err)
	}
	// Another mutation is rejected synchronously while one is running.
	if _, err := m.Install(context.Background(), installRequest("curated", "dev.example.slow", "1.0.0", nil)); ErrorCode(err) != CodeOperationInProgress {
		t.Fatalf("concurrent install error = %v", err)
	}
	if _, err := m.Remove(context.Background(), RemoveRequest{PluginID: "dev.example.slow"}); ErrorCode(err) != CodeOperationInProgress {
		t.Fatalf("concurrent remove error = %v", err)
	}
	if current, ok := m.Operation(context.Background(), op.ID); !ok || current.State != StateRunning || current.Phase != PhaseDownload {
		t.Fatalf("running operation snapshot = %+v, %v", current, ok)
	}
	jobs := m.Jobs()
	if len(jobs) != 1 || jobs[0].ID != op.ID || jobs[0].State != StateRunning {
		t.Fatalf("Jobs while running = %+v", jobs)
	}
	// WaitOperation with a short context times out without canceling the op.
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if _, err := m.WaitOperation(waitCtx, op.ID); !errors.Is(err, context.DeadlineExceeded) {
		cancel()
		t.Fatalf("WaitOperation deadline = %v", err)
	}
	cancel()
	close(release)
	final, err := m.WaitOperation(context.Background(), op.ID)
	if err != nil || final.State != StateSucceeded {
		t.Fatalf("blocked install final = %+v, %v", final, err)
	}
	// Reads are allowed and operations serialize again after completion.
	if entry := m.List(); len(entry) != 1 || !entry[0].Enabled {
		t.Fatalf("list after blocked install = %+v", entry)
	}
	if _, err := m.Disable(context.Background(), DisableRequest{PluginID: "dev.example.slow"}); err != nil {
		t.Fatalf("later mutation rejected: %v", err)
	}
}

type cancelFetch struct {
	inner   *memFetcher
	started chan struct{}
}

func (f *cancelFetch) Fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	if strings.HasSuffix(url, ".tgz") {
		select {
		case f.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.inner.Fetch(ctx, url, maxBytes)
}

func TestCloseCancelsActiveOperationAndRejectsNewOnes(t *testing.T) {
	inner := newMemFetcher()
	repo := newTestRepo(t, inner, "curated")
	spec := newPackageSpec("dev.example.cancel", "1.0.0", "cancel.v1")
	ip := indexPluginForSpecs(t, inner, repo, "dev.example.cancel", "Cancel", spec)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{ip}})
	fetcher := &cancelFetch{inner: inner, started: make(chan struct{}, 1)}
	stateDir := t.TempDir()
	m, err := New(Options{StateDir: stateDir, Repos: []RepoConfig{repo.config}, Runtime: &fakeRuntime{}, Fetch: fetcher})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	op, err := m.Install(context.Background(), installRequest("curated", "dev.example.cancel", "1.0.0", nil))
	if err != nil {
		t.Fatalf("Install accepted: %v", err)
	}
	select {
	case <-fetcher.started:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not start")
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	final, waitErr := m.WaitOperation(context.Background(), op.ID)
	if waitErr == nil || ErrorCode(waitErr) != CodeOperationCanceled {
		t.Fatalf("canceled operation = %+v, %v", final, waitErr)
	}
	if final.State != StateFailed || final.ErrorCode != CodeOperationCanceled {
		t.Fatalf("canceled op fields = %+v", final)
	}
	if _, err := m.Install(context.Background(), installRequest("curated", "dev.example.cancel", "1.0.0", nil)); err == nil {
		t.Fatal("Install after Close was accepted")
	}
	if err := m.Init(context.Background()); err == nil {
		t.Fatal("Init after Close succeeded")
	}
	if err := m.Close(closeCtx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
