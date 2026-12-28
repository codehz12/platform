package pluginkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

// ---- 测试用插件 ----

type testPlugin struct {
	id      string
	version string
	caps    []string

	initFn     func(context.Context, Host) error
	handleFn   func(context.Context, Request) (Result, error)
	applyFn    func(context.Context, ApplyFrame) error
	shutdownFn func(context.Context) error

	shutdownCalls atomic.Int32
}

func (p *testPlugin) PluginID() string       { return p.id }
func (p *testPlugin) Version() string        { return p.version }
func (p *testPlugin) Capabilities() []string { return p.caps }
func (p *testPlugin) Init(ctx context.Context, host Host) error {
	if p.initFn != nil {
		return p.initFn(ctx, host)
	}
	return nil
}
func (p *testPlugin) HandleRequest(ctx context.Context, req Request) (Result, error) {
	if p.handleFn != nil {
		return p.handleFn(ctx, req)
	}
	return Result{}, nil
}
func (p *testPlugin) Apply(ctx context.Context, frame ApplyFrame) error {
	if p.applyFn != nil {
		return p.applyFn(ctx, frame)
	}
	return nil
}
func (p *testPlugin) Shutdown(ctx context.Context) error {
	p.shutdownCalls.Add(1)
	if p.shutdownFn != nil {
		return p.shutdownFn(ctx)
	}
	return nil
}

func newTestPlugin() *testPlugin {
	return &testPlugin{id: "pty", version: "1.0.0", caps: []string{"pty.v1"}}
}

// ---- 测试用内核侧 rpc.Handler ----

type hostCall struct {
	method  string
	params  json.RawMessage
	payload []byte
}

type testHostHandler struct {
	mu sync.Mutex

	calls        []hostCall
	sessionID    string
	workspace    string
	streamID     string
	seq          uint64
	methodErrors map[string]error
	notices      []string
}

func (h *testHostHandler) setError(method string, err error) {
	h.mu.Lock()
	if h.methodErrors == nil {
		h.methodErrors = make(map[string]error)
	}
	h.methodErrors[method] = err
	h.mu.Unlock()
}

func (h *testHostHandler) recordedCalls() []hostCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]hostCall, len(h.calls))
	copy(out, h.calls)
	return out
}

func (h *testHostHandler) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, hostCall{method: method, params: append(json.RawMessage(nil), params...), payload: append([]byte(nil), payload...)})
	if err := h.methodErrors[method]; err != nil {
		return nil, nil, err
	}
	switch method {
	case "host.session.get":
		raw, err := json.Marshal(map[string]any{"sessionId": h.sessionID, "workspaceRoot": h.workspace})
		return raw, nil, err
	case "host.workspace.list":
		raw, err := json.Marshal(map[string]any{"workspaces": []map[string]any{{
			"workspaceId": "ws-legacy", "label": "Workspace", "root": "/work",
			"state": "available", "scopes": []string{"fs.read", "pty.exec"}, "default": true,
		}}})
		return raw, nil, err
	case "host.workspace.get":
		raw, err := json.Marshal(map[string]any{
			"workspaceId": "ws-legacy", "label": "Workspace", "root": "/work",
			"state": "available", "scopes": []string{"fs.read", "pty.exec"}, "default": true,
		})
		return raw, nil, err
	case "host.instance.register", "host.instance.unregister":
		return json.RawMessage(`{}`), nil, nil
	case "host.stream.open":
		raw, err := json.Marshal(map[string]any{"streamId": h.streamID})
		return raw, nil, err
	case "host.stream.write":
		raw, err := json.Marshal(map[string]any{"seq": h.seq})
		return raw, nil, err
	default:
		return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "unknown " + method}
	}
}

func (h *testHostHandler) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	h.mu.Lock()
	h.notices = append(h.notices, method)
	h.mu.Unlock()
	return nil
}

// ---- 测试用内核侧连接（模拟 pluginhost） ----

type testKernelSide struct {
	t          *testing.T
	socketPath string
	ln         net.Listener
	ready      chan struct{}
	startErr   chan error

	mu       sync.Mutex
	conn     *rpc.Conn
	hello    rpc.Message
	setupErr error
}

