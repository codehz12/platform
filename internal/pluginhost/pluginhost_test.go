package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"platform/internal/config"
	"platform/internal/session"
	"platform/internal/stream"
	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

const helperVersion = "1.0.0"

// ---- 测试基础设施 ----

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func helperSpec(id, capability, mode string, extra ...string) config.PluginSpec {
	args := []string{
		"-test.run=^TestHelperPluginProcess$",
		"--",
		"--mode=" + mode,
		"--plugin-id=" + id,
		"--version=" + helperVersion,
		"--capability=" + capability,
	}
	args = append(args, extra...)
	return config.PluginSpec{
		ID:         id,
		Command:    os.Args[0],
		Args:       args,
		Capability: capability,
		Version:    helperVersion,
	}
}

func testConfig(runtimeDir, stateDir string, specs ...config.PluginSpec) *config.Config {
	plugins := make(map[string]config.PluginSpec, len(specs))
	for _, s := range specs {
		plugins[s.ID] = s
	}
	return &config.Config{
		RuntimeDir: runtimeDir,
		StateDir:   stateDir,
		Plugins:    plugins,
		Limits: config.Limits{
			PluginApplyTimeout: time.Second,
		},
		Timeouts: config.Timeouts{
			ControlRequest:  time.Second,
			PluginHandshake: 10 * time.Second,
			PluginShutdown:  300 * time.Millisecond,
			PluginPing:      time.Second,
		},
	}
}

func newTestManager(t *testing.T, cfg *config.Config, host HostAPI) *Manager {
	t.Helper()
	m := NewManager(cfg, host, discardLogger())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = m.Stop(ctx)
	})
	return m
}

type startStopCloser interface {
	Stop(ctx context.Context) error
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// shortTempDir avoids Linux's ~108-byte Unix socket path limit when a long
// subtest name makes t.TempDir() paths too deep for runtimeDir/plugins/*.sock.
func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("short temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func statusOf(t *testing.T, m *Manager, pluginID string) PluginStatus {
	t.Helper()
	for _, st := range m.Status() {
		if st.PluginID == pluginID {
			return st
		}
	}
	t.Fatalf("status for plugin %q not found in %+v", pluginID, m.Status())
	return PluginStatus{}
}

func protocolErrOf(t *testing.T, err error) *protocol.Error {
	t.Helper()
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe == nil {
		t.Fatalf("expected *protocol.Error, got %T: %v", err, err)
	}
	return pe
}

func processGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	return errors.Is(err, syscall.ESRCH)
}

func waitProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, fmt.Sprintf("process %d to be reaped", pid), func() bool { return processGone(pid) })
}

type markerRecord struct {
	PID      int    `json:"pid"`
	Mode     string `json:"mode"`
	PluginID string `json:"pluginId"`
	DataDir  string `json:"dataDir"`
}

func readMarker(t *testing.T, path string) []markerRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read marker %s: %v", path, err)
	}
	var out []markerRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec markerRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode marker line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// ---- fake HostAPI ----

type hostAPICall struct {
	method     string
	pluginID   string
	capability string
	instanceID string
	streamID   string
	spec       stream.OpenSpec
	out        stream.OutFrame
}

type fakeHostAPI struct {
	mu sync.Mutex

	session        session.Session
	calls          []hostAPICall
	streamOpenID   string
	streamWriteSeq uint64
	methodErrors   map[string]error
	blockStream    chan struct{}
	streamBlocked  chan struct{}
}

var _ HostAPI = (*fakeHostAPI)(nil)

func newFakeHostAPI() *fakeHostAPI {
	return &fakeHostAPI{
		session:        session.Session{ID: "s-test", CreatedAtMs: 1, SchemaVersion: session.SchemaVersion},
		streamOpenID:   "st-host",
		streamWriteSeq: 77,
		methodErrors:   make(map[string]error),
	}
}

func (h *fakeHostAPI) setError(method string, err error) {
	h.mu.Lock()
	h.methodErrors[method] = err
	h.mu.Unlock()
}

func (h *fakeHostAPI) setBlockStream(block, blocked chan struct{}) {
	h.mu.Lock()
	h.blockStream = block
	h.streamBlocked = blocked
	h.mu.Unlock()
}

func (h *fakeHostAPI) callsSnapshot() []hostAPICall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]hostAPICall, len(h.calls))
	copy(out, h.calls)
	return out
}

func (h *fakeHostAPI) SessionGet(pluginID string) (session.Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, hostAPICall{method: "session.get", pluginID: pluginID})
	if err := h.methodErrors["session.get"]; err != nil {
		return session.Session{}, err
	}
	return h.session, nil
}

func (h *fakeHostAPI) InstanceRegister(pluginID, capability, instanceID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, hostAPICall{method: "instance.register", pluginID: pluginID, capability: capability, instanceID: instanceID})
	return h.methodErrors["instance.register"]
}

func (h *fakeHostAPI) InstanceUnregister(pluginID, instanceID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, hostAPICall{method: "instance.unregister", pluginID: pluginID, instanceID: instanceID})
	return h.methodErrors["instance.unregister"]
}

