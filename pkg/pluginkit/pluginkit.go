// Package pluginkit 是服务端插件 SDK：插件进程通过它连接内核的本地 RPC socket，
// 处理内核转发的 plugin.* 请求，并通过 Host 接口调用内核的 host.* 方法。
//
// 依赖方向（docs/impl/README.md）：本包只依赖 pkg/rpc 与 pkg/protocol；
// 插件源码只 import 本包与标准库，不直接 import internal/*、pkg/protocol 或 pkg/rpc。
//
// Serve 的调用链：校验参数 → 连接 Unix socket → hello/welcome 握手 → 把同一连接
// 交给 rpc.Conn（先启动读循环）→ 调用 plugin.Init → 处理 plugin.* 请求直到连接
// 关闭或 ctx 取消。插件返回的错误对象经 dispatcher 转为本地 RPC 错误；Host API
// 远端错误在 hostClient 中还原为 *pluginkit.Error（保留 code/retryable/details）。
package pluginkit

import (
	"context"
	"errors"
	"os"
	"time"

	"platform/pkg/protocol"
)

// 以下别名让插件包通过 pluginkit 使用协议类型，而不必直接 import pkg/protocol。
type (
	// Mode 是流帧的语义模式。
	Mode = protocol.Mode
	// Direction 是流的传输方向。
	Direction = protocol.Direction
	// Error 是协议/本地 RPC 的结构化错误。插件实现应返回 *Error 来表达能力/
	// 平台错误；其他错误会被 SDK 归为 internal，不向内核泄露内部细节。
	Error = protocol.Error
)