func startKernelSide(t *testing.T, handler rpc.Handler) *testKernelSide {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "plugin.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	k := &testKernelSide{
		t:          t,
		socketPath: socketPath,
		ln:         ln,
		ready:      make(chan struct{}),
		startErr:   make(chan error, 1),
	}
	go k.run(handler)
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-k.ready:
		case <-time.After(2 * time.Second):
		}
		k.mu.Lock()
		conn := k.conn
		k.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
	})
	return k
}

func (k *testKernelSide) run(handler rpc.Handler) {
	defer close(k.ready)

	conn, err := k.ln.Accept()
	if err != nil {
		k.mu.Lock()
		k.setupErr = fmt.Errorf("accept: %w", err)
		k.mu.Unlock()
		return
	}
	_ = k.ln.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	msg, _, err := rpc.ReadMessage(conn, rpc.DefaultLimits())
	if err != nil {
		_ = conn.Close()
		k.mu.Lock()
		k.setupErr = fmt.Errorf("read hello: %w", err)
		k.mu.Unlock()
		return
	}
	limits := rpc.DefaultLimits()
	welcome := rpc.Message{
		V:    rpc.Version,
		Kind: rpc.KindWelcome,
		Limits: map[string]any{
			"maxHeader":  limits.MaxHeader,
			"maxPayload": limits.MaxPayload,
		},
	}
	if err := rpc.WriteMessage(conn, welcome, nil, limits); err != nil {
		_ = conn.Close()
		k.mu.Lock()
		k.setupErr = fmt.Errorf("write welcome: %w", err)
		k.mu.Unlock()
		return
	}
	_ = conn.SetDeadline(time.Time{})

	rc := rpc.NewConn(conn, handler, limits)
	k.mu.Lock()
	k.conn = rc
	k.hello = msg
	k.mu.Unlock()
	go func() { k.startErr <- rc.Start(context.Background()) }()
}

func (k *testKernelSide) waitReady(t *testing.T) *rpc.Conn {
	t.Helper()
	select {
	case <-k.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for kernel side handshake")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.setupErr != nil {
		t.Fatalf("kernel side setup failed: %v", k.setupErr)
	}
	return k.conn
}

func (k *testKernelSide) helloMsg() rpc.Message {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.hello
}

func startServe(t *testing.T, k *testKernelSide, p Plugin, ctx context.Context) <-chan error {
	t.Helper()
	dataDir := t.TempDir()
	ch := make(chan error, 1)
	go func() {
		ch <- Serve(ctx, k.socketPath, dataDir, p)
	}()
	return ch
}

func waitErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

func rpcCode(t *testing.T, err error) *rpc.Error {
	t.Helper()
	var re *rpc.Error
	if !errors.As(err, &re) || re == nil {
		t.Fatalf("expected *rpc.Error, got %T: %v", err, err)
	}
	return re
}

// ---- 测试 ----

