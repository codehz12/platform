package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testTimeout = 5 * time.Second

// funcHandler 用函数字段拼装测试用 Handler。
type funcHandler struct {
	handleRequest func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error)
	handleNotice  func(ctx context.Context, method string, params json.RawMessage) error
}

func (h *funcHandler) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	if h.handleRequest == nil {
		return nil, nil, &Error{Code: "protocol.unsupported", Message: "test handler: no such method " + method, Details: map[string]any{"method": method}}
	}
	return h.handleRequest(ctx, method, params, payload)
}

func (h *funcHandler) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	if h.handleNotice == nil {
		return nil
	}
	return h.handleNotice(ctx, method, params)
}

type testCallResult struct {
	res Result
	err error
}

// badParams 的 MarshalJSON 故意返回 *Error，用于验证 Call 的本地编码失败
// 不会被当成远端 *Error 暴露。
type badParams struct{}

func (badParams) MarshalJSON() ([]byte, error) {
	return nil, &Error{Code: "test.marshal_failure", Message: "intentional marshal failure"}
}

// failWriteConn 让所有写操作立即返回固定错误（可能故意是 *Error）。
type failWriteConn struct {
	net.Conn
	err error
}

func (c *failWriteConn) Write([]byte) (int, error) { return 0, c.err }

// startHandle 捕获后台 Start 的返回值，允许测试等待它且只读取一次。
type startHandle struct {
	done chan struct{}
	err  error
}

func goStart(conn *Conn, ctx context.Context) *startHandle {
	h := &startHandle{done: make(chan struct{})}
	go func() {
		h.err = conn.Start(ctx)
		close(h.done)
	}()
	return h
}

func (h *startHandle) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-h.done:
		return h.err
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for Start to return")
		return nil
	}
}

// receive 等待通道，加超时保护避免测试永久挂起。
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for channel")
		var zero T
		return zero
	}
}

// startTestConn 构造并在后台启动一个 Conn，测试清理时关闭并等待 Start 返回。
func startTestConn(t *testing.T, rw io.ReadWriteCloser, h Handler, limits Limits) *Conn {
	t.Helper()
	conn := NewConn(rw, h, limits)
	ctx, cancel := context.WithCancel(context.Background())
	handle := goStart(conn, ctx)
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
		select {
		case <-handle.done:
		case <-time.After(testTimeout):
			t.Errorf("Conn.Start did not return during cleanup")
		}
	})
	return conn
}

// newConnPair 用 net.Pipe 连接两个都已启动的 Conn。
func newConnPair(t *testing.T, clientHandler, serverHandler Handler, limits Limits) (*Conn, *Conn) {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	client := startTestConn(t, clientEnd, clientHandler, limits)
	server := startTestConn(t, serverEnd, serverHandler, limits)
	return client, server
}

// newManualPipe 启动一个只在测试中手动读写的原始对端（net.Pipe 另一端）。
func newManualPipe(t *testing.T, h Handler, limits Limits) (*Conn, net.Conn, *startHandle) {
	t.Helper()
	connEnd, peerEnd := net.Pipe()
	conn := NewConn(connEnd, h, limits)
	handle := goStart(conn, context.Background())
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peerEnd.Close()
		select {
		case <-handle.done:
		case <-time.After(testTimeout):
			t.Errorf("Conn.Start did not return during cleanup")
		}
	})
	return conn, peerEnd, handle
}

// newRawPeer 启动一个 Conn，并返回可直接用 ReadMessage/WriteMessage 操作的
// 另一侧 net.Conn。
func newRawPeer(t *testing.T, h Handler, limits Limits) (*Conn, net.Conn) {
	t.Helper()
	connEnd, peerEnd := net.Pipe()
	conn := startTestConn(t, connEnd, h, limits)
	t.Cleanup(func() { _ = peerEnd.Close() })
	if err := peerEnd.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	return conn, peerEnd
}

func startCall(ctx context.Context, conn *Conn, method string, params any, payload []byte) <-chan testCallResult {
	ch := make(chan testCallResult, 1)
	go func() {
		res, err := conn.Call(ctx, method, params, payload)
		ch <- testCallResult{res: res, err: err}
	}()
	return ch
}

// callWithin 调 Call 并额外加一道测试级超时，防止实现 bug 让测试卡死。
func callWithin(t *testing.T, conn *Conn, method string, params any, payload []byte) testCallResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	ch := startCall(ctx, conn, method, params, payload)
	select {
	case out := <-ch:
		return out
	case <-time.After(testTimeout + time.Second):
		t.Fatalf("Call(%q) did not return", method)
		return testCallResult{}
	}
}

func assertNoPending(t *testing.T, conn *Conn) {
	t.Helper()
	conn.mu.Lock()
	n := len(conn.pending)
	conn.mu.Unlock()
	if n != 0 {
		t.Fatalf("pending requests leaked: %d", n)
	}
}

func TestConnCallBasic(t *testing.T) {
	gotParams := make(chan json.RawMessage, 4)
	gotPayload := make(chan []byte, 4)
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		switch method {
		case "echo":
			gotParams <- append(json.RawMessage(nil), params...)
			gotPayload <- append([]byte(nil), payload...)
			return json.RawMessage(`{"value":42}`), []byte("server-payload"), nil
		case "empty":
			gotParams <- append(json.RawMessage(nil), params...)
			gotPayload <- append([]byte(nil), payload...)
			return nil, nil, nil
		default:
			return nil, nil, &Error{Code: "protocol.unsupported", Message: "unknown method", Details: map[string]any{"method": method}}
		}
	}}
	client, _ := newConnPair(t, nil, server, DefaultLimits())

	out := callWithin(t, client, "echo", map[string]any{"x": 7}, []byte{0, 1, 2, 255})
	if out.err != nil {
		t.Fatalf("Call(echo): %v", out.err)
	}
	if string(out.res.Result) != `{"value":42}` {
		t.Fatalf("result = %s", out.res.Result)
	}
	if !bytes.Equal(out.res.Payload, []byte("server-payload")) {
		t.Fatalf("payload = %q", out.res.Payload)
	}
	params := receive(t, gotParams)
	var p map[string]any
	if err := json.Unmarshal(params, &p); err != nil {
		t.Fatalf("handler params %s: %v", params, err)
	}
	if p["x"] != float64(7) {
		t.Fatalf("handler param x = %v", p["x"])
	}
	if got := receive(t, gotPayload); !bytes.Equal(got, []byte{0, 1, 2, 255}) {
		t.Fatalf("handler payload = %x", got)
	}

	// 空参数统一编码为 {}，handler 返回空 result 时对端得到 {}。
	out = callWithin(t, client, "empty", nil, nil)
	if out.err != nil {
		t.Fatalf("Call(empty): %v", out.err)
	}
	if string(out.res.Result) != `{}` {
		t.Fatalf("empty result = %q, want {}", out.res.Result)
	}
	if len(out.res.Payload) != 0 {
		t.Fatalf("empty result payload = %x", out.res.Payload)
	}
	if got := receive(t, gotParams); string(got) != `{}` {
		t.Fatalf("nil params were sent as %q, want {}", got)
	}
	if got := receive(t, gotPayload); len(got) != 0 {
		t.Fatalf("nil payload was sent as %x", got)
	}

	// 远端 ok:false → *Error，并保留错误码。
	out = callWithin(t, client, "nope", nil, nil)
	re := wantRPCError(t, out.err)
	if re.Code != "protocol.unsupported" {
		t.Fatalf("remote error code = %q, want protocol.unsupported", re.Code)
	}
	if len(out.res.Result) != 0 || len(out.res.Payload) != 0 {
		t.Fatalf("failed Call returned result data: %+v", out.res)
	}
	assertNoPending(t, client)
}

