package pluginkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"platform/pkg/rpc"
)

// 本地 RPC 方法名（design/server/plugins/rpc.md）。内核 → 插件的方法以 plugin. 开头。
const (
	methodPluginRequest     = "plugin.request"
	methodPluginStreamApply = "plugin.stream.apply"
	methodPluginPing        = "plugin.ping"
	methodPluginShutdown    = "plugin.shutdown"
	methodPluginStreamClose = "plugin.stream.closed"
)

// dialRetryInterval 是连接内核 socket 时的短暂重试间隔（调用方可能刚监听）。
const dialRetryInterval = 20 * time.Millisecond

// dialRetryWindow 是无 ctx 截止时间时插件侧连接 socket 的最长等待窗口；
// 超过后返回明确错误而不是无限重试（内核通常在 exec 插件前已监听）。
const dialRetryWindow = 2 * time.Second

// dispatcher 是插件侧的消息分派器：实现 rpc.Handler，把内核经本地 RPC 发来的
// plugin.* 方法分派到 Plugin 接口，并由 hostClient 承载反向的 host.* 调用。
type dispatcher struct {
	plugin Plugin
	host   *hostClient

	shutdownRequested atomic.Bool
	shutdownOnce      sync.Once
	shutdownErr       error
}

// 编译期确认 dispatcher 可以作为 rpc.Conn 的入站处理器。
var _ rpc.Handler = (*dispatcher)(nil)

// newDispatcher 构造分派器；rpc 连接在握手完成后由 serve 绑定到 host 客户端。
func newDispatcher(plugin Plugin) *dispatcher {
	return &dispatcher{
		plugin: plugin,
		host:   &hostClient{},
	}
}

// serve 完成 Serve 的完整生命周期：
//
//  1. 连接内核为插件准备的 Unix socket；
//  2. 发送 hello 并校验 welcome；
//  3. 把同一连接交给 rpc.Conn，绑定 hostClient；
//  4. 先启动 rpc.Conn 读循环，再调用 plugin.Init；
//  5. 等待读循环结束或 ctx 取消，并返回明确的终止原因。
func (d *dispatcher) serve(ctx context.Context, socketPath, dataDir string) error {
	_ = dataDir // 数据目录由内核准备并传入；SDK 只做参数校验（见 Serve）。

	conn, err := dialLocal(ctx, socketPath)
	if err != nil {
		return err
	}
	if conn == nil {
		return errors.New("pluginkit: dial returned no connection")
	}
	// 任何提前返回都要关闭底层连接；交接给 rpc.Conn 之后由 rpc.Conn.Close 负责。
	connClosed := false
	defer func() {
		if !connClosed {
			_ = conn.Close()
		}
	}()

	limits, err := handshake(ctx, conn, d.plugin)
	if err != nil {
		return err
	}
	// 握手完成后清除握手阶段的读写截止时间。
	_ = conn.SetDeadline(time.Time{})

	rpcConn := rpc.NewConn(conn, d, limits)
	d.host.setConn(rpcConn)
	connClosed = true // rpc.Conn 拥有底层连接

	startCh := make(chan error, 1)
	go func() {
		startCh <- rpcConn.Start(ctx)
	}()

	if err := d.plugin.Init(ctx, d.host); err != nil {
		// Init 失败：关闭连接（读循环随之退出），等待读循环 goroutine 回收。
		_ = rpcConn.Close()
		<-startCh
		return fmt.Errorf("pluginkit: plugin init failed: %w", err)
	}
	// 本地就绪通知：宿主必须等 Init 成功后才把插件标为 healthy/可路由，
	// 否则启动/重载后的首批请求会撞上“plugin is not initialized”。
	if err := rpcConn.Notify(ctx, "plugin.ready", struct{}{}); err != nil {
		_ = rpcConn.Close()
		startErr := <-startCh
		if ctx.Err() != nil {
			return fmt.Errorf("pluginkit: serve canceled: %w", ctx.Err())
		}
		if startErr == nil {
			startErr = errors.New("rpc: connection closed")
		}
		return fmt.Errorf("pluginkit: connection closed: %w", startErr)
	}

	var startErr error
	var ctxErr error
	select {
	case startErr = <-startCh:
	case <-ctx.Done():
		ctxErr = ctx.Err()
		_ = rpcConn.Close()
		startErr = <-startCh
	}

	// 先取消 host 客户端的连接引用，避免后续误用已关闭连接。
	d.host.clearConn(rpcConn)

	if ctxErr != nil {
		// 取消与 shutdown 同时发生时，shutdown 成功仍按正常关闭处理。
		if d.shutdownRequested.Load() {
			return nil
		}
		return fmt.Errorf("pluginkit: serve canceled: %w", ctxErr)
	}
	if d.shutdownRequested.Load() {
		// 插件已被内核要求优雅退出；连接关闭属于正常流程。Shutdown 的错误已经
		// 通过 plugin.shutdown 的结果返回给内核，这里不重复阻塞等待。
		return nil
	}
	if startErr == nil {
		return errors.New("pluginkit: connection closed unexpectedly")
	}
	return fmt.Errorf("pluginkit: connection closed: %w", startErr)
}