func TestServeLifecycleAndDispatcher(t *testing.T) {
	handler := &testHostHandler{
		sessionID: "s-test",
		workspace: "/work",
		streamID:  "st-123",
		seq:       42,
	}
	k := startKernelSide(t, handler)

	plugin := newTestPlugin()
	initDone := make(chan struct{})
	plugin.initFn = func(ctx context.Context, host Host) error {
		// Init 期间调用 host.*：只有 rpc.Conn 读循环已先启动才能成功。
		sid, root, err := host.SessionGet(ctx)
		if err != nil {
			return fmt.Errorf("init session get: %w", err)
		}
		if sid != "s-test" || root != "/work" {
			return fmt.Errorf("init session = (%q,%q), want (s-test,/work)", sid, root)
		}
		if err := host.InstanceRegister(ctx, "pty.v1", "i-1"); err != nil {
			return fmt.Errorf("init register: %w", err)
		}
		if err := host.InstanceUnregister(ctx, "i-1"); err != nil {
			return fmt.Errorf("init unregister: %w", err)
		}
		streamID, err := host.StreamOpen(ctx, StreamSpec{
			Capability: "pty.v1", InstanceID: "i-1", Direction: protocol.DirectionServerToClient, Content: "pty.output", RetentionBytes: 1024,
		})
		if err != nil {
			return fmt.Errorf("init stream open: %w", err)
		}
		if streamID != "st-123" {
			return fmt.Errorf("init stream id = %q", streamID)
		}
		seq, err := host.StreamWrite(ctx, WriteRequest{
			StreamID: streamID, Mode: protocol.ModeDelta, Content: "pty.output", Digest: "abc",
			Payload: []byte{0, 1, 2, 255},
		})
		if err != nil {
			return fmt.Errorf("init stream write: %w", err)
		}
		if seq != 42 {
			return fmt.Errorf("init seq = %d", seq)
		}
		close(initDone)
		return nil
	}
	plugin.handleFn = func(ctx context.Context, req Request) (Result, error) {
		switch req.Op {
		case "echo":
			n, ok := req.Params["n"].(json.Number)
			if !ok {
				return Result{}, &Error{Code: "test.bad_number", Message: fmt.Sprintf("n type %T", req.Params["n"])}
			}
			if string(n) != "9007199254740993" {
				return Result{}, &Error{Code: "test.bad_number", Message: "n=" + string(n)}
			}
			if req.SessionID != "s-test" || req.Capability != "pty.v1" || req.InstanceID != "i-1" || req.ViewID != "v-1" || req.Target != "t-1" || req.IdempotencyKey != "k-1" {
				return Result{}, &Error{Code: "test.bad_context", Message: "request envelope mismatch"}
			}
			if !bytes.Equal(req.Payload, []byte{1, 2, 3}) {
				return Result{}, &Error{Code: "test.bad_payload", Message: "payload mismatch"}
			}
			return Result{Result: map[string]any{"n": n, "ok": true}, Payload: []byte("pong")}, nil
		case "cap-error":
			return Result{}, &Error{
				Code:      "pty.invalid_size",
				Message:   "bad size",
				Retryable: true,
				Details:   map[string]any{"cols": 0},
			}
		case "plain":
			return Result{}, errors.New("secret internal detail: /home/secret/path")
		case "empty":
			return Result{}, nil
		default:
			return Result{}, &Error{Code: "test.unknown_op", Message: req.Op}
		}
	}
	plugin.applyFn = func(ctx context.Context, frame ApplyFrame) error {
		if frame.StreamID == "bad" {
			return &Error{Code: "fs.invalid_argument", Message: "bad frame", Retryable: false}
		}
		if frame.StreamID != "st-1" || frame.Seq != 7 || frame.Mode != protocol.ModeDelta || frame.Content != "fs.chunk" || frame.Digest != "d" {
			return &Error{Code: "test.bad_frame", Message: "apply frame mismatch"}
		}
		if !bytes.Equal(frame.Payload, []byte{9, 8, 7}) {
			return &Error{Code: "test.bad_frame", Message: "apply payload mismatch"}
		}
		return nil
	}

	serveErr := startServe(t, k, plugin, context.Background())
	conn := k.waitReady(t)

	// 插件 Init 已成功完成（其中包含多次 host.* 往返）。
	select {
	case <-initDone:
	case <-time.After(3 * time.Second):
		t.Fatal("plugin Init did not complete; host.* during Init likely deadlocked")
	}

	hello := k.helloMsg()
	if hello.V != rpc.Version || hello.Kind != rpc.KindHello || hello.PluginID != "pty" || hello.Version != "1.0.0" || len(hello.Capabilities) != 1 || hello.Capabilities[0] != "pty.v1" {
		t.Fatalf("unexpected hello: %+v", hello)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// plugin.request：数字用 UseNumber 保留，二进制 payload 双向透传。
	res, err := conn.Call(ctx, "plugin.request", map[string]any{
		"sessionId":      "s-test",
		"capability":     "pty.v1",
		"op":             "echo",
		"instanceId":     "i-1",
		"viewId":         "v-1",
		"target":         "t-1",
		"idempotencyKey": "k-1",
		"params":         map[string]any{"n": int64(9007199254740993)},
	}, []byte{1, 2, 3})
	if err != nil {
		t.Fatalf("plugin.request echo: %v", err)
	}
	if !bytes.Equal(res.Payload, []byte("pong")) {
		t.Fatalf("echo payload = %q", res.Payload)
	}
	if !strings.Contains(string(res.Result), "9007199254740993") {
		t.Fatalf("echo result lost numeric precision: %s", res.Result)
	}
	var decoded map[string]any
	dec := json.NewDecoder(bytes.NewReader(res.Result))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("decode echo result: %v", err)
	}
	if decoded["ok"] != true {
		t.Fatalf("echo result = %v", decoded)
	}

	// nil/空结果编码为 {}。
	res, err = conn.Call(ctx, "plugin.request", map[string]any{
		"sessionId": "s-test", "capability": "pty.v1", "op": "empty",
	}, nil)
	if err != nil {
		t.Fatalf("plugin.request empty: %v", err)
	}
	if string(res.Result) != "{}" {
		t.Fatalf("empty result = %s, want {}", res.Result)
	}

	// 能力错误对象：保留 code/retryable/details。
	_, err = conn.Call(ctx, "plugin.request", map[string]any{
		"sessionId": "s-test", "capability": "pty.v1", "op": "cap-error",
	}, nil)
	re := rpcCode(t, err)
	if re.Code != "pty.invalid_size" || !re.Retryable || re.Message != "bad size" || re.Details["cols"] == nil {
		t.Fatalf("capability error not preserved: %+v", re)
	}

	// 普通 Go error → internal，不泄露内部细节。
	_, err = conn.Call(ctx, "plugin.request", map[string]any{
		"sessionId": "s-test", "capability": "pty.v1", "op": "plain",
	}, nil)
	re = rpcCode(t, err)
	if re.Code != "internal" {
		t.Fatalf("plain error code = %q", re.Code)
	}
	if strings.Contains(re.Message, "secret") || strings.Contains(re.Message, "/home/") {
		t.Fatalf("plain error leaked internal detail: %q", re.Message)
	}

	// ping 回 {}。
	res, err = conn.Call(ctx, "plugin.ping", map[string]any{}, nil)
	if err != nil || string(res.Result) != "{}" {
		t.Fatalf("ping = (%s, %v), want ({}, nil)", res.Result, err)
	}

	// 未知 method → protocol.unsupported。
	_, err = conn.Call(ctx, "plugin.nope", map[string]any{}, nil)
	if re := rpcCode(t, err); re.Code != "protocol.unsupported" {
		t.Fatalf("unknown method code = %q", re.Code)
	}

	// 坏 params → protocol.bad_frame。
	_, err = conn.Call(ctx, "plugin.request", json.RawMessage(`{"sessionId":123}`), nil)
	if re := rpcCode(t, err); re.Code != "protocol.bad_frame" {
		t.Fatalf("bad params code = %q", re.Code)
	}
	_, err = conn.Call(ctx, "plugin.request", json.RawMessage(`{}`), nil)
	if re := rpcCode(t, err); re.Code != "protocol.bad_frame" {
		t.Fatalf("missing required params code = %q", re.Code)
	}

	// plugin.stream.apply：成功与能力错误。
	res, err = conn.Call(ctx, "plugin.stream.apply", map[string]any{
		"streamId": "st-1", "seq": 7, "mode": "delta", "content": "fs.chunk", "digest": "d",
	}, []byte{9, 8, 7})
	if err != nil || string(res.Result) != "{}" {
		t.Fatalf("stream apply = (%s, %v)", res.Result, err)
	}
	_, err = conn.Call(ctx, "plugin.stream.apply", map[string]any{
		"streamId": "bad", "seq": 8, "mode": "delta",
	}, nil)
	if re := rpcCode(t, err); re.Code != "fs.invalid_argument" {
		t.Fatalf("stream apply error code = %q", re.Code)
	}

	// plugin.shutdown：调用 Shutdown 一次，幂等；关闭连接后 Serve 返回 nil。
	res, err = conn.Call(ctx, "plugin.shutdown", map[string]any{}, nil)
	if err != nil || string(res.Result) != "{}" {
		t.Fatalf("shutdown = (%s, %v)", res.Result, err)
	}
	if _, err = conn.Call(ctx, "plugin.shutdown", map[string]any{}, nil); err != nil {
		t.Fatalf("second shutdown: %v", err)
	}
	if got := plugin.shutdownCalls.Load(); got != 1 {
		t.Fatalf("Shutdown calls = %d, want 1", got)
	}
	_ = conn.Close()
	if err := waitErr(t, serveErr, "Serve after shutdown"); err != nil {
		t.Fatalf("Serve after graceful shutdown = %v, want nil", err)
	}

	// 校验 Init 期间 host.* 的映射。
	calls := handler.recordedCalls()
	wantMethods := []string{"host.session.get", "host.instance.register", "host.instance.unregister", "host.stream.open", "host.stream.write"}
	if len(calls) != len(wantMethods) {
		t.Fatalf("host calls = %d, want %d", len(calls), len(wantMethods))
	}
	for i, m := range wantMethods {
		if calls[i].method != m {
			t.Errorf("host call[%d] = %q, want %q", i, calls[i].method, m)
		}
	}
	// host.stream.write 必须带二进制 payload 与 error 省略字段。
	writeCall := calls[4]
	if !bytes.Equal(writeCall.payload, []byte{0, 1, 2, 255}) {
		t.Errorf("host.stream.write payload = %v", writeCall.payload)
	}
	var wp map[string]any
	if err := json.Unmarshal(writeCall.params, &wp); err != nil {
		t.Fatalf("decode host.stream.write params: %v", err)
	}
	if wp["streamId"] != "st-123" || wp["mode"] != "delta" || wp["content"] != "pty.output" || wp["digest"] != "abc" {
		t.Errorf("host.stream.write params = %v", wp)
	}
	var open map[string]any
	if err := json.Unmarshal(calls[3].params, &open); err != nil {
		t.Fatalf("decode host.stream.open params: %v", err)
	}
	if open["capability"] != "pty.v1" || open["instanceId"] != "i-1" || open["direction"] != "server->client" || open["content"] != "pty.output" || open["retentionBytes"] != float64(1024) {
		t.Errorf("host.stream.open params = %v", open)
	}
}