func (h *fakeHostAPI) StreamOpen(pluginID string, spec stream.OpenSpec) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, hostAPICall{method: "stream.open", pluginID: pluginID, spec: spec})
	if err := h.methodErrors["stream.open"]; err != nil {
		return "", err
	}
	return h.streamOpenID, nil
}

func (h *fakeHostAPI) StreamWrite(ctx context.Context, pluginID, streamID string, f stream.OutFrame) (uint64, error) {
	h.mu.Lock()
	call := hostAPICall{method: "stream.write", pluginID: pluginID, streamID: streamID, out: f}
	call.out.Payload = append([]byte(nil), f.Payload...)
	h.calls = append(h.calls, call)
	err := h.methodErrors["stream.write"]
	seq := h.streamWriteSeq
	block := h.blockStream
	blocked := h.streamBlocked
	h.mu.Unlock()

	if block != nil && streamID == "st-block" {
		if blocked != nil {
			select {
			case blocked <- struct{}{}:
			default:
			}
		}
		select {
		case <-block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if err != nil {
		return 0, err
	}
	return seq, nil
}

// ---- 测试 ----

func TestManagerStartHealthyCallStatus(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"),
		helperSpec("fs", "fs.v1", "normal"),
	)
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for _, id := range []string{"pty", "fs"} {
		if !m.Healthy(id) {
			t.Fatalf("plugin %s not healthy after Start", id)
		}
	}
	if got, want := m.Capabilities(), []string{"fs.v1", "pty.v1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Capabilities() = %v, want %v", got, want)
	}
	status := m.Status()
	if len(status) != 2 {
		t.Fatalf("Status() returned %d plugins, want 2", len(status))
	}
	for _, st := range status {
		if !st.Healthy || st.Failed || st.Disabled || st.Restarting || st.Code != "" || st.Error != "" {
			t.Errorf("healthy status = %+v", st)
		}
		if len(st.Capabilities) != 1 {
			t.Errorf("healthy capabilities = %v", st.Capabilities)
		}
	}
	if st := statusOf(t, m, "pty"); st.Capabilities[0] != "pty.v1" {
		t.Errorf("pty capabilities = %v", st.Capabilities)
	}
	// 运行目录/数据目录 0700、socket 0600。
	if info, err := os.Stat(filepath.Join(root, "run", "plugins")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("runtime plugins dir = (%v, %v), want 0700", info, err)
	}
	if info, err := os.Stat(filepath.Join(root, "run", "plugins", "pty.sock")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("plugin socket = (%v, %v), want 0600", info, err)
	}
	if info, err := os.Stat(filepath.Join(root, "state", "plugins", "pty")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("plugin data dir = (%v, %v), want 0700", info, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 请求字段与数字精度（UseNumber）透传。
	res, err := m.Call(ctx, "pty", PluginRequest{
		SessionID:      "s-test",
		Capability:     "pty.v1",
		Op:             "echo",
		InstanceID:     "i-1",
		ViewID:         "v-1",
		Target:         "t-1",
		IdempotencyKey: "k-1",
		Params:         map[string]any{"n": int64(9007199254740993)},
		Payload:        []byte("in"),
	})
	if err != nil {
		t.Fatalf("Call echo: %v", err)
	}
	if res.Error != nil {
		t.Fatalf("Call echo returned plugin error: %+v", res.Error)
	}
	if res.Result["sessionId"] != "s-test" || res.Result["capability"] != "pty.v1" || res.Result["op"] != "echo" ||
		res.Result["instanceId"] != "i-1" || res.Result["viewId"] != "v-1" || res.Result["target"] != "t-1" || res.Result["idempotencyKey"] != "k-1" {
		t.Fatalf("echo result envelope mismatch: %v", res.Result)
	}
	params, ok := res.Result["params"].(map[string]any)
	if !ok {
		t.Fatalf("echo params = %T", res.Result["params"])
	}
	n, ok := params["n"].(json.Number)
	if !ok || string(n) != "9007199254740993" {
		t.Fatalf("echo params n = %#v, want json.Number 9007199254740993", params["n"])
	}

	// 二进制 payload。
	payload := []byte{0, 1, 2, 255}
	res, err = m.Call(ctx, "fs", PluginRequest{
		SessionID: "s-test", Capability: "fs.v1", Op: "echo-payload", Payload: payload,
	})
	if err != nil || res.Error != nil {
		t.Fatalf("Call echo-payload = (%+v, %v)", res, err)
	}
	if string(res.Payload) != string(payload) {
		t.Fatalf("echo-payload payload = %v, want %v", res.Payload, payload)
	}
	if got := res.Result["len"]; got == nil || string(got.(json.Number)) != "4" {
		t.Fatalf("echo-payload len = %#v", got)
	}

	// 空结果对象。
	res, err = m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "empty"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call empty = (%+v, %v)", res, err)
	}
	if res.Result == nil || len(res.Result) != 0 {
		t.Fatalf("empty result = %#v, want non-nil empty map", res.Result)
	}

	// 插件能力错误：Result.Error 透传，err 为 nil。
	res, err = m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "cap-error"})
	if err != nil {
		t.Fatalf("Call cap-error returned local error: %v", err)
	}
	if res.Error == nil || res.Error.Code != "pty.invalid_size" || !res.Error.Retryable || res.Error.Message == "" {
		t.Fatalf("cap-error = %+v", res.Error)
	}

	// 非协议错误 → internal，且不泄露内部细节。
	res, err = m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "plain-error"})
	if err != nil {
		t.Fatalf("Call plain-error returned local error: %v", err)
	}
	if res.Error == nil || res.Error.Code != "internal" {
		t.Fatalf("plain-error = %+v", res.Error)
	}
	if strings.Contains(res.Error.Message, "secret") || strings.Contains(res.Error.Message, "/home/") {
		t.Fatalf("plain-error leaked detail: %q", res.Error.Message)
	}

	// Stop 正常关闭不触发 OnPluginDown。
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(pluginID string, cause *protocol.Error) { hookCount.Add(1) }})

	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for _, id := range []string{"pty", "fs"} {
		if m.Healthy(id) {
			t.Errorf("plugin %s still healthy after Stop", id)
		}
		st := statusOf(t, m, id)
		if st.Healthy || st.Restarting || st.Disabled || st.Failed || st.Code != "capability.unavailable" {
			t.Errorf("status after Stop = %+v", st)
		}
	}
	if got := m.Capabilities(); len(got) != 0 {
		t.Errorf("Capabilities after Stop = %v", got)
	}
	if _, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"}); err == nil {
		t.Fatal("Call after Stop should fail")
	} else if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" {
		t.Errorf("Call after Stop code = %q", pe.Code)
	}
	time.Sleep(50 * time.Millisecond)
	if got := hookCount.Load(); got != 0 {
		t.Errorf("OnPluginDown called %d times during graceful Stop, want 0", got)
	}
}

