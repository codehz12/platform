package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
)

// Handler 是 Conn 收到对端请求/通知时的回调。
type Handler interface {
	HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (result json.RawMessage, resultPayload []byte, err error)
	HandleNotice(ctx context.Context, method string, params json.RawMessage) error
}

// Result 是一次请求的返回结果。
type Result struct {
	Result  json.RawMessage
	Payload []byte
}

// errConnClosed 是连接关闭的本地错误。它故意不是 *Error：*Error 只用于表示
// 远端返回的结构化错误（见 Conn.Call 的约定）。
var errConnClosed = errors.New("rpc: connection closed")

// callOutcome 是一次 Call 的完成结果；err 非空时是远端 *Error（ok:false）
// 或本地普通 error（连接关闭、协议/IO 故障等）。
type callOutcome struct {
	result Result
	err    error
}

type pendingCall struct {
	ch chan callOutcome
}

// Conn 是一条本地 RPC 双向连接。
//
// 生命周期：NewConn 只做构造，不启动任何 goroutine；Start 启动唯一读循环，
// 直到 Start 的 ctx 取消、对端关闭或协议/IO 错误；读循环结束时连接被关闭，
// 所有待决 Call 失败。入站 request/notice 各自在独立 goroutine 中处理，
// 因此 handler 可以反向调用同一 Conn.Call 而不会与读循环互锁。
//
// 写方向用容量 1 的信号量串行化，保证一帧的字节不会被并发写交错；读取方
// 只由 Start 的单读循环负责。Close 幂等，可随时调用（包括 Start 之前或
// 并发于 Start）。
type Conn struct {
	rw     io.ReadWriteCloser
	h      Handler
	limits Limits

	// ctx 是连接级上下文：传给入站 handler，关闭连接时取消。
	ctx    context.Context
	cancel context.CancelFunc

	writeSem chan struct{}
	done     chan struct{}

	nextID atomic.Uint64

	mu          sync.Mutex
	pending     map[string]*pendingCall
	inbound     map[string]struct{}
	started     bool
	closed      bool
	termErr     error
	rwCloseErr  error
	shutdownOne sync.Once
}

// NewConn 用底层流、回调处理器和限制构造连接；真正的收发由 Start 启动。
func NewConn(rw io.ReadWriteCloser, h Handler, limits Limits) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	return &Conn{
		rw:       rw,
		h:        h,
		limits:   normalizeLimits(limits),
		ctx:      ctx,
		cancel:   cancel,
		writeSem: make(chan struct{}, 1),
		done:     make(chan struct{}),
		pending:  make(map[string]*pendingCall),
		inbound:  make(map[string]struct{}),
	}
}

// localize 把内部原因转换为 Call 的本地错误：任何 *Error（例如读循环的
// protocol.* 错误）都不得作为 *Error 暴露给 Call 的调用方，因为 *Error 只表示
// 远端 ok:false 的 error。其他 error（IO、context、连接关闭）保持原样。
func localize(err error) error {
	if err == nil {
		return errConnClosed
	}
	var re *Error
	if errors.As(err, &re) {
		return fmt.Errorf("rpc: connection failed: %s", re.Error())
	}
	return err
}

// terminalErr 返回 Start 的终止原因（协议错误保留 *Error，便于 Start 的调用方
// 诊断）；pending 的 Call 另经 localize 处理。
func (c *Conn) terminalErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.termErr != nil {
		return c.termErr
	}
	return errConnClosed
}

// shutdown 以 cause 终止连接：关闭底层流、取消 handler 上下文、让所有待决
// Call 失败。只有第一次调用生效，后续调用返回首次记录的原因。
func (c *Conn) shutdown(cause error) error {
	if cause == nil {
		cause = errConnClosed
	}
	c.shutdownOne.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.termErr = cause
		pending := c.pending
		c.pending = make(map[string]*pendingCall)
		c.inbound = make(map[string]struct{})
		rw := c.rw
		c.mu.Unlock()

		// 先取消连接级上下文，让 handler 和等待它的反向 Call 尽快退出。
		c.cancel()
		var closeErr error
		if rw != nil {
			closeErr = rw.Close()
		}
		c.mu.Lock()
		c.rwCloseErr = closeErr
		c.mu.Unlock()

		// done 唤醒所有等待写锁/关闭的 goroutine；pending 用普通 error 唤醒。
		close(c.done)
		for _, p := range pending {
			p.ch <- callOutcome{err: localize(cause)}
		}
	})
	c.mu.Lock()
	err := c.termErr
	c.mu.Unlock()
	return err
}

