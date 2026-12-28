// Package kernel 是服务端的单一控制平面：连接握手、请求分发、实例归属校验、
// 平台流操作，以及管理 Backend 的实现（design/server/kernel.md）。
//
// 依赖方向：kernel → session / auth / instance / stream / pluginhost /
// adminrpc（仅返回类型）/ pkg/protocol。内核不理解能力的 op/params/payload，
// 只校验信封字段、Session/实例归属，并把请求原样转给插件宿主。
//
// 控制流：
//
//	httpapi → ServeConn → 握手（auth.Authenticate）→ 请求分发
//	  ├─ platform.v1/stream.attach|detach → stream.Manager
//	  └─ 其它能力 → 实例归属 → pluginhost.Call → 结果回写连接
//
// 帧编解码/流状态机/插件调用/续流在下层实现；内核只做信封、会话/实例归属、
// 结果排序与流自动附着，不解析能力 op/params/payload。
package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"platform/internal/adminrpc"
	"platform/internal/auditlog"
	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/instance"
	"platform/internal/pluginhost"
	"platform/internal/pluginmgr"
	"platform/internal/session"
	"platform/internal/stream"
	"platform/internal/workspace"
	"platform/pkg/protocol"
)

const (
	platformCapability      = "platform.v1"
	webappRuntimeCapability = "webapp.runtime.v1"
	opStreamAttach          = "stream.attach"
	opStreamDetach          = "stream.detach"
	opConnectionStatus      = "connection.status"
)

// Deps 是内核的下层依赖集合。Cfg 用于协议限制、请求超时与内置能力→插件映射。
type Deps struct {
	Cfg     *config.Config
	Session *session.Manager
	Auth    auth.Auth
	// Audit optionally persists mutating admin operation audit events.
	// Nil keeps the slog-only audit behavior and makes audit.list return an
	// empty list.
	Audit     *auditlog.Log
	Instances instance.InstanceRegistry
	Streams   *stream.Manager
	Plugins   pluginhost.PluginHost
	// Workspaces is the P1 Workspace Registry snapshot used for workspace
	// routing/authorization and platform.v1/workspaces.list. Nil keeps minimal
	// P0 test assemblies working; production platformd always sets it.
	Workspaces *workspace.Registry
	// WebApps optionally implements the Wave 3 platform-reserved webapp.v1
	// capability. Nil keeps P0/P1 behavior and tests unchanged.
	WebApps WebApps
	// DSHRemote optionally implements the Wave 4 platform-reserved
	// dshremote.v1 capability. Nil keeps P0/P1 behavior and tests unchanged.
	DSHRemote DSHRemote
	// WebTask optionally implements the Wave 9 platform-reserved webtask.v1
	// capability. Nil keeps the capability hidden.
	WebTask WebTask
	// PluginSettings is the Wave 17 allowlisted plugin-settings overlay store.
	// Nil keeps the admin pluginSettings.* operations unavailable.
	PluginSettings PluginSettings
}

// Kernel 是控制平面实现。它同时实现 adminrpc.Backend 与管理操作，
// 并把 *websocket.Conn 交给 ServeConn 处理。
type Kernel struct {
	deps Deps

	connsMu sync.Mutex
	conns   map[*kernelConn]struct{}
	closed  bool

	connSeq atomic.Uint64

	// Runtime workspace registry snapshot (P1). Guarded by workspaceMu; the
	// pointer itself is immutable after publication. Admin mutations replace it.
	workspaceMu sync.RWMutex
	workspaces  *workspace.Registry

	// adminMu serializes admin registry mutations. workspaceHook is installed by
	// platformd to propagate snapshots to HostAPI and reload affected plugins.
	adminMu         sync.Mutex
	workspaceHookMu sync.RWMutex
	workspaceHook   func(*workspace.Registry, bool) WorkspaceChangeResult

	// P1f plugin manager (core service) for external plugin operations.
	pluginMgrMu   sync.RWMutex
	pluginManager *pluginmgr.Manager
}

// 编译期确认 Kernel 的 admin 方法与管理 Backend 契约完全匹配。
var _ adminrpc.Backend = (*Kernel)(nil)

// New 构造内核，并注册设备撤销回调：
// auth 撤销设备时通知内核关闭该设备的全部活跃连接。
func New(deps Deps) *Kernel {
	var initial *workspace.Registry
	if deps.Workspaces != nil {
		initial = deps.Workspaces.Clone()
	}
	k := &Kernel{
		deps:       deps,
		conns:      make(map[*kernelConn]struct{}),
		workspaces: initial,
	}
	if deps.Auth != nil {
		deps.Auth.OnRevoke(k.CloseDeviceConnections)
	}
	return k
}

// ServeConn 处理一条已经通过 HTTP/Origin/WebSocket 升级的连接。
//
// 正常调用链：注册连接 → 读 hello → auth.Authenticate → 绑定 Session →
// 回 welcome → 读循环（request 并发分发 / frame → stream.Ingest /
// ack → stream.Ack / ping → pong）。握手/认证失败按协议以受控 Close code
// 与错误码 reason 结束。
func (k *Kernel) ServeConn(ctx context.Context, conn *websocket.Conn) {
	if conn == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithCancel(ctx)
	c := &kernelConn{
		id:      fmt.Sprintf("conn-%d", k.connSeq.Add(1)),
		k:       k,
		ws:      conn,
		ctx:     cctx,
		cancel:  cancel,
		pongCh:  make(chan string, 4),
		started: time.Now(),
	}
	if !k.addConn(c) {
		_ = conn.Close(websocket.StatusGoingAway, "shutdown")
		cancel()
		return
	}
	defer func() {
		// 连接断开只解除流附着（保留 5 分钟），不停止实例/流；内核不自动
		// 取消已经转发给插件的请求（请求有独立软超时）。
		cancel()
		if k.deps.Streams != nil {
			k.deps.Streams.DetachAll(c)
		}
		k.removeConn(c)
		// One compact line per WSS connection; counters only, never tokens,
		// paths, payload bytes or message contents.
		if c.rxBytes.Load()+c.txBytes.Load() > 0 {
			slog.Info("traffic connection",
				"conn", c.id,
				"device", c.deviceIDValue(),
				"duration_ms", time.Since(c.started).Milliseconds(),
				"rx_bytes", c.rxBytes.Load(),
				"tx_bytes", c.txBytes.Load(),
				"frames_in", c.rxFrames.Load(),
				"frames_out", c.txFrames.Load(),
				"requests", c.requests.Load(),
				"stream_in_bytes", c.streamInBytes.Load(),
				"stream_out_bytes", c.streamOutBytes.Load(),
			)
		}
	}()

	err := k.serveConn(c)
	if err == nil {
		c.close(websocket.StatusNormalClosure, "")
		return
	}
	// 对端已经关闭（收到 Close 帧）时不再重复发 Close。
	if websocket.CloseStatus(err) != -1 {
		return
	}
	perr := asProtocolError(err)
	code, reason := closeCodeFor(perr)
	c.close(code, reason)
	slog.Debug("kernel: connection closed", "conn", c.id, "code", perr.Code)
}

