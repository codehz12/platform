// Package hostapi 实现插件通过本地 RPC 调用内核的 Host API：
// Session 信息、实例注册/注销、流打开/写入（design/server/plugins/host-api.md）。
//
// 依赖方向：hostapi → session / instance / stream，并实现
// pluginhost.HostAPI（pluginhost 不反向 import hostapi）。
//
// 插件身份由插件宿主在握手后传入 pluginID；Host API 校验插件身份、实例
// 归属，并在配置了插件能力映射时校验 capability 与 pluginID 的对应关系。
package hostapi

import (
	"context"
	"sort"
	"sync"
	"time"

	"platform/internal/instance"
	"platform/internal/pluginhost"
	"platform/internal/session"
	"platform/internal/stream"
	"platform/internal/workspace"
	"platform/pkg/protocol"
)

// Server 实现 pluginhost.HostAPI。
//
// 它只持有下层的 Manager/Registry；不 import kernel，也不解析插件本地 RPC
// 帧（那是 pluginhost 的职责）。
type Server struct {
	sessions  *session.Manager
	streams   *stream.Manager
	instances instance.InstanceRegistry

	// capabilities is the legacy single-capability map (P0 tests/builtins).
	// capabilityResolver, when set, is the dynamic P1f provider lookup
	// (pluginmgr/pluginhost catalog) supporting multi-capability plugins.
	capabilities       map[string]string
	capabilityResolver func(pluginID, capability string) bool

	workspaceMu sync.RWMutex
	workspaces  *workspace.Registry

	webApps WebAppRegistrar
}

// WebAppRegistrar is implemented by the platform Web application service. The
// Host API only projects plugin identity plus app metadata; no application
// cookie/secret ever passes through it.
type WebAppRegistrar interface {
	RegisterApp(pluginID string, reg pluginhost.WebAppRegistration) error
	UnregisterApp(pluginID, appID string) error
	UnregisterPlugin(pluginID string) error
}

// 编译期确认 Server 满足 P0 HostAPI 与 P1 workspace-aware Host API 扩展。
var _ pluginhost.HostAPI = (*Server)(nil)
var _ pluginhost.WorkspaceHostAPI = (*Server)(nil)
var _ pluginhost.WebAppHostAPI = (*Server)(nil)

// NewServer 用下层管理器构造 Host API 服务端。
func NewServer(sessions *session.Manager, streams *stream.Manager, instances instance.InstanceRegistry) *Server {
	return &Server{
		sessions:  sessions,
		streams:   streams,
		instances: instances,
	}
}

// SetCapabilities 配置内置插件的能力归属映射（pluginID → capability）。
// 配置后，插件只能为自身声明的能力注册实例或打开能力流；未配置时保持
// 最小装配的兼容行为。cmd/platformd 从服务端配置注入该映射。
func (s *Server) SetCapabilities(capabilities map[string]string) {
	if len(capabilities) == 0 {
		s.capabilities = nil
		return
	}
	copied := make(map[string]string, len(capabilities))
	for pluginID, capability := range capabilities {
		if pluginID != "" && capability != "" {
			copied[pluginID] = capability
		}
	}
	s.capabilities = copied
}

// SetCapabilityResolver installs the dynamic capability ownership lookup used
// after pluginhost acquires external plugins. When set it supersedes the
// legacy single-capability map.
func (s *Server) SetCapabilityResolver(fn func(pluginID, capability string) bool) {
	if s == nil {
		return
	}
	s.capabilityResolver = fn
}

// checkCapability 在配置了能力归属映射时确认 pluginID 可以代表 capability。
func (s *Server) checkCapability(pluginID, capability string) error {
	if s.capabilityResolver != nil {
		if !s.capabilityResolver(pluginID, capability) {
			return protocol.NewError("permission.denied", "hostapi: capability does not belong to plugin", false)
		}
		return nil
	}
	if s.capabilities == nil {
		return nil
	}
	want, ok := s.capabilities[pluginID]
	if !ok {
		return protocol.NewError("permission.denied", "hostapi: plugin has no configured capability", false)
	}
	if want != capability {
		return protocol.NewError("permission.denied", "hostapi: capability does not belong to plugin", false)
	}
	return nil
}