func TestHostClientPreservesRemoteErrorCode(t *testing.T) {
	handler := &testHostHandler{sessionID: "s", workspace: "/w", streamID: "st", seq: 1}
	handler.setError("host.stream.write", &rpc.Error{
		Code:      "stream.closed",
		Message:   "stream is closed",
		Retryable: true,
		Details:   map[string]any{"streamId": "st-1"},
	})
	k := startKernelSide(t, handler)

	plugin := newTestPlugin()
	initDone := make(chan struct{})
	plugin.initFn = func(ctx context.Context, host Host) error {
		// 远端错误：必须是 *pluginkit.Error 且保留 code/retryable/details。
		_, err := host.StreamWrite(ctx, WriteRequest{StreamID: "st-1", Mode: protocol.ModeDelta})
		if err == nil {
			return errors.New("expected stream.write error")
		}
		var pe *Error
		if !errors.As(err, &pe) || pe == nil {
			return fmt.Errorf("stream.write error type = %T, want *pluginkit.Error", err)
		}
		if pe.Code != "stream.closed" || !pe.Retryable || pe.Details["streamId"] != "st-1" {
			return fmt.Errorf("stream.write error not preserved: %+v", pe)
		}
		if strings.Contains(pe.Message, "rpc:") {
			return fmt.Errorf("remote error message unexpectedly wrapped: %q", pe.Message)
		}

		// 本地取消：保留 errors.Is(context.Canceled) 语义。
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, _, cancelErr := host.SessionGet(canceled)
		if cancelErr == nil || !errors.Is(cancelErr, context.Canceled) {
			return fmt.Errorf("canceled host call error = %v, want context.Canceled", cancelErr)
		}
		// 调用方主动取消没有被当作远端错误。
		var localPE *Error
		if errors.As(cancelErr, &localPE) && localPE.Code == "stream.closed" {
			return errors.New("canceled call surfaced remote error")
		}

		close(initDone)
		return nil
	}
	serveErr := startServe(t, k, plugin, context.Background())
	conn := k.waitReady(t)
	select {
	case <-initDone:
	case <-time.After(3 * time.Second):
		select {
		case err := <-serveErr:
			t.Fatalf("Init did not complete; Serve returned %v", err)
		default:
		}
		t.Fatal("Init did not complete")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := conn.Call(ctx, "plugin.shutdown", map[string]any{}, nil); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	_ = conn.Close()
	if err := waitErr(t, serveErr, "Serve"); err != nil {
		t.Fatalf("Serve = %v, want nil", err)
	}
}

func TestServeInitFailureClosesConnection(t *testing.T) {
	handler := &testHostHandler{}
	k := startKernelSide(t, handler)
	plugin := newTestPlugin()
	plugin.initFn = func(ctx context.Context, host Host) error {
		return errors.New("init boom")
	}

	serveErr := startServe(t, k, plugin, context.Background())
	conn := k.waitReady(t)
	err := waitErr(t, serveErr, "Serve Init failure")
	if err == nil || !strings.Contains(err.Error(), "init boom") {
		t.Fatalf("Serve error = %v, want init boom", err)
	}
	// 内核侧连接应被关闭（读循环返回）。
	select {
	case <-k.startErr:
	case <-time.After(3 * time.Second):
		t.Fatal("kernel connection was not closed after Init failure")
	}
	_ = conn
}

func TestServeConnectionClosedWithoutShutdown(t *testing.T) {
	handler := &testHostHandler{}
	k := startKernelSide(t, handler)
	plugin := newTestPlugin()
	serveErr := startServe(t, k, plugin, context.Background())
	conn := k.waitReady(t)

	// 内核没有发送 plugin.shutdown 就断开：插件侧必须给出明确错误并回收读循环。
	_ = conn.Close()
	err := waitErr(t, serveErr, "Serve after unexpected disconnect")
	if err == nil || !strings.Contains(err.Error(), "connection closed") {
		t.Fatalf("Serve after unexpected disconnect = %v, want explicit connection-closed error", err)
	}
}

func TestServeContextCancel(t *testing.T) {
	handler := &testHostHandler{}
	k := startKernelSide(t, handler)
	plugin := newTestPlugin()
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := startServe(t, k, plugin, ctx)
	_ = k.waitReady(t)

	cancel()
	err := waitErr(t, serveErr, "Serve context cancellation")
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve after cancel = %v, want wrapped context.Canceled", err)
	}
	select {
	case <-k.startErr:
	case <-time.After(3 * time.Second):
		t.Fatal("kernel connection was not closed after plugin ctx cancel")
	}
}