// Request 是内核转发来的 plugin.request 内容。
type Request struct {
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

// WorkspaceInfo is the Host API view of one workspace granted to a plugin.
// Root is a host path for server plugins only and must never be sent to
// clients or written to logs.
type WorkspaceInfo struct {
	WorkspaceID string
	Label       string
	Root        string
	State       string
	Scopes      []string
	Default     bool
}

// WorkspaceHost is the optional P1 Host API extension implemented by the
// plugin SDK's hostClient. Plugins that need workspace discovery/grant
// enforcement type-assert Host to WorkspaceHost; older test hosts that only
// implement Host remain source-compatible for legacy plugins.
type WorkspaceHost interface {
	// Workspaces returns enabled workspaces where the calling plugin has a
	// non-empty effective scope set (workspace.scopes ∩ pluginGrants).
	Workspaces(ctx context.Context) ([]WorkspaceInfo, error)
	// Workspace returns one granted enabled workspace or permission.denied.
	Workspace(ctx context.Context, workspaceID string) (WorkspaceInfo, error)
	// InstanceRegisterInWorkspace registers an instance with its workspaceId.
	InstanceRegisterInWorkspace(ctx context.Context, capability, instanceID, workspaceID string) error
}

// Result 是插件对 plugin.request 的返回结果。
type Result struct {
	Result  map[string]any
	Payload []byte
}

// ApplyFrame 是内核转发来的一条待应用 client->server 流帧。
type ApplyFrame struct {
	StreamID string
	Seq      uint64
	Mode     Mode
	Content  string
	Digest   string
	Payload  []byte
}

// StreamSpec 是插件调用 host.stream.open 时提供的流描述。
type StreamSpec struct {
	Capability     string
	InstanceID     string
	Direction      Direction
	Content        string
	RetentionBytes int
}

// WriteRequest 是插件调用 host.stream.write 时提交的一帧。
type WriteRequest struct {
	StreamID string
	Mode     Mode
	Content  string
	Digest   string
	Error    *Error
	Payload  []byte
}

// WebAppInfo is the minimal metadata a trusted plugin registers for an app.
// UpstreamURL must be a loopback HTTP origin; credentials never travel through
// this Host API.
type WebAppInfo struct {
	AppID       string
	Name        string
	UpstreamURL string
}

// WebAppHost is the optional Host API extension for plugins that register a
// platform Web application (for example the built-in DSH wrapper). Older Host
// implementations remain source-compatible because Host does not embed it.
type WebAppHost interface {
	WebAppRegister(ctx context.Context, app WebAppInfo) error
	WebAppUnregister(ctx context.Context, appID string) error
}

// Host 是内核暴露给插件的 Host API 客户端接口，对应 host.* 方法。
//
// 所有方法都通过本地 RPC 的 request/result 与内核交互；内核返回的错误以
// *Error 形式返回（保留 code/retryable/details），本地连接/取消等故障返回
// 其他明确错误（context 取消可用 errors.Is 判断）。
type Host interface {
	SessionGet(ctx context.Context) (sessionID, workspaceRoot string, err error)
	InstanceRegister(ctx context.Context, capability, instanceID string) error
	InstanceUnregister(ctx context.Context, instanceID string) error
	StreamOpen(ctx context.Context, spec StreamSpec) (streamID string, err error)
	StreamWrite(ctx context.Context, req WriteRequest) (seq uint64, err error)
}

// Plugin 是服务端插件需要实现的接口。
type Plugin interface {
	PluginID() string
	Version() string
	Capabilities() []string
	Init(ctx context.Context, host Host) error
	HandleRequest(ctx context.Context, req Request) (Result, error)
	Apply(ctx context.Context, frame ApplyFrame) error
	Shutdown(ctx context.Context) error
}

// NoticeHandler is an OPTIONAL extension implemented by plugins that need
// one-way notices from the kernel. Currently the kernel sends
// "plugin.stream.closed" with JSON params {"streamId":"..."} when a stream
// expires or is force-closed; plugins must handle notices defensively and
// idempotently. Existing plugins that do not implement this interface keep
// the previous unsupported-notice behavior.
type NoticeHandler interface {
	HandleNotice(ctx context.Context, method string, params []byte) error
}

// Serve 连接内核为插件准备的 Unix socket，完成 hello/welcome 握手，构造 Host 客户端，
// 调用 plugin.Init，并处理内核发来的 plugin.* 请求，直到连接关闭或 ctx 取消。
//
// 生命周期约定：
//   - rpc.Conn 的读循环在 plugin.Init 之前启动，因此 Init/请求处理期间可以安全
//     调用 host.*（不会与读循环互锁）。
//   - plugin.Shutdown 由 dispatcher 在收到 plugin.shutdown 时调用（幂等，只调用一次）。
//   - 收到 plugin.shutdown 并由内核关闭连接后，Serve 返回 nil。
//   - ctx 取消（例如进程收到 SIGTERM）时关闭连接并返回包装了 ctx.Err() 的错误。
//   - 未收到 plugin.shutdown 连接即断开时返回明确错误。
//   - Init 失败时关闭连接并返回包装后的错误。
func Serve(ctx context.Context, socketPath, dataDir string, plugin Plugin) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if plugin == nil {
		return errors.New("pluginkit.Serve: plugin is nil")
	}
	if plugin.PluginID() == "" {
		return errors.New("pluginkit.Serve: plugin id is required")
	}
	if plugin.Version() == "" {
		return errors.New("pluginkit.Serve: plugin version is required")
	}
	if len(plugin.Capabilities()) == 0 {
		return errors.New("pluginkit.Serve: plugin must declare at least one capability")
	}
	if socketPath == "" {
		return errors.New("pluginkit.Serve: socket path is required")
	}
	if dataDir == "" {
		return errors.New("pluginkit.Serve: data dir is required")
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return errors.New("pluginkit.Serve: data dir is not accessible: " + err.Error())
	}
	if !info.IsDir() {
		return errors.New("pluginkit.Serve: data dir is not a directory: " + dataDir)
	}
	return newDispatcher(plugin).serve(ctx, socketPath, dataDir)
}

// defaultHandshakeTimeout 是插件侧等待内核 welcome 的安全上限；内核侧另有
// cfg.Timeouts.PluginHandshake 约束。两者独立，避免任一侧无界等待。
const defaultHandshakeTimeout = 10 * time.Second