// writeFrame 串行写出一帧完整字节。ctx 只约束等待写锁与写入前的取消；
// 一旦开始写，要中断阻塞写只能依靠 Close/对端关闭底层流。
func (c *Conn) writeFrame(ctx context.Context, frame []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return localize(c.terminalErr())
	}
	defer func() { <-c.writeSem }()

	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	closed := c.closed
	term := c.termErr
	rw := c.rw
	c.mu.Unlock()
	if closed {
		return localize(term)
	}
	if rw == nil {
		err := errors.New("rpc: connection has no underlying stream")
		c.shutdown(err)
		return err
	}
	if err := writeAll(rw, frame); err != nil {
		// 写失败属于本地故障：即使底层 Writer 返回的是 *Error 之类的错误，
		// 也不能把它当作远端 ok:false 的 *Error 交给 Call 的调用方。连接
		// 的终止原因同样使用这个普通 error。
		localErr := fmt.Errorf("rpc: write frame: %s", err.Error())
		c.shutdown(localErr)
		return localErr
	}
	return nil
}

// removePending 在取消/写失败时移除一个待决请求；结果已到达时是 no-op。
func (c *Conn) removePending(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// clearInbound 结束一个入站请求的 ID 登记。在真正写回结果之前调用，避免
// 对端收到结果后立即复用 ID 时被误判为重复。
func (c *Conn) clearInbound(id string) {
	c.mu.Lock()
	delete(c.inbound, id)
	c.mu.Unlock()
}

// marshalParams 把 Call/Notify 的 params 统一编码为 JSON。nil 或空的
// json.RawMessage 视为空对象 {}。失败是本地普通 error。
func marshalParams(params any) (json.RawMessage, error) {
	switch v := params.(type) {
	case nil:
		return json.RawMessage(`{}`), nil
	case json.RawMessage:
		if len(v) == 0 {
			return json.RawMessage(`{}`), nil
		}
		if !json.Valid(v) {
			return nil, errors.New("rpc: params is not valid JSON")
		}
		return v, nil
	case *json.RawMessage:
		if v == nil || len(*v) == 0 {
			return json.RawMessage(`{}`), nil
		}
		if !json.Valid(*v) {
			return nil, errors.New("rpc: params is not valid JSON")
		}
		return *v, nil
	default:
		raw, err := json.Marshal(params)
		if err != nil {
			// 不包装底层错误链：params 的 MarshalJSON 可能返回 *Error，
			// 但这里的失败是本地编码失败，不能暴露成远端 *Error。
			return nil, fmt.Errorf("rpc: marshal params: %v", err)
		}
		return raw, nil
	}
}

// Start 在连接上启动唯一读循环，阻塞直到读循环结束。
//
// ctx 取消会关闭连接并返回 ctx.Err()；对端在帧边界关闭返回 io.EOF（或其他
// 读错误）；协议错误返回 *Error（protocol.*）；本地 Close 中断时返回普通
// error（rpc: connection closed）。Start 返回前一定已经关闭底层流并让所有
// 待决 Call 失败。每个 Conn 只能调用一次 Start；重复调用或对已关闭连接调用
// 返回错误。
func (c *Conn) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return errors.New("rpc: Start called more than once")
	}
	c.started = true
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return c.terminalErr()
	}
	if err := ctx.Err(); err != nil {
		c.shutdown(err)
		return err
	}

	// ctx 取消时关闭连接，让阻塞在 ReadMessage 的读循环返回。
	stop := context.AfterFunc(ctx, func() {
		err := ctx.Err()
		if err == nil {
			err = context.Canceled
		}
		c.shutdown(err)
	})
	defer stop()

	for {
		msg, payload, err := ReadMessage(c.rw, c.limits)
		if err != nil {
			c.shutdown(err)
			return c.terminalErr()
		}
		if err := c.dispatch(msg, payload); err != nil {
			c.shutdown(err)
			return c.terminalErr()
		}
	}
}

// dispatch 把一帧已解码的消息交给对应处理器。返回非 nil 表示协议违规，
// 读循环会关闭连接；入站 request/notice 的实际处理在独立 goroutine 中。
func (c *Conn) dispatch(msg Message, payload []byte) error {
	switch msg.Kind {
	case KindRequest:
		return c.dispatchRequest(msg, payload)
	case KindResult:
		return c.dispatchResult(msg, payload)
	case KindNotice:
		return c.dispatchNotice(msg)
	default:
		return &Error{Code: "protocol.unsupported", Message: "rpc: unexpected message kind for a running connection", Details: map[string]any{"kind": msg.Kind}}
	}
}