func TestConnCallLargePayload(t *testing.T) {
	const size = 1 << 20
	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i*7 + i>>8)
	}
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		if method != "echo" {
			return nil, nil, &Error{Code: "protocol.unsupported", Message: "unknown method"}
		}
		if len(payload) != len(want) || !bytes.Equal(payload, want) {
			return nil, nil, &Error{Code: "test.payload_mismatch", Message: fmt.Sprintf("got %d payload bytes", len(payload))}
		}
		return json.RawMessage(`{"bytes":1048576}`), append([]byte(nil), payload...), nil
	}}
	client, _ := newConnPair(t, nil, server, DefaultLimits())

	out := callWithin(t, client, "echo", nil, want)
	if out.err != nil {
		t.Fatalf("Call(echo 1 MiB): %v", out.err)
	}
	if string(out.res.Result) != `{"bytes":1048576}` {
		t.Fatalf("result = %s", out.res.Result)
	}
	if !bytes.Equal(out.res.Payload, want) {
		t.Fatalf("1 MiB payload round trip mismatch: got %d bytes", len(out.res.Payload))
	}
	assertNoPending(t, client)
}

func TestConnCallConcurrentOutOfOrder(t *testing.T) {
	const n = 8
	releases := make([]chan struct{}, n)
	for i := range releases {
		releases[i] = make(chan struct{})
	}
	arrived := make(chan int, n)
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		if method != "work" {
			return nil, nil, &Error{Code: "protocol.unsupported", Message: "unknown method"}
		}
		var p struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, nil, &Error{Code: "protocol.bad_frame", Message: "bad work params"}
		}
		arrived <- p.N
		<-releases[p.N]
		return json.RawMessage(fmt.Sprintf(`{"n":%d}`, p.N)), []byte{byte(p.N)}, nil
	}}
	client, _ := newConnPair(t, nil, server, DefaultLimits())

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	results := make(chan testCallResult, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			res, err := client.Call(ctx, "work", map[string]int{"n": i}, nil)
			results <- testCallResult{res: res, err: err}
		}(i)
	}

	// 所有 handler 都必须并发进入（若被读循环串行化则永远到不齐），然后再
	// 按相反顺序逐个释放，制造乱序完成。
	seen := make(map[int]bool, n)
	for i := 0; i < n; i++ {
		select {
		case got := <-arrived:
			if got < 0 || got >= n {
				t.Fatalf("handler arrived with n=%d", got)
			}
			if seen[got] {
				t.Fatalf("handler for n=%d ran twice", got)
			}
			seen[got] = true
		case <-time.After(testTimeout):
			t.Fatalf("only %d/%d handlers entered concurrently", len(seen), n)
		}
	}
	for i := n - 1; i >= 0; i-- {
		close(releases[i])
	}

	got := make(map[int]string, n)
	for i := 0; i < n; i++ {
		out := receive(t, results)
		if out.err != nil {
			t.Fatalf("call %d failed: %v", i, out.err)
		}
		var r struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(out.res.Result, &r); err != nil {
			t.Fatalf("call result %s: %v", out.res.Result, err)
		}
		got[r.N] = string(out.res.Result)
	}
	for i := 0; i < n; i++ {
		if got[i] != fmt.Sprintf(`{"n":%d}`, i) {
			t.Fatalf("result for %d = %q", i, got[i])
		}
	}
	assertNoPending(t, client)
}

func TestConnReentrantCallNoDeadlock(t *testing.T) {
	var client, server *Conn
	clientHandler := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		if method != "client.host" {
			return nil, nil, &Error{Code: "protocol.unsupported", Message: "client: unknown method " + method}
		}
		// 客户端 handler 在服务内核发来的请求时，反向调用同一 Conn 的
		// server.nested（服务端 handler 此时也正阻塞在等本请求的结果）。
		res, err := client.Call(ctx, "server.nested", map[string]any{"from": "host"}, []byte("host-call-payload"))
		if err != nil {
			return nil, nil, err
		}
		out, err := json.Marshal(map[string]any{
			"nested":        json.RawMessage(res.Result),
			"nestedPayload": string(res.Payload),
			"hostRequest":   string(payload),
		})
		if err != nil {
			return nil, nil, err
		}
		return out, []byte("host-reply"), nil
	}}
	serverHandler := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		switch method {
		case "server.outer":
			res, err := server.Call(ctx, "client.host", map[string]any{"from": "outer"}, []byte("outer-call-payload"))
			if err != nil {
				return nil, nil, err
			}
			out, err := json.Marshal(map[string]any{
				"host":         json.RawMessage(res.Result),
				"hostPayload":  string(res.Payload),
				"outerRequest": string(payload),
			})
			if err != nil {
				return nil, nil, err
			}
			return out, []byte("outer-reply"), nil
		case "server.nested":
			return json.RawMessage(`{"nested":true}`), []byte("nested-reply"), nil
		default:
			return nil, nil, &Error{Code: "protocol.unsupported", Message: "server: unknown method " + method}
		}
	}}
	client, server = newConnPair(t, clientHandler, serverHandler, DefaultLimits())

	out := callWithin(t, client, "server.outer", nil, []byte("outer-request"))
	if out.err != nil {
		t.Fatalf("Call(server.outer): %v", out.err)
	}
	var got struct {
		Host struct {
			Nested struct {
				Nested bool `json:"nested"`
			} `json:"nested"`
			NestedPayload string `json:"nestedPayload"`
			HostRequest   string `json:"hostRequest"`
		} `json:"host"`
		HostPayload  string `json:"hostPayload"`
		OuterRequest string `json:"outerRequest"`
	}
	if err := json.Unmarshal(out.res.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", out.res.Result, err)
	}
	if !got.Host.Nested.Nested ||
		got.Host.NestedPayload != "nested-reply" ||
		got.Host.HostRequest != "outer-call-payload" ||
		got.HostPayload != "host-reply" ||
		got.OuterRequest != "outer-request" {
		t.Fatalf("nested call result = %+v", got)
	}
	if string(out.res.Payload) != "outer-reply" {
		t.Fatalf("outer payload = %q", out.res.Payload)
	}
	assertNoPending(t, client)
}