func TestServeRejectsBadArgsAndCanceledDial(t *testing.T) {
	if err := Serve(context.Background(), "", t.TempDir(), newTestPlugin()); err == nil {
		t.Fatal("Serve with empty socket path should fail")
	}
	if err := Serve(context.Background(), filepath.Join(t.TempDir(), "x.sock"), t.TempDir(), nil); err == nil {
		t.Fatal("Serve with nil plugin should fail")
	}
	if err := Serve(context.Background(), filepath.Join(t.TempDir(), "x.sock"), filepath.Join(t.TempDir(), "missing"), newTestPlugin()); err == nil {
		t.Fatal("Serve with missing data dir should fail")
	}

	// 没有监听者时，ctx 取消应终止拨号重试，而不是无限等待。
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	err := Serve(ctx, filepath.Join(t.TempDir(), "absent.sock"), t.TempDir(), newTestPlugin())
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Serve dial timeout error = %v, want context.DeadlineExceeded", err)
	}
}

func TestHandshakeValidatesWelcome(t *testing.T) {
	tests := []struct {
		name  string
		build func() rpc.Message
	}{
		{
			name: "wrong kind",
			build: func() rpc.Message {
				return rpc.Message{V: rpc.Version, Kind: rpc.KindHello}
			},
		},
		{
			name: "bad limits type",
			build: func() rpc.Message {
				return rpc.Message{V: rpc.Version, Kind: rpc.KindWelcome, Limits: map[string]any{"maxPayload": "big"}}
			},
		},
		{
			name: "bad limits value",
			build: func() rpc.Message {
				return rpc.Message{V: rpc.Version, Kind: rpc.KindWelcome, Limits: map[string]any{"maxHeader": 0}}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()

			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
				if _, _, err := rpc.ReadMessage(peer, rpc.DefaultLimits()); err != nil {
					return
				}
				_ = rpc.WriteMessage(peer, tc.build(), nil, rpc.DefaultLimits())
			}()

			limits, err := handshake(context.Background(), client, newTestPlugin())
			if err == nil {
				t.Fatalf("handshake = nil error (limits %+v), want failure", limits)
			}
			<-done
		})
	}
}

