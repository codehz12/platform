// Package adminrpc 实现本地管理通道：CLI 经 <runtimeDir>/admin.sock 调用
// 运行中的内核（design/security/pairing.md、design/plan/server-implementation.md §4.8）。
//
// 管理 socket 只允许同 UID 的本机客户端访问（0600），帧格式复用 pkg/rpc；
// 不提供远程管理 API。listen/dial、陈旧 socket 清理与连接读循环均已实现。
package adminrpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

// 管理方法名（本地 RPC method 字段）。
const (
	methodPair          = "pair"
	methodDevicesList   = "devices.list"
	methodDevicesRevoke = "devices.revoke"
	methodStatus        = "status"
	methodAdminCall     = "admin.call"
)

// PairResult 是生成配对码的结果。
//
// URL 形如 https://<origin>/#pair=<code>；code 只通过管理通道返回给本地管理员，
// 不得写日志。
type PairResult struct {
	Code        string `json:"code"`
	URL         string `json:"url"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
	Role        string `json:"role,omitempty"`
}

// DeviceInfo 是对外展示的设备记录（不包含公钥、token 等凭据）。
type DeviceInfo struct {
	DeviceID      string `json:"deviceId"`
	Name          string `json:"name,omitempty"`
	Role          string `json:"role,omitempty"`
	EffectiveRole string `json:"effectiveRole,omitempty"`
	AccessMode    string `json:"accessMode,omitempty"`
	Online        bool   `json:"online"`
	CreatedAtMs   int64  `json:"createdAtMs"`
	LastSeenMs    int64  `json:"lastSeenMs,omitempty"`
	RevokedAtMs   int64  `json:"revokedAtMs,omitempty"`
}

// PluginStatus 是单个插件的健康/能力状态。
type PluginStatus struct {
	PluginID     string   `json:"pluginId"`
	Version      string   `json:"version,omitempty"`
	Healthy      bool     `json:"healthy"`
	Failed       bool     `json:"failed"`
	Disabled     bool     `json:"disabled,omitempty"`
	Restarting   bool     `json:"restarting,omitempty"`
	State        string   `json:"state,omitempty"`
	Source       string   `json:"source,omitempty"`
	Code         string   `json:"code,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// Status 是运行中内核的状态快照。
type Status struct {
	Ready        bool           `json:"ready"`
	SessionID    string         `json:"sessionId,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
	Plugins      []PluginStatus `json:"plugins,omitempty"`
}

// Backend 是内核实现的管理操作。管理服务只做方法路由与 JSON 编解码，
// 不直接接触 auth/store。
type Backend interface {
	Pair(ctx context.Context) (PairResult, error)
	ListDevices(ctx context.Context, includeRevoked bool) ([]DeviceInfo, error)
	RevokeDevice(ctx context.Context, deviceID string) error
	Status(ctx context.Context) (Status, error)
}

// Actor identifies the management transport/source for audit and policy.
// Remote actors are platform.admin.v1 calls authenticated as a device; local
// actors are the same-UID admin.sock/CLI/console.
type Actor struct {
	Remote        bool
	Role          string
	AccessMode    string
	EffectiveRole string
	DeviceID      string
	Source        string
}

// AdminCaller is the optional transport-neutral AdminService exposed by the
// kernel. Local adminrpc and remote platform.admin.v1 both use this same
// entry point so role/remote/local-only policy and results stay identical.
type AdminCaller interface {
	AdminCall(ctx context.Context, actor Actor, op string, params json.RawMessage) (map[string]any, error)
}

// methodHandler 是一个管理方法的处理函数；返回值会被编码为结果 JSON。
type methodHandler func(ctx context.Context, params json.RawMessage) (result any, err error)

// Server 是管理 socket 服务端。它本身实现 rpc.Handler，方法表在 NewServer 中
// 注册，收到本地 RPC 请求后转给 Backend。
type Server struct {
	socketPath string
	backend    Backend
	methods    map[string]methodHandler

	mu       sync.Mutex
	listener net.Listener
	conns    map[*rpc.Conn]struct{}
	closed   bool
}

var _ rpc.Handler = (*Server)(nil)

// NewServer 构造管理服务端并注册全部管理方法。
//
// socketPath 为 <runtimeDir>/admin.sock；真正的监听在 Run 中完成。
func NewServer(socketPath string, backend Backend) *Server {
	s := &Server{
		socketPath: socketPath,
		backend:    backend,
		conns:      make(map[*rpc.Conn]struct{}),
	}
	// 方法注册：每个方法只做参数解码 → Backend 调用 → 结果对象。
	s.methods = map[string]methodHandler{
		methodPair:          s.handlePair,
		methodDevicesList:   s.handleDevicesList,
		methodDevicesRevoke: s.handleDevicesRevoke,
		methodStatus:        s.handleStatus,
		methodAdminCall:     s.handleAdminCall,
	}
	return s
}

// HandleRequest 实现 rpc.Handler：按方法名分派到注册的 handler，再转给 Backend。
func (s *Server) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	if len(payload) != 0 {
		return nil, nil, &rpc.Error{
			Code:    "protocol.bad_frame",
			Message: "adminrpc: admin methods do not accept a payload",
			Details: map[string]any{"method": method},
		}
	}
	handler, ok := s.methods[method]
	if !ok {
		return nil, nil, &rpc.Error{
			Code:    "protocol.unsupported",
			Message: "adminrpc: unknown admin method",
			Details: map[string]any{"method": method},
		}
	}
	result, err := handler(ctx, params)
	if err != nil {
		return nil, nil, toRPCError(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, nil, &rpc.Error{
			Code:    "internal",
			Message: "adminrpc: encode result: " + err.Error(),
		}
	}
	return raw, nil, nil
}

// HandleNotice 实现 rpc.Handler。管理通道当前没有通知方法。
func (s *Server) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	return &rpc.Error{
		Code:    "protocol.unsupported",
		Message: "adminrpc: admin client does not send notices",
		Details: map[string]any{"method": method},
	}
}

func (s *Server) handlePair(ctx context.Context, _ json.RawMessage) (any, error) {
	if s.backend == nil {
		return nil, errNoBackend
	}
	return s.backend.Pair(ctx)
}

func (s *Server) handleDevicesList(ctx context.Context, params json.RawMessage) (any, error) {
	var p struct {
		IncludeRevoked bool `json:"includeRevoked"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if s.backend == nil {
		return nil, errNoBackend
	}
	devices, err := s.backend.ListDevices(ctx, p.IncludeRevoked)
	if err != nil {
		return nil, err
	}
	if devices == nil {
		// 线上结果保持数组形态 [] 而不是 null。
		devices = []DeviceInfo{}
	}
	return devices, nil
}

func (s *Server) handleDevicesRevoke(ctx context.Context, params json.RawMessage) (any, error) {
	var p struct {
		DeviceID string `json:"deviceId"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.DeviceID == "" {
		return nil, &rpc.Error{
			Code:    "auth.invalid_request",
			Message: "adminrpc: deviceId is required",
		}
	}
	if s.backend == nil {
		return nil, errNoBackend
	}
	if err := s.backend.RevokeDevice(ctx, p.DeviceID); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (s *Server) handleStatus(ctx context.Context, _ json.RawMessage) (any, error) {
	if s.backend == nil {
		return nil, errNoBackend
	}
	return s.backend.Status(ctx)
}

// handleAdminCall routes the local admin.sock to the same AdminService used by
// the remote platform.admin.v1 capability. It is always a local root actor.
func (s *Server) handleAdminCall(ctx context.Context, params json.RawMessage) (any, error) {
	var p struct {
		Op     string          `json:"op"`
		Params json.RawMessage `json:"params"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.Op == "" {
		return nil, &rpc.Error{Code: "admin.invalid_request", Message: "adminrpc: op is required"}
	}
	caller, ok := s.backend.(AdminCaller)
	if !ok {
		return nil, &rpc.Error{Code: "unavailable", Message: "adminrpc: admin service is not available"}
	}
	return caller.AdminCall(ctx, Actor{Remote: false, Source: "local"}, p.Op, p.Params)
}

var errNoBackend = &rpc.Error{Code: "internal", Message: "adminrpc: backend is not configured"}

// decodeAdminParams 解码管理方法参数；空参数按零值处理。
func decodeAdminParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &rpc.Error{
			Code:    "protocol.bad_frame",
			Message: "adminrpc: decode params: " + err.Error(),
		}
	}
	return nil
}