func TestManagerHostAPICallbacksAndBackpressure(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "host"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call host = (%+v, %v)", res, err)
	}
	if res.Result["sessionId"] != "s-test" || res.Result["workspaceRoot"] != nil || res.Result["streamId"] != "st-host" {
		t.Fatalf("host result = %v", res.Result)
	}
	if got := res.Result["seq"]; got == nil || string(got.(json.Number)) != "77" {
		t.Fatalf("host result seq = %#v", res.Result["seq"])
	}

	calls := host.callsSnapshot()
	wantMethods := []string{"session.get", "instance.register", "stream.open", "stream.write", "instance.unregister"}
	if len(calls) != len(wantMethods) {
		t.Fatalf("HostAPI calls = %d, want %d: %+v", len(calls), len(wantMethods), calls)
	}
	for i, want := range wantMethods {
		if calls[i].method != want {
			t.Errorf("HostAPI call[%d] = %q, want %q", i, calls[i].method, want)
		}
		if calls[i].pluginID != "pty" {
			t.Errorf("HostAPI call[%d] pluginID = %q, want pty", i, calls[i].pluginID)
		}
	}
	if calls[1].capability != "pty.v1" || calls[1].instanceID != "i-host" {
		t.Errorf("register call = %+v", calls[1])
	}
	spec := calls[2].spec
	if spec.PluginID != "pty" || spec.Capability != "pty.v1" || spec.InstanceID != "i-host" ||
		spec.Direction != protocol.DirectionServerToClient || spec.Content != "pty.output" || spec.RetentionBytes != 2048 {
		t.Errorf("stream.open spec = %+v", spec)
	}
	write := calls[3]
	if write.streamID != "st-host" || write.out.Mode != protocol.ModeDelta || write.out.Content != "pty.output" ||
		write.out.Digest != "digest-1" || string(write.out.Payload) != string([]byte{1, 2, 3}) {
		t.Errorf("stream.write = %+v", write)
	}
	if calls[4].instanceID != "i-host" {
		t.Errorf("unregister call = %+v", calls[4])
	}

	// Host API 远端错误码经 pluginHandler → rpc.Error → hostClient 后保留为 *pluginkit.Error。
	host.setError("stream.write", protocol.NewError("stream.closed", "stream is closed", true))
	res, err = m.Call(ctx, "pty", PluginRequest{
		SessionID: "s-test", Capability: "pty.v1", Op: "host-error",
		Params: map[string]any{"streamId": "st-closed"},
	})
	if err != nil || res.Error != nil {
		t.Fatalf("Call host-error = (%+v, %v)", res, err)
	}
	if res.Result["code"] != "stream.closed" || res.Result["retryable"] != true {
		t.Fatalf("host-error result = %v (want preserved stream.closed)", res.Result)
	}
	host.setError("stream.write", nil)

	// host.stream.write 背压阻塞期间，读写循环仍能处理其它双向请求。
	block := make(chan struct{})
	blocked := make(chan struct{}, 1)
	host.setBlockStream(block, blocked)

	blockedResult := make(chan error, 1)
	go func() {
		_, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "host-block"})
		blockedResult <- err
	}()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("host.stream.write did not reach the blocking HostAPI")
	}

	echoCtx, echoCancel := context.WithTimeout(context.Background(), time.Second)
	defer echoCancel()
	res, err = m.Call(echoCtx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call echo while host.stream.write blocked = (%+v, %v)", res, err)
	}
	close(block)
	select {
	case err := <-blockedResult:
		if err != nil {
			t.Fatalf("blocked host-block call failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked host-block call did not complete after release")
	}
	if !m.Healthy("pty") {
		t.Fatal("plugin became unhealthy after blocked host.stream.write")
	}
}