// SetWorkspaces installs an immutable snapshot of the Workspace Registry used
// for Host API workspace/grants checks (P1). The registry is cloned so later
// caller mutations cannot bypass authorization; AdminService can replace it
// with a newer snapshot after each committed change.
func (s *Server) SetWorkspaces(reg *workspace.Registry) {
	if s == nil {
		return
	}
	var cloned *workspace.Registry
	if reg != nil {
		cloned = reg.Clone()
	}
	s.workspaceMu.Lock()
	s.workspaces = cloned
	s.workspaceMu.Unlock()
}

func (s *Server) workspaceRegistry() *workspace.Registry {
	s.workspaceMu.RLock()
	defer s.workspaceMu.RUnlock()
	return s.workspaces
}

// WorkspaceList implements host.workspace.list for a plugin: enabled
// workspaces where workspaces.scopes ∩ pluginGrants[plugin] is non-empty,
// with effective scopes and host root for server-plugin internal use only.
func (s *Server) WorkspaceList(pluginID string) ([]pluginhost.WorkspaceInfo, error) {
	if err := requirePluginIdentity(pluginID); err != nil {
		return nil, err
	}
	reg := s.workspaceRegistry()
	if reg == nil {
		return nil, protocol.NewError("unavailable", "hostapi: workspace registry is not configured", true)
	}
	type item struct {
		ws        workspace.Workspace
		effective []string
	}
	items := make([]item, 0)
	for _, ws := range reg.Workspaces {
		if !ws.Enabled {
			continue
		}
		effective := reg.EffectiveScopes(pluginID, ws.ID)
		if len(effective) == 0 {
			continue
		}
		items = append(items, item{ws: ws, effective: effective})
	}
	// Default workspace first (matching platform.v1/workspaces.list and the
	// fs default instance ordering); remaining stable by createdAt/ID.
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
	out := make([]pluginhost.WorkspaceInfo, 0, len(items))
	for _, it := range items {
		out = append(out, pluginhost.WorkspaceInfo{
			WorkspaceID: it.ws.ID,
			Label:       it.ws.Label,
			Root:        it.ws.HostRoot,
			State:       workspace.ProbeState(it.ws.HostRoot),
			Scopes:      append([]string(nil), it.effective...),
			Default:     it.ws.ID == reg.DefaultWorkspaceID,
		})
	}
	return out, nil
}

// WorkspaceGet implements host.workspace.get; unknown, disabled or ungranted
// workspaces all return permission.denied without revealing existence.
func (s *Server) WorkspaceGet(pluginID, workspaceID string) (pluginhost.WorkspaceInfo, error) {
	if err := requirePluginIdentity(pluginID); err != nil {
		return pluginhost.WorkspaceInfo{}, err
	}
	if workspaceID == "" {
		return pluginhost.WorkspaceInfo{}, protocol.NewError("protocol.bad_frame", "hostapi: workspaceId is required", false)
	}
	reg := s.workspaceRegistry()
	if reg == nil {
		return pluginhost.WorkspaceInfo{}, protocol.NewError("unavailable", "hostapi: workspace registry is not configured", true)
	}
	ws, ok := reg.WorkspaceByID(workspaceID)
	if !ok || !ws.Enabled {
		return pluginhost.WorkspaceInfo{}, protocol.NewError("permission.denied", "hostapi: workspace is not granted to this plugin", false)
	}
	effective := reg.EffectiveScopes(pluginID, workspaceID)
	if len(effective) == 0 {
		return pluginhost.WorkspaceInfo{}, protocol.NewError("permission.denied", "hostapi: workspace is not granted to this plugin", false)
	}
	return pluginhost.WorkspaceInfo{
		WorkspaceID: ws.ID,
		Label:       ws.Label,
		Root:        ws.HostRoot,
		State:       workspace.ProbeState(ws.HostRoot),
		Scopes:      append([]string(nil), effective...),
		Default:     ws.ID == reg.DefaultWorkspaceID,
	}, nil
}

