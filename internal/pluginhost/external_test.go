package pluginhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/pkg/protocol"
)

func absTestBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		t.Fatalf("abs executable: %v", err)
	}
	return abs
}

func externalHelperSpec(t *testing.T, id string, caps []string, mode string, extra ...string) Spec {
	t.Helper()
	if len(caps) == 0 {
		t.Fatal("externalHelperSpec requires at least one capability")
	}
	args := []string{
		"-test.run=^TestHelperPluginProcess$",
		"--",
		"--mode=" + mode,
		"--plugin-id=" + id,
		"--version=" + helperVersion,
		"--capability=" + caps[0],
		"--capabilities=" + strings.Join(caps, ","),
	}
	args = append(args, extra...)
	return Spec{
		ID:           id,
		Version:      helperVersion,
		Command:      absTestBinary(t),
		Args:         args,
		Capabilities: append([]string(nil), caps...),
		Source:       "test-external",
	}
}

func callResult(t *testing.T, m *Manager, pluginID, capability, op string, params map[string]any) (Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return m.Call(ctx, pluginID, PluginRequest{SessionID: "s-test", Capability: capability, Op: op, Params: params})
}

func TestReconcileAddsMultiCapabilityExternal(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	marker := filepath.Join(root, "ext-marker.jsonl")
	ext := externalHelperSpec(t, "ext", []string{"foo.v1", "bar.v1"}, "normal", "--marker="+marker)
	// Declare capabilities in an order different from the hello: exact-set
	// validation must accept it (order-insensitive but exact membership).
	ext.Capabilities = []string{"bar.v1", "foo.v1"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Reconcile(ctx, []Spec{ext}); err != nil {
		t.Fatalf("Reconcile add: %v", err)
	}
	if !m.Healthy("ext") || !m.Healthy("pty") {
		t.Fatalf("health ext=%v pty=%v", m.Healthy("ext"), m.Healthy("pty"))
	}
	if got, ok := m.Provider("foo.v1"); !ok || got != "ext" {
		t.Fatalf("Provider(foo.v1) = (%q, %v)", got, ok)
	}
	if got, ok := m.Provider("bar.v1"); !ok || got != "ext" {
		t.Fatalf("Provider(bar.v1) = (%q, %v)", got, ok)
	}
	if _, ok := m.Provider("baz.v1"); ok {
		t.Fatal("Provider(baz.v1) unexpectedly reported a plugin")
	}
	if !m.Provides("ext", "foo.v1") || !m.Provides("ext", "bar.v1") || m.Provides("ext", "baz.v1") {
		t.Fatal("Provides mismatch for external multi-capability plugin")
	}
	if m.Provides("missing", "foo.v1") {
		t.Fatal("Provides(unknown) = true")
	}
	if m.IsBuiltin("ext") || !m.IsBuiltin("pty") || m.IsBuiltin("missing") {
		t.Fatal("IsBuiltin mismatch")
	}
	extSpecs := m.ExternalSpecs()
	if len(extSpecs) != 1 || extSpecs[0].ID != "ext" || extSpecs[0].Version != helperVersion ||
		extSpecs[0].Source != "test-external" || extSpecs[0].Builtin {
		t.Fatalf("ExternalSpecs = %+v", extSpecs)
	}
	if !reflect.DeepEqual(extSpecs[0].Capabilities, []string{"bar.v1", "foo.v1"}) {
		t.Fatalf("normalized external capabilities = %v", extSpecs[0].Capabilities)
	}
	if len(extSpecs[0].HostAPI) != 0 {
		t.Fatalf("normalized empty hostApi = %v", extSpecs[0].HostAPI)
	}
	if _, ok := m.Provider("pty.v1"); !ok {
		t.Fatal("builtin Provider(pty.v1) missing")
	}
	caps := m.Capabilities()
	for _, want := range []string{"pty.v1", "foo.v1", "bar.v1"} {
		if !e2eContainsString(caps, want) {
			t.Fatalf("Capabilities() = %v, missing %s", caps, want)
		}
	}
	status := m.Status()
	if len(status) != 2 {
		t.Fatalf("Status len = %d, want 2: %+v", len(status), status)
	}
	st := statusOf(t, m, "ext")
	if !st.Healthy || st.Failed || st.Disabled || !reflect.DeepEqual(st.Capabilities, []string{"bar.v1", "foo.v1"}) {
		t.Fatalf("ext status = %+v", st)
	}
	if st := statusOf(t, m, "pty"); !st.Healthy || !reflect.DeepEqual(st.Capabilities, []string{"pty.v1"}) {
		t.Fatalf("pty status = %+v", st)
	}

	for _, capID := range []string{"foo.v1", "bar.v1"} {
		res, err := callResult(t, m, "ext", capID, "echo", map[string]any{"k": "v"})
		if err != nil || res.Error != nil {
			t.Fatalf("Call ext %s = (%+v, %v)", capID, res, err)
		}
		if res.Result["capability"] != capID || res.Result["op"] != "echo" {
			t.Fatalf("ext echo result = %+v", res.Result)
		}
	}
	if res, err := callResult(t, m, "pty", "pty.v1", "echo", nil); err != nil || res.Error != nil {
		t.Fatalf("builtin pty Call = (%+v, %v)", res, err)
	}

	// Unchanged reconciliation must not restart the external process.
	if err := m.Reconcile(ctx, []Spec{ext}); err != nil {
		t.Fatalf("Reconcile unchanged: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 1 {
		t.Fatalf("unchanged Reconcile launched %d processes, want 1", got)
	}
}

func TestReconcileRemovesAndReplacesExternalWithHook(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("fs", "fs.v1", "normal"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	marker := filepath.Join(root, "ext-marker.jsonl")
	ext := externalHelperSpec(t, "ext", []string{"foo.v1", "bar.v1"}, "normal", "--marker="+marker)

	type hookRec struct {
		id    string
		cause *protocol.Error
		saw   int
	}
	var hookMu sync.Mutex
	var hooks []hookRec
	m.SetHooks(Hooks{OnPluginDown: func(pluginID string, cause *protocol.Error) {
		saw := countMarkerLines(marker)
		hookMu.Lock()
		hooks = append(hooks, hookRec{id: pluginID, cause: cause, saw: saw})
		hookMu.Unlock()
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Reconcile(ctx, []Spec{ext}); err != nil {
		t.Fatalf("Reconcile add: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 1 {
		t.Fatalf("marker after add = %d, want 1", got)
	}

	ext2 := externalHelperSpec(t, "ext", []string{"foo.v1", "baz.v1"}, "normal", "--marker="+marker)
	if err := m.Reconcile(ctx, []Spec{ext2}); err != nil {
		t.Fatalf("Reconcile replace: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 2 {
		t.Fatalf("marker after replace = %d, want 2", got)
	}
	if !m.Healthy("ext") || !m.Healthy("fs") {
		t.Fatalf("health after replace ext=%v fs=%v", m.Healthy("ext"), m.Healthy("fs"))
	}
	if _, ok := m.Provider("bar.v1"); ok {
		t.Fatal("removed capability bar.v1 still provided")
	}
	if got, ok := m.Provider("baz.v1"); !ok || got != "ext" {
		t.Fatalf("Provider(baz.v1) = (%q, %v)", got, ok)
	}
	hookMu.Lock()
	if len(hooks) != 1 {
		hookMu.Unlock()
		t.Fatalf("hook count after replace = %d, want 1", len(hooks))
	}
	h := hooks[0]
	hookMu.Unlock()
	if h.id != "ext" || h.cause == nil || h.cause.Details["reason"] != "reconcile" || h.cause.Details["action"] != "replace" {
		t.Fatalf("replacement hook = %+v cause=%+v", h, h.cause)
	}
	if h.saw != 1 {
		t.Fatalf("replacement hook saw %d launches, want 1 (new process must start after hook)", h.saw)
	}
	if got := len(m.ExternalSpecs()); got != 1 {
		t.Fatalf("ExternalSpecs after replace = %d, want 1", got)
	}
	if st := statusOf(t, m, "ext"); !reflect.DeepEqual(st.Capabilities, []string{"foo.v1", "baz.v1"}) {
		t.Fatalf("ext capabilities after replace = %v", st.Capabilities)
	}

	if err := m.Reconcile(ctx, nil); err != nil {
		t.Fatalf("Reconcile remove: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 2 {
		t.Fatalf("marker after remove = %d, want 2", got)
	}
	hookMu.Lock()
	if len(hooks) != 2 {
		hookMu.Unlock()
		t.Fatalf("hook count after remove = %d, want 2", len(hooks))
	}
	rh := hooks[1]
	hookMu.Unlock()
	if rh.cause == nil || rh.cause.Details["reason"] != "reconcile" || rh.cause.Details["action"] != "remove" {
		t.Fatalf("removal hook = %+v cause=%+v", rh, rh.cause)
	}
	if m.Healthy("ext") {
		t.Fatal("removed external still healthy")
	}
	if _, ok := m.Provider("foo.v1"); ok {
		t.Fatal("removed external still provides foo.v1")
	}
	if len(m.ExternalSpecs()) != 0 {
		t.Fatalf("ExternalSpecs after remove = %+v", m.ExternalSpecs())
	}
	for _, st := range m.Status() {
		if st.PluginID == "ext" {
			t.Fatalf("removed plugin still in Status: %+v", st)
		}
	}
	if !m.Healthy("fs") {
		t.Fatal("removing external broke builtin fs")
	}
	if res, err := callResult(t, m, "ext", "foo.v1", "echo", nil); err == nil || res.Error != nil {
		t.Fatalf("Call removed plugin = (%+v, %v), want local error", res, err)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	hookMu.Lock()
	if len(hooks) != 2 {
		hookMu.Unlock()
		t.Fatalf("normal Stop fired OnPluginDown; hooks=%d", len(hooks))
	}
	hookMu.Unlock()
}

func TestExternalHostAPIAllowlist(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ext := externalHelperSpec(t, "ext", []string{"foo.v1"}, "normal")
	if err := m.Reconcile(ctx, []Spec{ext}); err != nil {
		t.Fatalf("Reconcile no-hostApi: %v", err)
	}
	for _, op := range []string{"host-session", "host-stream-open", "host-instance"} {
		res, err := callResult(t, m, "ext", "foo.v1", op, nil)
		if err != nil || res.Error == nil || res.Error.Code != "permission.denied" {
			t.Fatalf("external with empty hostApi %s = (%+v, %v), want permission.denied", op, res, err)
		}
	}
	if calls := host.callsSnapshot(); len(calls) != 0 {
		t.Fatalf("denied Host API calls reached HostAPI: %+v", calls)
	}

	// Group token "instances" allows instance registration only.
	extInstances := externalHelperSpec(t, "ext", []string{"foo.v1"}, "normal")
	extInstances.HostAPI = []string{"instances"}
	if err := m.Reconcile(ctx, []Spec{extInstances}); err != nil {
		t.Fatalf("Reconcile instances: %v", err)
	}
	if got := m.ExternalSpecs()[0].HostAPI; !reflect.DeepEqual(got, []string{methodHostInstanceRegister, methodHostInstanceUnregister}) {
		t.Fatalf("normalized instances hostApi = %v", got)
	}
	if res, err := callResult(t, m, "ext", "foo.v1", "host-instance", nil); err != nil || res.Error != nil || res.Result["ok"] != true {
		t.Fatalf("instances allowed host-instance = (%+v, %v)", res, err)
	}
	for _, op := range []string{"host-session", "host-stream-open"} {
		res, err := callResult(t, m, "ext", "foo.v1", op, nil)
		if err != nil || res.Error == nil || res.Error.Code != "permission.denied" {
			t.Fatalf("instances-only %s = (%+v, %v), want permission.denied", op, res, err)
		}
	}

	// Full short-name/group allowlist lets the helper exercise Host API.
	extAll := externalHelperSpec(t, "ext", []string{"foo.v1"}, "normal")
	extAll.HostAPI = []string{"session.get", "instances", "streams"}
	if err := m.Reconcile(ctx, []Spec{extAll}); err != nil {
		t.Fatalf("Reconcile all hostApi: %v", err)
	}
	res, err := callResult(t, m, "ext", "foo.v1", "host", nil)
	if err != nil || res.Error != nil {
		t.Fatalf("allowed host op = (%+v, %v) error=%+v", res, err, res.Error)
	}
	if res.Result["sessionId"] != "s-test" || res.Result["streamId"] != "st-host" {
		t.Fatalf("allowed host result = %+v", res.Result)
	}
}

func TestExternalEnvIsolationAndWorkDir(t *testing.T) {
	t.Setenv("PLUGINHOST_TEST_SENTINEL", "host-sentinel-secret")
	t.Setenv("PLUGINHOST_TEST_EXPLICIT", "host-explicit-value")
	home := t.TempDir()
	t.Setenv("HOME", home)
	workDir := t.TempDir()

	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	keys := []string{"PLUGINHOST_TEST_SENTINEL", "PLUGINHOST_TEST_EXPLICIT", "HOME", "PATH"}
	envReport := func(pluginID, capID string) map[string]any {
		t.Helper()
		res, err := callResult(t, m, pluginID, capID, "env-report", map[string]any{"keys": keys})
		if err != nil || res.Error != nil {
			t.Fatalf("env-report %s = (%+v, %v)", pluginID, res, err)
		}
		env, ok := res.Result["env"].(map[string]any)
		if !ok {
			t.Fatalf("env-report result = %+v", res.Result)
		}
		return env
	}
	builtinEnv := envReport("pty", "pty.v1")
	if builtinEnv["PLUGINHOST_TEST_SENTINEL_present"] != true || builtinEnv["PLUGINHOST_TEST_SENTINEL"] != "host-sentinel-secret" ||
		builtinEnv["PLUGINHOST_TEST_EXPLICIT"] != "host-explicit-value" || builtinEnv["HOME_present"] != true {
		t.Fatalf("builtin did not inherit host env: %+v", builtinEnv)
	}

	ext := externalHelperSpec(t, "env-ext", []string{"foo.v1"}, "normal")
	ext.Env = map[string]string{"PLUGINHOST_TEST_EXPLICIT": "external-override"}
	ext.WorkDir = workDir
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Reconcile(ctx, []Spec{ext}); err != nil {
		t.Fatalf("Reconcile env external: %v", err)
	}
	extEnv := envReport("env-ext", "foo.v1")
	if extEnv["PLUGINHOST_TEST_SENTINEL_present"] != false {
		t.Fatalf("external inherited host sentinel: %+v", extEnv)
	}
	if extEnv["PLUGINHOST_TEST_EXPLICIT_present"] != true || extEnv["PLUGINHOST_TEST_EXPLICIT"] != "external-override" {
		t.Fatalf("external explicit env = %+v", extEnv)
	}
	if extEnv["HOME_present"] != false {
		t.Fatalf("external inherited HOME: %+v", extEnv)
	}
	if _, hostHasPath := os.LookupEnv("PATH"); hostHasPath {
		if extEnv["PATH_present"] != true {
			t.Fatalf("external missing safe PATH default: %+v", extEnv)
		}
	}
	res, err := callResult(t, m, "env-ext", "foo.v1", "cwd", nil)
	if err != nil || res.Error != nil {
		t.Fatalf("cwd = (%+v, %v)", res, err)
	}
	wantDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}
	gotCwd, _ := res.Result["cwd"].(string)
	resolvedGot, evalErr := filepath.EvalSymlinks(gotCwd)
	if evalErr != nil || resolvedGot != wantDir {
		t.Fatalf("external cwd = %q, want %q (eval=%q, err=%v)", gotCwd, workDir, resolvedGot, evalErr)
	}
}

func TestReconcileValidationConflictsAndFailedLaunch(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	marker := filepath.Join(root, "ext-marker.jsonl")
	valid := externalHelperSpec(t, "ext", []string{"foo.v1"}, "normal", "--marker="+marker)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Reconcile(ctx, []Spec{valid}); err != nil {
		t.Fatalf("Reconcile valid: %v", err)
	}
	assertUnchanged := func(label string) {
		t.Helper()
		if !m.Healthy("ext") || !m.Healthy("pty") {
			t.Fatalf("%s: health ext=%v pty=%v", label, m.Healthy("ext"), m.Healthy("pty"))
		}
		if got := len(readMarker(t, marker)); got != 1 {
			t.Fatalf("%s: marker count = %d, want 1 (existing ext restarted?)", label, got)
		}
		specs := m.ExternalSpecs()
		if len(specs) != 1 || specs[0].ID != "ext" || !reflect.DeepEqual(specs[0].Capabilities, []string{"foo.v1"}) {
			t.Fatalf("%s: ExternalSpecs = %+v", label, specs)
		}
	}
	badCases := []struct {
		name  string
		specs []Spec
	}{
		{"relative_command", func() []Spec {
			s := valid
			s.Command = "relative/helper"
			return []Spec{s}
		}()},
		{"missing_command", func() []Spec {
			s := valid
			s.Command = filepath.Join(t.TempDir(), "missing-helper")
			return []Spec{s}
		}()},
		{"builtin_id_conflict", []Spec{externalHelperSpec(t, "pty", []string{"other.v1"}, "normal")}},
		{"builtin_capability_conflict", []Spec{externalHelperSpec(t, "ext2", []string{"pty.v1"}, "normal")}},
		{"duplicate_external_id", []Spec{valid, valid}},
		{"conflicting_external_capability", []Spec{
			externalHelperSpec(t, "a", []string{"foo.v1"}, "normal"),
			externalHelperSpec(t, "b", []string{"foo.v1"}, "normal"),
		}},
		{"invalid_host_api_token", func() []Spec {
			s := valid
			s.HostAPI = []string{"host.nope"}
			return []Spec{s}
		}()},
		{"builtin_spec_rejected", func() []Spec {
			s := valid
			s.Builtin = true
			return []Spec{s}
		}()},
		{"relative_workdir", func() []Spec {
			s := valid
			s.WorkDir = "relative/dir"
			return []Spec{s}
		}()},
		{"invalid_env_key", func() []Spec {
			s := valid
			s.Env = map[string]string{"A=B": "x"}
			return []Spec{s}
		}()},
		{"duplicate_declared_capability", func() []Spec {
			s := valid
			s.Capabilities = []string{"foo.v1", "foo.v1"}
			return []Spec{s}
		}()},
		{"unknown_duplicate_id_in_desired", []Spec{
			externalHelperSpec(t, "ext", []string{"foo.v1"}, "normal", "--marker="+marker),
			externalHelperSpec(t, "ext", []string{"bar.v1"}, "normal", "--marker="+marker),
		}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.Reconcile(ctx, tc.specs); err == nil {
				t.Fatalf("%s: Reconcile unexpectedly succeeded", tc.name)
			}
			assertUnchanged(tc.name)
		})
	}

	// A syntactically valid executable that exits before handshake fails at
	// runtime; the error is aggregated while builtins/previous plugins survive.
	failExt := externalHelperSpec(t, "ext-fail", []string{"fail.v1"}, "exit", "--marker="+marker)
	if err := m.Reconcile(ctx, []Spec{valid, failExt}); err == nil {
		t.Fatal("Reconcile with failing external launch unexpectedly succeeded")
	}
	if !m.Healthy("pty") || !m.Healthy("ext") {
		t.Fatalf("failed launch broke healthy plugins: pty=%v ext=%v", m.Healthy("pty"), m.Healthy("ext"))
	}
	if m.Healthy("ext-fail") {
		t.Fatal("failed external reported healthy")
	}
	if _, ok := m.Provider("fail.v1"); ok {
		t.Fatal("failed external visible as provider")
	}
	// Retrying the same desired set still reports the unhealthy plugin instead
	// of pretending the catalog reconciled.
	if err := m.Reconcile(ctx, []Spec{valid, failExt}); err == nil {
		t.Fatal("Reconcile with unchanged failing external unexpectedly succeeded")
	}
	// Replace the failed, retrying plugin with a healthy spec of the same ID.
	fixed := externalHelperSpec(t, "ext-fail", []string{"fail.v1"}, "normal", "--marker="+marker)
	if err := m.Reconcile(ctx, []Spec{valid, fixed}); err != nil {
		t.Fatalf("Reconcile fix failed plugin: %v", err)
	}
	if !m.Healthy("ext-fail") || !m.Healthy("ext") || !m.Healthy("pty") {
		t.Fatalf("health after fix ext-fail=%v ext=%v pty=%v", m.Healthy("ext-fail"), m.Healthy("ext"), m.Healthy("pty"))
	}
	if got, ok := m.Provider("fail.v1"); !ok || got != "ext-fail" {
		t.Fatalf("Provider(fail.v1) after fix = (%q, %v)", got, ok)
	}
}

func TestReconcileRequiresStartedAndHonorsContext(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	ext := externalHelperSpec(t, "ext", []string{"foo.v1"}, "normal")
	if err := m.Reconcile(context.Background(), []Spec{ext}); err == nil {
		t.Fatal("Reconcile before Start succeeded")
	} else if perr := protocolErrOf(t, err); perr.Code != "capability.unavailable" {
		t.Fatalf("Reconcile before Start code = %q", perr.Code)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Reconcile(canceled, []Spec{ext}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reconcile canceled ctx error = %v, want context.Canceled", err)
	}
	// Reconcile into a stopped manager must not launch anything.
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := m.Reconcile(context.Background(), []Spec{ext}); err == nil {
		t.Fatal("Reconcile after Stop succeeded")
	}
}

func TestReconcileContextExpiryLeavesSupervisorAndRemoval(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	slow := externalHelperSpec(t, "slow", []string{"slow.v1"}, "normal", "--start-delay=250ms")
	short, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	err := m.Reconcile(short, []Spec{slow})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Reconcile slow error = %v, want DeadlineExceeded", err)
	}
	// The supervisor continues independently and becomes healthy; a later
	// reconcile update/removal still works.
	waitFor(t, 4*time.Second, "slow external to become healthy", func() bool { return m.Healthy("slow") })
	if got, ok := m.Provider("slow.v1"); !ok || got != "slow" {
		t.Fatalf("Provider(slow.v1) = (%q, %v)", got, ok)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Reconcile(ctx, nil); err != nil {
		t.Fatalf("Reconcile remove slow: %v", err)
	}
	if m.Healthy("slow") {
		t.Fatal("slow plugin still healthy after removal")
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestReconcileConcurrentCallsSerialize(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	a := externalHelperSpec(t, "ext-a", []string{"ca.v1"}, "normal", "--start-delay=80ms")
	b := externalHelperSpec(t, "ext-b", []string{"cb.v1"}, "normal", "--start-delay=80ms")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type outcome struct {
		which string
		err   error
	}
	done := make(chan outcome, 2)
	go func() { done <- outcome{"a", m.Reconcile(ctx, []Spec{a})} }()
	time.Sleep(20 * time.Millisecond)
	go func() { done <- outcome{"b", m.Reconcile(ctx, []Spec{b})} }()
	for i := 0; i < 2; i++ {
		select {
		case o := <-done:
			if o.err != nil {
				t.Fatalf("concurrent Reconcile %s: %v", o.which, o.err)
			}
		case <-ctx.Done():
			t.Fatal("concurrent Reconcile timed out")
		}
	}
	specs := m.ExternalSpecs()
	if len(specs) != 1 || (specs[0].ID != "ext-a" && specs[0].ID != "ext-b") {
		t.Fatalf("final external specs = %+v, want exactly one of ext-a/ext-b", specs)
	}
	winner := specs[0].ID
	if !m.Healthy(winner) || m.Healthy("ext-a") && winner != "ext-a" || m.Healthy("ext-b") && winner != "ext-b" {
		t.Fatalf("unexpected final health: winner=%s healthy(a=%v,b=%v)", winner, m.Healthy("ext-a"), m.Healthy("ext-b"))
	}
}

func TestNormalizeHostAPITokensAndSpecPolicy(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"instances"}, []string{methodHostInstanceRegister, methodHostInstanceUnregister}},
		{[]string{"streams"}, []string{methodHostStreamOpen, methodHostStreamWrite}},
		{[]string{"workspaces"}, []string{methodHostWorkspaceGet, methodHostWorkspaceList}},
		{[]string{"session.get"}, []string{methodHostSessionGet}},
		{[]string{"host.stream.write", "stream.open"}, []string{methodHostStreamOpen, methodHostStreamWrite}},
		{[]string{"stream.write", "instances", "instances"}, []string{methodHostInstanceRegister, methodHostInstanceUnregister, methodHostStreamWrite}},
		{nil, []string{}},
		{[]string{}, []string{}},
	}
	for _, tc := range cases {
		got, err := normalizeHostAPITokens(tc.in)
		if err != nil {
			t.Fatalf("normalizeHostAPITokens(%v): %v", tc.in, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("normalizeHostAPITokens(%v) = %v, want %v", tc.in, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("normalizeHostAPITokens(%v) = %v, want %v", tc.in, got, tc.want)
			}
		}
	}
	for _, bad := range [][]string{{"*"}, {"all"}, {"host.nope"}, {"streams", ""}, {" host.stream.open "}} {
		if _, err := normalizeHostAPITokens(bad); err == nil {
			t.Fatalf("normalizeHostAPITokens(%v) succeeded, want error", bad)
		}
	}
}

func e2eContainsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