// serveConn 完成握手、认证并进入帧循环。
func (k *Kernel) serveConn(c *kernelConn) error {
	limits := k.protocolLimits()
	// github.com/coder/websocket defaults to a 32 KiB per-message read limit,
	// below the protocol's 4 + maxHeader + maxPayload envelope (128 KiB with
	// defaults). Without raising it, a legal maxPayload request or stream frame
	// makes the WebSocket reader fail before protocol.Decode runs, so the
	// connection closes (1009) and the frame is never applied. Match the limit
	// to the same effective values protocol.Decode enforces.
	defaults := protocol.DefaultLimits()
	maxHeader := limits.MaxHeader
	if maxHeader <= 0 {
		maxHeader = defaults.MaxHeader
	}
	maxPayload := limits.MaxPayload
	if maxPayload <= 0 {
		maxPayload = defaults.MaxPayload
	}
	c.ws.SetReadLimit(int64(maxHeader) + int64(maxPayload) + 4)

	// 1. 首帧必须是协议版本匹配的 hello。
	hello, payload, err := c.readFrame(limits)
	if err != nil {
		return err
	}
	if hello.V != protocol.ProtocolVersion {
		return protocol.NewError("protocol.version_mismatch", "unsupported protocol version", false)
	}
	if hello.Kind != protocol.KindHello {
		return protocol.NewError("protocol.bad_frame", "first frame must be hello", false)
	}
	if len(payload) != 0 {
		return protocol.NewError("protocol.bad_frame", "hello must not carry a payload", false)
	}

	// 2. 认证：hello.auth = {deviceId, token}，由 auth.Authenticate 校验。
	deviceID, token, ok := helloAuth(hello)
	if !ok {
		return protocol.NewError("auth.failed", "hello must carry auth.deviceId and auth.token", false)
	}
	if k.deps.Auth == nil {
		return protocol.NewError("internal", "kernel: auth manager is not configured", false)
	}
	device, err := k.deps.Auth.Authenticate(c.ctx, deviceID, token)
	if err != nil {
		return err
	}
	boundDeviceID := device.DeviceID
	if boundDeviceID == "" {
		boundDeviceID = deviceID
	}
	c.setDeviceID(boundDeviceID)

	// 3. 绑定默认 Session；welcome 返回 Session、健康能力与协议限制。
	sess, ok := k.currentSession()
	if !ok {
		return protocol.NewError("internal", "kernel: default session is not loaded", false)
	}
	c.setSessionID(sess.ID)

	role := string(device.Role)
	if role == "" {
		role = string(auth.RoleOperator)
	}
	caps := k.capabilities()
	accessMode := ""
	if k.ownerMode() {
		// Old clients only understand operator/admin; advertise the compatible
		// admin value and expose the exact policy through accessMode.
		role = string(auth.RoleAdmin)
		accessMode = "owner"
		caps = append(caps, adminCapability)
	} else if role == string(auth.RoleAdmin) && k.deps.Cfg != nil && k.deps.Cfg.AdminRemote {
		caps = append(caps, adminCapability)
	}
	welcome := protocol.Header{
		V:            protocol.ProtocolVersion,
		Kind:         protocol.KindWelcome,
		SessionID:    sess.ID,
		Capabilities: caps,
		Role:         role,
		AccessMode:   accessMode,
		Limits:       limitsPtr(limits),
	}
	if err := c.writeFrame(welcome, nil, limits); err != nil {
		return err
	}
	c.heartbeatIntervalMs = limits.HeartbeatIntervalMs
	c.heartbeatTimeoutMs = limits.HeartbeatTimeoutMs
	// 服务端按 welcome.limits 主动发 ping 并以 heartbeatTimeoutMs 判失效。
	// c.ctx 在 ServeConn 返回时取消，心跳协程随之退出。
	go k.heartbeatLoop(c, limits)

	// 4. 进入请求/帧循环。
	return k.connectionLoop(c, limits)
}

// connectionLoop 读逐帧并分发。request 在独立 goroutine 中处理，避免阻塞
// 读循环（插件处理请求期间可能反向调用 Host API，必须能双向并发）。
func (k *Kernel) connectionLoop(c *kernelConn, limits protocol.Limits) error {
	for {
		h, payload, err := c.readFrame(limits)
		if err != nil {
			return err
		}
		if h.V != protocol.ProtocolVersion {
			return protocol.NewError("protocol.version_mismatch", "unsupported protocol version", false)
		}
		switch h.Kind {
		case protocol.KindRequest:
			c.requests.Add(1)
			go k.handleRequest(c, h, payload)
		case protocol.KindFrame:
			k.handleStreamFrame(c, h, payload)
		case protocol.KindAck:
			k.handleAck(c, h)
		case protocol.KindPing:
			k.handlePing(c, h, limits)
		case protocol.KindPong:
			c.notePong(h.RequestID)
		default:
			return protocol.NewError("protocol.bad_frame", "unexpected protocol message kind", false)
		}
	}
}