func TestManagerApplySuccessErrorTimeout(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"))
	cfg.Limits.PluginApplyTimeout = 80 * time.Millisecond
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 15 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    5,
	})
	hookCh := make(chan *protocol.Error, 4)
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(pluginID string, cause *protocol.Error) {
		hookCount.Add(1)
		hookCh <- cause
	}})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 成功应用；payload/seq/mode 原样交给插件。
	in := stream.InFrame{StreamID: "st-1", Seq: 5, Mode: protocol.ModeDelta, Content: "fs.chunk", Digest: "d", Payload: []byte{1, 2, 3}}
	if err := m.Apply(ctx, "pty", "st-1", 5, in); err != nil {
		t.Fatalf("Apply success: %v", err)
	}
	res, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "last-apply"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call last-apply = (%+v, %v)", res, err)
	}
	if res.Result["present"] != true || res.Result["streamId"] != "st-1" || res.Result["mode"] != "delta" ||
		res.Result["content"] != "fs.chunk" || res.Result["digest"] != "d" || res.Result["payload"] != string([]byte{1, 2, 3}) {
		t.Fatalf("last-apply = %v", res.Result)
	}
	if got := res.Result["seq"]; got == nil || string(got.(json.Number)) != "5" {
		t.Fatalf("last-apply seq = %#v", res.Result["seq"])
	}

	// 插件返回的 apply 错误转换为 *protocol.Error，不重启插件。
	err = m.Apply(ctx, "pty", "apply-error", 6, stream.InFrame{Mode: protocol.ModeDelta, Payload: []byte("x")})
	pe := protocolErrOf(t, err)
	if pe.Code != "fs.invalid_argument" {
		t.Fatalf("apply remote error code = %q", pe.Code)
	}
	if !m.Healthy("pty") {
		t.Fatal("plugin became unhealthy after remote apply error")
	}
	if got := hookCount.Load(); got != 0 {
		t.Fatalf("OnPluginDown called %d times after remote apply error", got)
	}

	// 调用方取消不视为插件故障。
	canceled, cancelCall := context.WithCancel(context.Background())
	cancelCall()
	err = m.Apply(canceled, "pty", "st-1", 7, stream.InFrame{Mode: protocol.ModeDelta})
	if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" || pe.Details["reason"] != "canceled" {
		t.Fatalf("canceled apply = %+v", pe)
	}
	if !m.Healthy("pty") {
		t.Fatal("plugin became unhealthy after caller-canceled apply")
	}

	// apply 超时：插件不健康处理（终止并重启），返回 capability.unavailable/timeout。
	err = m.Apply(ctx, "pty", "apply-hang", 8, stream.InFrame{Mode: protocol.ModeDelta, Payload: []byte("hang")})
	pe = protocolErrOf(t, err)
	if pe.Code != "capability.unavailable" || pe.Details["reason"] != "timeout" {
		t.Fatalf("apply timeout error = %+v", pe)
	}
	var hookCause *protocol.Error
	select {
	case hookCause = <-hookCh:
	case <-time.After(3 * time.Second):
		t.Fatal("OnPluginDown was not called after apply timeout")
	}
	if hookCause.Code != "capability.unavailable" || hookCause.Details["reason"] != "timeout" {
		t.Fatalf("apply timeout hook cause = %+v", hookCause)
	}
	waitFor(t, 3*time.Second, "plugin pty to recover after apply timeout", func() bool { return m.Healthy("pty") })
	res, err = m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call after apply-timeout restart = (%+v, %v)", res, err)
	}
	if got := hookCount.Load(); got != 1 {
		t.Fatalf("OnPluginDown calls after one apply timeout = %d, want 1", got)
	}
}