// Run 开始接受本地管理连接，并把每个连接交给 pkg/rpc 处理双向请求
// （accept → rpc.NewConn → Start）。
func (s *Server) Run(ctx context.Context) error {
	if s.socketPath == "" {
		return &rpc.Error{Code: "internal", Message: "adminrpc: admin socket path is empty"}
	}
	if s.backend == nil {
		return errNoBackend
	}
	ln, err := s.listen(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return &rpc.Error{Code: "internal", Message: "adminrpc: server is closed"}
	}
	s.listener = ln
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.listener = nil
		s.mu.Unlock()
		_ = ln.Close()
	}()

	// ctx 取消时关闭监听，让 Accept 返回。
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	defer func() {
		// Unix socket 是本次监听的运行时文件；退出时清理，避免留下可误连的陈旧路径。
		_ = removeSocketIfExists(s.socketPath)
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return &rpc.Error{Code: "internal", Message: "adminrpc: accept: " + err.Error()}
		}
		rpcConn := rpc.NewConn(conn, s, rpc.DefaultLimits())
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = rpcConn.Close()
			_ = conn.Close()
			return nil
		}
		s.conns[rpcConn] = struct{}{}
		s.mu.Unlock()

		go func() {
			defer func() {
				// Start 返回表示这条本地 RPC 连接结束：移除登记并关闭底层
				// 连接，避免留下悬挂 socket。
				_ = conn.Close()
				s.mu.Lock()
				delete(s.conns, rpcConn)
				s.mu.Unlock()
			}()
			// Start 是 rpc.Conn 的读循环入口；连接结束/出错时退出。
			_ = rpcConn.Start(ctx)
		}()
	}
}