// handleRequest 处理一条能力请求或平台保留操作。
func (k *Kernel) handleRequest(c *kernelConn, h protocol.Header, payload []byte) {
	// requestId 是结果关联键；缺失时仍尽力回一个错误结果，不编造成功。
	if h.RequestID == "" {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "request is missing requestId", false))
		return
	}
	if h.Capability == "" {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "request is missing capability", false))
		return
	}
	if h.Op == "" {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "request is missing op", false))
		return
	}
	if err := c.checkSession(h.SessionID); err != nil {
		k.writeResult(c, h, nil, nil, err)
		return
	}

	// 平台保留操作与远程管理保留 capability 由内核处理，不经过插件。
	if h.Capability == platformCapability {
		k.handlePlatformRequest(c, h, payload)
		return
	}
	if h.Capability == adminCapability {
		handleAdminCapability(k, c, h, payload)
		return
	}
	if h.Capability == webappCapability {
		k.handleWebAppRequest(c, h, payload)
		return
	}
	if h.Capability == webappRuntimeCapability {
		// Internal plugin-to-platform runtime contract; never a client capability.
		k.writeResult(c, h, nil, nil, protocol.NewError("capability.not_found", "capability is not available", false))
		return
	}
	if h.Capability == dshremoteCapability {
		k.handleDSHRemoteRequest(c, h)
		return
	}
	if h.Capability == webtaskCapability {
		k.handleWebTaskRequest(c, h, payload)
		return
	}

	// 1. 找能力提供者并检查插件健康。
	pluginID, perr := k.resolvePlugin(h.Capability)
	if perr != nil {
		k.writeResult(c, h, nil, nil, perr)
		return
	}

	// 2. P1 workspace authorization + instance ownership. The kernel checks
	// workspace existence/enabled/plugin grant and instance-workspace
	// consistency; op-level scopes stay with trusted plugins.
	if reg := k.workspaceRegistry(); reg != nil {
		if h.WorkspaceID != "" {
			if !k.workspaceUsable(pluginID, h.WorkspaceID) {
				k.writeResult(c, h, nil, nil, protocol.NewError("permission.denied", "kernel: workspace is not available", false))
				return
			}
		}
	}
	if h.InstanceID != "" {
		if k.deps.Instances == nil {
			k.writeResult(c, h, nil, nil, protocol.NewError("unavailable", "kernel: instance registry is not configured", true))
			return
		}
		meta, err := k.deps.Instances.Lookup(c.sessionIDValue(), h.Capability, h.InstanceID)
		if err != nil {
			k.writeResult(c, h, nil, nil, asProtocolError(err))
			return
		}
		if meta.InstanceID != h.InstanceID ||
			meta.SessionID != c.sessionIDValue() ||
			meta.Capability != h.Capability ||
			meta.PluginID != pluginID {
			k.writeResult(c, h, nil, nil,
				protocol.NewError("instance.not_found", "instance does not belong to this session/capability/plugin", false))
			return
		}
		if reg := k.workspaceRegistry(); reg != nil {
			if h.WorkspaceID != "" && h.WorkspaceID != meta.WorkspaceID {
				k.writeResult(c, h, nil, nil, protocol.NewError("permission.denied", "kernel: workspaceId does not match the instance", false))
				return
			}
			if meta.WorkspaceID != "" {
				if !k.workspaceUsable(pluginID, meta.WorkspaceID) {
					k.writeResult(c, h, nil, nil, protocol.NewError("permission.denied", "kernel: instance workspace is not available", false))
					return
				}
			} else if h.Capability == "fs.v1" || h.Capability == "pty.v1" {
				k.writeResult(c, h, nil, nil, protocol.NewError("permission.denied", "kernel: P1 fs.v1/pty.v1 instance has no workspace", false))
				return
			}
		}
	}

	// 3. 原样转发给插件宿主；params/payload 不解析。
	if k.deps.Plugins == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("capability.unavailable", "kernel: plugin host is not configured", true))
		return
	}
	req := pluginhost.PluginRequest{
		SessionID:      c.sessionIDValue(),
		Capability:     h.Capability,
		Op:             h.Op,
		InstanceID:     h.InstanceID,
		WorkspaceID:    h.WorkspaceID,
		ViewID:         h.ViewID,
		Target:         h.Target,
		IdempotencyKey: h.IdempotencyKey,
		Params:         h.Params,
		Payload:        payload,
	}

	callCtx, cancel := k.controlContext(c.ctx)
	defer cancel()
	res, err := k.deps.Plugins.Call(callCtx, pluginID, req)
	if err != nil {
		k.writeResult(c, h, nil, nil, k.pluginError(err))
		return
	}
	if res.Error != nil {
		// 插件返回的能力错误原样透传。
		k.writeResult(c, h, nil, nil, res.Error)
		return
	}

	// 4. 回写结果。result 先入连接写队列；新流附着在 result 之后。
	if err := k.writeResult(c, h, res.Result, res.Payload, nil); err != nil {
		slog.Debug("kernel: write result failed", "conn", c.id, "requestId", h.RequestID, "code", "internal")
		return
	}
	k.autoAttachStreams(c, res.Result)
}

// handlePlatformRequest 处理 capability == "platform.v1" 的保留操作。
// 其他平台操作在 P0 未定义时返回 capability.unsupported。
func (k *Kernel) handlePlatformRequest(c *kernelConn, h protocol.Header, payload []byte) {
	_ = payload
	switch h.Op {
	case opStreamAttach:
		k.handleStreamAttach(c, h)
	case opStreamDetach:
		k.handleStreamDetach(c, h)
	case "workspaces.list":
		k.handleWorkspacesList(c, h)
	case "extensions.list":
		k.handleExtensionsList(c, h)
	case opConnectionStatus:
		k.handleConnectionStatus(c, h)
	default:
		k.writeResult(c, h, nil, nil, protocol.NewError("capability.unsupported", "unsupported platform operation", false))
	}
}

// handleConnectionStatus implements platform.v1/connection.status. It is a
// read-only snapshot of the current connection's existing traffic counters.
// Params must be absent or an empty object; any field is rejected so future
// clients cannot accidentally rely on parameters that do not exist. The
// result deliberately exposes only connection-scoped counters (never device,
// session, auth, network address, host path or payload data).
func (k *Kernel) handleConnectionStatus(c *kernelConn, h protocol.Header) {
	if len(h.Params) != 0 {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "connection.status does not accept params", false))
		return
	}
	now := time.Now()
	durationMs := now.Sub(c.started).Milliseconds()
	if durationMs < 0 {
		durationMs = 0
	}
	nonNeg := func(v int64) int64 {
		if v < 0 {
			return 0
		}
		return v
	}
	result := map[string]any{
		"connectionId":   c.id,
		"durationMs":     durationMs,
		"rxBytes":        nonNeg(c.rxBytes.Load()),
		"txBytes":        nonNeg(c.txBytes.Load()),
		"rxFrames":       nonNeg(c.rxFrames.Load()),
		"txFrames":       nonNeg(c.txFrames.Load()),
		"requests":       nonNeg(c.requests.Load()),
		"streamInBytes":  nonNeg(c.streamInBytes.Load()),
		"streamOutBytes": nonNeg(c.streamOutBytes.Load()),
		"serverTimeMs":   now.UnixMilli(),
	}
	k.writeResult(c, h, result, nil, nil)
}

// handleExtensionsList implements platform.v1/extensions.list. It returns the
// read-only client extension descriptors of enabled active external plugins; a
// missing plugin manager yields an empty list rather than an unsupported error.
// No host paths, tokens or package internals are exposed.
func (k *Kernel) handleExtensionsList(c *kernelConn, h protocol.Header) {
	extensions := []pluginmgr.ExtensionInfo{}
	if pm := k.pluginManagerSnapshot(); pm != nil {
		if list := pm.Extensions(); list != nil {
			extensions = list
		}
	}
	k.writeResult(c, h, map[string]any{"extensions": extensions}, nil, nil)
}