func TestManagerStreamClosedNotice(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "raw-notice"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	m.StreamClosed("pty", "st-9")
	waitFor(t, 3*time.Second, "plugin to receive plugin.stream.closed notice", func() bool {
		res, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "notices"})
		if err != nil || res.Error != nil {
			return false
		}
		list, _ := res.Result["notices"].([]any)
		for _, item := range list {
			if s, ok := item.(string); ok && s == "st-9" {
				return true
			}
		}
		return false
	})

	// 未知插件/不健康插件的通知被忽略且不阻塞。
	m.StreamClosed("nope", "st-1")
	m.StreamClosed("", "st-1")
	if !m.Healthy("pty") {
		t.Fatal("plugin not healthy after StreamClosed notification")
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerCrashRestartAndHook(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    3,
	})
	type downEvent struct {
		pluginID string
		cause    *protocol.Error
	}
	hookCh := make(chan downEvent, 4)
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(pluginID string, cause *protocol.Error) {
		hookCount.Add(1)
		hookCh <- downEvent{pluginID: pluginID, cause: cause}
	}})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 触发插件进程崩溃：本地 RPC 请求以本地错误返回。
	_, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "crash"})
	if err == nil {
		t.Fatal("Call crash returned nil error")
	}
	if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" {
		t.Fatalf("crash call code = %q", pe.Code)
	}

	var ev downEvent
	select {
	case ev = <-hookCh:
	case <-time.After(3 * time.Second):
		t.Fatal("OnPluginDown was not called after plugin crash")
	}
	if ev.pluginID != "pty" {
		t.Fatalf("hook pluginID = %q", ev.pluginID)
	}
	if ev.cause == nil || ev.cause.Code != "capability.unavailable" || ev.cause.Details["reason"] == "" {
		t.Fatalf("hook cause = %+v", ev.cause)
	}

	// 宿主按退避重启插件并恢复健康。
	waitFor(t, 3*time.Second, "plugin pty to restart after crash", func() bool { return m.Healthy("pty") })
	waitFor(t, 3*time.Second, "second plugin process to start", func() bool { return len(readMarker(t, marker)) >= 2 })
	res, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call after crash restart = (%+v, %v)", res, err)
	}
	if got := hookCount.Load(); got != 1 {
		t.Fatalf("OnPluginDown calls after one crash = %d, want 1", got)
	}
	if st := statusOf(t, m, "pty"); !st.Healthy || st.Failed || st.Disabled {
		t.Fatalf("status after restart = %+v", st)
	}

	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if got := hookCount.Load(); got != 1 {
		t.Fatalf("OnPluginDown calls after graceful Stop = %d, want 1", got)
	}
	if got := len(readMarker(t, marker)); got != 2 {
		t.Fatalf("plugin launches = %d, want 2 (initial + one restart)", got)
	}
}