func TestConnRemoteErrorPreserved(t *testing.T) {
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		switch method {
		case "remote.error":
			return nil, nil, &Error{
				Code:      "pty.invalid_size",
				Message:   "rows must be > 0",
				Retryable: true,
				Details:   map[string]any{"rows": 0, "field": "rows"},
			}
		case "wrapped.error":
			return nil, nil, fmt.Errorf("outer: %w", &Error{Code: "fs.not_found", Message: "missing file", Details: map[string]any{"path": "/x"}})
		case "plain.error":
			return nil, nil, errors.New("boom")
		default:
			return json.RawMessage(`{"ok":true}`), nil, nil
		}
	}}
	client, _ := newConnPair(t, nil, server, DefaultLimits())

	out := callWithin(t, client, "remote.error", nil, nil)
	re := wantRPCError(t, out.err)
	if re.Code != "pty.invalid_size" || re.Message != "rows must be > 0" || !re.Retryable {
		t.Fatalf("remote error = %+v", re)
	}
	if re.Details["rows"] != float64(0) || re.Details["field"] != "rows" {
		t.Fatalf("remote error details = %#v", re.Details)
	}

	out = callWithin(t, client, "wrapped.error", nil, nil)
	re = wantRPCError(t, out.err)
	if re.Code != "fs.not_found" || re.Message != "missing file" || re.Retryable {
		t.Fatalf("wrapped remote error = %+v", re)
	}
	if re.Details["path"] != "/x" {
		t.Fatalf("wrapped remote error details = %#v", re.Details)
	}

	// handler 的普通 error 被映射为 internal 的远端 *Error，不泄露栈。
	out = callWithin(t, client, "plain.error", nil, nil)
	re = wantRPCError(t, out.err)
	if re.Code != "internal" || re.Retryable {
		t.Fatalf("plain handler error = %+v", re)
	}
	if strings.Contains(re.Message, "goroutine ") || strings.Contains(re.Message, ".go:") {
		t.Fatalf("stack leaked into error: %q", re.Message)
	}

	// 错误不会终止连接。
	out = callWithin(t, client, "ok", nil, nil)
	if out.err != nil {
		t.Fatalf("Call after errors: %v", out.err)
	}
}

func TestConnCallLocalContextErrors(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		done := make(chan struct{})
		server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
			if method != "block" {
				return json.RawMessage(`{"ok":true}`), nil, nil
			}
			entered <- struct{}{}
			<-release
			close(done)
			return json.RawMessage(`{"done":true}`), nil, nil
		}}
		client, _ := newConnPair(t, nil, server, DefaultLimits())

		ctx, cancel := context.WithCancel(context.Background())
		callCh := startCall(ctx, client, "block", nil, nil)
		receive(t, entered)
		cancel()

		out := receive(t, callCh)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("Call error = %v, want context.Canceled", out.err)
		}
		wantNoRPCError(t, out.err)
		assertNoPending(t, client)

		// 远端仍可能执行并返回结果；迟到的结果必须被忽略，连接继续可用。
		close(release)
		receive(t, done)
		ping := callWithin(t, client, "ping", nil, nil)
		if ping.err != nil {
			t.Fatalf("Call after late result: %v", ping.err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		done := make(chan struct{})
		server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
			if method != "block" {
				return json.RawMessage(`{"ok":true}`), nil, nil
			}
			entered <- struct{}{}
			<-release
			close(done)
			return json.RawMessage(`{"done":true}`), nil, nil
		}}
		client, _ := newConnPair(t, nil, server, DefaultLimits())

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		callCh := startCall(ctx, client, "block", nil, nil)
		receive(t, entered)

		out := receive(t, callCh)
		if !errors.Is(out.err, context.DeadlineExceeded) {
			t.Fatalf("Call error = %v, want context.DeadlineExceeded", out.err)
		}
		wantNoRPCError(t, out.err)
		assertNoPending(t, client)

		close(release)
		receive(t, done)
		ping := callWithin(t, client, "ping", nil, nil)
		if ping.err != nil {
			t.Fatalf("Call after late result: %v", ping.err)
		}
	})

	t.Run("canceled-before-call", func(t *testing.T) {
		var pings atomic.Int32
		server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
			pings.Add(1)
			return json.RawMessage(`{"ok":true}`), nil, nil
		}}
		client, _ := newConnPair(t, nil, server, DefaultLimits())

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := client.Call(ctx, "ping", nil, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Call with canceled ctx: err = %v, want context.Canceled", err)
		}
		wantNoRPCError(t, err)
		if len(res.Result) != 0 {
			t.Fatalf("canceled Call returned result %s", res.Result)
		}
		if pings.Load() != 0 {
			t.Fatalf("canceled Call still reached handler %d times", pings.Load())
		}

		ping := callWithin(t, client, "ping", nil, nil)
		if ping.err != nil {
			t.Fatalf("Call after canceled call: %v", ping.err)
		}
		if pings.Load() != 1 {
			t.Fatalf("handler ping count = %d, want 1", pings.Load())
		}
	})
}

func TestConnCallLocalFailuresAreNotRPCError(t *testing.T) {
	lim := Limits{MaxHeader: 4096, MaxPayload: 8}
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		return json.RawMessage(`{"ok":true}`), nil, nil
	}}
	client, _ := newConnPair(t, nil, server, lim)

	// 本地 payload 上限失败。
	out := callWithin(t, client, "m", nil, make([]byte, 9))
	wantNoRPCError(t, out.err)
	assertNoPending(t, client)

	// 本地 params 编码失败（非法 RawMessage）。
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_, err := client.Call(ctx, "m", json.RawMessage(`{bad`), nil)
	wantNoRPCError(t, err)
	assertNoPending(t, client)

	// 自定义 MarshalJSON 返回 *Error 时，本地 params 编码失败仍必须是普通 error。
	_, err = client.Call(ctx, "m", badParams{}, nil)
	wantNoRPCError(t, err)
	assertNoPending(t, client)

	if err := client.Notify(ctx, "m", json.RawMessage(`{bad`)); err == nil {
		t.Fatal("Notify with invalid params succeeded")
	} else {
		wantNoRPCError(t, err)
	}

	// 这些本地失败不应终止连接。
	out = callWithin(t, client, "ok", nil, nil)
	if out.err != nil {
		t.Fatalf("Call after local failures: %v", out.err)
	}
	// 请求帧/结果帧的往返仍正常（上限 8 字节 payload）。
	out = callWithin(t, client, "ok", nil, []byte("12345678"))
	if out.err != nil {
		t.Fatalf("Call with 8-byte payload: %v", out.err)
	}
}