// workspaceUsable reports whether the workspace exists, is enabled and the
// given plugin has at least one effective scope there.
func (k *Kernel) workspaceUsable(pluginID, workspaceID string) bool {
	reg := k.workspaceRegistry()
	if reg == nil {
		return false
	}
	ws, ok := reg.WorkspaceByID(workspaceID)
	if !ok || !ws.Enabled {
		return false
	}
	return len(reg.EffectiveScopes(pluginID, workspaceID)) > 0
}

// handleWorkspacesList implements platform.v1/workspaces.list. It exposes
// workspace scopes (not plugin grants) and runtime state; hostRoot is never
// included. Default workspace is first, then createdAtMs and workspaceId.
func (k *Kernel) handleWorkspacesList(c *kernelConn, h protocol.Header) {
	reg := k.workspaceRegistry()
	if reg == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("capability.unsupported", "unsupported platform operation", false))
		return
	}
	type item struct {
		ws workspace.Workspace
	}
	items := make([]item, 0, len(reg.Workspaces))
	for _, ws := range reg.Workspaces {
		if ws.Enabled {
			items = append(items, item{ws: ws})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		ai := items[i].ws.ID == reg.DefaultWorkspaceID
		aj := items[j].ws.ID == reg.DefaultWorkspaceID
		if ai != aj {
			return ai
		}
		if items[i].ws.CreatedAtMs != items[j].ws.CreatedAtMs {
			return items[i].ws.CreatedAtMs < items[j].ws.CreatedAtMs
		}
		return items[i].ws.ID < items[j].ws.ID
	})
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"workspaceId": it.ws.ID,
			"label":       it.ws.Label,
			"state":       workspace.ProbeState(it.ws.HostRoot),
			"scopes":      append([]string(nil), it.ws.Scopes...),
		})
	}
	k.writeResult(c, h, map[string]any{"workspaces": out}, nil, nil)
}

// handleStreamAttach 处理 stream.attach：只读取平台操作自己的 params。
func (k *Kernel) handleStreamAttach(c *kernelConn, h protocol.Header) {
	streamID, ok := stringParam(h.Params, "streamId")
	if !ok || streamID == "" {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "stream.attach requires params.streamId", false))
		return
	}
	cursor, ok := uint64Param(h.Params, "cursor")
	if !ok {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "stream.attach requires numeric params.cursor", false))
		return
	}
	if k.deps.Streams == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("unavailable", "kernel: stream manager is not configured", true))
		return
	}
	// 连接本身是 stream.Attachment；附着/补发与旧连接代次由流管理器负责。
	// 持连接写锁完成“Attach + 写 result”，使可能立即唤醒的流发送协程在
	// result 之后才能取得写锁；随后释放锁，补发帧按序发送（result 先于帧）。
	c.writeMu.Lock()
	fromSeq, err := k.deps.Streams.Attach(c, streamID, cursor)
	if err != nil {
		c.writeMu.Unlock()
		k.writeResult(c, h, nil, nil, asProtocolError(err))
		return
	}
	if werr := k.writeResultLocked(c, h, map[string]any{
		"attached": true,
		"fromSeq":  fromSeq,
	}, nil, nil); werr != nil {
		slog.Debug("kernel: write attach result failed", "conn", c.id, "requestId", h.RequestID)
	}
	c.writeMu.Unlock()
}

// handleStreamDetach 处理 stream.detach：解除当前连接与流的附着，不停止实例。
func (k *Kernel) handleStreamDetach(c *kernelConn, h protocol.Header) {
	streamID, ok := stringParam(h.Params, "streamId")
	if !ok || streamID == "" {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "stream.detach requires params.streamId", false))
		return
	}
	if k.deps.Streams == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("unavailable", "kernel: stream manager is not configured", true))
		return
	}
	if err := k.deps.Streams.Detach(c, streamID); err != nil {
		k.writeResult(c, h, nil, nil, asProtocolError(err))
		return
	}
	k.writeResult(c, h, map[string]any{}, nil, nil)
}

// handleStreamFrame 把 client→server 帧交给流管理器（校验方向/序号/窗口）。
// 这类帧没有 result；失败只记录，不伪造 ack。
func (k *Kernel) handleStreamFrame(c *kernelConn, h protocol.Header, payload []byte) {
	if err := c.checkSession(h.SessionID); err != nil {
		slog.Debug("kernel: stream frame rejected", "conn", c.id, "code", err.Code)
		return
	}
	if h.StreamID == "" {
		slog.Debug("kernel: stream frame without streamId", "conn", c.id)
		return
	}
	if k.deps.Streams == nil {
		slog.Debug("kernel: stream frame dropped; stream manager is not configured", "conn", c.id)
		return
	}
	f := stream.InFrame{
		StreamID: h.StreamID,
		Seq:      h.Seq,
		Mode:     h.Mode,
		Content:  h.Content,
		Digest:   h.Digest,
		Payload:  payload,
	}
	if err := k.deps.Streams.Ingest(c, f); err != nil {
		var perr *protocol.Error
		if errors.As(err, &perr) {
			slog.Debug("kernel: stream ingest rejected", "conn", c.id, "streamId", h.StreamID, "code", perr.Code)
		} else {
			slog.Debug("kernel: stream ingest failed", "conn", c.id, "streamId", h.StreamID, "error", err)
		}
	}
}

// handleAck 把客户端的累计确认推进到流管理器。
func (k *Kernel) handleAck(c *kernelConn, h protocol.Header) {
	if err := c.checkSession(h.SessionID); err != nil {
		slog.Debug("kernel: ack rejected", "conn", c.id, "code", err.Code)
		return
	}
	if h.StreamID == "" || k.deps.Streams == nil {
		return
	}
	if err := k.deps.Streams.Ack(c, h.StreamID, h.Seq); err != nil {
		var perr *protocol.Error
		if errors.As(err, &perr) {
			slog.Debug("kernel: ack rejected", "conn", c.id, "streamId", h.StreamID, "code", perr.Code)
		} else {
			slog.Debug("kernel: ack failed", "conn", c.id, "streamId", h.StreamID, "error", err)
		}
	}
}

// handlePing 回 pong；按协议带 requestId 配对（客户端发起的 ping）。
func (k *Kernel) handlePing(c *kernelConn, req protocol.Header, limits protocol.Limits) {
	pong := protocol.Header{
		V:         protocol.ProtocolVersion,
		Kind:      protocol.KindPong,
		SessionID: c.sessionIDValue(),
		RequestID: req.RequestID,
	}
	if err := c.writeFrame(pong, nil, limits); err != nil {
		slog.Debug("kernel: write pong failed", "conn", c.id)
	}
}