func TestManagerFailureThresholdStopsRestart(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "exit", "--marker="+marker))
	cfg.Timeouts.PluginHandshake = time.Second
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    3,
	})
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(string, *protocol.Error) { hookCount.Add(1) }})

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v (single plugin launch failure must not fail Start)", err)
	}
	waitFor(t, 3*time.Second, "plugin to be marked failed after 3 failed launches", func() bool {
		return statusOf(t, m, "pty").Failed
	})
	st := statusOf(t, m, "pty")
	if st.Healthy || st.Disabled || st.Restarting || st.Code != "capability.unavailable" {
		t.Fatalf("failed status = %+v", st)
	}
	if st.Error == "" {
		t.Fatal("failed status should carry a diagnostic error")
	}
	// 达到阈值后不再继续启动新进程。
	time.Sleep(150 * time.Millisecond)
	if got := len(readMarker(t, marker)); got != 3 {
		t.Fatalf("plugin launches = %d, want 3 (threshold)", got)
	}
	if st := statusOf(t, m, "pty"); !st.Failed {
		t.Fatalf("status changed after failed threshold: %+v", st)
	}
	if got := hookCount.Load(); got != 0 {
		t.Fatalf("OnPluginDown called %d times for never-healthy plugin, want 0", got)
	}
	_, err := m.Call(context.Background(), "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"})
	if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" {
		t.Fatalf("Call failed plugin code = %q", pe.Code)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerCrashLoopStopsAfterFailureThreshold(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     30 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    3,
	})
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(string, *protocol.Error) { hookCount.Add(1) }})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for i := 1; i <= 3; i++ {
		if _, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "crash"}); err == nil {
			t.Fatalf("crash #%d returned nil error", i)
		}
		if i < 3 {
			wantLaunches := i + 1
			waitFor(t, 3*time.Second, fmt.Sprintf("restart after crash #%d", i), func() bool {
				return len(readMarker(t, marker)) >= wantLaunches && m.Healthy("pty")
			})
			continue
		}
		waitFor(t, 3*time.Second, "plugin to be marked failed after crash loop", func() bool {
			return statusOf(t, m, "pty").Failed
		})
	}
	waitFor(t, 3*time.Second, "3 OnPluginDown calls", func() bool { return hookCount.Load() == 3 })
	// 达到阈值后不再重启：初始 + 前两次崩溃后的重启 = 3 个进程。
	time.Sleep(120 * time.Millisecond)
	if got := len(readMarker(t, marker)); got != 3 {
		t.Fatalf("plugin launches = %d, want 3", got)
	}
	st := statusOf(t, m, "pty")
	if st.Healthy || !st.Failed || st.Disabled || st.Code != "capability.unavailable" {
		t.Fatalf("status after crash loop = %+v", st)
	}
	if got := hookCount.Load(); got != 3 {
		t.Fatalf("OnPluginDown calls = %d, want 3", got)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerHandshakeMismatchDisablesAndContinues(t *testing.T) {
	cases := []struct {
		name        string
		mode        string
		extra       []string
		wantContain []string
	}{
		{
			name:        "plugin id mismatch",
			mode:        "normal",
			extra:       []string{"--plugin-id=other"},
			wantContain: []string{"pluginId mismatch", "expected", "other"},
		},
		{
			name:        "version mismatch",
			mode:        "normal",
			extra:       []string{"--version=9.9.9"},
			wantContain: []string{"version mismatch", helperVersion, "9.9.9"},
		},
		{
			name:        "capability mismatch",
			mode:        "normal",
			extra:       []string{"--capability=fs.v1"},
			wantContain: []string{"capability mismatch", "pty.v1", "fs.v1"},
		},
		{
			name:        "protocol version mismatch",
			mode:        "raw-v2",
			wantContain: []string{"protocol", "expected", "2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			marker := filepath.Join(root, "marker.jsonl")
			extra := append([]string{"--marker=" + marker}, tc.extra...)
			// The long subtest name plus socket path can exceed the Unix
			// socket path limit on CI; keep only runtime dir short.
			runtimeDir := shortTempDir(t, "ph-")
			cfg := testConfig(runtimeDir, filepath.Join(root, "state"),
				helperSpec("pty", "pty.v1", tc.mode, extra...),
				helperSpec("fs", "fs.v1", "normal"),
			)
			host := newFakeHostAPI()
			m := newTestManager(t, cfg, host)
			// Slow CI runners can make a sibling plugin's first handshake time
			// out while the deliberately incompatible plugin is starting.
			// Retry quickly so this test verifies isolation rather than runner speed.
			m.SetRetryPolicy(RetryPolicy{
				InitialBackoff: 100 * time.Millisecond,
				MaxBackoff:     time.Second,
				FailureWindow:  time.Minute,
				MaxFailures:    50,
			})

			if err := m.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			// Start waits for each plugin's first outcome. A healthy plugin may
			// briefly report an initial failure and recover via its retry loop
			// under slow CI scheduling; wait for the recovered state before
			// asserting the other plugin was not affected by the mismatch.
			deadline := time.Now().Add(15 * time.Second)
			for !m.Healthy("fs") && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if !m.Healthy("fs") {
				t.Fatalf("other plugin fs not healthy; statuses=%+v", m.Status())
			}
			st := statusOf(t, m, "pty")
			if st.Healthy || !st.Disabled || !st.Failed || st.Code != "capability.version" {
				t.Fatalf("mismatched plugin status = %+v", st)
			}
			for _, want := range tc.wantContain {
				if !strings.Contains(st.Error, want) {
					t.Errorf("status error %q does not contain %q", st.Error, want)
				}
			}
			if got, want := m.Capabilities(), []string{"fs.v1"}; !reflect.DeepEqual(got, want) {
				t.Errorf("Capabilities = %v, want %v", got, want)
			}
			// 握手不匹配的插件进程必须被终止并回收。
			records := readMarker(t, marker)
			if len(records) == 1 {
				waitProcessGone(t, records[0].PID, 2*time.Second)
			} else {
				t.Errorf("marker records = %+v, want one launch", records)
			}
			// 禁用后不自动重启。
			time.Sleep(80 * time.Millisecond)
			if got := len(readMarker(t, marker)); got != 1 {
				t.Errorf("disabled plugin launches = %d, want 1 (no restart)", got)
			}
			if st := statusOf(t, m, "pty"); !st.Disabled {
				t.Errorf("disabled plugin status changed: %+v", st)
			}

			_, err := m.Call(context.Background(), "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"})
			if pe := protocolErrOf(t, err); pe.Code != "capability.version" {
				t.Errorf("Call disabled plugin code = %q, want capability.version", pe.Code)
			}
			res, err := m.Call(context.Background(), "fs", PluginRequest{SessionID: "s-test", Capability: "fs.v1", Op: "echo"})
			if err != nil || res.Error != nil {
				t.Errorf("Call other plugin fs failed: (%+v, %v)", res, err)
			}
		})
	}
}

func TestManagerStartContinuesWhenCommandMissing(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		config.PluginSpec{
			ID:         "pty",
			Command:    filepath.Join(root, "missing-platform-pty"),
			Capability: "pty.v1",
			Version:    helperVersion,
		},
		helperSpec("fs", "fs.v1", "normal"),
	)
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 15 * time.Millisecond,
		MaxBackoff:     30 * time.Millisecond,
		FailureWindow:  time.Minute,
		MaxFailures:    10000,
	})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !m.Healthy("fs") {
		t.Fatal("fs should be healthy even though pty command is missing")
	}
	st := statusOf(t, m, "pty")
	if st.Healthy || st.Failed || st.Disabled || !st.Restarting || st.Code != "capability.unavailable" {
		t.Fatalf("missing-command plugin status = %+v", st)
	}
	if st.Error == "" {
		t.Fatal("missing-command status should carry an error")
	}
	if _, err := m.Call(context.Background(), "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"}); err == nil {
		t.Fatal("Call missing-command plugin should fail")
	} else if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" {
		t.Fatalf("Call missing-command plugin code = %q", pe.Code)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerStopGracefulAndIdempotent(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	runtimeDir := filepath.Join(root, "run")
	cfg := testConfig(runtimeDir, filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 300 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(string, *protocol.Error) { hookCount.Add(1) }})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	records := readMarker(t, marker)
	if len(records) != 1 || records[0].PID <= 0 {
		t.Fatalf("marker records = %+v", records)
	}
	pid := records[0].PID

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("graceful Stop took %s", elapsed)
	}
	waitProcessGone(t, pid, 2*time.Second)
	socketPath := filepath.Join(runtimeDir, "plugins", "pty.sock")
	if _, err := os.Lstat(socketPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket still exists after Stop: %v", err)
	}
	if m.Healthy("pty") {
		t.Fatal("plugin still healthy after Stop")
	}
	if got := m.Capabilities(); len(got) != 0 {
		t.Fatalf("Capabilities after Stop = %v", got)
	}
	st := statusOf(t, m, "pty")
	if st.Healthy || st.Failed || st.Disabled || st.Restarting || st.Code != "capability.unavailable" {
		t.Fatalf("status after Stop = %+v", st)
	}
	if got := hookCount.Load(); got != 0 {
		t.Fatalf("OnPluginDown calls after graceful Stop = %d, want 0", got)
	}
	// 重复 Stop 幂等。
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := m.Stop(ctx2); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 1 {
		t.Fatalf("plugin launches after Stop = %d, want 1", got)
	}
}