// InstanceRegisterInWorkspace implements the P1 host.instance.register with a
// workspaceId. The workspace must exist, be enabled, and be granted (effective
// scopes non-empty) to the registering plugin before the instance is routed.
func (s *Server) InstanceRegisterInWorkspace(pluginID, capability, instanceID, workspaceID string) error {
	if err := requirePluginIdentity(pluginID); err != nil {
		return err
	}
	if capability == "" || instanceID == "" || workspaceID == "" {
		return protocol.NewError("protocol.bad_frame", "hostapi: capability, instanceId and workspaceId are required", false)
	}
	if err := s.checkCapability(pluginID, capability); err != nil {
		return err
	}
	if s.instances == nil {
		return protocol.NewError("unavailable", "hostapi: instance registry is not configured", true)
	}
	if s.sessions == nil {
		return protocol.NewError("unavailable", "hostapi: session manager is not configured", true)
	}
	reg := s.workspaceRegistry()
	if reg == nil {
		return protocol.NewError("unavailable", "hostapi: workspace registry is not configured", true)
	}
	ws, ok := reg.WorkspaceByID(workspaceID)
	if !ok || !ws.Enabled || len(reg.EffectiveScopes(pluginID, workspaceID)) == 0 {
		return protocol.NewError("permission.denied", "hostapi: workspace is not available to this plugin", false)
	}
	sess, ok := s.sessions.Current()
	if !ok {
		return protocol.NewError("unavailable", "hostapi: no default session is loaded", true)
	}
	meta := instance.InstanceMeta{
		InstanceID:     instanceID,
		SessionID:      sess.ID,
		Capability:     capability,
		PluginID:       pluginID,
		WorkspaceID:    workspaceID,
		RegisteredAtMs: time.Now().UnixMilli(),
	}
	return s.instances.Register(pluginID, meta)
}

// SessionGet 返回当前默认 Session 的只读快照（host.session.get）。
//
// 正常调用链：校验插件身份 → sessions.Current() → 返回 Session。
// P0 只有一个默认 Session；未来多 Session 时需要明确作用域。
func (s *Server) SessionGet(pluginID string) (session.Session, error) {
	if err := requirePluginIdentity(pluginID); err != nil {
		return session.Session{}, err
	}
	if s.sessions == nil {
		return session.Session{}, protocol.NewError("unavailable", "hostapi: session manager is not configured", true)
	}
	sess, ok := s.sessions.Current()
	if !ok {
		return session.Session{}, protocol.NewError("unavailable", "hostapi: no default session is loaded", true)
	}
	return sess, nil
}

// InstanceRegister 把插件创建的能力实例登记到内核路由表（host.instance.register）。
//
// 正常调用链：校验参数 → 取当前 Session → 构造 InstanceMeta →
// instances.Register(pluginID, meta)。
//
// 校验插件身份、capability 归属（如已配置）、运行环境与重复注册；重复
// 注册返回 instance.exists。
func (s *Server) InstanceRegister(pluginID, capability, instanceID string) error {
	if err := requirePluginIdentity(pluginID); err != nil {
		return err
	}
	if capability == "" || instanceID == "" {
		return protocol.NewError("protocol.bad_frame", "hostapi: capability and instanceId are required", false)
	}
	if err := s.checkCapability(pluginID, capability); err != nil {
		return err
	}
	if s.instances == nil {
		return protocol.NewError("unavailable", "hostapi: instance registry is not configured", true)
	}
	if s.sessions == nil {
		return protocol.NewError("unavailable", "hostapi: session manager is not configured", true)
	}
	if s.workspaceRegistry() != nil && (capability == "fs.v1" || capability == "pty.v1") {
		return protocol.NewError("protocol.bad_frame", "hostapi: P1 fs.v1/pty.v1 instance registration requires workspaceId", false)
	}
	sess, ok := s.sessions.Current()
	if !ok {
		return protocol.NewError("unavailable", "hostapi: no default session is loaded", true)
	}
	meta := instance.InstanceMeta{
		InstanceID:     instanceID,
		SessionID:      sess.ID,
		Capability:     capability,
		PluginID:       pluginID,
		RegisteredAtMs: time.Now().UnixMilli(),
	}
	return s.instances.Register(pluginID, meta)
}