// heartbeatLoop 按 welcome.limits 周期性发 ping；发出后 heartbeatTimeoutMs
// 内未收到匹配 requestId 的 pong 即关闭连接（客户端重连后按保留/过期恢复）。
func (k *Kernel) heartbeatLoop(c *kernelConn, limits protocol.Limits) {
	interval := time.Duration(limits.HeartbeatIntervalMs) * time.Millisecond
	if interval <= 0 {
		interval = 30 * time.Second
	}
	timeout := time.Duration(limits.HeartbeatTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		}
		// 丢弃上一轮迟到的 pong，避免把旧 pong 当成本轮应答。
		for {
			select {
			case <-c.pongCh:
			default:
				goto drained
			}
		}
	drained:
		id := fmt.Sprintf("srv-hb-%d", c.hbSeq.Add(1))
		ping := protocol.Header{
			V:         protocol.ProtocolVersion,
			Kind:      protocol.KindPing,
			SessionID: c.sessionIDValue(),
			RequestID: id,
		}
		if err := c.writeFrame(ping, nil, limits); err != nil {
			slog.Debug("kernel: heartbeat ping write failed", "conn", c.id)
			c.close(websocket.StatusGoingAway, "heartbeat failed")
			c.cancel()
			return
		}
		if !c.waitPong(id, timeout) {
			if c.ctx.Err() != nil {
				return
			}
			slog.Info("kernel: heartbeat timeout; closing connection", "conn", c.id)
			c.close(websocket.StatusGoingAway, "heartbeat timeout")
			c.cancel()
			return
		}
	}
}

// waitPong 等待与 id 匹配的 pong，超时/连接取消返回 false。
func (c *kernelConn) waitPong(id string, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return false
		case got := <-c.pongCh:
			if got == id {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

// notePong 记录一条入站 pong 的 requestId；不阻塞读循环。
func (c *kernelConn) notePong(requestID string) {
	select {
	case c.pongCh <- requestID:
	default:
	}
}

// autoAttachStreams 在 result 已发送之后，读取协议级字段 result.streams
// 并把其中声明的新流自动附着到发起请求的连接。内核只读 streams 中的
// streamId，不解析其他业务 result 字段；绝不解析 payload。
//
// 附件顺序：writeResult 先同步写入连接（在 writeMu 下），本函数返回后才
// 对每条流调用 Streams.Attach；流管理器只在附着后才补发/新增帧，因此保证
// result 先于该流任何 frame。对平台操作之外的结果不读取 streams 以外的键。
func (k *Kernel) autoAttachStreams(c *kernelConn, result map[string]any) {
	if result == nil || k.deps.Streams == nil {
		return
	}
	rawStreams, ok := result["streams"]
	if !ok || rawStreams == nil {
		return
	}
	descriptors, ok := rawStreams.(map[string]any)
	if !ok {
		slog.Debug("kernel: result.streams is not an object; ignoring", "conn", c.id)
		return
	}
	keys := make([]string, 0, len(descriptors))
	for name := range descriptors {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		desc, ok := descriptors[name].(map[string]any)
		if !ok {
			continue
		}
		streamID, _ := desc["streamId"].(string)
		if streamID == "" {
			continue
		}
		// 新流自动附着：cursor=0（尚无已应用帧；对 client->server 由服务端
		// 返回其 appliedSeq+1）。若流管理器拒绝，记日志；result 已经发出。
		if _, err := k.deps.Streams.Attach(c, streamID, 0); err != nil {
			slog.Debug("kernel: auto attach new stream failed", "conn", c.id, "streamId", streamID, "error", err)
		}
	}
}

// writeResult 按原始 requestId 回写 result；成功/失败都必须在同一信封中。
// 调用方不得持有连接写锁。
func (k *Kernel) writeResult(c *kernelConn, req protocol.Header, result map[string]any, payload []byte, perr *protocol.Error) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return k.writeResultLocked(c, req, result, payload, perr)
}

// writeResultLocked 与 writeResult 相同，但要求调用方已持有 c.writeMu；
// 用于需要在 result 与流帧之间建立顺序的调用（stream.attach）。
func (k *Kernel) writeResultLocked(c *kernelConn, req protocol.Header, result map[string]any, payload []byte, perr *protocol.Error) error {
	ok := perr == nil
	if ok && result == nil {
		result = map[string]any{}
	}
	if !ok {
		result = nil
		payload = nil
	}
	// result 只回填协议允许的字段：v/kind/sessionId/requestId/instanceId/
	// ok/result/error。capability/op 只适用于 request，不复制进 result。
	h := protocol.Header{
		V:          protocol.ProtocolVersion,
		Kind:       protocol.KindResult,
		SessionID:  c.sessionIDValue(),
		RequestID:  req.RequestID,
		InstanceID: req.InstanceID,
		OK:         &ok,
		Result:     result,
		Error:      perr,
	}
	if err := c.writeFrameLocked(h, payload, k.protocolLimits()); err != nil {
		slog.Debug("kernel: write result failed", "conn", c.id, "requestId", req.RequestID)
		return err
	}
	return nil
}

// resolvePlugin 按内置配置把能力映射到首方插件，并检查插件健康。
//
// 第 2 轮需区分：配置存在但握手/版本不符被禁用 → capability.version；
// 崩溃/重启中 → capability.unavailable；从未配置 → capability.not_found。
func (k *Kernel) resolvePlugin(capability string) (string, *protocol.Error) {
	pluginID := ""
	// P1f dynamic provider lookup (pluginhost.Manager): healthy plugins include
	// builtin and dynamically enabled external providers. If it reports none,
	// fall back to configured builtins so disabled/version-mismatched builtins
	// still surface capability.version/capability.unavailable diagnostics.
	if provider, ok := k.deps.Plugins.(interface {
		Provider(capability string) (pluginID string, ok bool)
	}); ok {
		if id, found := provider.Provider(capability); found {
			pluginID = id
		}
	}
	if pluginID == "" && k.deps.Cfg != nil {
		for _, spec := range k.deps.Cfg.Plugins {
			if spec.Capability == capability {
				pluginID = spec.ID
				break
			}
		}
	}
	if pluginID == "" && k.deps.Cfg == nil && k.deps.Plugins != nil {
		// 最小装配/测试未提供配置时，退回插件宿主声明的能力。
		for _, st := range k.deps.Plugins.Status() {
			if st.Healthy {
				for _, capID := range st.Capabilities {
					if capID == capability {
						pluginID = st.PluginID
						break
					}
				}
			}
			if pluginID != "" {
				break
			}
		}
	}
	if pluginID == "" {
		return "", protocol.NewError("capability.not_found", "no plugin provides capability "+capability, false)
	}
	if k.deps.Plugins == nil {
		return "", protocol.NewError("capability.unavailable", "kernel: plugin host is not configured", true)
	}
	// 配置存在但握手/版本不符（Disabled）→ capability.version；
	// 其余不健康（崩溃、重启中、failed）→ capability.unavailable。
	for _, st := range k.deps.Plugins.Status() {
		if st.PluginID != pluginID {
			continue
		}
		if st.Disabled || st.Code == "capability.version" {
			return "", protocol.NewError("capability.version", "plugin "+pluginID+" is disabled (handshake/version mismatch)", false)
		}
		if !st.Healthy {
			return "", protocol.NewError("capability.unavailable", "plugin "+pluginID+" is unavailable", true)
		}
		return pluginID, nil
	}
	if !k.deps.Plugins.Healthy(pluginID) {
		return "", protocol.NewError("capability.unavailable", "plugin "+pluginID+" is not healthy", true)
	}
	return pluginID, nil
}

// controlContext 为已转发的插件请求创建上下文：连接断开不取消插件请求，
// 但受控制请求软超时约束（超时只表示结果未知，不代表未执行）。
func (k *Kernel) controlContext(parent context.Context) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(parent)
	var timeout time.Duration
	if k.deps.Cfg != nil {
		timeout = k.deps.Cfg.Limits.ControlRequestTimeout
		if timeout <= 0 {
			timeout = k.deps.Cfg.Timeouts.ControlRequest
		}
	}
	if timeout > 0 {
		return context.WithTimeout(base, timeout)
	}
	return base, func() {}
}