func TestManagerStopForcesKill(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	runtimeDir := filepath.Join(root, "run")
	cfg := testConfig(runtimeDir, filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "hang", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 80 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	var hookCount atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(string, *protocol.Error) { hookCount.Add(1) }})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	records := readMarker(t, marker)
	if len(records) != 1 || records[0].PID <= 0 {
		t.Fatalf("marker records = %+v", records)
	}
	pid := records[0].PID

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Errorf("forced Stop took %s, expected prompt SIGKILL escalation", elapsed)
	}
	if elapsed < 100*time.Millisecond {
		t.Errorf("Stop returned after %s without waiting for shutdown timeouts", elapsed)
	}
	waitProcessGone(t, pid, 2*time.Second)
	socketPath := filepath.Join(runtimeDir, "plugins", "pty.sock")
	if _, err := os.Lstat(socketPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket still exists after forced Stop: %v", err)
	}
	if got := hookCount.Load(); got != 0 {
		t.Fatalf("OnPluginDown calls after forced Stop = %d, want 0", got)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

func TestManagerStopRespectsContextCancellation(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "hang", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 2 * time.Second
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	records := readMarker(t, marker)
	if len(records) != 1 || records[0].PID <= 0 {
		t.Fatalf("marker records = %+v", records)
	}
	pid := records[0].PID

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	err := m.Stop(ctx)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop with expired ctx = %v, want context.DeadlineExceeded", err)
	}
	waitProcessGone(t, pid, 2*time.Second)
	if m.Healthy("pty") {
		t.Fatal("plugin still healthy after cancelled Stop")
	}
	// 已停止后再次调用返回首次结果，不 panic。
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err2 := m.Stop(ctx2); !errors.Is(err2, context.DeadlineExceeded) {
		t.Fatalf("second Stop = %v, want stored context.DeadlineExceeded", err2)
	}
}

func TestManagerPingTimeoutTriggersDown(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "raw-ignore-ping"))
	cfg.Timeouts.PluginPing = 60 * time.Millisecond
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    1000,
	})
	causeCh := make(chan *protocol.Error, 4)
	m.SetHooks(Hooks{OnPluginDown: func(pluginID string, cause *protocol.Error) { causeCh <- cause }})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !m.Healthy("pty") {
		t.Fatal("raw plugin should be healthy after handshake")
	}
	var cause *protocol.Error
	select {
	case cause = <-causeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("OnPluginDown was not called after ping timeout")
	}
	if cause == nil || cause.Code != "capability.unavailable" || cause.Details["reason"] != "ping_timeout" {
		t.Fatalf("ping timeout cause = %+v", cause)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerDataDirPreparer(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 15 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    5,
	})

	customRoot := filepath.Join(root, "custom-data")
	var prepMu sync.Mutex
	var prepared []string
	m.SetDataDirPreparer(func(pluginID string) (string, error) {
		prepMu.Lock()
		prepared = append(prepared, pluginID)
		prepMu.Unlock()
		dir := filepath.Join(customRoot, pluginID)
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		return dir, nil
	})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	records := readMarker(t, marker)
	if len(records) != 1 {
		t.Fatalf("marker records = %+v", records)
	}
	wantDir := filepath.Join(customRoot, "pty")
	if records[0].DataDir != wantDir {
		t.Fatalf("plugin data dir = %q, want %q", records[0].DataDir, wantDir)
	}
	prepMu.Lock()
	if len(prepared) != 1 || prepared[0] != "pty" {
		t.Fatalf("preparer calls = %v, want [pty]", prepared)
	}
	prepMu.Unlock()

	// 崩溃重启前再次调用 preparer（数据目录被清空重建）。
	if _, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "crash"}); err == nil {
		t.Fatal("Call crash returned nil error")
	}
	waitFor(t, 3*time.Second, "plugin to restart after crash with preparer", func() bool {
		return len(readMarker(t, marker)) >= 2 && m.Healthy("pty")
	})
	prepMu.Lock()
	if len(prepared) != 2 || prepared[1] != "pty" {
		t.Fatalf("preparer calls after restart = %v, want [pty pty]", prepared)
	}
	prepMu.Unlock()
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestManagerStartCanceledContext(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"))
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start(canceled) = %v, want context.Canceled", err)
	}
	if m.Healthy("pty") {
		t.Fatal("plugin reported healthy after canceled Start")
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after canceled Start: %v", err)
	}
}