func (c *Conn) dispatchRequest(msg Message, payload []byte) error {
	if msg.ID == "" {
		// 没有 ID 无法回结果；这是对端的协议违规。
		return &Error{Code: "protocol.bad_frame", Message: "rpc: request is missing id"}
	}
	if msg.Method == "" {
		go c.sendErrorResult(msg.ID, &Error{Code: "protocol.bad_frame", Message: "rpc: request is missing method"})
		return nil
	}
	h := c.h
	if h == nil {
		go c.sendErrorResult(msg.ID, &Error{Code: "protocol.unsupported", Message: "rpc: no handler registered for request", Details: map[string]any{"method": msg.Method}})
		return nil
	}

	c.mu.Lock()
	_, duplicate := c.inbound[msg.ID]
	if !duplicate {
		c.inbound[msg.ID] = struct{}{}
	}
	c.mu.Unlock()
	if duplicate {
		// 同一 ID 仍在处理中：不再次调用 handler，也不终止整条连接；回一个
		// 明确的协议错误结果，原请求仍会正常完成。
		go c.sendErrorResult(msg.ID, &Error{Code: "protocol.bad_frame", Message: "rpc: duplicate in-flight request id", Details: map[string]any{"id": msg.ID}})
		return nil
	}
	go c.serveRequest(h, msg, payload)
	return nil
}

func (c *Conn) dispatchResult(msg Message, payload []byte) error {
	if msg.ID == "" {
		return &Error{Code: "protocol.bad_frame", Message: "rpc: result is missing id"}
	}
	if msg.OK == nil {
		return &Error{Code: "protocol.bad_frame", Message: "rpc: result is missing ok", Details: map[string]any{"id": msg.ID}}
	}

	c.mu.Lock()
	p, ok := c.pending[msg.ID]
	if ok {
		delete(c.pending, msg.ID)
	}
	c.mu.Unlock()
	if !ok {
		// 未知 ID：通常是调用方已经超时/取消后迟到的结果，忽略即可；不能
		// 因此关闭连接，否则一次超时就会拖垮所有并发请求。
		return nil
	}

	var out callOutcome
	if *msg.OK {
		result := msg.Result
		if len(result) == 0 {
			// 对端省略空 result 时统一给 {}，保证调用方可以直接解码。
			result = json.RawMessage(`{}`)
		}
		out.result = Result{Result: result, Payload: payload}
	} else {
		rpcErr := msg.Error
		if rpcErr == nil {
			rpcErr = &Error{Code: "internal", Message: "rpc: remote returned ok=false without an error"}
		}
		out.err = rpcErr
	}
	p.ch <- out
	return nil
}

func (c *Conn) dispatchNotice(msg Message) error {
	if msg.Method == "" {
		return &Error{Code: "protocol.bad_frame", Message: "rpc: notice is missing method"}
	}
	h := c.h
	if h == nil {
		return nil
	}
	go c.serveNotice(h, msg)
	return nil
}

// sendErrorResult 在独立 goroutine 中发送一个 ok:false 的错误结果。用于
// 读循环本身发现的、仍可按 ID 对应的请求错误，避免写阻塞读循环。
func (c *Conn) sendErrorResult(id string, rpcErr *Error) {
	msg := Message{V: Version, Kind: KindResult, ID: id, OK: boolPtr(false), Error: rpcErr}
	frame, err := EncodeMessage(msg, nil, c.limits)
	if err != nil {
		// 错误对象本身无法编码（例如 details 含不可序列化值）时退化为通用错误。
		fallback := Message{V: Version, Kind: KindResult, ID: id, OK: boolPtr(false), Error: &Error{Code: "internal", Message: "rpc: request rejected"}}
		frame, err = EncodeMessage(fallback, nil, c.limits)
		if err != nil {
			c.shutdown(err)
			return
		}
	}
	if err := c.writeFrame(context.Background(), frame); err != nil {
		c.shutdown(err)
	}
}

// serveRequest 在独立 goroutine 中执行入站请求并写回结果。
func (c *Conn) serveRequest(h Handler, msg Message, payload []byte) {
	result, resultPayload, err := callHandlerSafely(c.ctx, h, msg, payload)

	out := Message{V: Version, Kind: KindResult, ID: msg.ID}
	var outPayload []byte
	if err != nil {
		out.OK = boolPtr(false)
		out.Error = asRPCError(err)
	} else {
		if len(result) == 0 {
			result = json.RawMessage(`{}`)
		}
		out.OK = boolPtr(true)
		out.Result = result
		outPayload = resultPayload
	}

	c.clearInbound(msg.ID)

	frame, encErr := EncodeMessage(out, outPayload, c.limits)
	if encErr != nil {
		// handler 的 result/resultPayload 不满足限制或不是合法 JSON：向对端回
		// 明确的错误结果，而不是让连接静默卡住。错误对象不可编码时再退化。
		fbErr := &Error{Code: "internal", Message: "rpc: result could not be encoded"}
		var re *Error
		if errors.As(encErr, &re) && re != nil {
			fbErr = &Error{Code: re.Code, Message: re.Message, Retryable: re.Retryable}
		}
		fallback := Message{V: Version, Kind: KindResult, ID: msg.ID, OK: boolPtr(false), Error: fbErr}
		frame, encErr = EncodeMessage(fallback, nil, c.limits)
		if encErr != nil {
			c.shutdown(encErr)
			return
		}
	}
	if err := c.writeFrame(context.Background(), frame); err != nil {
		c.shutdown(err)
	}
}

