// Package pluginhost 实现内核侧插件宿主：插件子进程监管、本地 RPC 调用、
// 握手校验、健康监测、崩溃重启退避与优雅停止。
//
// 依赖方向（docs/impl/README.md）：本包只依赖 internal/config、internal/session、
// internal/stream、pkg/rpc、pkg/protocol；不 import internal/hostapi（HostAPI 由
// internal/hostapi.Server 实现）或 internal/kernel，避免循环依赖。
package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"platform/internal/config"
	"platform/internal/session"
	"platform/internal/stream"
	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

// PluginRequest 是内核转发给插件的客户端能力请求上下文。
type PluginRequest struct {
	SessionID      string
	Capability     string
	Op             string
	InstanceID     string
	WorkspaceID    string
	ViewID         string
	Target         string
	IdempotencyKey string
	Params         map[string]any
	Payload        []byte
}

// Result 是插件返回给内核的能力结果。Error 是插件返回的远端能力错误。
type Result struct {
	Result  map[string]any
	Payload []byte
	Error   *protocol.Error
}

// PluginStatus 是单个插件的健康/能力状态快照。
//
// Disabled 表示握手校验不匹配（pluginId/能力/版本/协议版本），内核应将其映射为
// capability.version；Code 进一步给出当前不可用类别（"capability.version" /
// "capability.unavailable"，健康时为空）。Restarting 表示宿主正在/将要重启该插件。
type PluginStatus struct {
	PluginID     string
	Healthy      bool
	Failed       bool
	Capabilities []string
	Error        string
	Disabled     bool
	Code         string
	Restarting   bool
}

// HostAPI 是插件通过本地 RPC 回调内核的 Host API；由 internal/hostapi.Server 实现。
type HostAPI interface {
	SessionGet(pluginID string) (session.Session, error)
	InstanceRegister(pluginID, capability, instanceID string) error
	InstanceUnregister(pluginID, instanceID string) error
	StreamOpen(pluginID string, spec stream.OpenSpec) (string, error)
	StreamWrite(ctx context.Context, pluginID, streamID string, f stream.OutFrame) (uint64, error)
}

// WorkspaceInfo is the Host API projection of one granted workspace. Root is
// server-plugin-only data (never client-facing).
type WorkspaceInfo struct {
	WorkspaceID string
	Label       string
	Root        string
	State       string
	Scopes      []string
	Default     bool
}

// WorkspaceHostAPI is the optional P1 Host API extension. It is separate from
// HostAPI so legacy HostAPI fakes in P0 tests remain source-compatible.
type WorkspaceHostAPI interface {
	WorkspaceList(pluginID string) ([]WorkspaceInfo, error)
	WorkspaceGet(pluginID, workspaceID string) (WorkspaceInfo, error)
	InstanceRegisterInWorkspace(pluginID, capability, instanceID, workspaceID string) error
}

// WebAppRegistration is the Host API projection of one registered Web app.
// UpstreamURL is the plugin's own loopback authentication proxy; it carries no
// credential and is never returned to clients.
type WebAppRegistration struct {
	AppID       string
	Name        string
	UpstreamURL string
}

// WebAppHostAPI is the optional Host API extension used by trusted Web-app
// runtime plugins. pluginhost depends on this narrow interface; hostapi.Server
// implements it without pluginhost importing the webapp package.
type WebAppHostAPI interface {
	WebAppRegister(pluginID string, reg WebAppRegistration) error
	WebAppUnregister(pluginID, appID string) error
	WebAppUnregisterPlugin(pluginID string) error
}

// PluginHost 是插件宿主对内核暴露的接口。
type PluginHost interface {
	Start(ctx context.Context) error
	Call(ctx context.Context, pluginID string, req PluginRequest) (Result, error)
	Apply(ctx context.Context, pluginID, streamID string, seq uint64, f stream.InFrame) error
	Healthy(pluginID string) bool
	Stop(ctx context.Context) error
	Capabilities() []string
	Status() []PluginStatus
}

// Hooks 是宿主生命周期事件的回调。OnPluginDown 在已运行的插件崩溃/断开/ping
// 超时/apply 超时导致不可用时被异步调用一次（不持有宿主锁）；正常 Stop 不触发。
// 通过 RestartPlugin 发起的干净重载会以 Details.reason="reload" 的哨兵 cause
// 同步调用一次 OnPluginDown（仍不持有宿主锁），并在新进程启动前完成，使内核
// 先清理旧实例/流；回调不得调用 Manager.Stop（会等待监管循环）或重入同插件的
// RestartPlugin（会返回 busy）。
type Hooks struct {
	OnPluginDown func(pluginID string, cause *protocol.Error)
}