func TestHandshakeAcceptsCustomLimits(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()

	done := make(chan rpc.Message, 1)
	go func() {
		_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
		msg, _, err := rpc.ReadMessage(peer, rpc.DefaultLimits())
		if err != nil {
			done <- rpc.Message{}
			return
		}
		done <- msg
		_ = rpc.WriteMessage(peer, rpc.Message{
			V: rpc.Version, Kind: rpc.KindWelcome,
			Limits: map[string]any{"maxHeader": 8192, "maxPayload": 16384, "unknownField": true},
		}, nil, rpc.DefaultLimits())
	}()

	limits, err := handshake(context.Background(), client, newTestPlugin())
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if limits.MaxHeader != 8192 || limits.MaxPayload != 16384 {
		t.Fatalf("limits = %+v, want 8192/16384", limits)
	}
	hello := <-done
	if hello.Kind != rpc.KindHello || hello.PluginID != "pty" || hello.Version != "1.0.0" {
		t.Fatalf("hello = %+v", hello)
	}
}

func TestHandleNoticeDoesNotPanic(t *testing.T) {
	d := newDispatcher(newTestPlugin())
	if err := d.HandleNotice(context.Background(), "plugin.stream.closed", json.RawMessage(`{"streamId":"st"}`)); err == nil {
		t.Fatal("HandleNotice should return an explicit unsupported error")
	}
}