func TestConnWriteFailureIsLocalAndClosesConnection(t *testing.T) {
	writeErr := &Error{Code: "test.write_failed", Message: "intentional write failure"}
	connEnd, peerEnd := net.Pipe()
	conn := NewConn(&failWriteConn{Conn: connEnd, err: writeErr}, nil, DefaultLimits())
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peerEnd.Close()
	})
	handle := goStart(conn, context.Background())

	out := callWithin(t, conn, "m", nil, nil)
	wantNoRPCError(t, out.err)
	if !strings.Contains(out.err.Error(), "write frame") || !strings.Contains(out.err.Error(), "test.write_failed") {
		t.Fatalf("write failure error = %q", out.err)
	}
	assertNoPending(t, conn)

	// 写失败必须终止连接：Start 返回普通 error，后续调用立即本地失败。
	startErr := handle.wait(t)
	if startErr == nil {
		t.Fatal("Start returned nil after a write failure")
	}
	wantNoRPCError(t, startErr)

	after := callWithin(t, conn, "m", nil, nil)
	wantNoRPCError(t, after.err)
	if errors.Is(after.err, context.DeadlineExceeded) {
		t.Fatalf("Call after write failure waited for its context: %v", after.err)
	}
}

func TestConnNotify(t *testing.T) {
	type notice struct {
		method string
		params string
	}
	notices := make(chan notice, 4)
	holdEntered := make(chan struct{}, 1)
	release := make(chan struct{})
	server := &funcHandler{
		handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
			if method == "hold" {
				holdEntered <- struct{}{}
				<-release
				return json.RawMessage(`{"held":true}`), nil, nil
			}
			return json.RawMessage(`{"ok":true}`), nil, nil
		},
		handleNotice: func(ctx context.Context, method string, params json.RawMessage) error {
			notices <- notice{method: method, params: string(params)}
			return errors.New("notice handler error must not kill the connection")
		},
	}
	client, _ := newConnPair(t, nil, server, DefaultLimits())

	if err := client.Notify(context.Background(), "host.ping", map[string]any{"n": 1}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	got := receive(t, notices)
	if got.method != "host.ping" || got.params != `{"n":1}` {
		t.Fatalf("notice = %+v", got)
	}

	// nil params → {}；notice 没有结果/ID。
	if err := client.Notify(context.Background(), "host.tick", nil); err != nil {
		t.Fatalf("Notify(nil params): %v", err)
	}
	got = receive(t, notices)
	if got.method != "host.tick" || got.params != `{}` {
		t.Fatalf("notice = %+v", got)
	}

	// 一个被阻塞的 request handler 不得阻止 notice 的接收与处理。
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	holdCh := startCall(ctx, client, "hold", nil, nil)
	receive(t, holdEntered)

	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), time.Second)
	defer notifyCancel()
	if err := client.Notify(notifyCtx, "host.during-hold", map[string]any{"during": true}); err != nil {
		t.Fatalf("Notify while handler blocked: %v", err)
	}
	got = receive(t, notices)
	if got.method != "host.during-hold" || got.params != `{"during":true}` {
		t.Fatalf("notice while blocked = %+v", got)
	}

	close(release)
	out := receive(t, holdCh)
	if out.err != nil {
		t.Fatalf("held Call: %v", out.err)
	}
}

func TestConnResultCorrelation(t *testing.T) {
	t.Run("unknown-id-ignored", func(t *testing.T) {
		conn, peer := newRawPeer(t, nil, DefaultLimits())
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		callCh := startCall(ctx, conn, "echo", nil, nil)

		req, reqPayload, err := ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("peer read request: %v", err)
		}
		if req.Kind != KindRequest || req.ID == "" || req.Method != "echo" || len(reqPayload) != 0 {
			t.Fatalf("request = %+v payload=%q", req, reqPayload)
		}
		okTrue := true
		// 先发一个未知 ID 的结果（模拟已取消请求的迟到结果），再发真实结果。
		if err := WriteMessage(peer, Message{V: Version, Kind: KindResult, ID: "unknown-id", OK: &okTrue, Result: json.RawMessage(`{"bogus":true}`)}, nil, DefaultLimits()); err != nil {
			t.Fatalf("write unknown result: %v", err)
		}
		if err := WriteMessage(peer, Message{V: Version, Kind: KindResult, ID: req.ID, OK: &okTrue, Result: json.RawMessage(`{"real":true}`)}, []byte("pong"), DefaultLimits()); err != nil {
			t.Fatalf("write real result: %v", err)
		}

		out := receive(t, callCh)
		if out.err != nil {
			t.Fatalf("Call failed: %v", out.err)
		}
		if string(out.res.Result) != `{"real":true}` || string(out.res.Payload) != "pong" {
			t.Fatalf("result = %s payload=%q", out.res.Result, out.res.Payload)
		}
	})

	t.Run("omitted-result-normalized", func(t *testing.T) {
		conn, peer := newRawPeer(t, nil, DefaultLimits())
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		callCh := startCall(ctx, conn, "empty", nil, nil)

		req, _, err := ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("peer read request: %v", err)
		}
		okTrue := true
		if err := WriteMessage(peer, Message{V: Version, Kind: KindResult, ID: req.ID, OK: &okTrue}, nil, DefaultLimits()); err != nil {
			t.Fatalf("write result: %v", err)
		}
		out := receive(t, callCh)
		if out.err != nil {
			t.Fatalf("Call failed: %v", out.err)
		}
		if string(out.res.Result) != `{}` {
			t.Fatalf("omitted result decoded as %q, want {}", out.res.Result)
		}
	})

	t.Run("ok-false-without-error", func(t *testing.T) {
		conn, peer := newRawPeer(t, nil, DefaultLimits())
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		callCh := startCall(ctx, conn, "empty", nil, nil)

		req, _, err := ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("peer read request: %v", err)
		}
		okFalse := false
		if err := WriteMessage(peer, Message{V: Version, Kind: KindResult, ID: req.ID, OK: &okFalse}, nil, DefaultLimits()); err != nil {
			t.Fatalf("write result: %v", err)
		}
		out := receive(t, callCh)
		re := wantRPCError(t, out.err)
		if re.Code != "internal" {
			t.Fatalf("synthesized error code = %q, want internal", re.Code)
		}
	})
}