// Close 关闭管理监听与全部管理连接。未启动或已经关闭时是幂等的。
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.listener
	conns := make([]*rpc.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.conns = make(map[*rpc.Conn]struct{})
	s.mu.Unlock()

	var errs []error
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
		if err := removeSocketIfExists(s.socketPath); err != nil {
			errs = append(errs, err)
		}
	}
	for _, c := range conns {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeSocketIfExists 只清理真实存在的 Unix socket；非 socket（目录/普通文件/
// 符号链接）一律拒绝，避免误删运行时目录中的其他对象。
func removeSocketIfExists(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &rpc.Error{Code: "internal", Message: "adminrpc: inspect admin socket failed"}
	}
	if info.Mode()&os.ModeSocket == 0 {
		return &rpc.Error{Code: "internal", Message: "adminrpc: admin socket path exists and is not a socket"}
	}
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &rpc.Error{Code: "internal", Message: "adminrpc: remove stale admin socket failed"}
	}
	return nil
}

// listen 在 socketPath 上创建 0600 权限的 Unix domain socket。
// 运行目录必须已存在且仅服务端用户可访问（0700）；陈旧 socket 会被清理。
func (s *Server) listen(ctx context.Context) (net.Listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.socketPath == "" || !filepath.IsAbs(s.socketPath) {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: admin socket path must be absolute"}
	}
	dir := filepath.Dir(s.socketPath)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: runtime directory is unavailable"}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: runtime directory must not be accessible by other users (0700)"}
	}
	if err := removeSocketIfExists(s.socketPath); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: cannot listen on admin socket"}
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.socketPath)
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: cannot secure admin socket permissions"}
	}
	return ln, nil
}

// Client 是管理 socket 客户端，每条命令建立（或复用）一条本地 RPC 连接。
type Client struct {
	socketPath string

	mu     sync.Mutex
	conn   *rpc.Conn
	cancel context.CancelFunc
	closed bool
}

// NewClient 构造管理客户端；真正连接在第一次调用时建立。
func NewClient(socketPath string) *Client {
	return &Client{socketPath: socketPath}
}

// clientHandler 处理服务端反向发来的请求/通知。管理客户端不提供服务方法。
type clientHandler struct{}

var _ rpc.Handler = clientHandler{}

func (clientHandler) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	return nil, nil, &rpc.Error{
		Code:    "protocol.unsupported",
		Message: "adminrpc: admin client does not serve requests",
		Details: map[string]any{"method": method},
	}
}

func (clientHandler) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	return &rpc.Error{
		Code:    "protocol.unsupported",
		Message: "adminrpc: admin client does not accept notices",
		Details: map[string]any{"method": method},
	}
}

// call 是所有管理客户端方法的唯一出口：确保连接可用后调用 rpc.Conn.Call。
func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, []byte, error) {
	conn, err := c.connection(ctx)
	if err != nil {
		return nil, nil, err
	}
	res, err := conn.Call(ctx, method, params, nil)
	if err != nil {
		return nil, nil, toRPCError(err)
	}
	return res.Result, res.Payload, nil
}

// connection 返回已建立的 rpc.Conn；尚未连接时先 dial 建立。
func (c *Client) connection(ctx context.Context) (*rpc.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: client is closed"}
	}
	if c.conn != nil {
		return c.conn, nil
	}
	rw, err := c.dial(ctx)
	if err != nil {
		return nil, toRPCError(err)
	}
	conn := rpc.NewConn(rw, clientHandler{}, rpc.DefaultLimits())
	connCtx, cancel := context.WithCancel(context.Background())
	c.conn = conn
	c.cancel = cancel
	go func() {
		// Start 维护这条管理本地连接的读循环；使用连接级上下文（不能用单次
		// 命令的 ctx，否则命令结束后读循环会被取消）。
		_ = conn.Start(connCtx)
		cancel()
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
			c.cancel = nil
		}
		c.mu.Unlock()
	}()
	return conn, nil
}