// InstanceUnregister 注销实例（host.instance.unregister）。
//
// 正常调用链：校验参数 → instances.Unregister → 成功后将实例的未结束流
// 交给 streams.CloseInstance 收尾（已正常 end 的流由流管理器按保留规则处理）。
func (s *Server) InstanceUnregister(pluginID, instanceID string) error {
	if err := requirePluginIdentity(pluginID); err != nil {
		return err
	}
	if instanceID == "" {
		return protocol.NewError("protocol.bad_frame", "hostapi: instanceId is required", false)
	}
	if s.instances == nil {
		return protocol.NewError("unavailable", "hostapi: instance registry is not configured", true)
	}
	if err := s.instances.Unregister(pluginID, instanceID); err != nil {
		return err
	}
	if s.streams != nil {
		// 实例已停止：让流管理器关闭/结束该实例尚未结束的流。
		s.streams.CloseInstance(pluginID, instanceID,
			protocol.NewError("instance.stopped", "instance was unregistered", false))
	}
	return nil
}

// StreamOpen 创建一条流并返回服务端分配的 streamId（host.stream.open）。
//
// 正常调用链：校验参数 → 取当前 Session → 若带 instanceId 则
// instances.Lookup 校验实例归属 → streams.Open(pluginID, spec)。
//
// 校验参数、capability 归属（如已配置）、Session 与实例归属；流配额与
// retention 策略由 stream.Manager 统一执行。
func (s *Server) StreamOpen(pluginID string, spec stream.OpenSpec) (string, error) {
	if err := requirePluginIdentity(pluginID); err != nil {
		return "", err
	}
	if spec.Capability == "" {
		return "", protocol.NewError("protocol.bad_frame", "hostapi: capability is required", false)
	}
	if err := s.checkCapability(pluginID, spec.Capability); err != nil {
		return "", err
	}
	if spec.Content == "" {
		return "", protocol.NewError("protocol.bad_frame", "hostapi: content is required", false)
	}
	switch spec.Direction {
	case protocol.DirectionServerToClient, protocol.DirectionClientToServer:
	case "":
		return "", protocol.NewError("protocol.bad_frame", "hostapi: direction is required", false)
	default:
		return "", protocol.NewError("protocol.bad_frame", "hostapi: invalid stream direction", false)
	}
	if spec.RetentionBytes < 0 {
		return "", protocol.NewError("protocol.bad_frame", "hostapi: retentionBytes must not be negative", false)
	}
	if s.sessions == nil {
		return "", protocol.NewError("unavailable", "hostapi: session manager is not configured", true)
	}
	sess, ok := s.sessions.Current()
	if !ok {
		return "", protocol.NewError("unavailable", "hostapi: no default session is loaded", true)
	}
	if spec.SessionID != "" && spec.SessionID != sess.ID {
		return "", protocol.NewError("permission.denied", "hostapi: stream session does not match the bound session", false)
	}
	// 插件不能通过 Host API 访问其他插件的实例。
	if spec.InstanceID != "" {
		if s.instances == nil {
			return "", protocol.NewError("unavailable", "hostapi: instance registry is not configured", true)
		}
		meta, err := s.instances.Lookup(sess.ID, spec.Capability, spec.InstanceID)
		if err != nil {
			return "", err
		}
		if meta.PluginID != pluginID {
			return "", protocol.NewError("permission.denied", "hostapi: instance is owned by another plugin", false)
		}
	}
	if s.streams == nil {
		return "", protocol.NewError("unavailable", "hostapi: stream manager is not configured", true)
	}
	// 以服务端绑定的 Session/插件身份为准，不信任插件在 spec 中自带的值。
	spec.SessionID = sess.ID
	spec.PluginID = pluginID
	// 冻结的 HostAPI 契约没有 ctx 参数；stream.Manager 的 Open 不依赖请求级
	// 取消（取消/崩溃由连接关闭与 stream.ClosePlugin 清理）。
	return s.streams.Open(context.Background(), pluginID, spec)
}