// serveNotice 在独立 goroutine 中执行入站通知。通知没有结果帧，handler 返回
// 的错误无法回传；host.* 调用应使用 request 而不是 notice。
func (c *Conn) serveNotice(h Handler, msg Message) {
	defer func() { _ = recover() }()
	_ = h.HandleNotice(c.ctx, msg.Method, msg.Params)
}

// callHandlerSafely 调用 handler 并把 panic 转成内部错误，避免一个插件的
// 错误处理代码拖垮整个进程；不把 panic 栈发给对端。
func callHandlerSafely(ctx context.Context, h Handler, msg Message, payload []byte) (result json.RawMessage, resultPayload []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			result = nil
			resultPayload = nil
			err = &Error{Code: "internal", Message: "rpc: request handler panicked"}
		}
	}()
	return h.HandleRequest(ctx, msg.Method, msg.Params, payload)
}

// asRPCError 把 handler 返回的错误映射为结果帧里的 *Error：*Error（含包装）
// 保留原 Code/Message/Retryable/Details；其他错误统一为 internal，且不附带栈。
func asRPCError(err error) *Error {
	if err == nil {
		return nil
	}
	var re *Error
	if errors.As(err, &re) && re != nil {
		return re
	}
	return &Error{Code: "internal", Message: "rpc: handler error: " + err.Error()}
}

// Call 向对端发起一个请求并等待匹配结果，支持并发与乱序完成。
//
// 返回约定：
//   - 远端 ok:false 的 error 以 *Error 返回，Code/Message/Retryable/Details 原样。
//   - 本地故障（ctx 取消/超时、连接关闭、写失败、连接因协议/IO 错误终止导致
//     的 pending 失败、params 编码失败等）返回非 *Error 的普通 error；
//     ctx 取消/超时返回 ctx.Err()。
//
// ctx 取消只停止本地等待并清理 pending，不会取消远端已收到的请求。
func (c *Conn) Call(ctx context.Context, method string, params any, payload []byte) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	paramsRaw, err := marshalParams(params)
	if err != nil {
		return Result{}, err
	}

	id := "rpc-" + strconv.FormatUint(c.nextID.Add(1), 10)
	msg := Message{V: Version, Kind: KindRequest, ID: id, Method: method, Params: paramsRaw}
	frame, err := EncodeMessage(msg, payload, c.limits)
	if err != nil {
		// 本地编码/限制失败不是远端错误，不能以 *Error 暴露。
		return Result{}, fmt.Errorf("rpc: encode request: %s", err.Error())
	}

	p := &pendingCall{ch: make(chan callOutcome, 1)}
	c.mu.Lock()
	if c.closed {
		term := c.termErr
		c.mu.Unlock()
		return Result{}, localize(term)
	}
	c.pending[id] = p
	c.mu.Unlock()

	if err := c.writeFrame(ctx, frame); err != nil {
		c.removePending(id)
		return Result{}, err
	}

	select {
	case <-ctx.Done():
		c.removePending(id)
		return Result{}, ctx.Err()
	case out := <-p.ch:
		// 结果与 ctx 取消同时就绪时，本地取消/超时优先返回 ctx.Err()。
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if out.err != nil {
			return Result{}, out.err
		}
		return out.result, nil
	}
}

// Notify 向对端发送一条单向 notice（无 ID、不等结果）。失败均为本地普通 error。
func (c *Conn) Notify(ctx context.Context, method string, params any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	paramsRaw, err := marshalParams(params)
	if err != nil {
		return err
	}
	msg := Message{V: Version, Kind: KindNotice, Method: method, Params: paramsRaw}
	frame, err := EncodeMessage(msg, nil, c.limits)
	if err != nil {
		return fmt.Errorf("rpc: encode notice: %s", err.Error())
	}
	return c.writeFrame(ctx, frame)
}

// Close 关闭底层连接并唤醒所有等待者。可重复调用、可随时调用；第一次关闭
// 返回底层 Close 的错误，之后返回 nil。已启动的 Start 被中断时返回普通
// error（rpc: connection closed）。
func (c *Conn) Close() error {
	c.mu.Lock()
	already := c.closed
	c.mu.Unlock()
	if already {
		return nil
	}
	c.shutdown(errConnClosed)
	c.mu.Lock()
	err := c.rwCloseErr
	c.mu.Unlock()
	return err
}

func boolPtr(v bool) *bool { return &v }