// dial 连接 <runtimeDir>/admin.sock，并校验本地 socket 文件权限与属主。
func (c *Client) dial(ctx context.Context) (io.ReadWriteCloser, error) {
	if c.socketPath == "" || !filepath.IsAbs(c.socketPath) {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: admin socket path must be absolute"}
	}
	info, err := os.Lstat(c.socketPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &rpc.Error{Code: "unavailable", Message: "adminrpc: admin service is not running", Retryable: true}
		}
		return nil, &rpc.Error{Code: "unavailable", Message: "adminrpc: cannot inspect admin socket", Retryable: true}
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, &rpc.Error{Code: "unavailable", Message: "adminrpc: admin socket path is not a socket", Retryable: false}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, &rpc.Error{Code: "permission.denied", Message: "adminrpc: admin socket permissions are too open", Retryable: false}
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return nil, &rpc.Error{Code: "permission.denied", Message: "adminrpc: admin socket owner mismatch", Retryable: false}
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return nil, &rpc.Error{Code: "unavailable", Message: "adminrpc: cannot connect to admin service", Retryable: true}
	}
	return conn, nil
}

// Pair 请求生成一次性配对码。
func (c *Client) Pair(ctx context.Context) (PairResult, error) {
	raw, _, err := c.call(ctx, methodPair, struct{}{})
	if err != nil {
		return PairResult{}, err
	}
	var out PairResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return PairResult{}, &rpc.Error{Code: "internal", Message: "adminrpc: decode pair result: " + err.Error()}
	}
	return out, nil
}

// ListDevices 列出设备；includeRevoked 为 true 时包含已撤销记录。
func (c *Client) ListDevices(ctx context.Context, includeRevoked bool) ([]DeviceInfo, error) {
	raw, _, err := c.call(ctx, methodDevicesList, struct {
		IncludeRevoked bool `json:"includeRevoked"`
	}{IncludeRevoked: includeRevoked})
	if err != nil {
		return nil, err
	}
	var out []DeviceInfo
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &rpc.Error{Code: "internal", Message: "adminrpc: decode devices.list result: " + err.Error()}
	}
	return out, nil
}

// RevokeDevice 撤销设备；服务端会保留记录并写 revokedAtMs。
func (c *Client) RevokeDevice(ctx context.Context, deviceID string) error {
	if deviceID == "" {
		return &rpc.Error{Code: "auth.invalid_request", Message: "adminrpc: deviceId is required"}
	}
	_, _, err := c.call(ctx, methodDevicesRevoke, struct {
		DeviceID string `json:"deviceId"`
	}{DeviceID: deviceID})
	return err
}

// AdminCall invokes a transport-neutral AdminService operation through the
// local admin socket (the local root actor). params may be nil, any JSON
// marshalable value, or json.RawMessage.
func (c *Client) AdminCall(ctx context.Context, op string, params any) (json.RawMessage, error) {
	if op == "" {
		return nil, &rpc.Error{Code: "admin.invalid_request", Message: "adminrpc: op is required"}
	}
	body := struct {
		Op     string `json:"op"`
		Params any    `json:"params,omitempty"`
	}{Op: op, Params: params}
	raw, _, err := c.call(ctx, methodAdminCall, body)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// Status 查询运行中内核的状态。
func (c *Client) Status(ctx context.Context) (Status, error) {
	raw, _, err := c.call(ctx, methodStatus, struct{}{})
	if err != nil {
		return Status{}, err
	}
	var out Status
	if err := json.Unmarshal(raw, &out); err != nil {
		return Status{}, &rpc.Error{Code: "internal", Message: "adminrpc: decode status result: " + err.Error()}
	}
	return out, nil
}

// Close 关闭客户端连接；未连接或已经关闭时是幂等的。
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	conn := c.conn
	cancel := c.cancel
	c.conn = nil
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// toRPCError 把任意下层错误归一化为 *rpc.Error。
//
// 协议错误（*protocol.Error）与 rpc 错误保留 code/message/retryable/details；
// 其它错误统一为 internal，避免把未分类错误伪装成成功或网络抖动。
func toRPCError(err error) *rpc.Error {
	if err == nil {
		return nil
	}
	var re *rpc.Error
	if errors.As(err, &re) {
		return re
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return &rpc.Error{
			Code:      pe.Code,
			Message:   pe.Message,
			Retryable: pe.Retryable,
			Details:   pe.Details,
		}
	}
	return &rpc.Error{Code: "internal", Message: err.Error()}
}

// socketPath 辅助函数保留路径拼接约定，供第 2 轮实现使用。
func adminSocketPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, "admin.sock")
}