func TestManagerNoGoroutineLeak(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal"),
		helperSpec("fs", "fs.v1", "normal"))
	host := newFakeHostAPI()
	m := NewManager(cfg, host, discardLogger())

	baseline := runtime.NumGoroutine()
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitFor(t, 3*time.Second, "goroutines to return to baseline after Stop", func() bool {
		return runtime.NumGoroutine() <= baseline+4
	})
}

func TestDecodePluginResult(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantLen int
		wantErr bool
	}{
		{name: "empty", raw: "", wantLen: 0},
		{name: "null", raw: "null", wantLen: 0},
		{name: "object", raw: `{"ok":true}`, wantLen: 1},
		{name: "array", raw: `[1,2]`, wantErr: true},
		{name: "string", raw: `"x"`, wantErr: true},
		{name: "trailing", raw: `{"ok":true} {"x":1}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodePluginResult(json.RawMessage(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("decodePluginResult(%q) = %v, want error", tc.raw, got)
				}
				if pe := protocolErrOf(t, err); pe.Code != "internal" {
					t.Fatalf("decodePluginResult error code = %q", pe.Code)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodePluginResult(%q) error = %v", tc.raw, err)
			}
			if got == nil || len(got) != tc.wantLen {
				t.Fatalf("decodePluginResult(%q) = %#v (nil=%v), want len %d", tc.raw, got, got == nil, tc.wantLen)
			}
		})
	}

	obj, err := decodePluginResult(json.RawMessage(`{"n":9007199254740993,"nested":{"x":2}}`))
	if err != nil {
		t.Fatalf("decodePluginResult: %v", err)
	}
	if n, ok := obj["n"].(json.Number); !ok || string(n) != "9007199254740993" {
		t.Fatalf("decodePluginResult n = %#v, want json.Number", obj["n"])
	}
}

func TestPluginHandlerDispatchAndErrors(t *testing.T) {
	host := newFakeHostAPI()
	h := &pluginHandler{host: host, pluginID: "pty"}
	ctx := context.Background()

	raw, _, err := h.HandleRequest(ctx, "host.session.get", nil, nil)
	if err != nil {
		t.Fatalf("host.session.get: %v", err)
	}
	var sess struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &sess); err != nil || sess.SessionID != "s-test" {
		t.Fatalf("host.session.get result = %s (err %v)", raw, err)
	}
	if strings.Contains(string(raw), "workspaceRoot") {
		t.Fatalf("host.session.get must not expose workspaceRoot: %s", raw)
	}

	raw, _, err = h.HandleRequest(ctx, "host.instance.register", json.RawMessage(`{"capability":"pty.v1","instanceId":"i-1"}`), nil)
	if err != nil {
		t.Fatalf("host.instance.register: %v", err)
	}
	if string(raw) != "{}" {
		t.Fatalf("host.instance.register result = %s", raw)
	}

	if _, _, err := h.HandleRequest(ctx, "host.instance.register", json.RawMessage(`{"capability":1}`), nil); err == nil {
		t.Fatal("bad Host API params should fail")
	} else if re := rpcErrOf(t, err); re.Code != "protocol.bad_frame" {
		t.Fatalf("bad Host API params code = %q", re.Code)
	}
	if _, _, err := h.HandleRequest(ctx, "host.unknown", nil, nil); err == nil {
		t.Fatal("unknown Host API method should fail")
	} else if re := rpcErrOf(t, err); re.Code != "protocol.unsupported" {
		t.Fatalf("unknown Host API method code = %q", re.Code)
	}

	// HostAPI 错误保留 code。
	host.setError("instance.register", protocol.NewError("instance.exists", "already registered", false))
	_, _, err = h.HandleRequest(ctx, "host.instance.register", json.RawMessage(`{"capability":"pty.v1","instanceId":"i-1"}`), nil)
	if re := rpcErrOf(t, err); re.Code != "instance.exists" {
		t.Fatalf("HostAPI error code = %q, want instance.exists", re.Code)
	}

	if err := h.HandleNotice(ctx, "plugin.note", nil); err == nil {
		t.Fatal("HandleNotice should return an explicit unsupported error")
	}
}

func rpcErrOf(t *testing.T, err error) *rpc.Error {
	t.Helper()
	var re *rpc.Error
	if !errors.As(err, &re) || re == nil {
		t.Fatalf("expected *rpc.Error, got %T: %v", err, err)
	}
	return re
}

// 编译期确认辅助接口未漂移。
var _ startStopCloser = (*Manager)(nil)