// RetryPolicy 控制失败插件的重启退避与停止条件。
//
//   - InitialBackoff：首次重启等待；之后每次启动失败倍增。
//   - MaxBackoff：退避上限。
//   - FailureWindow / MaxFailures：滑动窗口内失败次数达到 MaxFailures 时标记
//     Failed 并停止自动重启。成功启动不会清空历史；旧失败在窗口滑出后自然失效。
//   - Jitter：退避的随机抖动比例（0 表示无抖动）。
type RetryPolicy struct {
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	FailureWindow  time.Duration
	MaxFailures    int
	Jitter         float64
}

// pluginRequestParams 是 plugin.request 的本地 RPC params。
type pluginRequestParams struct {
	SessionID      string         `json:"sessionId"`
	Capability     string         `json:"capability"`
	Op             string         `json:"op"`
	InstanceID     string         `json:"instanceId,omitempty"`
	WorkspaceID    string         `json:"workspaceId,omitempty"`
	ViewID         string         `json:"viewId,omitempty"`
	Target         string         `json:"target,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	Params         map[string]any `json:"params"`
}

// streamApplyParams 是 plugin.stream.apply 的本地 RPC params。
type streamApplyParams struct {
	StreamID string        `json:"streamId"`
	Seq      uint64        `json:"seq"`
	Mode     protocol.Mode `json:"mode"`
	Content  string        `json:"content,omitempty"`
	Digest   string        `json:"digest,omitempty"`
}

// pluginHandler 实现 rpc.Handler，接收插件发起的 host.* 请求并转给 HostAPI。
//
// rpc.Conn 为每个入站 request 起独立 goroutine，因此 host.stream.write 的背压
// 只阻塞对应的请求 goroutine，不会阻塞读循环或其它双向请求。
type pluginHandler struct {
	host     HostAPI
	pluginID string
	// ready receives the plugin.ready notice sent after Init succeeds.
	ready chan struct{}
	// allowedHostAPI is nil for builtins/legacy hosts (allow all); external
	// plugins get a non-nil map (possibly empty) of permitted full host.* names.
	allowedHostAPI map[string]bool
	// capabilities is nil for legacy direct test handlers (allow any capability
	// declaration); launched plugins get the exact spec capability set.
	capabilities map[string]bool
}

// 编译期确认 pluginHandler 可以作为 rpc.Conn 的入站处理器。
var _ rpc.Handler = (*pluginHandler)(nil)

// host.* 方法的 params 形状（design/server/plugins/host-api.md）。
type hostInstanceParams struct {
	Capability  string `json:"capability"`
	InstanceID  string `json:"instanceId"`
	WorkspaceID string `json:"workspaceId"`
}

type hostWorkspaceParams struct {
	WorkspaceID string `json:"workspaceId"`
}

type hostInstanceUnregisterParams struct {
	InstanceID string `json:"instanceId"`
}

type hostStreamOpenParams struct {
	Capability     string             `json:"capability"`
	InstanceID     string             `json:"instanceId,omitempty"`
	Direction      protocol.Direction `json:"direction"`
	Content        string             `json:"content"`
	RetentionBytes int                `json:"retentionBytes,omitempty"`
}

type hostStreamWriteParams struct {
	StreamID string          `json:"streamId"`
	Mode     protocol.Mode   `json:"mode"`
	Content  string          `json:"content,omitempty"`
	Digest   string          `json:"digest,omitempty"`
	Error    *protocol.Error `json:"error,omitempty"`
}

// 本地 RPC Host API 方法名。
const (
	methodHostSessionGet         = "host.session.get"
	methodHostWorkspaceList      = "host.workspace.list"
	methodHostWorkspaceGet       = "host.workspace.get"
	methodHostInstanceRegister   = "host.instance.register"
	methodHostInstanceUnregister = "host.instance.unregister"
	methodHostStreamOpen         = "host.stream.open"
	methodHostStreamWrite        = "host.stream.write"
	methodHostWebAppRegister     = "host.webapp.register"
	methodHostWebAppUnregister   = "host.webapp.unregister"
)

// HandleRequest 处理插件发来的 host.* 请求并转给 HostAPI。
// 未知 method 返回 protocol.unsupported；params 解析失败返回 protocol.bad_frame。
func (h *pluginHandler) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	if h.host == nil {
		return nil, nil, &rpc.Error{
			Code:      "internal",
			Message:   "pluginhost: HostAPI is not configured",
			Retryable: false,
		}
	}

	if h.allowedHostAPI != nil && !h.allowedHostAPI[method] {
		return nil, nil, &rpc.Error{
			Code:      "permission.denied",
			Message:   "pluginhost: Host API method is not allowed for this plugin",
			Retryable: false,
		}
	}

	switch method {
	case methodHostSessionGet:
		return h.handleSessionGet()
	case methodHostWorkspaceList:
		return h.handleWorkspaceList()
	case methodHostWorkspaceGet:
		return h.handleWorkspaceGet(params)
	case methodHostInstanceRegister:
		return h.handleInstanceRegister(params)
	case methodHostInstanceUnregister:
		return h.handleInstanceUnregister(params)
	case methodHostStreamOpen:
		return h.handleStreamOpen(params)
	case methodHostStreamWrite:
		return h.handleStreamWrite(ctx, params, payload)
	case methodHostWebAppRegister:
		return h.handleWebAppRegister(params)
	case methodHostWebAppUnregister:
		return h.handleWebAppUnregister(params)
	default:
		return nil, nil, &rpc.Error{
			Code:      "protocol.unsupported",
			Message:   "pluginhost: unsupported Host API method " + method,
			Retryable: false,
		}
	}
}

// handleSessionGet 处理 host.session.get：返回当前绑定 Session 的
// sessionId 与 workspaceRoot（不含其他持久化字段）。
func (h *pluginHandler) handleSessionGet() (json.RawMessage, []byte, error) {
	sess, err := h.host.SessionGet(h.pluginID)
	if err != nil {
		return nil, nil, asRPCError(err)
	}
	raw, err := json.Marshal(map[string]any{
		"sessionId": sess.ID,
	})
	if err != nil {
		return nil, nil, &rpc.Error{
			Code:      "internal",
			Message:   "pluginhost: encode host.session.get result failed",
			Retryable: false,
		}
	}
	return raw, nil, nil
}

// handleWorkspaceList 处理 host.workspace.list。仅返回当前插件被授予有效
// scope 的 enabled 工作区（含 Root 供服务端插件内部使用）。
func (h *pluginHandler) handleWorkspaceList() (json.RawMessage, []byte, error) {
	wh, ok := h.host.(WorkspaceHostAPI)
	if !ok {
		return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "pluginhost: workspace-aware Host API is not configured", Retryable: false}
	}
	list, err := wh.WorkspaceList(h.pluginID)
	if err != nil {
		return nil, nil, asRPCError(err)
	}
	items := make([]map[string]any, 0, len(list))
	for _, w := range list {
		items = append(items, map[string]any{
			"workspaceId": w.WorkspaceID,
			"label":       w.Label,
			"root":        w.Root,
			"state":       w.State,
			"scopes":      append([]string(nil), w.Scopes...),
			"default":     w.Default,
		})
	}
	raw, err := json.Marshal(map[string]any{"workspaces": items})
	if err != nil {
		return nil, nil, &rpc.Error{Code: "internal", Message: "pluginhost: encode host.workspace.list result failed", Retryable: false}
	}
	return raw, nil, nil
}

// handleWorkspaceGet 处理 host.workspace.get。
func (h *pluginHandler) handleWorkspaceGet(params json.RawMessage) (json.RawMessage, []byte, error) {
	wh, ok := h.host.(WorkspaceHostAPI)
	if !ok {
		return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "pluginhost: workspace-aware Host API is not configured", Retryable: false}
	}
	var p hostWorkspaceParams
	if err := decodeHostParams(methodHostWorkspaceGet, params, &p); err != nil {
		return nil, nil, err
	}
	w, err := wh.WorkspaceGet(h.pluginID, p.WorkspaceID)
	if err != nil {
		return nil, nil, asRPCError(err)
	}
	raw, err := json.Marshal(map[string]any{
		"workspaceId": w.WorkspaceID,
		"label":       w.Label,
		"root":        w.Root,
		"state":       w.State,
		"scopes":      append([]string(nil), w.Scopes...),
		"default":     w.Default,
	})
	if err != nil {
		return nil, nil, &rpc.Error{Code: "internal", Message: "pluginhost: encode host.workspace.get result failed", Retryable: false}
	}
	return raw, nil, nil
}

// handleWebAppRegister 处理 host.webapp.register。仅声明了内部能力
// webapp.runtime.v1 的受信任插件可注册一个 loopback Web 应用。
func (h *pluginHandler) handleWebAppRegister(params json.RawMessage) (json.RawMessage, []byte, error) {
	if h.capabilities != nil && !h.capabilities["webapp.runtime.v1"] {
		return nil, nil, &rpc.Error{Code: "permission.denied", Message: "pluginhost: plugin does not provide webapp.runtime.v1", Retryable: false}
	}
	var p struct {
		AppID       string `json:"appId"`
		Name        string `json:"name"`
		UpstreamURL string `json:"upstreamUrl"`
	}
	if err := decodeHostParams(methodHostWebAppRegister, params, &p); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(p.AppID) == "" || strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.UpstreamURL) == "" {
		return nil, nil, &rpc.Error{Code: "webapp.invalid_request", Message: "pluginhost: appId, name and upstreamUrl are required", Retryable: false}
	}
	api, ok := h.host.(WebAppHostAPI)
	if !ok {
		return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "pluginhost: WebApp Host API is not configured", Retryable: false}
	}
	if err := api.WebAppRegister(h.pluginID, WebAppRegistration{AppID: p.AppID, Name: p.Name, UpstreamURL: p.UpstreamURL}); err != nil {
		return nil, nil, asRPCError(err)
	}
	raw, _ := json.Marshal(map[string]any{"appId": p.AppID})
	return raw, nil, nil
}

// handleWebAppUnregister 处理 host.webapp.unregister。
func (h *pluginHandler) handleWebAppUnregister(params json.RawMessage) (json.RawMessage, []byte, error) {
	if h.capabilities != nil && !h.capabilities["webapp.runtime.v1"] {
		return nil, nil, &rpc.Error{Code: "permission.denied", Message: "pluginhost: plugin does not provide webapp.runtime.v1", Retryable: false}
	}
	var p struct {
		AppID string `json:"appId"`
	}
	if err := decodeHostParams(methodHostWebAppUnregister, params, &p); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(p.AppID) == "" {
		return nil, nil, &rpc.Error{Code: "webapp.invalid_request", Message: "pluginhost: appId is required", Retryable: false}
	}
	api, ok := h.host.(WebAppHostAPI)
	if !ok {
		return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "pluginhost: WebApp Host API is not configured", Retryable: false}
	}
	if err := api.WebAppUnregister(h.pluginID, p.AppID); err != nil {
		return nil, nil, asRPCError(err)
	}
	return json.RawMessage(`{}`), nil, nil
}

// handleInstanceRegister 处理 host.instance.register。
func (h *pluginHandler) handleInstanceRegister(params json.RawMessage) (json.RawMessage, []byte, error) {
	var p hostInstanceParams
	if err := decodeHostParams(methodHostInstanceRegister, params, &p); err != nil {
		return nil, nil, err
	}
	if h.capabilities != nil && !h.capabilities[p.Capability] {
		return nil, nil, &rpc.Error{Code: "permission.denied", Message: "pluginhost: capability is not provided by this plugin", Retryable: false}
	}
	if p.WorkspaceID != "" {
		wh, ok := h.host.(WorkspaceHostAPI)
		if !ok {
			return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "pluginhost: workspace-aware instance registration is not configured", Retryable: false}
		}
		if err := wh.InstanceRegisterInWorkspace(h.pluginID, p.Capability, p.InstanceID, p.WorkspaceID); err != nil {
			return nil, nil, asRPCError(err)
		}
		return json.RawMessage(`{}`), nil, nil
	}
	if err := h.host.InstanceRegister(h.pluginID, p.Capability, p.InstanceID); err != nil {
		return nil, nil, asRPCError(err)
	}
	return json.RawMessage(`{}`), nil, nil
}

// handleInstanceUnregister 处理 host.instance.unregister。
func (h *pluginHandler) handleInstanceUnregister(params json.RawMessage) (json.RawMessage, []byte, error) {
	var p hostInstanceUnregisterParams
	if err := decodeHostParams(methodHostInstanceUnregister, params, &p); err != nil {
		return nil, nil, err
	}
	if err := h.host.InstanceUnregister(h.pluginID, p.InstanceID); err != nil {
		return nil, nil, asRPCError(err)
	}
	return json.RawMessage(`{}`), nil, nil
}

// handleStreamOpen 处理 host.stream.open：把 params 映射为 stream.OpenSpec
// 后调用 HostAPI.StreamOpen，并返回 {"streamId": ...}。SessionID 由 HostAPI
// 实现方按当前 Session 填充；这里填入调用方插件 ID。
func (h *pluginHandler) handleStreamOpen(params json.RawMessage) (json.RawMessage, []byte, error) {
	var p hostStreamOpenParams
	if err := decodeHostParams(methodHostStreamOpen, params, &p); err != nil {
		return nil, nil, err
	}
	if h.capabilities != nil && !h.capabilities[p.Capability] {
		return nil, nil, &rpc.Error{Code: "permission.denied", Message: "pluginhost: capability is not provided by this plugin", Retryable: false}
	}
	streamID, err := h.host.StreamOpen(h.pluginID, stream.OpenSpec{
		PluginID:       h.pluginID,
		Capability:     p.Capability,
		InstanceID:     p.InstanceID,
		Direction:      p.Direction,
		Content:        p.Content,
		RetentionBytes: p.RetentionBytes,
	})
	if err != nil {
		return nil, nil, asRPCError(err)
	}
	raw, err := json.Marshal(map[string]any{"streamId": streamID})
	if err != nil {
		return nil, nil, &rpc.Error{
			Code:      "internal",
			Message:   "pluginhost: encode host.stream.open result failed",
			Retryable: false,
		}
	}
	return raw, nil, nil
}

// handleStreamWrite 处理 host.stream.write：params 映射为 stream.OutFrame，
// payload 作为帧数据透传，返回 {"seq": ...}。该调用可能因流背压长时间阻塞；
// 它运行在 rpc.Conn 的独立请求 goroutine 中，不阻塞读循环。
func (h *pluginHandler) handleStreamWrite(ctx context.Context, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	var p hostStreamWriteParams
	if err := decodeHostParams(methodHostStreamWrite, params, &p); err != nil {
		return nil, nil, err
	}
	seq, err := h.host.StreamWrite(ctx, h.pluginID, p.StreamID, stream.OutFrame{
		Mode:    p.Mode,
		Content: p.Content,
		Digest:  p.Digest,
		Error:   p.Error,
		Payload: payload,
	})
	if err != nil {
		return nil, nil, asRPCError(err)
	}
	raw, err := json.Marshal(map[string]any{"seq": seq})
	if err != nil {
		return nil, nil, &rpc.Error{
			Code:      "internal",
			Message:   "pluginhost: encode host.stream.write result failed",
			Retryable: false,
		}
	}
	return raw, nil, nil
}

// HandleNotice 处理插件发来的通知。P0 插件 → 内核只使用 host.* 请求，
// 未定义 notice 方法；明确返回 protocol.unsupported（rpc.Conn 会忽略该错误）。
func (h *pluginHandler) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	_ = ctx
	_ = params
	if method == "plugin.ready" {
		if h.ready != nil {
			select {
			case h.ready <- struct{}{}:
			default:
			}
		}
		return nil
	}
	return &rpc.Error{
		Code:      "protocol.unsupported",
		Message:   "pluginhost: plugin notices are not supported: " + method,
		Retryable: false,
	}
}

// decodeHostParams 用 json.Decoder.UseNumber 解析 host.* 请求参数；空 params
// 视为未提供。解析失败/尾随数据属于 protocol.bad_frame。
func decodeHostParams(method string, raw json.RawMessage, out any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return &rpc.Error{
			Code:      "protocol.bad_frame",
			Message:   "pluginhost: invalid " + method + " params: " + err.Error(),
			Retryable: false,
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return &rpc.Error{
			Code:      "protocol.bad_frame",
			Message:   "pluginhost: invalid " + method + " params: trailing data",
			Retryable: false,
		}
	}
	return nil
}

// asRPCError 把 HostAPI 返回的错误映射为本地 RPC 的错误对象：
// *protocol.Error 保留能力/平台错误码；*rpc.Error 原样返回；其他错误归为 internal。
func asRPCError(err error) error {
	if err == nil {
		return nil
	}
	var pe *protocol.Error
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
		Message:   "pluginhost: Host API call failed",
		Retryable: false,
	}
}

// Manager 是 PluginHost 的默认实现：每个配置插件一个监管 goroutine，负责
// 启动/握手、ping 健康检查、崩溃清理与退避重启。
type Manager struct {
	cfg    *config.Config
	host   HostAPI
	logger *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu             sync.Mutex
	plugins        map[string]*managedPlugin
	externalSpecs  map[string]Spec
	builtinDesired map[string]bool
	started        bool
	stopping       bool
	stopDone       chan struct{}
	stopErr        error
	stopErrs       []error // Stop 期间收集的插件关闭错误
	hooks          Hooks
	retry          RetryPolicy
	dataDirPrep    func(pluginID string) (string, error)
	firstCh        chan string

	reconcileMu sync.Mutex // serializes Reconcile calls (external catalog changes)

	wg       sync.WaitGroup // 监管 goroutine
	notifyWg sync.WaitGroup // StreamClosed 通知 goroutine（停止后不再 Add）
}

// 编译期确认 Manager 同时满足 PluginHost 与 stream.Applier/stream.Notifier 契约。
var (
	_ PluginHost      = (*Manager)(nil)
	_ stream.Applier  = (*Manager)(nil)
	_ stream.Notifier = (*Manager)(nil)
)

// NewManager 构造插件宿主管理器。此时不启动任何进程或 goroutine；Start 负责启动。
func NewManager(cfg *config.Config, host HostAPI, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:            cfg,
		host:           host,
		logger:         logger,
		ctx:            ctx,
		cancel:         cancel,
		plugins:        make(map[string]*managedPlugin),
		externalSpecs:  make(map[string]Spec),
		builtinDesired: make(map[string]bool),
		retry:          DefaultRetryPolicy(),
	}
}

// newManagedPlugin creates the per-plugin runtime state and its supervisor
// context (a child of Manager.ctx so removing one plugin can cancel it without
// disturbing builtins or other externals).
func (m *Manager) newManagedPlugin(spec Spec, hostAPIAllowed map[string]bool) *managedPlugin {
	ctx, cancel := context.WithCancel(m.ctx)
	return &managedPlugin{
		id:             spec.ID,
		spec:           copySpec(spec),
		hostAPIAllowed: hostAPIAllowed,
		ctx:            ctx,
		cancel:         cancel,
		firstCh:        make(chan struct{}, 1),
		superDone:      make(chan struct{}),
		code:           "capability.unavailable",
		errMsg:         "plugin is not running",
		reloadCh:       make(chan struct{}, 1),
	}
}

// DefaultRetryPolicy 返回默认重启策略：1s 起倍增、上限 30s、1 分钟内 5 次失败。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		InitialBackoff: time.Second,
		MaxBackoff:     30 * time.Second,
		FailureWindow:  time.Minute,
		MaxFailures:    5,
		Jitter:         0.1,
	}
}

// SetHooks 设置生命周期回调（应在 Start 之前调用；并发安全）。
func (m *Manager) SetHooks(h Hooks) {
	m.mu.Lock()
	m.hooks = h
	m.mu.Unlock()
}

// SetRetryPolicy 设置重启退避/失败阈值（应在 Start 之前调用；零值字段回退默认值）。
func (m *Manager) SetRetryPolicy(p RetryPolicy) {
	m.mu.Lock()
	m.retry = normalizeRetryPolicy(p)
	m.mu.Unlock()
}

// SetDataDirPreparer 注入插件数据目录准备函数（cmd 传入 store.PreparePluginDir）。
// 每次插件启动/重启前调用，函数应清空并返回新目录。nil 时使用安全默认实现。
func (m *Manager) SetDataDirPreparer(fn func(pluginID string) (string, error)) {
	m.mu.Lock()
	m.dataDirPrep = fn
	m.mu.Unlock()
}

// StreamClosed 实现 stream.Notifier：尽力异步通知对应插件某条流已关闭/过期。
// 不阻塞调用方；插件不健康、正在停止或未运行时直接忽略。
func (m *Manager) StreamClosed(pluginID, streamID string) {
	if pluginID == "" || streamID == "" {
		return
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return
	}
	p, ok := m.plugins[pluginID]
	if !ok || !p.healthy || p.run == nil {
		m.mu.Unlock()
		return
	}
	run := p.run
	m.notifyWg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.notifyWg.Done()
		ctx, cancel := context.WithTimeout(m.ctx, defaultNotifyTimeout)
		defer cancel()
		if err := run.conn.Notify(ctx, "plugin.stream.closed", map[string]any{"streamId": streamID}); err != nil {
			m.logDebug("plugin stream close notice failed", "pluginId", pluginID, "streamId", streamID, "error", err)
		}
	}()
}

// Call 把一个客户端能力请求转发给指定插件并等待结果。
//
// 远端 ok:false（插件返回的能力错误/本地协议错误）转换为 Result.Error 并返回
// (Result{}, nil)；本地故障（取消/超时/连接关闭等）返回 error，由内核映射为
// capability.unavailable（超时带 details.reason=timeout）。
func (m *Manager) Call(ctx context.Context, pluginID string, req PluginRequest) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := m.currentRun(pluginID)
	if err != nil {
		return Result{}, err
	}
	params := pluginRequestParams{
		SessionID:      req.SessionID,
		Capability:     req.Capability,
		Op:             req.Op,
		InstanceID:     req.InstanceID,
		WorkspaceID:    req.WorkspaceID,
		ViewID:         req.ViewID,
		Target:         req.Target,
		IdempotencyKey: req.IdempotencyKey,
		Params:         req.Params,
	}
	if params.Params == nil {
		params.Params = map[string]any{}
	}

	rpcRes, callErr := run.conn.Call(ctx, "plugin.request", params, req.Payload)
	if callErr != nil {
		if perr, ok := rpcErrorToProtocol(callErr); ok {
			return Result{Error: perr}, nil
		}
		return Result{}, localCallError(pluginID, "request", callErr)
	}

	result, decodeErr := decodePluginResult(rpcRes.Result)
	if decodeErr != nil {
		return Result{}, decodeErr
	}
	return Result{Result: result, Payload: rpcRes.Payload}, nil
}

// Apply 把一条 client->server 流帧交给指定插件应用（实现 stream.Applier）。
//
// 插件返回的远端错误转换为 *protocol.Error 返回且不重启插件；apply 超时
// （cfg.Limits.PluginApplyTimeout）或底层连接故障按插件不健康处理：立即标记
// 不可用、触发监管循环清理/重启，并返回 capability.unavailable。
func (m *Manager) Apply(ctx context.Context, pluginID, streamID string, seq uint64, f stream.InFrame) error {
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := m.currentRun(pluginID)
	if err != nil {
		return err
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if timeout := m.applyTimeout(); timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	_, callErr := run.conn.Call(callCtx, "plugin.stream.apply", streamApplyParams{
		StreamID: streamID,
		Seq:      seq,
		Mode:     f.Mode,
		Content:  f.Content,
		Digest:   f.Digest,
	}, f.Payload)
	if callErr == nil {
		return nil
	}
	if perr, ok := rpcErrorToProtocol(callErr); ok {
		return perr
	}

	// 本地故障：超时/连接断开按插件不健康处理；调用方主动取消不算插件故障。
	if ctx.Err() != nil && errors.Is(callErr, context.Canceled) {
		return &protocol.Error{
			Code:      "capability.unavailable",
			Message:   "pluginhost: stream apply was canceled",
			Retryable: true,
			Details:   map[string]any{"reason": "canceled", "pluginId": pluginID},
		}
	}
	reason := "disconnected"
	causeMsg := "plugin " + pluginID + " stream apply failed"
	if errors.Is(callErr, context.DeadlineExceeded) {
		reason = "timeout"
		causeMsg = "plugin " + pluginID + " stream apply timed out"
	}
	cause := &protocol.Error{
		Code:      "capability.unavailable",
		Message:   causeMsg,
		Retryable: true,
		Details:   map[string]any{"reason": reason, "pluginId": pluginID},
	}
	m.triggerDown(run, cause)
	return cause
}

// rpcErrorToProtocol 把远端 *rpc.Error 转成 *protocol.Error（保留全部字段）。
// 本地故障不是 *rpc.Error，返回 false。
func rpcErrorToProtocol(err error) (*protocol.Error, bool) {
	var re *rpc.Error
	if errors.As(err, &re) && re != nil {
		return &protocol.Error{
			Code:      re.Code,
			Message:   re.Message,
			Retryable: re.Retryable,
			Details:   re.Details,
		}, true
	}
	return nil, false
}

// localCallError 把本地 RPC 故障映射为内核可识别的能力不可用错误。
func localCallError(pluginID, action string, err error) error {
	details := map[string]any{"pluginId": pluginID}
	reason := "disconnected"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	}
	details["reason"] = reason
	return &protocol.Error{
		Code:      "capability.unavailable",
		Message:   "plugin " + pluginID + " is unavailable during " + action,
		Retryable: true,
		Details:   details,
	}
}

// decodePluginResult 用 json.Decoder.UseNumber 解析插件返回的对象结果。
// 空结果/null 视为空对象；非对象或无法解析的 JSON 返回 internal 错误。
func decodePluginResult(raw json.RawMessage) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, protocol.NewError("internal", "pluginhost: plugin returned an invalid result", false)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, protocol.NewError("internal", "pluginhost: plugin result has trailing data", false)
	}
	if v == nil {
		return map[string]any{}, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, protocol.NewError("internal", "pluginhost: plugin result is not a JSON object", false)
	}
	return obj, nil
}

// RestartPlugin 对一个当前健康运行的插件执行干净重载：清理旧进程/连接，
// 以 reload 哨兵 cause 调用一次 OnPluginDown，然后立即按原配置重新启动并等待
// 新进程通过握手变为健康。它不经过崩溃/失败计数路径，不增加失败滑动窗口、
// 不进入 failed 状态，也不使用退避。
//
// 返回：
//   - nil：新进程已健康，且 OnPluginDown 已同步完成；
//   - *protocol.Error：manager 未启动/停止中、插件未配置（capability.not_found）、
//     插件 disabled/failed/未运行不健康、同插件已有重载进行中，或新进程启动失败
//     （该真实启动失败会按正常启动失败计数/退避/握手禁用策略继续监管）；
//   - ctx.Err()：等待期间调用方 ctx 取消/超时；已发起的重载仍在后台完成，
//     结果通道带缓冲不会泄漏 goroutine。
//
// 同一插件并发调用时后到者返回 capability.unavailable（busy），不会触发两次
// 重载；不同插件可并行重载。
func (m *Manager) RestartPlugin(ctx context.Context, pluginID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m == nil {
		return &protocol.Error{
			Code: "capability.unavailable", Message: "pluginhost: manager is nil",
			Retryable: true, Details: map[string]any{"reason": "manager_unavailable"},
		}
	}
	if pluginID == "" {
		return protocol.NewError("capability.not_found", "pluginhost: plugin is not configured", false)
	}

	m.mu.Lock()
	if !m.started || m.stopping || m.stopDone != nil {
		m.mu.Unlock()
		return &protocol.Error{
			Code: "capability.unavailable", Message: "pluginhost: manager is not running",
			Retryable: true, Details: map[string]any{"reason": "manager_not_running"},
		}
	}
	p, ok := m.plugins[pluginID]
	if !ok || p == nil {
		m.mu.Unlock()
		return protocol.NewError("capability.not_found", "plugin "+pluginID+" is not configured", false)
	}
	fail := func(message, reason string) error {
		return &protocol.Error{
			Code: "capability.unavailable", Message: message, Retryable: true,
			Details: map[string]any{"reason": reason, "pluginId": pluginID},
		}
	}
	if p.disabled {
		m.mu.Unlock()
		return fail("plugin "+pluginID+" is disabled", "disabled")
	}
	if p.failed {
		m.mu.Unlock()
		return fail("plugin "+pluginID+" has failed and is not being restarted", "failed")
	}
	if p.reloadReq != nil {
		m.mu.Unlock()
		return fail("plugin "+pluginID+" is already reloading", "reloading")
	}
	if !p.healthy || p.run == nil {
		m.mu.Unlock()
		return fail("plugin "+pluginID+" is not running or healthy", "not_running")
	}
	if p.reloadCh == nil {
		p.reloadCh = make(chan struct{}, 1)
	}
	req := &reloadRequest{result: make(chan error, 1)}
	p.reloadReq = req
	// 从这一刻起插件不再健康/可调用，直到新进程握手成功；不设置 failed。
	p.healthy = false
	p.restarting = true
	p.code = "capability.unavailable"
	p.errMsg = "plugin " + pluginID + " is reloading"
	p.caps = nil
	select {
	case p.reloadCh <- struct{}{}:
	default:
		// 清掉历史残留信号后发送本次请求；仍在锁内，监管循环不会先跑。
		select {
		case <-p.reloadCh:
		default:
		}
		p.reloadCh <- struct{}{}
	}
	m.mu.Unlock()

	select {
	case err := <-req.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-m.ctx.Done():
		return &protocol.Error{
			Code: "capability.unavailable", Message: "pluginhost: manager stopped during reload",
			Retryable: true, Details: map[string]any{"reason": "manager_stopping", "pluginId": pluginID},
		}
	}
}

// Healthy 报告插件当前是否健康：运行中、握手成功、未禁用且未失败。
func (m *Manager) Healthy(pluginID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.plugins[pluginID]
	if !ok {
		return false
	}
	return p.healthy && !p.disabled && !p.failed && p.run != nil
}

// Capabilities 返回当前健康插件提供的能力（按插件 ID 排序，结果稳定）。
func (m *Manager) Capabilities() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	caps := make([]string, 0, len(m.plugins))
	ids := make([]string, 0, len(m.plugins))
	for id := range m.plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := m.plugins[id]
		if p == nil || !p.healthy || p.disabled || p.failed || p.run == nil {
			continue
		}
		for _, c := range p.caps {
			if c != "" {
				caps = append(caps, c)
			}
		}
	}
	return caps
}

// Status 返回配置中所有插件的当前状态（包括未启动/启动中/disabled/failed/restarting）。
func (m *Manager) Status() []PluginStatus {
	m.mu.Lock()
	defer m.mu.Unlock()

	ids := make([]string, 0, len(m.plugins))
	if m.cfg != nil {
		for id := range m.cfg.Plugins {
			ids = append(ids, id)
		}
	}
	for id := range m.plugins {
		if m.cfg == nil {
			ids = append(ids, id)
			continue
		}
		if _, ok := m.cfg.Plugins[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	out := make([]PluginStatus, 0, len(ids))
	for _, id := range ids {
		st := PluginStatus{PluginID: id, Code: "capability.unavailable", Error: "plugin is not running"}
		if p, ok := m.plugins[id]; ok && p != nil {
			st.Healthy = p.healthy && !p.disabled && !p.failed && p.run != nil
			st.Failed = p.failed
			st.Disabled = p.disabled
			st.Restarting = p.restarting
			if p.code != "" {
				st.Code = p.code
			}
			if p.errMsg != "" {
				st.Error = p.errMsg
			}
			if st.Healthy {
				st.Code = ""
				st.Error = ""
				st.Capabilities = append([]string(nil), p.caps...)
			} else if st.Error == "" {
				st.Error = "plugin is not running"
			}
		}
		out = append(out, st)
	}
	return out
}

// currentRun 返回插件当前可用于 RPC 的运行实例，或返回符合内核错误映射的错误。
func (m *Manager) currentRun(pluginID string) (*pluginRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.plugins[pluginID]
	if !ok {
		if m.cfg != nil {
			if _, configured := m.cfg.Plugins[pluginID]; configured {
				return nil, protocol.NewError("capability.unavailable", "plugin "+pluginID+" is not running", true)
			}
		}
		return nil, protocol.NewError("capability.not_found", "plugin "+pluginID+" is not configured", false)
	}
	if p.disabled {
		msg := p.errMsg
		code := "capability.version"
		if p.spec.Managed {
			code = "capability.unavailable"
			if msg == "" {
				msg = "plugin " + pluginID + " is disabled"
			}
		} else if msg == "" {
			msg = "plugin " + pluginID + " is disabled (capability/version mismatch)"
		}
		return nil, protocol.NewError(code, msg, false)
	}
	if p.failed {
		return nil, protocol.NewError("capability.unavailable", "plugin "+pluginID+" has failed and is not being restarted", true)
	}
	if !p.healthy || p.run == nil {
		return nil, protocol.NewError("capability.unavailable", "plugin "+pluginID+" is not healthy", true)
	}
	return p.run, nil
}

// triggerDown 由 Apply 等路径在发现当前运行实例不可用时调用：立即标记不可用并
// 通知监管循环（异步清理/重启）。同一运行实例只触发一次外；若已经开始停止或
// 实例已被替换则忽略。
func (m *Manager) triggerDown(run *pluginRun, cause *protocol.Error) {
	if run == nil {
		return
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return
	}
	p, ok := m.plugins[run.pluginID]
	if !ok || p == nil || p.run != run {
		m.mu.Unlock()
		return
	}
	p.healthy = false
	p.restarting = true
	p.code = "capability.unavailable"
	p.caps = nil
	if cause != nil {
		p.errMsg = cause.Message
	}
	m.mu.Unlock()

	run.downOnce.Do(func() {
		select {
		case run.downCh <- cause:
		default:
		}
	})
}