type noticePlugin struct {
	*testPlugin
	notices []string
	params  [][]byte
}

func (p *noticePlugin) HandleNotice(_ context.Context, method string, params []byte) error {
	p.notices = append(p.notices, method)
	p.params = append(p.params, append([]byte(nil), params...))
	return nil
}

func TestHandleNoticeDeliversToOptionalHandler(t *testing.T) {
	p := &noticePlugin{testPlugin: newTestPlugin()}
	d := newDispatcher(p)
	if err := d.HandleNotice(context.Background(), "plugin.stream.closed", json.RawMessage(`{"streamId":"st-1"}`)); err != nil {
		t.Fatalf("HandleNotice: %v", err)
	}
	if len(p.notices) != 1 || p.notices[0] != "plugin.stream.closed" ||
		string(p.params[0]) != `{"streamId":"st-1"}` {
		t.Fatalf("notice delivery = %v %q", p.notices, p.params)
	}
}

func TestDecodeParamsRejectsTrailingData(t *testing.T) {
	var out pluginRequestParams
	if err := decodeParams(json.RawMessage(`{"sessionId":"s"} trailing`), &out); err == nil {
		t.Fatal("decodeParams should reject trailing data")
	} else {
		var re *rpc.Error
		if !errors.As(err, &re) || re.Code != "protocol.bad_frame" {
			t.Fatalf("decodeParams error = %v, want protocol.bad_frame", err)
		}
	}
}

func TestHostClientWithoutConnection(t *testing.T) {
	hc := &hostClient{}
	if _, _, err := hc.SessionGet(context.Background()); err == nil {
		t.Fatal("SessionGet without connection should fail")
	} else {
		var pe *Error
		if !errors.As(err, &pe) || pe.Code != "internal" {
			t.Fatalf("SessionGet error = %v, want *Error internal", err)
		}
	}
	if _, err := hc.StreamWrite(context.Background(), WriteRequest{StreamID: "st", Mode: protocol.ModeDelta}); err == nil {
		t.Fatal("StreamWrite without connection should fail")
	}
}