// StreamWrite 向 server→client 流提交一个客户端可见帧（host.stream.write）。
//
// 正常调用链：校验参数 → streams.Write(ctx, pluginID, streamID, frame)。
// 流的归属、方向（写 client→server 流返回 stream.wrong_direction）、是否
// 已结束/过期与背压由流管理器判定；这里只做信封级最小检查。
func (s *Server) StreamWrite(ctx context.Context, pluginID, streamID string, f stream.OutFrame) (uint64, error) {
	if err := requirePluginIdentity(pluginID); err != nil {
		return 0, err
	}
	if streamID == "" {
		return 0, protocol.NewError("protocol.bad_frame", "hostapi: streamId is required", false)
	}
	switch f.Mode {
	case protocol.ModeDelta, protocol.ModeSnapshot, protocol.ModeReset, protocol.ModeEnd:
	case "":
		return 0, protocol.NewError("protocol.bad_frame", "hostapi: mode is required", false)
	default:
		return 0, protocol.NewError("protocol.bad_frame", "hostapi: invalid stream mode", false)
	}
	if f.Error != nil && f.Mode != protocol.ModeEnd {
		return 0, protocol.NewError("protocol.bad_frame", "hostapi: error is only allowed on a mode=end frame", false)
	}
	if s.streams == nil {
		return 0, protocol.NewError("unavailable", "hostapi: stream manager is not configured", true)
	}
	return s.streams.Write(ctx, pluginID, streamID, f)
}

// requirePluginIdentity 做最小插件身份检查；空插件身份拒绝。插件身份由
// pluginhost 在握手后传入，能力归属由 checkCapability 在已配置时校验。
func requirePluginIdentity(pluginID string) error {
	if pluginID == "" {
		return protocol.NewError("permission.denied", "hostapi: plugin identity is missing", false)
	}
	return nil
}

// SetWebAppRegistrar installs the optional Web application registry adapter.
func (s *Server) SetWebAppRegistrar(r WebAppRegistrar) {
	if s == nil {
		return
	}
	s.workspaceMu.Lock()
	s.webApps = r
	s.workspaceMu.Unlock()
}

func (s *Server) webAppRegistrar() WebAppRegistrar {
	s.workspaceMu.RLock()
	defer s.workspaceMu.RUnlock()
	return s.webApps
}

// WebAppRegister implements host.webapp.register for a trusted plugin that
// owns the internal webapp.runtime.v1 capability.
func (s *Server) WebAppRegister(pluginID string, reg pluginhost.WebAppRegistration) error {
	if err := requirePluginIdentity(pluginID); err != nil {
		return err
	}
	if err := s.checkCapability(pluginID, "webapp.runtime.v1"); err != nil {
		return err
	}
	registrar := s.webAppRegistrar()
	if registrar == nil {
		return protocol.NewError("unavailable", "hostapi: webapp registry is not configured", true)
	}
	return registrar.RegisterApp(pluginID, reg)
}

// WebAppUnregister implements host.webapp.unregister.
func (s *Server) WebAppUnregister(pluginID, appID string) error {
	if err := requirePluginIdentity(pluginID); err != nil {
		return err
	}
	if err := s.checkCapability(pluginID, "webapp.runtime.v1"); err != nil {
		return err
	}
	registrar := s.webAppRegistrar()
	if registrar == nil {
		return protocol.NewError("unavailable", "hostapi: webapp registry is not configured", true)
	}
	return registrar.UnregisterApp(pluginID, appID)
}

// WebAppUnregisterPlugin is the cleanup hook invoked by pluginhost when a
// plugin is stopped, disabled, crashes or disconnects. It is idempotent and
// does not require the plugin capability: cleanup must work after a failure.
func (s *Server) WebAppUnregisterPlugin(pluginID string) error {
	if err := requirePluginIdentity(pluginID); err != nil {
		return err
	}
	registrar := s.webAppRegistrar()
	if registrar == nil {
		return nil
	}
	return registrar.UnregisterPlugin(pluginID)
}