// dialLocal 通过 net.Dialer 连接内核监听的本地 Unix socket。
//
// 内核通常在启动插件进程前已经监听；这里仍按短间隔重试少量次数以容忍调度
// 竞态，同时尊重 ctx 的取消/截止时间。最终失败时返回包含 socket 路径的错误。
func dialLocal(ctx context.Context, socketPath string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	deadline := time.Now().Add(dialRetryWindow)
	usedCtxDeadline := false
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
		usedCtxDeadline = true
	}
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, fmt.Errorf("pluginkit: connect %s: %w (last dial error: %v)", socketPath, err, lastErr)
			}
			return nil, fmt.Errorf("pluginkit: connect %s: %w", socketPath, err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			ctxErr := ctx.Err()
			if ctxErr == nil && usedCtxDeadline {
				// ctx 的定时器可能比我们基于同一截止时间计算的计时器晚几微秒触发；
				// 仍然按调用方 ctx 的截止错误返回，保留 errors.Is 语义。
				ctxErr = context.DeadlineExceeded
			}
			if ctxErr != nil {
				if lastErr != nil {
					return nil, fmt.Errorf("pluginkit: connect %s: %w (last dial error: %v)", socketPath, ctxErr, lastErr)
				}
				return nil, fmt.Errorf("pluginkit: connect %s: %w", socketPath, ctxErr)
			}
			if lastErr != nil {
				return nil, fmt.Errorf("pluginkit: connect %s: timed out after %s (last dial error: %v)", socketPath, dialRetryWindow, lastErr)
			}
			return nil, fmt.Errorf("pluginkit: connect %s: timed out after %s", socketPath, dialRetryWindow)
		}
		conn, err := dialer.DialContext(ctx, "unix", socketPath)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		wait := dialRetryInterval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("pluginkit: connect %s: %w (last dial error: %v)", socketPath, ctx.Err(), lastErr)
		case <-timer.C:
		}
	}
}

// handshake 在已连接的本地 socket 上发送 hello（插件 ID/版本/能力）并读取、
// 校验 welcome（本地协议版本、限制），返回后续 rpc.Conn 使用的限制。
func handshake(ctx context.Context, conn net.Conn, plugin Plugin) (rpc.Limits, error) {
	limits := rpc.DefaultLimits()

	deadline := time.Now().Add(defaultHandshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return limits, fmt.Errorf("pluginkit: set handshake deadline: %w", err)
	}

	hello := rpc.Message{
		V:            rpc.Version,
		Kind:         rpc.KindHello,
		PluginID:     plugin.PluginID(),
		Version:      plugin.Version(),
		Capabilities: plugin.Capabilities(),
	}
	if err := rpc.WriteMessage(conn, hello, nil, limits); err != nil {
		return limits, fmt.Errorf("pluginkit: write hello: %w", err)
	}

	msg, _, err := rpc.ReadMessage(conn, limits)
	if err != nil {
		return limits, fmt.Errorf("pluginkit: read welcome: %w", err)
	}
	if msg.Kind != rpc.KindWelcome {
		return limits, &Error{
			Code:      "protocol.bad_frame",
			Message:   fmt.Sprintf("pluginkit: expected welcome, got %q", msg.Kind),
			Retryable: false,
		}
	}
	if msg.V != rpc.Version {
		// rpc.ReadMessage 已校验版本；这里保留显式检查以防实现变化。
		return limits, &Error{
			Code:      "protocol.version_mismatch",
			Message:   fmt.Sprintf("pluginkit: unsupported local protocol version %d (want %d)", msg.V, rpc.Version),
			Retryable: false,
		}
	}
	if msg.Limits != nil {
		if err := applyWelcomeLimits(&limits, msg.Limits); err != nil {
			return limits, err
		}
	}
	return limits, nil
}