func TestConnInboundRequestValidation(t *testing.T) {
	t.Run("missing-method-replies-error", func(t *testing.T) {
		var calls atomic.Int32
		h := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
			calls.Add(1)
			return json.RawMessage(`{"ok":true}`), nil, nil
		}}
		_, peer := newRawPeer(t, h, DefaultLimits())

		if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"request","id":"m1"}`), nil)); err != nil {
			t.Fatalf("write missing-method request: %v", err)
		}
		msg, _, err := ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("read error result: %v", err)
		}
		if msg.Kind != KindResult || msg.ID != "m1" || msg.OK == nil || *msg.OK {
			t.Fatalf("result = %+v", msg)
		}
		if msg.Error == nil || msg.Error.Code != "protocol.bad_frame" {
			t.Fatalf("error = %+v, want protocol.bad_frame", msg.Error)
		}
		if calls.Load() != 0 {
			t.Fatalf("handler invoked %d times for missing-method request", calls.Load())
		}

		// 连接仍可处理正常请求。
		if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"request","id":"m2","method":"ok"}`), nil)); err != nil {
			t.Fatalf("write valid request: %v", err)
		}
		msg, _, err = ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("read valid result: %v", err)
		}
		if msg.ID != "m2" || msg.OK == nil || !*msg.OK {
			t.Fatalf("valid result = %+v", msg)
		}
		if calls.Load() != 1 {
			t.Fatalf("handler calls = %d, want 1", calls.Load())
		}
	})

	t.Run("nil-handler-replies-unsupported", func(t *testing.T) {
		_, peer := newRawPeer(t, nil, DefaultLimits())
		for _, id := range []string{"n1", "n2"} {
			if _, err := peer.Write(rawFrame([]byte(fmt.Sprintf(`{"v":1,"kind":"request","id":%q,"method":"x"}`, id)), nil)); err != nil {
				t.Fatalf("write request: %v", err)
			}
			msg, _, err := ReadMessage(peer, DefaultLimits())
			if err != nil {
				t.Fatalf("read result: %v", err)
			}
			if msg.Kind != KindResult || msg.ID != id || msg.OK == nil || *msg.OK {
				t.Fatalf("result = %+v", msg)
			}
			if msg.Error == nil || msg.Error.Code != "protocol.unsupported" {
				t.Fatalf("error = %+v, want protocol.unsupported", msg.Error)
			}
		}
	})

	t.Run("notification-without-handler-ignored", func(t *testing.T) {
		_, peer := newRawPeer(t, nil, DefaultLimits())
		if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"notice","method":"host.none"}`), nil)); err != nil {
			t.Fatalf("write notice: %v", err)
		}
		// 没有 handler 时 notice 被忽略；随后请求仍能得到回复。
		if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"request","id":"n3","method":"x"}`), nil)); err != nil {
			t.Fatalf("write request: %v", err)
		}
		msg, _, err := ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("read result: %v", err)
		}
		if msg.ID != "n3" || msg.Error == nil || msg.Error.Code != "protocol.unsupported" {
			t.Fatalf("result = %+v", msg)
		}
	})
}

func TestConnDuplicateRequestID(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	h := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		calls.Add(1)
		if method == "hold" {
			entered <- struct{}{}
			<-release
			return json.RawMessage(`{"held":true}`), nil, nil
		}
		return json.RawMessage(`{"once":true}`), nil, nil
	}}
	_, peer := newRawPeer(t, h, DefaultLimits())

	// 第一个请求在途（阻塞）时用相同 ID 再发一个。
	if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"request","id":"dup","method":"hold"}`), nil)); err != nil {
		t.Fatalf("write first request: %v", err)
	}
	receive(t, entered)
	if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"request","id":"dup","method":"other"}`), nil)); err != nil {
		t.Fatalf("write duplicate request: %v", err)
	}

	// 重复 ID 不被再次派发，而是立即返回 protocol.bad_frame 错误结果。
	msg, _, err := ReadMessage(peer, DefaultLimits())
	if err != nil {
		t.Fatalf("read duplicate result: %v", err)
	}
	if msg.Kind != KindResult || msg.ID != "dup" || msg.OK == nil || *msg.OK {
		t.Fatalf("duplicate result = %+v", msg)
	}
	if msg.Error == nil || msg.Error.Code != "protocol.bad_frame" {
		t.Fatalf("duplicate error = %+v, want protocol.bad_frame", msg.Error)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls after duplicate = %d, want 1", calls.Load())
	}

	// 原请求仍正常完成。
	close(release)
	msg, _, err = ReadMessage(peer, DefaultLimits())
	if err != nil {
		t.Fatalf("read original result: %v", err)
	}
	if msg.ID != "dup" || msg.OK == nil || !*msg.OK || string(msg.Result) != `{"held":true}` {
		t.Fatalf("original result = %+v", msg)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}

	// 请求完成后，同一 ID 可以合法复用（不能被误判为重复）。
	for i := 0; i < 2; i++ {
		if _, err := peer.Write(rawFrame([]byte(`{"v":1,"kind":"request","id":"reuse","method":"once"}`), nil)); err != nil {
			t.Fatalf("write reuse request %d: %v", i, err)
		}
		msg, _, err = ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("read reuse result %d: %v", i, err)
		}
		if msg.ID != "reuse" || msg.OK == nil || !*msg.OK || string(msg.Result) != `{"once":true}` {
			t.Fatalf("reuse result %d = %+v", i, msg)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("handler calls = %d, want 3", calls.Load())
	}
}

func TestConnHandlerFailureMapping(t *testing.T) {
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		switch method {
		case "panic":
			panic("boom")
		case "bad-json":
			return json.RawMessage(`{not-json`), nil, nil
		default:
			return json.RawMessage(`{"ok":true}`), nil, nil
		}
	}}
	client, _ := newConnPair(t, nil, server, DefaultLimits())

	out := callWithin(t, client, "panic", nil, nil)
	re := wantRPCError(t, out.err)
	if re.Code != "internal" {
		t.Fatalf("panic error code = %q, want internal", re.Code)
	}
	if strings.Contains(out.err.Error(), "goroutine ") || strings.Contains(out.err.Error(), ".go:") {
		t.Fatalf("panic stack leaked in error: %q", out.err.Error())
	}

	out = callWithin(t, client, "bad-json", nil, nil)
	re = wantRPCError(t, out.err)
	if re.Code != "protocol.bad_frame" {
		t.Fatalf("bad result error code = %q, want protocol.bad_frame", re.Code)
	}

	// 连接未因 handler 错误/非法结果而损坏。
	out = callWithin(t, client, "ok", nil, nil)
	if out.err != nil {
		t.Fatalf("Call after handler failures: %v", out.err)
	}
	if string(out.res.Result) != `{"ok":true}` {
		t.Fatalf("result = %s", out.res.Result)
	}
}