// pluginError 映射插件调用错误：能力/协议错误保持原样；超时为
// capability.unavailable + details.reason=timeout；其余为 internal。
func (k *Kernel) pluginError(err error) *protocol.Error {
	if err == nil {
		return nil
	}
	var perr *protocol.Error
	if errors.As(err, &perr) {
		return perr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &protocol.Error{
			Code:      "capability.unavailable",
			Message:   "plugin request timed out",
			Retryable: true,
			Details:   map[string]any{"reason": "timeout"},
		}
	}
	if errors.Is(err, context.Canceled) {
		return protocol.NewError("internal", "plugin request was canceled", false)
	}
	return protocol.NewError("internal", err.Error(), false)
}

// -----------------------------------------------------------------------------
// 连接状态
// -----------------------------------------------------------------------------

// kernelConn 是一条已升级的 WebSocket 连接，并实现 stream.Attachment
// （由流管理器持有；Send 只把已编码的原始帧写入连接）。
type kernelConn struct {
	id      string
	k       *Kernel
	ws      *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	started time.Time

	writeMu   sync.Mutex
	closeOnce sync.Once

	mu        sync.Mutex
	deviceID  string
	sessionID string

	rxBytes        atomic.Int64
	txBytes        atomic.Int64
	rxFrames       atomic.Int64
	txFrames       atomic.Int64
	requests       atomic.Int64
	streamInBytes  atomic.Int64
	streamOutBytes atomic.Int64

	heartbeatIntervalMs int
	heartbeatTimeoutMs  int
	hbSeq               atomic.Uint64
	pongCh              chan string
}

var _ stream.Attachment = (*kernelConn)(nil)

func (c *kernelConn) ID() string { return c.id }

// Send 把流管理器生成的已编码帧写入连接；写由 writeMu 串行化，
// 保证同一连接上 result 与 frame 的相对顺序。
func (c *kernelConn) Send(raw []byte) error {
	err := c.writeRaw(raw)
	if err == nil {
		c.streamOutBytes.Add(int64(len(raw)))
	}
	return err
}

func (c *kernelConn) setDeviceID(deviceID string) {
	c.mu.Lock()
	c.deviceID = deviceID
	c.mu.Unlock()
}

func (c *kernelConn) deviceIDValue() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deviceID
}

func (c *kernelConn) setSessionID(sessionID string) {
	c.mu.Lock()
	c.sessionID = sessionID
	c.mu.Unlock()
}

func (c *kernelConn) sessionIDValue() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// checkSession 校验请求/帧的 sessionId 已绑定且与连接一致。
func (c *kernelConn) checkSession(sessionID string) *protocol.Error {
	bound := c.sessionIDValue()
	if bound == "" {
		return protocol.NewError("permission.denied", "connection is not bound to a session", false)
	}
	if sessionID == "" {
		return protocol.NewError("protocol.bad_frame", "sessionId is required", false)
	}
	if sessionID != bound {
		return protocol.NewError("permission.denied", "sessionId does not match the bound session", false)
	}
	return nil
}

// close 发送受控 Close 帧；同一连接只关闭一次。
func (c *kernelConn) close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		_ = c.ws.Close(code, reason)
	})
}

// readFrame 读一个 WebSocket 二进制消息并交给协议解码。
// 协议只使用二进制消息；文本帧按协议错误拒绝。
func (c *kernelConn) readFrame(limits protocol.Limits) (protocol.Header, []byte, error) {
	msgType, raw, err := c.ws.Read(c.ctx)
	if err != nil {
		return protocol.Header{}, nil, err
	}
	c.rxBytes.Add(int64(len(raw)))
	c.rxFrames.Add(1)
	if msgType != websocket.MessageBinary {
		return protocol.Header{}, nil, protocol.NewError("protocol.bad_frame", "protocol frames must be binary WebSocket messages", false)
	}
	h, payload, err := protocol.Decode(raw, limits)
	if err != nil {
		return protocol.Header{}, nil, err
	}
	if h.Kind == protocol.KindFrame {
		c.streamInBytes.Add(int64(len(payload)))
	}
	return h, payload, nil
}

// writeFrame 编码并写入一个协议帧。
func (c *kernelConn) writeFrame(h protocol.Header, payload []byte, limits protocol.Limits) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(h, payload, limits)
}

// writeFrameLocked 要求调用方已持有 writeMu。
func (c *kernelConn) writeFrameLocked(h protocol.Header, payload []byte, limits protocol.Limits) error {
	raw, err := protocol.Encode(h, payload, limits)
	if err != nil {
		return err
	}
	return c.writeRawLocked(raw)
}

// writeRaw 是连接的唯一写入口（获取 writeMu）。
func (c *kernelConn) writeRaw(raw []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeRawLocked(raw)
}

// writeRawLocked 要求调用方已持有 writeMu；保证单连接上的写入串行。
func (c *kernelConn) writeRawLocked(raw []byte) error {
	err := c.ws.Write(c.ctx, websocket.MessageBinary, raw)
	if err == nil {
		c.txBytes.Add(int64(len(raw)))
		c.txFrames.Add(1)
	}
	return err
}

// -----------------------------------------------------------------------------
// 连接表与生命周期
// -----------------------------------------------------------------------------

func (k *Kernel) addConn(c *kernelConn) bool {
	k.connsMu.Lock()
	defer k.connsMu.Unlock()
	if k.closed {
		return false
	}
	k.conns[c] = struct{}{}
	return true
}

func (k *Kernel) removeConn(c *kernelConn) {
	k.connsMu.Lock()
	delete(k.conns, c)
	k.connsMu.Unlock()
}