func TestHostCallErrorMapping(t *testing.T) {
	// 远端 *rpc.Error → *pluginkit.Error 保留字段。
	err := hostCallError("host.x", &rpc.Error{Code: "stream.closed", Message: "closed", Retryable: true, Details: map[string]any{"k": "v"}})
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != "stream.closed" || !pe.Retryable || pe.Details["k"] != "v" {
		t.Fatalf("remote mapping = %#v", err)
	}
	// 本地超时保留 context 语义。
	err = hostCallError("host.x", context.DeadlineExceeded)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("local timeout mapping = %v", err)
	}
	// 其他本地错误 → internal 且不泄露底层消息。
	err = hostCallError("host.x", errors.New("secret raw detail"))
	if !errors.As(err, &pe) || pe.Code != "internal" || strings.Contains(err.Error(), "secret") {
		t.Fatalf("local mapping = %v", err)
	}
}

func TestWorkspaceHostClientCalls(t *testing.T) {
	handler := &testHostHandler{sessionID: "s-test", workspace: "/work", streamID: "st"}
	k := startKernelSide(t, handler)
	plugin := newTestPlugin()
	done := make(chan error, 1)
	plugin.initFn = func(ctx context.Context, host Host) error {
		wh, ok := host.(WorkspaceHost)
		if !ok {
			err := fmt.Errorf("host does not implement WorkspaceHost")
			done <- err
			return err
		}
		list, err := wh.Workspaces(ctx)
		if err != nil {
			done <- err
			return err
		}
		if len(list) != 1 || list[0].WorkspaceID != "ws-legacy" || list[0].Root != "/work" ||
			list[0].State != "available" || !list[0].Default ||
			len(list[0].Scopes) != 2 || list[0].Scopes[0] != "fs.read" || list[0].Scopes[1] != "pty.exec" {
			err := fmt.Errorf("Workspaces = %+v", list)
			done <- err
			return err
		}
		w, err := wh.Workspace(ctx, "ws-legacy")
		if err != nil {
			done <- err
			return err
		}
		if w.Label != "Workspace" || w.Root != "/work" || len(w.Scopes) != 2 {
			err := fmt.Errorf("Workspace = %+v", w)
			done <- err
			return err
		}
		if err := wh.InstanceRegisterInWorkspace(ctx, "pty.v1", "i-1", "ws-legacy"); err != nil {
			done <- err
			return err
		}
		done <- nil
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := startServe(t, k, plugin, ctx)
	_ = k.waitReady(t)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("workspace host calls: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("plugin Init workspace calls did not complete")
	}
	calls := handler.recordedCalls()
	var sawList, sawGet, sawRegister bool
	for _, call := range calls {
		switch call.method {
		case "host.workspace.list":
			sawList = true
		case "host.workspace.get":
			sawGet = true
			if !strings.Contains(string(call.params), `"workspaceId":"ws-legacy"`) {
				t.Fatalf("workspace.get params = %s", call.params)
			}
		case "host.instance.register":
			if strings.Contains(string(call.params), `"workspaceId":"ws-legacy"`) {
				sawRegister = true
			}
		}
	}
	if !sawList || !sawGet || !sawRegister {
		t.Fatalf("workspace host calls = %+v (list=%v get=%v register=%v)", calls, sawList, sawGet, sawRegister)
	}
	cancel()
	_ = waitErr(t, serveErr, "Serve after workspace host test")
}

func TestHostClientWorkspaceWithoutConnection(t *testing.T) {
	hc := &hostClient{}
	if _, err := hc.Workspaces(context.Background()); err == nil {
		t.Fatal("Workspaces without connection should fail")
	}
	if err := hc.InstanceRegisterInWorkspace(context.Background(), "pty.v1", "i-1", "ws-legacy"); err == nil {
		t.Fatal("InstanceRegisterInWorkspace without connection should fail")
	}
}