// applyWelcomeLimits 解析 welcome.limits 中的 maxHeader/maxPayload。未知字段忽略；
// 已知字段必须是正整数，否则按本地协议错误拒绝。
func applyWelcomeLimits(limits *rpc.Limits, declared map[string]any) error {
	for _, key := range []string{"maxHeader", "maxPayload"} {
		raw, ok := declared[key]
		if !ok || raw == nil {
			continue
		}
		n, ok := intValue(raw)
		if !ok || n <= 0 {
			return &Error{
				Code:      "protocol.bad_frame",
				Message:   fmt.Sprintf("pluginkit: invalid welcome limit %s=%v", key, raw),
				Retryable: false,
			}
		}
		if key == "maxHeader" {
			limits.MaxHeader = n
		} else {
			limits.MaxPayload = n
		}
	}
	return nil
}

// intValue 把 JSON 解码得到的数值（float64 / json.Number / int 等）转为 int。
func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

// pluginRequestParams 是 plugin.request 的 params 结构（design/server/plugins/rpc.md）。
type pluginRequestParams struct {
	SessionID      string         `json:"sessionId"`
	Capability     string         `json:"capability"`
	Op             string         `json:"op"`
	InstanceID     string         `json:"instanceId,omitempty"`
	WorkspaceID    string         `json:"workspaceId,omitempty"`
	ViewID         string         `json:"viewId,omitempty"`
	Target         string         `json:"target,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	Params         map[string]any `json:"params,omitempty"`
}

// streamApplyParams 是 plugin.stream.apply 的 params 结构。
type streamApplyParams struct {
	StreamID string `json:"streamId"`
	Seq      uint64 `json:"seq"`
	Mode     Mode   `json:"mode"`
	Content  string `json:"content,omitempty"`
	Digest   string `json:"digest,omitempty"`
}

// HandleRequest 实现 rpc.Handler：按本地 RPC method 路由到 Plugin 的能力方法。
//
// 插件返回的能力错误会转换成 *rpc.Error，由 rpc.Conn 以 ok:false 的 result 发回内核。
// 参数解析失败和未知 method 属于本地协议错误，返回 protocol.* 前缀的 *rpc.Error。
func (d *dispatcher) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	switch method {
	case methodPluginRequest:
		return d.handlePluginRequest(ctx, params, payload)
	case methodPluginStreamApply:
		return d.handleStreamApply(ctx, params, payload)
	case methodPluginPing:
		// ping 只确认插件侧 SDK 的读循环仍能分派消息；不触碰 PTY/文件状态。
		return json.RawMessage(`{}`), nil, nil
	case methodPluginShutdown:
		return d.handleShutdown(ctx)
	default:
		return nil, nil, &rpc.Error{
			Code:      "protocol.unsupported",
			Message:   "pluginkit: unsupported method " + method,
			Retryable: false,
		}
	}
}

// handleShutdown 调用 plugin.Shutdown 并回 {}。重复调用幂等：Shutdown 只执行一次，
// 后续调用返回首次的错误结果（成功则回 {}）。
func (d *dispatcher) handleShutdown(ctx context.Context) (json.RawMessage, []byte, error) {
	d.shutdownRequested.Store(true)
	d.shutdownOnce.Do(func() {
		d.shutdownErr = d.plugin.Shutdown(ctx)
	})
	if d.shutdownErr != nil {
		return nil, nil, asRPCError(d.shutdownErr)
	}
	return json.RawMessage(`{}`), nil, nil
}

// HandleNotice 处理内核发来的单向通知（如 plugin.stream.closed）。
//
// If the plugin implements the optional NoticeHandler interface, the raw JSON
// params are delivered to it. Otherwise the notice is explicitly unsupported
// (no panic, no silent state change). Notices are invoked by rpc.Conn on a
// separate goroutine; errors are diagnostic only.
func (d *dispatcher) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	if nh, ok := d.plugin.(NoticeHandler); ok {
		return nh.HandleNotice(ctx, method, []byte(params))
	}
	return &rpc.Error{
		Code:      "protocol.unsupported",
		Message:   "pluginkit: notices are not supported by this plugin: " + method,
		Retryable: false,
	}
}

// handlePluginRequest 把 plugin.request 映射为 pluginkit.Request 并调用
// plugin.HandleRequest，再编码插件返回的结果对象与 payload。
func (d *dispatcher) handlePluginRequest(ctx context.Context, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	var p pluginRequestParams
	if err := decodeParams(params, &p); err != nil {
		return nil, nil, err
	}
	if p.SessionID == "" || p.Capability == "" || p.Op == "" {
		return nil, nil, &rpc.Error{
			Code:      "protocol.bad_frame",
			Message:   "pluginkit: plugin.request requires sessionId, capability and op",
			Retryable: false,
		}
	}

	res, err := d.plugin.HandleRequest(ctx, Request{
		SessionID:      p.SessionID,
		Capability:     p.Capability,
		Op:             p.Op,
		InstanceID:     p.InstanceID,
		WorkspaceID:    p.WorkspaceID,
		ViewID:         p.ViewID,
		Target:         p.Target,
		IdempotencyKey: p.IdempotencyKey,
		Params:         p.Params,
		Payload:        payload,
	})
	if err != nil {
		return nil, nil, asRPCError(err)
	}

	resultJSON, err := marshalResult(res.Result)
	if err != nil {
		return nil, nil, err
	}
	return resultJSON, res.Payload, nil
}

// handleStreamApply 把 plugin.stream.apply 映射为 ApplyFrame 并调用 plugin.Apply。
// 插件成功返回 {}；失败时不确认该帧（由内核按 apply 失败处理）。
func (d *dispatcher) handleStreamApply(ctx context.Context, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	var p streamApplyParams
	if err := decodeParams(params, &p); err != nil {
		return nil, nil, err
	}
	if p.StreamID == "" || p.Mode == "" {
		return nil, nil, &rpc.Error{
			Code:      "protocol.bad_frame",
			Message:   "pluginkit: plugin.stream.apply requires streamId and mode",
			Retryable: false,
		}
	}

	if err := d.plugin.Apply(ctx, ApplyFrame{
		StreamID: p.StreamID,
		Seq:      p.Seq,
		Mode:     p.Mode,
		Content:  p.Content,
		Digest:   p.Digest,
		Payload:  payload,
	}); err != nil {
		return nil, nil, asRPCError(err)
	}
	return json.RawMessage(`{}`), nil, nil
}

// decodeParams 用 json.Decoder.UseNumber 解码本地 RPC 的 params，保留数字精度
// （json.Number），并把空/缺失 params 视为未提供。解析失败或尾随垃圾数据属于
// protocol.bad_frame。
func decodeParams(raw json.RawMessage, out any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return &rpc.Error{
			Code:      "protocol.bad_frame",
			Message:   "pluginkit: invalid params: " + err.Error(),
			Retryable: false,
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return &rpc.Error{
			Code:      "protocol.bad_frame",
			Message:   "pluginkit: invalid params: trailing data after JSON value",
			Retryable: false,
		}
	}
	return nil
}

// marshalResult 把插件结果对象编码为 JSON；nil map 编码为空对象，避免 null result。
func marshalResult(result map[string]any) (json.RawMessage, error) {
	if result == nil {
		return json.RawMessage(`{}`), nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, &rpc.Error{
			Code:      "internal",
			Message:   "pluginkit: encode result failed",
			Retryable: false,
		}
	}
	return raw, nil
}

// asRPCError 把插件侧错误转换为本地 RPC 的错误对象：
// *pluginkit.Error（协议错误）映射到 *rpc.Error；已是 *rpc.Error 的原样返回；
// 其他错误归为 internal，不把堆栈/内部路径透出到本地 RPC 帧。
func asRPCError(err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) && pe != nil {
		return &rpc.Error{
			Code:      pe.Code,
			Message:   pe.Message,
			Retryable: pe.Retryable,
			Details:   pe.Details,
		}
	}
	var re *rpc.Error
	if errors.As(err, &re) && re != nil {
		return re
	}
	return &rpc.Error{
		Code:      "internal",
		Message:   "pluginkit: plugin handler failed",
		Retryable: false,
	}
}