// Shutdown 停止内核：关闭全部活跃连接 → 停止插件宿主 → 释放实例与流。
//
// 停止接受新连接/关闭管理 socket 由装配层（cmd/platformd）负责，以符合
// design/server/kernel.md 的关闭顺序。重复调用是幂等的。
func (k *Kernel) Shutdown(ctx context.Context) error {
	k.connsMu.Lock()
	if k.closed {
		k.connsMu.Unlock()
		return nil
	}
	k.closed = true
	conns := make([]*kernelConn, 0, len(k.conns))
	for c := range k.conns {
		conns = append(conns, c)
	}
	k.connsMu.Unlock()

	for _, c := range conns {
		c.close(websocket.StatusGoingAway, "shutdown")
		c.cancel()
	}

	var errs []error
	if k.deps.Plugins != nil {
		if err := k.deps.Plugins.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	// 插件停止后释放它们的实例，并关闭关联流；已正常 end 的流由流管理器
	// 按其保留规则处理。
	cause := protocol.NewError("unavailable", "server is shutting down", false)
	for _, pluginID := range k.pluginIDs() {
		if k.deps.Instances != nil {
			_ = k.deps.Instances.DropPlugin(pluginID)
		}
		if k.deps.Streams != nil {
			k.deps.Streams.ClosePlugin(pluginID, cause)
		}
	}
	if k.deps.Streams != nil {
		if err := k.deps.Streams.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// HandlePluginDown 由插件宿主在插件崩溃/断开/健康失败/禁用时回调：
// 注销该插件全部实例并关闭/结束关联流（错误 cause 用于 server→client end）。
// 逐插件清理不停止其它插件；插件重启不会恢复旧实例。
func (k *Kernel) HandlePluginDown(pluginID string, cause *protocol.Error) {
	if pluginID == "" {
		return
	}
	if cause == nil {
		cause = protocol.NewError("capability.unavailable", "plugin is unavailable", true)
	}
	var dropped int
	if k.deps.Instances != nil {
		dropped = len(k.deps.Instances.DropPlugin(pluginID))
	}
	if k.deps.Streams != nil {
		k.deps.Streams.ClosePlugin(pluginID, cause)
	}
	slog.Info("kernel: plugin became unavailable; cleaned up instances and streams",
		"pluginId", pluginID, "instances", dropped, "code", cause.Code)
}

// CloseDeviceConnections 关闭某设备的全部活跃连接（auth.OnRevoke 回调）。
// 被撤销设备的客户端以 4403 auth.revoked 结束。
func (k *Kernel) CloseDeviceConnections(deviceID string) {
	if deviceID == "" {
		return
	}
	k.connsMu.Lock()
	matched := make([]*kernelConn, 0)
	for c := range k.conns {
		if c.deviceIDValue() == deviceID {
			matched = append(matched, c)
		}
	}
	k.connsMu.Unlock()
	for _, c := range matched {
		c.close(websocket.StatusCode(4403), "auth.revoked")
		c.cancel()
	}
	// Webapp gateway sessions are independent of the WSS connection; revoke
	// them for a revoked device when the optional service supports it.
	if w, ok := k.deps.WebApps.(interface{ RevokeDevice(string) }); ok {
		w.RevokeDevice(deviceID)
	}
	if len(matched) > 0 {
		slog.Info("kernel: closed active connections for revoked device", "connections", len(matched))
	}
}

// currentSession 读取启动时加载的默认 Session 快照。
func (k *Kernel) currentSession() (session.Session, bool) {
	if k.deps.Session == nil {
		return session.Session{}, false
	}
	return k.deps.Session.Current()
}

// accessMode returns the configured administration policy. Empty means
// managed for old programmatic configs; Validate rejects unknown explicit modes.
func (k *Kernel) accessMode() string {
	if k.deps.Cfg != nil && k.deps.Cfg.AdminMode == "owner" {
		return "owner"
	}
	return "managed"
}

func (k *Kernel) ownerMode() bool { return k.accessMode() == "owner" }

// hideHostRoot reports whether a management response must omit host paths.
// Local actors and every owner-mode actor may see them; managed remote actors
// keep the historical restriction.
func (k *Kernel) hideHostRoot(remote bool) bool {
	return remote && !k.ownerMode()
}

func (k *Kernel) effectiveRole(storedRole string, _ bool) string {
	if storedRole == "" {
		storedRole = string(auth.RoleOperator)
	}
	if k.ownerMode() {
		return "owner"
	}
	return storedRole
}

// capabilities 返回当前健康插件提供的能力（welcome.capabilities）。
func (k *Kernel) capabilities() []string {
	var caps []string
	if k.deps.Plugins != nil {
		for _, capID := range k.deps.Plugins.Capabilities() {
			if capID != webappRuntimeCapability {
				caps = append(caps, capID)
			}
		}
	}
	if k.webappReady() {
		caps = append(caps, webappCapability)
	}
	if k.dshremoteReady() {
		caps = append(caps, dshremoteCapability)
	}
	if k.webtaskReady() {
		caps = append(caps, webtaskCapability)
	}
	return caps
}

// protocolLimits 取协议五项限制；配置缺失时退回协议默认值。
func (k *Kernel) protocolLimits() protocol.Limits {
	if k.deps.Cfg != nil {
		return k.deps.Cfg.ProtocolLimits()
	}
	return protocol.DefaultLimits()
}

// pluginIDs 返回配置与插件宿主状态中出现的全部插件 ID（用于清理）。
func (k *Kernel) pluginIDs() []string {
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if k.deps.Cfg != nil {
		for id := range k.deps.Cfg.Plugins {
			add(id)
		}
	}
	if k.deps.Plugins != nil {
		for _, st := range k.deps.Plugins.Status() {
			add(st.PluginID)
		}
	}
	sort.Strings(ids)
	return ids
}

// -----------------------------------------------------------------------------
// adminrpc.Backend
// -----------------------------------------------------------------------------

// Pair 生成一次性配对码与管理入口 URL。配对码只经管理通道返回，不写日志。
func (k *Kernel) Pair(ctx context.Context) (adminrpc.PairResult, error) {
	if k.deps.Auth == nil {
		return adminrpc.PairResult{}, protocol.NewError("internal", "kernel: auth manager is not configured", false)
	}
	if k.deps.Cfg == nil {
		return adminrpc.PairResult{}, protocol.NewError("internal", "kernel: config is not configured", false)
	}
	origin := strings.TrimRight(k.deps.Cfg.PWAOrigin, "/")
	if origin == "" {
		return adminrpc.PairResult{}, protocol.NewError("internal", "kernel: pwa.origin is not configured", false)
	}
	code, expiresAtMs, err := k.deps.Auth.NewPairingCode(k.deps.Cfg.Timeouts.PairingCodeTTL)
	if err != nil {
		return adminrpc.PairResult{}, err
	}
	return adminrpc.PairResult{
		Code:        code,
		URL:         origin + "/#pair=" + code,
		ExpiresAtMs: expiresAtMs,
	}, nil
}

// ListDevices 列出设备记录，并转换为管理通道类型。
func (k *Kernel) ListDevices(ctx context.Context, includeRevoked bool) ([]adminrpc.DeviceInfo, error) {
	if k.deps.Auth == nil {
		return nil, protocol.NewError("internal", "kernel: auth manager is not configured", false)
	}
	devices, err := k.deps.Auth.ListDevices(includeRevoked)
	if err != nil {
		return nil, err
	}
	out := make([]adminrpc.DeviceInfo, 0, len(devices))
	accessMode := k.accessMode()
	activeDevices := k.activeDeviceIDs()
	for _, d := range devices {
		stored := string(d.Role)
		if stored == "" {
			stored = string(auth.RoleOperator)
		}
		_, online := activeDevices[d.DeviceID]
		out = append(out, adminrpc.DeviceInfo{
			DeviceID:      d.DeviceID,
			Name:          d.Name,
			Role:          stored,
			EffectiveRole: k.effectiveRole(stored, d.RevokedAtMs != 0),
			AccessMode:    accessMode,
			Online:        online,
			CreatedAtMs:   d.CreatedAtMs,
			LastSeenMs:    d.LastSeenMs,
			RevokedAtMs:   d.RevokedAtMs,
		})
	}
	return out, nil
}

// RevokeDevice 撤销设备。保留记录并写 revokedAtMs、清空 token/挑战，以及
// 关闭该设备活跃连接（经 auth.OnRevoke → Kernel.CloseDeviceConnections）。
func (k *Kernel) RevokeDevice(ctx context.Context, deviceID string) error {
	if deviceID == "" {
		return protocol.NewError("auth.invalid_request", "deviceId is required", false)
	}
	if k.deps.Auth == nil {
		return protocol.NewError("internal", "kernel: auth manager is not configured", false)
	}
	return k.deps.Auth.Revoke(ctx, deviceID)
}

// Status 报告就绪状态、默认 Session、健康能力与各插件状态。
func (k *Kernel) Status(ctx context.Context) (adminrpc.Status, error) {
	_ = ctx
	var st adminrpc.Status
	k.connsMu.Lock()
	closed := k.closed
	k.connsMu.Unlock()
	if !closed {
		if sess, ok := k.currentSession(); ok {
			st.Ready = true
			st.SessionID = sess.ID
		}
	}
	if k.deps.Plugins != nil {
		for _, capID := range k.deps.Plugins.Capabilities() {
			if capID != webappRuntimeCapability {
				st.Capabilities = append(st.Capabilities, capID)
			}
		}
		for _, ps := range k.deps.Plugins.Status() {
			st.Plugins = append(st.Plugins, adminrpc.PluginStatus{
				PluginID:     ps.PluginID,
				Healthy:      ps.Healthy,
				Failed:       ps.Failed,
				Disabled:     ps.Disabled,
				Restarting:   ps.Restarting,
				Code:         ps.Code,
				Capabilities: append([]string(nil), ps.Capabilities...),
				Error:        ps.Error,
			})
		}
	}
	if k.webappReady() {
		st.Capabilities = append(st.Capabilities, webappCapability)
	}
	if k.dshremoteReady() {
		st.Capabilities = append(st.Capabilities, dshremoteCapability)
	}
	if k.webtaskReady() {
		st.Capabilities = append(st.Capabilities, webtaskCapability)
	}
	return st, nil
}

// -----------------------------------------------------------------------------
// 小工具
// -----------------------------------------------------------------------------

// helloAuth 从 hello.auth 中取 {deviceId, token}。
func helloAuth(h protocol.Header) (deviceID, token string, ok bool) {
	if h.Auth == nil {
		return "", "", false
	}
	deviceID, _ = h.Auth["deviceId"].(string)
	token, _ = h.Auth["token"].(string)
	if deviceID == "" || token == "" {
		return "", "", false
	}
	return deviceID, token, true
}

// limitsPtr 返回可放进 Header 的协议限制副本。
func limitsPtr(l protocol.Limits) *protocol.Limits {
	return &l
}

// stringParam 从 params 中取字符串参数；不解析能力业务字段。
func stringParam(params map[string]any, key string) (string, bool) {
	if params == nil {
		return "", false
	}
	v, ok := params[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// uint64Param 从 params 中取非负整数参数。
//
// protocol.Decode 默认把 JSON 数字解成 float64；同时接受整数类型与
// json.Number，便于测试/后续改用 UseNumber 时保持同一行为。
func uint64Param(params map[string]any, key string) (uint64, bool) {
	if params == nil {
		return 0, false
	}
	v, ok := params[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case uint64:
		return n, true
	case uint:
		return uint64(n), true
	case uint32:
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int32:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case float64:
		if n < 0 || math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return uint64(n), true
	case float32:
		f := float64(n)
		if f < 0 || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
			return 0, false
		}
		return uint64(f), true
	case json.Number:
		u, err := strconv.ParseUint(n.String(), 10, 64)
		if err != nil {
			return 0, false
		}
		return u, true
	default:
		return 0, false
	}
}

// asProtocolError 把下层错误归一化为协议错误；非协议错误按 internal 处理，
// 不把内部异常伪装成普通网络错误。
func asProtocolError(err error) *protocol.Error {
	if err == nil {
		return nil
	}
	var perr *protocol.Error
	if errors.As(err, &perr) {
		return perr
	}
	return protocol.NewError("internal", err.Error(), false)
}

// closeCodeFor 依据协议 §3 把握手/首帧/认证错误映射为受控 Close code，
// reason 为稳定错误码字符串。
func closeCodeFor(perr *protocol.Error) (websocket.StatusCode, string) {
	if perr == nil {
		return websocket.StatusInternalError, "internal"
	}
	switch perr.Code {
	case "protocol.bad_frame", "protocol.unsupported":
		return websocket.StatusCode(4400), perr.Code
	case "auth.failed":
		return websocket.StatusCode(4401), perr.Code
	case "auth.revoked":
		return websocket.StatusCode(4403), perr.Code
	case "auth.expired":
		return websocket.StatusCode(4408), perr.Code
	case "protocol.version_mismatch":
		return websocket.StatusCode(4426), perr.Code
	case "auth.rate_limited":
		return websocket.StatusCode(4429), perr.Code
	case "permission.denied":
		return websocket.StatusPolicyViolation, perr.Code
	default:
		return websocket.StatusInternalError, "internal"
	}
}