func TestConnOversizedResultBecomesError(t *testing.T) {
	lim := Limits{MaxHeader: 4096, MaxPayload: 512}
	server := &funcHandler{handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
		if method == "big" {
			return nil, make([]byte, 513), nil
		}
		return json.RawMessage(`{"ok":true}`), nil, nil
	}}
	client, _ := newConnPair(t, nil, server, lim)

	out := callWithin(t, client, "big", nil, nil)
	re := wantRPCError(t, out.err)
	if re.Code != "protocol.bad_frame" {
		t.Fatalf("oversized result error code = %q, want protocol.bad_frame", re.Code)
	}
	if len(out.res.Payload) != 0 {
		t.Fatalf("oversized result returned payload of %d bytes", len(out.res.Payload))
	}

	// 错误结果本身不超限，连接保持可用。
	out = callWithin(t, client, "ok", nil, nil)
	if out.err != nil {
		t.Fatalf("Call after oversized result: %v", out.err)
	}
}

func TestConnCloseWakesPendingAndInterruptsStart(t *testing.T) {
	conn, peer, handle := newManualPipe(t, nil, DefaultLimits())
	_ = peer.SetDeadline(time.Now().Add(testTimeout))

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	callCh := startCall(ctx, conn, "block", nil, nil)
	msg, _, err := ReadMessage(peer, DefaultLimits())
	if err != nil {
		t.Fatalf("peer read request: %v", err)
	}
	if msg.Kind != KindRequest {
		t.Fatalf("frame kind = %q, want request", msg.Kind)
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	out := receive(t, callCh)
	wantNoRPCError(t, out.err)
	if !errors.Is(out.err, errConnClosed) {
		t.Fatalf("pending error = %v, want errConnClosed", out.err)
	}

	startErr := handle.wait(t)
	wantNoRPCError(t, startErr)
	if !errors.Is(startErr, errConnClosed) {
		t.Fatalf("Start error = %v, want errConnClosed", startErr)
	}
	assertNoPending(t, conn)

	// Close 之后的 Call/Notify 必须立即返回本地错误，不能等到 ctx 超时。
	after := callWithin(t, conn, "x", nil, nil)
	wantNoRPCError(t, after.err)
	if errors.Is(after.err, context.DeadlineExceeded) {
		t.Fatalf("Call after Close waited for its context: %v", after.err)
	}
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), time.Second)
	defer notifyCancel()
	if err := conn.Notify(notifyCtx, "n", nil); err == nil {
		t.Fatal("Notify after Close succeeded")
	} else {
		wantNoRPCError(t, err)
	}
}

func TestConnCloseBeforeStart(t *testing.T) {
	connEnd, peerEnd := net.Pipe()
	t.Cleanup(func() { _ = peerEnd.Close() })
	conn := NewConn(connEnd, nil, DefaultLimits())

	if err := conn.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	err := conn.Start(context.Background())
	wantNoRPCError(t, err)
	if !errors.Is(err, errConnClosed) {
		t.Fatalf("Start error = %v, want errConnClosed", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := conn.Call(ctx, "x", nil, nil); err == nil {
		t.Fatal("Call on closed conn succeeded")
	} else {
		wantNoRPCError(t, err)
	}
	if err := conn.Notify(ctx, "n", nil); err == nil {
		t.Fatal("Notify on closed conn succeeded")
	} else {
		wantNoRPCError(t, err)
	}
}

// gateRW 在第一次 Read 时关闭 readStarted，用来确认 Start 已进入读循环。
type gateRW struct {
	io.ReadWriteCloser
	readStarted chan struct{}
	once        sync.Once
}

func (g *gateRW) Read(p []byte) (int, error) {
	g.once.Do(func() { close(g.readStarted) })
	return g.ReadWriteCloser.Read(p)
}

func TestConnStartTwiceAndContextCancel(t *testing.T) {
	t.Run("start-twice", func(t *testing.T) {
		connEnd, peerEnd := net.Pipe()
		g := &gateRW{ReadWriteCloser: connEnd, readStarted: make(chan struct{})}
		conn := NewConn(g, nil, DefaultLimits())
		t.Cleanup(func() {
			_ = conn.Close()
			_ = peerEnd.Close()
		})
		startErr := make(chan error, 1)
		go func() { startErr <- conn.Start(context.Background()) }()
		receive(t, g.readStarted)

		err := conn.Start(context.Background())
		wantNoRPCError(t, err)

		if err := conn.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case first := <-startErr:
			wantNoRPCError(t, first)
			if !errors.Is(first, errConnClosed) {
				t.Fatalf("first Start error = %v, want errConnClosed", first)
			}
		case <-time.After(testTimeout):
			t.Fatal("first Start did not return after Close")
		}
	})

	t.Run("ctx-cancel-fails-pending", func(t *testing.T) {
		connEnd, peerEnd := net.Pipe()
		g := &gateRW{ReadWriteCloser: connEnd, readStarted: make(chan struct{})}
		conn := NewConn(g, nil, DefaultLimits())
		t.Cleanup(func() {
			_ = conn.Close()
			_ = peerEnd.Close()
		})
		ctx, cancel := context.WithCancel(context.Background())
		startErr := make(chan error, 1)
		go func() { startErr <- conn.Start(ctx) }()
		receive(t, g.readStarted)

		// 一个没有任何取消的 pending Call：连接被 Start 的 ctx 终止时，它必须
		// 收到本地错误，而不是永远等待。
		callCh := startCall(context.Background(), conn, "x", nil, nil)
		readErr := make(chan error, 1)
		go func() {
			_, _, err := ReadMessage(peerEnd, DefaultLimits())
			readErr <- err
		}()
		select {
		case err := <-readErr:
			if err != nil {
				t.Fatalf("peer read request: %v", err)
			}
		case <-time.After(testTimeout):
			t.Fatal("peer did not read request")
		}

		cancel()
		select {
		case err := <-startErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Start error = %v, want context.Canceled", err)
			}
			wantNoRPCError(t, err)
		case <-time.After(testTimeout):
			t.Fatal("Start did not return after ctx cancel")
		}

		out := receive(t, callCh)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("pending Call error = %v, want context.Canceled", out.err)
		}
		wantNoRPCError(t, out.err)
		assertNoPending(t, conn)
	})
}

func TestConnPeerCloseFailsPending(t *testing.T) {
	conn, peer, handle := newManualPipe(t, nil, DefaultLimits())
	_ = peer.SetDeadline(time.Now().Add(testTimeout))

	const n = 2
	cancelFuncs := make([]context.CancelFunc, 0, n)
	callChs := make([]<-chan testCallResult, 0, n)
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		cancelFuncs = append(cancelFuncs, cancel)
		callChs = append(callChs, startCall(ctx, conn, "block", nil, nil))
	}
	defer func() {
		for _, cancel := range cancelFuncs {
			cancel()
		}
	}()

	for i := 0; i < n; i++ {
		msg, _, err := ReadMessage(peer, DefaultLimits())
		if err != nil {
			t.Fatalf("peer read request %d: %v", i, err)
		}
		if msg.Kind != KindRequest {
			t.Fatalf("frame kind = %q, want request", msg.Kind)
		}
	}
	if err := peer.Close(); err != nil {
		t.Fatalf("peer Close: %v", err)
	}

	startErr := handle.wait(t)
	wantNoRPCError(t, startErr)
	if !errors.Is(startErr, io.EOF) {
		t.Fatalf("Start error = %v, want io.EOF", startErr)
	}
	for i, ch := range callChs {
		out := receive(t, ch)
		wantNoRPCError(t, out.err)
		if !errors.Is(out.err, io.EOF) {
			t.Fatalf("pending Call %d error = %v, want io.EOF", i, out.err)
		}
	}
	assertNoPending(t, conn)

	after := callWithin(t, conn, "x", nil, nil)
	wantNoRPCError(t, after.err)
	if errors.Is(after.err, context.DeadlineExceeded) {
		t.Fatalf("Call after peer close waited for its context: %v", after.err)
	}
}

func TestConnProtocolErrorFailsPending(t *testing.T) {
	lim := Limits{MaxHeader: 512, MaxPayload: 512}
	tests := []struct {
		name string
		raw  []byte
		code string
	}{
		{name: "bad-json", raw: rawFrame([]byte(`{not-json`), nil), code: "protocol.bad_frame"},
		{name: "non-utf8", raw: rawFrame([]byte("{\"v\":1,\"kind\":\"request\",\"method\":\"\xff\"}"), nil), code: "protocol.bad_frame"},
		{name: "version-mismatch", raw: rawFrame([]byte(`{"v":2,"kind":"request"}`), nil), code: "protocol.version_mismatch"},
		{name: "unknown-kind", raw: rawFrame([]byte(`{"v":1,"kind":"alien"}`), nil), code: "protocol.unsupported"},
		{name: "hello-after-handshake", raw: rawFrame([]byte(`{"v":1,"kind":"hello","pluginId":"x"}`), nil), code: "protocol.unsupported"},
		{name: "header-over-limit", raw: []byte{0, 0, 2, 1}, code: "protocol.bad_frame"}, // 513 > maxHeader 512
		{name: "payload-over-limit", raw: rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":513}`), nil), code: "protocol.bad_frame"},
		{name: "result-missing-ok", raw: rawFrame([]byte(`{"v":1,"kind":"result","id":"x"}`), nil), code: "protocol.bad_frame"},
		{name: "result-missing-id", raw: rawFrame([]byte(`{"v":1,"kind":"result","ok":true}`), nil), code: "protocol.bad_frame"},
		{name: "request-missing-id", raw: rawFrame([]byte(`{"v":1,"kind":"request","method":"m"}`), nil), code: "protocol.bad_frame"},
		{name: "notice-missing-method", raw: rawFrame([]byte(`{"v":1,"kind":"notice"}`), nil), code: "protocol.bad_frame"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn, peer, handle := newManualPipe(t, nil, lim)
			_ = peer.SetDeadline(time.Now().Add(testTimeout))

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			callCh := startCall(ctx, conn, "echo", nil, nil)

			req, _, err := ReadMessage(peer, lim)
			if err != nil {
				t.Fatalf("peer read request: %v", err)
			}
			if req.Kind != KindRequest {
				t.Fatalf("frame kind = %q, want request", req.Kind)
			}
			if _, err := peer.Write(tc.raw); err != nil {
				t.Fatalf("peer write malformed frame: %v", err)
			}

			// Start 仍返回带 protocol.* code 的 *Error（协议诊断）。
			startErr := handle.wait(t)
			wantCode(t, startErr, tc.code)

			// 但 pending 的 Call 只得到本地普通 error，不能是 *Error。
			out := receive(t, callCh)
			wantNoRPCError(t, out.err)
			if errors.Is(out.err, context.DeadlineExceeded) {
				t.Fatalf("pending Call waited for its context instead of failing with the connection: %v", out.err)
			}
			if !strings.Contains(out.err.Error(), tc.code) {
				t.Fatalf("pending Call error %q does not mention %q", out.err, tc.code)
			}
			assertNoPending(t, conn)
		})
	}
}

func TestConnStartPeerCloseReturnsEOF(t *testing.T) {
	connEnd, peerEnd := net.Pipe()
	conn := NewConn(connEnd, nil, DefaultLimits())
	t.Cleanup(func() { _ = conn.Close() })
	handle := goStart(conn, context.Background())

	if err := peerEnd.Close(); err != nil {
		t.Fatalf("peer Close: %v", err)
	}
	err := handle.wait(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("Start error = %v, want io.EOF", err)
	}
	wantNoRPCError(t, err)
	if closeErr := conn.Close(); closeErr != nil {
		t.Fatalf("Close after peer close: %v", closeErr)
	}
}

func TestConnNoGoroutineLeak(t *testing.T) {
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	base := runtime.NumGoroutine()

	for i := 0; i < 6; i++ {
		clientEnd, serverEnd := net.Pipe()
		server := NewConn(serverEnd, &funcHandler{
			handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
				return json.RawMessage(`{"ok":true}`), nil, nil
			},
			handleNotice: func(ctx context.Context, method string, params json.RawMessage) error { return nil },
		}, DefaultLimits())
		client := NewConn(clientEnd, nil, DefaultLimits())

		ctx, cancel := context.WithCancel(context.Background())
		startErrs := make(chan error, 2)
		go func() { startErrs <- server.Start(ctx) }()
		go func() { startErrs <- client.Start(ctx) }()

		var wg sync.WaitGroup
		for j := 0; j < 5; j++ {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				callCtx, callCancel := context.WithTimeout(context.Background(), testTimeout)
				defer callCancel()
				if _, err := client.Call(callCtx, "work", map[string]int{"j": j}, nil); err != nil {
					t.Errorf("iteration %d call %d: %v", i, j, err)
				}
			}(j)
			if err := client.Notify(context.Background(), "tick", map[string]int{"i": i}); err != nil {
				t.Errorf("iteration %d notify: %v", i, err)
			}
		}
		wg.Wait()

		cancel()
		_ = client.Close()
		_ = server.Close()
		for k := 0; k < 2; k++ {
			select {
			case err := <-startErrs:
				if err == nil {
					t.Errorf("iteration %d: Start returned nil error", i)
				}
			case <-time.After(testTimeout):
				t.Fatalf("iteration %d: Start did not return", i)
			}
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.GC()
		now := runtime.NumGoroutine()
		if now <= base+4 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutine leak: baseline %d, now %d", base, now)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConnHandshakeThenSameConnectionServes 覆盖 hello/welcome 握手后把同一
// 字节流交给 Conn 的路径（使用真实帧编解码与双向并发）。
func TestConnHandshakeThenSameConnectionServes(t *testing.T) {
	limits := DefaultLimits()
	pluginEnd, kernelEnd := net.Pipe()

	type pluginOutcome struct {
		ctxErr error
	}
	pluginDone := make(chan pluginOutcome, 1)
	served := make(chan struct{})
	go func() {
		// 1) 插件发 hello。
		hello := Message{
			V:            Version,
			Kind:         KindHello,
			PluginID:     "pty",
			Version:      "1.0.0",
			Capabilities: []string{"pty.v1"},
		}
		if err := WriteMessage(pluginEnd, hello, nil, limits); err != nil {
			pluginDone <- pluginOutcome{ctxErr: fmt.Errorf("write hello: %w", err)}
			return
		}
		// 2) 等 welcome。
		msg, _, err := ReadMessage(pluginEnd, limits)
		if err != nil {
			pluginDone <- pluginOutcome{ctxErr: fmt.Errorf("read welcome: %w", err)}
			return
		}
		if msg.Kind != KindWelcome || msg.V != Version {
			pluginDone <- pluginOutcome{ctxErr: fmt.Errorf("welcome = %+v", msg)}
			return
		}
		// 3) 握手完成后同一连接到 Conn。
		pluginConn := NewConn(pluginEnd, &funcHandler{
			handleRequest: func(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
				if method != "plugin.request" {
					return nil, nil, &Error{Code: "protocol.unsupported", Message: "unknown plugin method " + method}
				}
				var p struct {
					Capability string `json:"capability"`
					Op         string `json:"op"`
				}
				if err := json.Unmarshal(params, &p); err != nil {
					return nil, nil, &Error{Code: "protocol.bad_frame", Message: "bad plugin.request params"}
				}
				out, err := json.Marshal(map[string]any{
					"echoOp":     p.Op,
					"echoCap":    p.Capability,
					"gotPayload": string(payload),
				})
				if err != nil {
					return nil, nil, err
				}
				close(served)
				return out, []byte("plugin-payload"), nil
			},
		}, limits)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan error, 1)
		go func() { started <- pluginConn.Start(ctx) }()

		select {
		case <-served:
			// 请求已处理；内核会在拿到结果后关闭连接，Start 随之返回。
			<-started
			pluginDone <- pluginOutcome{}
		case err := <-started:
			pluginDone <- pluginOutcome{ctxErr: fmt.Errorf("plugin conn stopped before serving: %w", err)}
		case <-time.After(testTimeout):
			pluginDone <- pluginOutcome{ctxErr: fmt.Errorf("plugin did not serve the request in time")}
		}
		_ = pluginConn.Close()
	}()

	// 内核侧：读 hello、校验、回 welcome，然后把同一端交给 Conn。
	t.Cleanup(func() {
		_ = kernelEnd.Close()
		_ = pluginEnd.Close()
	})
	_ = kernelEnd.SetDeadline(time.Now().Add(testTimeout))

	hello, helloPayload, err := ReadMessage(kernelEnd, limits)
	if err != nil {
		t.Fatalf("kernel read hello: %v", err)
	}
	if hello.V != Version || hello.Kind != KindHello || hello.PluginID != "pty" ||
		hello.Version != "1.0.0" || len(hello.Capabilities) != 1 || hello.Capabilities[0] != "pty.v1" {
		t.Fatalf("hello = %+v", hello)
	}
	if len(helloPayload) != 0 {
		t.Fatalf("hello carried payload %x", helloPayload)
	}
	welcome := Message{V: Version, Kind: KindWelcome, Limits: map[string]any{"maxPayload": 1 << 20}}
	if err := WriteMessage(kernelEnd, welcome, nil, limits); err != nil {
		t.Fatalf("kernel write welcome: %v", err)
	}

	kernelConn := NewConn(kernelEnd, nil, limits)
	// 握手后可能还有旧的读 deadline，交给 Conn 前清掉。
	_ = kernelEnd.SetDeadline(time.Time{})
	startCtx, startCancel := context.WithCancel(context.Background())
	defer startCancel()
	handle := goStart(kernelConn, startCtx)
	t.Cleanup(func() {
		_ = kernelConn.Close()
		select {
		case <-handle.done:
		case <-time.After(testTimeout):
			t.Errorf("kernel Conn.Start did not return during cleanup")
		}
	})

	out := callWithin(t, kernelConn, "plugin.request", map[string]any{"capability": "pty.v1", "op": "pty.create"}, []byte("kernel-payload"))
	if out.err != nil {
		t.Fatalf("Call(plugin.request): %v", out.err)
	}
	var got struct {
		EchoOp     string `json:"echoOp"`
		EchoCap    string `json:"echoCap"`
		GotPayload string `json:"gotPayload"`
	}
	if err := json.Unmarshal(out.res.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", out.res.Result, err)
	}
	if got.EchoOp != "pty.create" || got.EchoCap != "pty.v1" || got.GotPayload != "kernel-payload" {
		t.Fatalf("plugin result = %+v", got)
	}
	if string(out.res.Payload) != "plugin-payload" {
		t.Fatalf("plugin result payload = %q", out.res.Payload)
	}

	// 请求完成后让插件侧 Conn 退出，确认握手后的连接清理路径。
	if err := kernelConn.Close(); err != nil {
		t.Fatalf("kernelConn.Close: %v", err)
	}
	select {
	case outcome := <-pluginDone:
		if outcome.ctxErr != nil {
			t.Fatalf("plugin side: %v", outcome.ctxErr)
		}
	case <-time.After(testTimeout):
		t.Fatal("plugin side did not finish")
	}
}

func TestConnHandshakeCodecMessages(t *testing.T) {
	// hello/welcome 是合法本地帧，编解码后可原样往返；不是 Conn 运行期 kind。
	hello := Message{
		V:            Version,
		Kind:         KindHello,
		PluginID:     "fs",
		Version:      "2.0.0",
		Capabilities: []string{"fs.v1"},
	}
	raw := mustEncodeFrame(t, hello, nil, DefaultLimits())
	msg, payload, err := DecodeMessage(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("DecodeMessage(hello): %v", err)
	}
	if msg.Kind != KindHello || msg.PluginID != "fs" || msg.Version != "2.0.0" || len(payload) != 0 {
		t.Fatalf("hello round trip = %+v", msg)
	}

	welcome := Message{V: Version, Kind: KindWelcome, Limits: map[string]any{"maxPayload": float64(1 << 20)}}
	raw = mustEncodeFrame(t, welcome, nil, DefaultLimits())
	msg, _, err = DecodeMessage(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("DecodeMessage(welcome): %v", err)
	}
	if msg.Kind != KindWelcome || msg.Limits["maxPayload"] != float64(1<<20) {
		t.Fatalf("welcome round trip = %+v", msg)
	}
}
