package kernel

// 本文件是内核的端到端测试：父测试进程把“当前测试二进制”当作真实插件子进程，
// 通过 pluginhost 启动 plugins/pty 与 plugins/fs，再经真实 HTTP 认证端点拿到
// 设备 token，用真实 WSS + 真实内核/流管理器完成终端与文件链路。
//
// 子进程入口是 TestHelperPluginPTY / TestHelperPluginFS：只有由 pluginhost 以
// `-test.run=^TestHelperPluginPTY$ -- --socket <path> --data-dir <dir>` 启动时
// 才真正执行 pluginkit.Serve；正常 `go test ./internal/kernel` 运行中直接跳过。

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"platform/internal/adminrpc"
	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/hostapi"
	"platform/internal/httpapi"
	"platform/internal/instance"
	"platform/internal/pluginhost"
	"platform/internal/session"
	"platform/internal/store"
	"platform/internal/stream"
	workspacepkg "platform/internal/workspace"
	"platform/pkg/pluginkit"
	"platform/pkg/protocol"
	fsplugin "platform/plugins/fs"
	ptyplugin "platform/plugins/pty"
)

const (
	e2eOrigin        = "https://kernel-e2e.test"
	e2ePluginVersion = "1.1.0"
)

// e2ePluginSpec 生成指向“当前测试二进制”的插件声明。pluginhost 会在 Args 后
// 追加 --socket 与 --data-dir；`--` 让 Go testing 忽略这些附加参数。
func e2ePluginSpec(id, capability, helperTest string) config.PluginSpec {
	return config.PluginSpec{
		ID:         id,
		Command:    os.Args[0],
		Args:       []string{"-test.run=^" + helperTest + "$", "--"},
		Capability: capability,
		Version:    e2ePluginVersion,
	}
}

// e2eHelperArgs 从测试二进制的 -- 之后提取插件宿主追加的 --socket/--data-dir。
// 找不到完整参数时返回 ok=false，helper 测试据此跳过。
func e2eHelperArgs() (socket, dataDir string, ok bool) {
	var rest []string
	for i, a := range os.Args {
		if a == "--" {
			rest = os.Args[i+1:]
			break
		}
	}
	if len(rest) == 0 {
		return "", "", false
	}
	fs := flag.NewFlagSet("kernel-e2e-helper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&socket, "socket", "", "")
	fs.StringVar(&dataDir, "data-dir", "", "")
	if err := fs.Parse(rest); err != nil || fs.NArg() != 0 {
		return "", "", false
	}
	if socket == "" || dataDir == "" {
		return "", "", false
	}
	return socket, dataDir, true
}

func runE2EPluginHelper(t *testing.T, newPlugin func() pluginkit.Plugin) {
	socket, dataDir, ok := e2eHelperArgs()
	if !ok {
		t.Skip("kernel e2e plugin helper process only (started by pluginhost with --socket/--data-dir)")
	}
	if err := pluginkit.Serve(context.Background(), socket, dataDir, newPlugin()); err != nil {
		t.Fatalf("pluginkit.Serve: %v", err)
	}
}

func TestHelperPluginPTY(t *testing.T) {
	runE2EPluginHelper(t, ptyplugin.New)
}

func TestHelperPluginFS(t *testing.T) {
	runE2EPluginHelper(t, fsplugin.New)
}

// e2eStack 是父测试的完整服务端装配：真实 store/session/auth/pluginhost/
// hostapi/stream/instance/kernel/httpapi，以及指向测试二进制的两个插件。
type e2eStack struct {
	t         *testing.T
	st        *store.Store
	session   session.Session
	auth      *auth.Manager
	streams   *stream.Manager
	instances *instance.Manager
	plugins   *pluginhost.Manager
	kernel    *Kernel
	httpSrv   *httptest.Server
	workspace string
	limits    protocol.Limits
}

// e2eStackOptions 允许单个用例在默认真实装配上调整配置（例如低心跳参数）。
type e2eStackOptions struct {
	configureConfig  func(cfg *config.Config)
	configurePlugins func(m *pluginhost.Manager)
	webApps          WebApps
	dshRemote        DSHRemote
	webTask          WebTask
}

func newE2EStack(t *testing.T) *e2eStack {
	t.Helper()
	return newE2EStackWithOptions(t, e2eStackOptions{})
}

func newE2EStackWithOptions(t *testing.T, opts e2eStackOptions) *e2eStack {
	t.Helper()
	// 终端能力按 $SHELL 选择 shell；固定为 /bin/sh，避免依赖测试机用户环境。
	t.Setenv("SHELL", "/bin/sh")

	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	workspace := filepath.Join(base, "workspace")
	if err := os.MkdirAll(filepath.Join(workspace, "work"), 0o700); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	st := store.New(stateDir, runtimeDir)
	if err := st.Lock(); err != nil {
		t.Fatalf("lock store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Unlock(); err != nil {
			t.Errorf("unlock store: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	sessions := session.NewManager(st)
	sess, err := sessions.LoadOrCreate(context.Background())
	if err != nil {
		t.Fatalf("load or create session: %v", err)
	}
	if err := st.SaveDevices([]auth.Device{}); err != nil {
		t.Fatalf("initialize devices: %v", err)
	}
	authMgr := auth.NewManager(st, nil)
	if err := authMgr.Init(context.Background()); err != nil {
		t.Fatalf("init auth: %v", err)
	}

	cfg := config.Default()
	cfg.PWAOrigin = e2eOrigin
	cfg.StateDir = stateDir
	cfg.RuntimeDir = runtimeDir
	cfg.WorkspaceRoot = workspace
	cfg.Plugins = map[string]config.PluginSpec{
		"pty": e2ePluginSpec("pty", "pty.v1", "TestHelperPluginPTY"),
		"fs":  e2ePluginSpec("fs", "fs.v1", "TestHelperPluginFS"),
	}
	// 只放宽测试机（尤其 -race）上的启动握手/控制请求窗口；默认栈的
	// welcome.limits 五项协议限制仍保持生产默认值。
	cfg.Timeouts.PluginHandshake = 15 * time.Second
	cfg.Limits.ControlRequestTimeout = 15 * time.Second
	cfg.Timeouts.ControlRequest = 15 * time.Second
	if opts.configureConfig != nil {
		opts.configureConfig(cfg)
	}

	limits := cfg.ProtocolLimits()
	instances := instance.NewManager()
	streams := stream.NewManager(stream.Options{
		WindowBytes:       cfg.Limits.StreamWindow,
		RetentionBytes:    cfg.Limits.RetainBytes,
		NoAttachRetention: cfg.Limits.NoAttachRetention,
		MaxStreams:        cfg.Limits.MaxStreams,
		MaxTotalBytes:     int64(cfg.Limits.MaxStreamBytes),
		ProtocolLimits:    limits,
	})
	workspaceReg, err := workspacepkg.NewLegacyRegistry(workspace, "Workspace", nil, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("seed workspace registry: %v", err)
	}
	hostAPI := hostapi.NewServer(sessions, streams, instances)
	hostAPI.SetWorkspaces(workspaceReg)
	hostAPI.SetCapabilities(map[string]string{"pty": "pty.v1", "fs": "fs.v1"})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	plugins := pluginhost.NewManager(cfg, hostAPI, logger)
	plugins.SetDataDirPreparer(st.PreparePluginDir)
	streams.SetApplier(plugins)
	streams.SetNotifier(plugins)

	k := New(Deps{
		Cfg:        cfg,
		Session:    sessions,
		Auth:       authMgr,
		Instances:  instances,
		Streams:    streams,
		Plugins:    plugins,
		Workspaces: workspaceReg,
		WebApps:    opts.webApps,
		DSHRemote:  opts.dshRemote,
		WebTask:    opts.webTask,
	})
	plugins.SetHooks(pluginhost.Hooks{OnPluginDown: k.HandlePluginDown})
	if opts.configurePlugins != nil {
		opts.configurePlugins(plugins)
	}

	api := httpapi.New(httpapi.Options{PWAOrigin: e2eOrigin, Auth: authMgr, Core: k})
	httpSrv := httptest.NewServer(api.Handler())

	// 关闭顺序：内核（停插件/关连接/清流）→ HTTP 入口 → 释放 store 锁。
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := k.Shutdown(ctx); err != nil {
			t.Errorf("kernel shutdown: %v", err)
		}
		httpSrv.Close()
		if pids := e2eChildPIDs(); len(pids) != 0 {
			t.Errorf("plugin child processes still alive after kernel shutdown: %v", pids)
		}
	})

	startCtx, cancelStart := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStart()
	// Mirror platformd's AdminService hook: publish the registry snapshot and
	// reload fs/pty on permission/root changes so plugins rebuild instances.
	k.SetWorkspaceChangeHook(func(reg *workspacepkg.Registry, reload bool) WorkspaceChangeResult {
		hostAPI.SetWorkspaces(reg)
		result := WorkspaceChangeResult{}
		if !reload {
			return result
		}
		for _, pluginID := range []string{"fs", "pty"} {
			rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := plugins.RestartPlugin(rctx, pluginID)
			cancel()
			if err != nil {
				result.Warnings = append(result.Warnings, "plugin "+pluginID+" reload failed")
				continue
			}
			result.Reloaded = append(result.Reloaded, pluginID)
		}
		return result
	})
	if err := plugins.Start(startCtx); err != nil {
		t.Fatalf("start plugin host: %v", err)
	}
	for _, id := range []string{"pty", "fs"} {
		if !plugins.Healthy(id) {
			t.Fatalf("plugin %s is not healthy after Start: status=%+v", id, plugins.Status())
		}
	}
	for _, want := range []string{"pty.v1", "fs.v1"} {
		if !e2eContains(plugins.Capabilities(), want) {
			t.Fatalf("plugin capabilities = %v, missing %s", plugins.Capabilities(), want)
		}
	}

	return &e2eStack{
		t:         t,
		st:        st,
		session:   sess,
		auth:      authMgr,
		streams:   streams,
		instances: instances,
		plugins:   plugins,
		kernel:    k,
		httpSrv:   httpSrv,
		workspace: workspace,
		limits:    limits,
	}
}

func (s *e2eStack) wsURL() string {
	return "ws" + strings.TrimPrefix(s.httpSrv.URL, "http") + "/ws"
}

// e2eChildPIDs 返回当前测试进程的直接子进程 PID（通过 Linux /proc）。
// 读不到 /proc 时返回 nil，由调用方跳过断言。清理后用于确认 pluginhost
// 启动的插件子进程都已被 Wait 回收。
func e2eChildPIDs() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// /proc/<pid>/stat: "pid (comm) state ppid ..."；comm 可含空格/括号，
		// 因此从最后一个 ')' 之后切分。
		idx := bytes.LastIndexByte(data, ')')
		if idx < 0 || idx+1 >= len(data) {
			continue
		}
		fields := strings.Fields(string(data[idx+1:]))
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		if ppid == self {
			pids = append(pids, pid)
		}
	}
	return pids
}

type e2eDevice struct {
	id    string
	token string
}

// postAPI 经真实 HTTP 认证端点发 JSON；Origin/Content-Type 必须符合 httpapi 规则。
func (s *e2eStack) postAPI(ctx context.Context, path string, body any) (int, []byte) {
	s.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		s.t.Fatalf("marshal request for %s: %v", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.httpSrv.URL+path, bytes.NewReader(raw))
	if err != nil {
		s.t.Fatalf("build request for %s: %v", path, err)
	}
	req.Header.Set("Origin", e2eOrigin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatalf("read response for %s: %v", path, err)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		s.t.Fatalf("POST %s Cache-Control = %q, want no-store", path, got)
	}
	return resp.StatusCode, respBody
}

// pairDevice 生成配对码并走完整真实认证流程：POST /api/pair →
// POST /api/auth/challenge → P-256/P1363 签名 → POST /api/auth/token。
func (s *e2eStack) pairDevice(name string) e2eDevice {
	s.t.Helper()
	code, _, err := s.auth.NewPairingCode(5 * time.Minute)
	if err != nil {
		s.t.Fatalf("NewPairingCode: %v", err)
	}
	return s.pairDeviceWithCode(name, code)
}

// pairDeviceWithCode 用调用方给出的配对码（例如管理通道 Pair 返回的码）完成
// 真实 HTTP 配对/挑战/签名/token 流程。
func (s *e2eStack) pairDeviceWithCode(name, code string) e2eDevice {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		s.t.Fatalf("generate device key: %v", err)
	}
	jwk := map[string]string{
		"kty": "EC",
		"crv": "P-256",
		"x":   base64.RawURLEncoding.EncodeToString(priv.PublicKey.X.FillBytes(make([]byte, 32))),
		"y":   base64.RawURLEncoding.EncodeToString(priv.PublicKey.Y.FillBytes(make([]byte, 32))),
	}

	status, body := s.postAPI(ctx, "/api/pair", map[string]any{
		"code": code, "name": name, "publicKey": jwk,
	})
	if status != http.StatusOK {
		s.t.Fatalf("POST /api/pair status=%d body=%s", status, body)
	}
	var pairResp struct {
		DeviceID string `json:"deviceId"`
	}
	if err := json.Unmarshal(body, &pairResp); err != nil {
		s.t.Fatalf("decode pair response: %v", err)
	}
	if pairResp.DeviceID == "" {
		s.t.Fatalf("pair response has empty deviceId: %s", body)
	}

	status, body = s.postAPI(ctx, "/api/auth/challenge", map[string]any{"deviceId": pairResp.DeviceID})
	if status != http.StatusOK {
		s.t.Fatalf("POST /api/auth/challenge status=%d body=%s", status, body)
	}
	var challengeResp struct {
		Nonce       string `json:"nonce"`
		ExpiresAtMs int64  `json:"expiresAtMs"`
	}
	if err := json.Unmarshal(body, &challengeResp); err != nil {
		s.t.Fatalf("decode challenge response: %v", err)
	}
	nonceBytes, err := base64.RawURLEncoding.DecodeString(challengeResp.Nonce)
	if err != nil {
		s.t.Fatalf("decode nonce: %v", err)
	}
	if len(nonceBytes) != 32 {
		s.t.Fatalf("nonce length = %d, want 32", len(nonceBytes))
	}
	msg := append([]byte("platform-auth-v1"), 0)
	msg = append(msg, nonceBytes...)
	digest := sha256.Sum256(msg)
	r, sigS, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		s.t.Fatalf("sign challenge: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	sigS.FillBytes(sig[32:])

	status, body = s.postAPI(ctx, "/api/auth/token", map[string]any{
		"deviceId":  pairResp.DeviceID,
		"nonce":     challengeResp.Nonce,
		"signature": base64.RawURLEncoding.EncodeToString(sig),
	})
	if status != http.StatusOK {
		s.t.Fatalf("POST /api/auth/token status=%d body=%s", status, body)
	}
	var tokenResp struct {
		Token       string `json:"token"`
		ExpiresAtMs int64  `json:"expiresAtMs"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		s.t.Fatalf("decode token response: %v", err)
	}
	if tokenResp.Token == "" || tokenResp.ExpiresAtMs <= 0 {
		s.t.Fatalf("invalid token response: %s", body)
	}
	return e2eDevice{id: pairResp.DeviceID, token: tokenResp.Token}
}

// e2eClient 是使用真实 WSS + pkg/protocol 编解码的测试客户端。
type e2eClient struct {
	t         *testing.T
	ws        *websocket.Conn
	limits    protocol.Limits
	sessionID string
	// autoPong 控制 readFrameErr 收到服务端心跳 ping 时是否自动回 pong。
	// 默认 true；心跳超时用例显式关闭以观察服务端 1001 关闭。
	autoPong bool

	writeMu sync.Mutex
	reqSeq  atomic.Uint64
}

func (s *e2eStack) dial(ctx context.Context, origin string) (*e2eClient, error) {
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	ws, _, err := websocket.Dial(ctx, s.wsURL(), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, err
	}
	// coder/websocket 默认读上限 32 KiB，小于协议允许的 maxHeader+maxPayload；
	// 按协商限制放开，才能接收合法的满尺寸二进制帧。
	ws.SetReadLimit(int64(s.limits.MaxHeader) + int64(s.limits.MaxPayload) + 4)
	return &e2eClient{t: s.t, ws: ws, limits: s.limits, autoPong: true}, nil
}

func (s *e2eStack) connect(ctx context.Context, dev e2eDevice) (*e2eClient, protocol.Header) {
	s.t.Helper()
	c, err := s.dial(ctx, e2eOrigin)
	if err != nil {
		s.t.Fatalf("dial websocket: %v", err)
	}
	s.t.Cleanup(func() { _ = c.ws.Close(websocket.StatusNormalClosure, "") })
	welcome := c.hello(ctx, dev)
	return c, welcome
}

func (c *e2eClient) writeErr(ctx context.Context, h protocol.Header, payload []byte) error {
	if h.V == 0 {
		h.V = protocol.ProtocolVersion
	}
	raw, err := protocol.Encode(h, payload, c.limits)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.Write(ctx, websocket.MessageBinary, raw)
}

func (c *e2eClient) write(ctx context.Context, h protocol.Header, payload []byte) {
	c.t.Helper()
	if err := c.writeErr(ctx, h, payload); err != nil {
		c.t.Fatalf("write frame kind=%s: %v", h.Kind, err)
	}
}

// readRawFrame 读取一条协议帧，不自动处理心跳 ping。
func (c *e2eClient) readRawFrame(ctx context.Context) (protocol.Header, []byte, error) {
	typ, raw, err := c.ws.Read(ctx)
	if err != nil {
		return protocol.Header{}, nil, err
	}
	if typ != websocket.MessageBinary {
		return protocol.Header{}, nil, fmt.Errorf("message type = %v, want binary", typ)
	}
	h, payload, err := protocol.Decode(raw, c.limits)
	if err != nil {
		return protocol.Header{}, nil, err
	}
	return h, payload, nil
}

// readFrameErr 读取一帧；遇到服务端心跳 ping 时，autoPong 为真则按协议回 pong
// （不把 ping 暴露给用例），否则忽略并继续读。
func (c *e2eClient) readFrameErr(ctx context.Context) (protocol.Header, []byte, error) {
	for {
		h, payload, err := c.readRawFrame(ctx)
		if err != nil {
			return protocol.Header{}, nil, err
		}
		if h.Kind == protocol.KindPing {
			if c.autoPong {
				if err := c.writeErr(ctx, protocol.Header{
					V: protocol.ProtocolVersion, Kind: protocol.KindPong,
					SessionID: h.SessionID, RequestID: h.RequestID,
				}, nil); err != nil {
					return protocol.Header{}, nil, err
				}
			}
			continue
		}
		return h, payload, nil
	}
}

func (c *e2eClient) read(ctx context.Context) (protocol.Header, []byte) {
	c.t.Helper()
	h, payload, err := c.readFrameErr(ctx)
	if err != nil {
		c.t.Fatalf("read frame: %v", err)
	}
	return h, payload
}

func e2eHelloHeader(deviceID, token string) protocol.Header {
	return protocol.Header{
		V:            protocol.ProtocolVersion,
		Kind:         protocol.KindHello,
		Auth:         map[string]any{"deviceId": deviceID, "token": token},
		Client:       map[string]any{"name": "kernel-e2e", "version": "1"},
		Capabilities: []string{"pty.v1", "fs.v1"},
	}
}

func (c *e2eClient) hello(ctx context.Context, dev e2eDevice) protocol.Header {
	c.t.Helper()
	c.write(ctx, e2eHelloHeader(dev.id, dev.token), nil)
	h, payload := c.read(ctx)
	if h.Kind != protocol.KindWelcome {
		c.t.Fatalf("expected welcome, got kind=%s error=%+v", h.Kind, h.Error)
	}
	if len(payload) != 0 {
		c.t.Fatalf("welcome payload = %d bytes, want 0", len(payload))
	}
	if h.SessionID == "" {
		c.t.Fatalf("welcome is missing sessionId")
	}
	c.sessionID = h.SessionID
	return h
}

func (c *e2eClient) request(ctx context.Context, h protocol.Header, payload []byte) (protocol.Header, []byte) {
	c.t.Helper()
	h.V = protocol.ProtocolVersion
	h.Kind = protocol.KindRequest
	h.SessionID = c.sessionID
	if h.RequestID == "" {
		h.RequestID = fmt.Sprintf("e2e-req-%d", c.reqSeq.Add(1))
	}
	c.write(ctx, h, payload)
	for {
		resp, respPayload, err := c.readFrameErr(ctx)
		if err != nil {
			c.t.Fatalf("waiting for result %s (%s/%s): %v", h.RequestID, h.Capability, h.Op, err)
		}
		if resp.Kind == protocol.KindResult && resp.RequestID == h.RequestID {
			return resp, respPayload
		}
		c.t.Fatalf("unexpected frame while waiting for result %s: kind=%s requestId=%s streamId=%s mode=%s",
			h.RequestID, resp.Kind, resp.RequestID, resp.StreamID, resp.Mode)
	}
}

// requestPrefix 发请求并断言成功，返回 result 与 payload。
func (c *e2eClient) requestOK(ctx context.Context, capability, op, instanceID string, params map[string]any, payload []byte) (map[string]any, []byte) {
	c.t.Helper()
	h, p := c.request(ctx, protocol.Header{
		Capability: capability, Op: op, InstanceID: instanceID, Params: params,
	}, payload)
	if !h.IsOK() {
		c.t.Fatalf("request %s/%s failed: %+v", capability, op, h.Error)
	}
	if h.Result == nil {
		// Header.result 带 omitempty：空对象（如 mkdir/rename/remove）在线上会
		// 被省略；ok:true 即成功，客户端同样按空对象处理。
		h.Result = map[string]any{}
	}
	return h.Result, p
}

func (c *e2eClient) expectError(ctx context.Context, capability, op, instanceID string, params map[string]any, wantCode string) {
	c.t.Helper()
	h, payload := c.request(ctx, protocol.Header{
		Capability: capability, Op: op, InstanceID: instanceID, Params: params,
	}, nil)
	if h.IsOK() {
		c.t.Fatalf("request %s/%s: expected error %q, got ok result=%v", capability, op, wantCode, h.Result)
	}
	if h.Error == nil || h.Error.Code != wantCode {
		c.t.Fatalf("request %s/%s: error = %+v, want code %q", capability, op, h.Error, wantCode)
	}
	if len(payload) != 0 {
		c.t.Fatalf("request %s/%s error result payload = %d bytes, want 0", capability, op, len(payload))
	}
}

func (c *e2eClient) ack(ctx context.Context, streamID string, seq uint64) {
	c.t.Helper()
	c.write(ctx, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindAck,
		SessionID: c.sessionID, StreamID: streamID, Seq: seq,
	}, nil)
}

func (c *e2eClient) sendFrame(ctx context.Context, streamID string, seq uint64, mode protocol.Mode, content, digest string, payload []byte) {
	c.t.Helper()
	c.write(ctx, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindFrame,
		SessionID: c.sessionID, StreamID: streamID, Seq: seq,
		Mode: mode, Content: content, Digest: digest,
	}, payload)
}

func e2eContains(list []string, want string) bool {
	for _, got := range list {
		if got == want {
			return true
		}
	}
	return false
}

func e2eSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func e2eInt(t *testing.T, v any) int64 {
	t.Helper()
	switch n := v.(type) {
	case float64:
		if n != float64(int64(n)) {
			t.Fatalf("value %v is not an integer", v)
		}
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			t.Fatalf("value %v is not an integer: %v", v, err)
		}
		return i
	default:
		t.Fatalf("value %#v (%T) is not numeric", v, v)
		return 0
	}
}

func e2eString(t *testing.T, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("value %#v (%T) is not a string", v, v)
	}
	return s
}

func e2eMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("value %#v (%T) is not an object", v, v)
	}
	return m
}

func e2eList(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("value %#v (%T) is not an array", v, v)
	}
	return l
}

func e2eStreamDescriptor(t *testing.T, result map[string]any, name string) (streamID string, desc map[string]any) {
	t.Helper()
	streams := e2eMap(t, result["streams"])
	desc = e2eMap(t, streams[name])
	streamID = e2eString(t, desc["streamId"])
	if streamID == "" {
		t.Fatalf("stream %q has empty streamId: %v", name, desc)
	}
	return streamID, desc
}

// assertE2EWelcome 断言默认协议限制下的 welcome。
func assertE2EWelcome(t *testing.T, welcome protocol.Header, sess session.Session) {
	t.Helper()
	assertE2EWelcomeWithLimits(t, welcome, sess, protocol.Limits{
		MaxHeader:           64 << 10,
		MaxPayload:          64 << 10,
		StreamWindow:        256 << 10,
		HeartbeatIntervalMs: 30000,
		HeartbeatTimeoutMs:  10000,
	})
}

// assertE2EWelcomeWithLimits 断言握手 welcome 的 sessionId/capabilities/limits 五项。
func assertE2EWelcomeWithLimits(t *testing.T, welcome protocol.Header, sess session.Session, want protocol.Limits) {
	t.Helper()
	if welcome.V != protocol.ProtocolVersion {
		t.Fatalf("welcome.v = %d, want %d", welcome.V, protocol.ProtocolVersion)
	}
	if welcome.SessionID != sess.ID {
		t.Fatalf("welcome.sessionId = %q, want %q", welcome.SessionID, sess.ID)
	}
	if len(welcome.Capabilities) != 2 || !e2eContains(welcome.Capabilities, "pty.v1") || !e2eContains(welcome.Capabilities, "fs.v1") {
		t.Fatalf("welcome.capabilities = %v, want exactly pty.v1 and fs.v1", welcome.Capabilities)
	}
	if welcome.Limits == nil {
		t.Fatal("welcome.limits is missing")
	}
	if *welcome.Limits != want {
		t.Fatalf("welcome.limits = %+v, want %+v", *welcome.Limits, want)
	}
}

// assertE2ECloseError 断言一个读取错误是期望的 WebSocket Close code/reason。
func assertE2ECloseError(t *testing.T, err error, wantCode websocket.StatusCode, wantReason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected close %d %q, got nil error", wantCode, wantReason)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed out waiting for close %d %q: %v", wantCode, wantReason, err)
	}
	var ce websocket.CloseError
	if !errors.As(err, &ce) {
		t.Fatalf("expected websocket close %d %q, got error %v", wantCode, wantReason, err)
	}
	if ce.Code != wantCode {
		t.Fatalf("close code = %d, want %d (reason %q)", ce.Code, wantCode, ce.Reason)
	}
	if ce.Reason != wantReason {
		t.Fatalf("close reason = %q, want %q", ce.Reason, wantReason)
	}
}

// expectClose 读取连接直到对端关闭，并断言 Close code 与 reason 字符串。
func expectE2EClose(t *testing.T, ctx context.Context, c *e2eClient, wantCode websocket.StatusCode, wantReason string) {
	t.Helper()
	_, _, err := c.readFrameErr(ctx)
	if err == nil {
		t.Fatalf("expected close %d %q, but received a frame", wantCode, wantReason)
	}
	assertE2ECloseError(t, err, wantCode, wantReason)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
}

// TestE2EPluginsHandshakeTerminal 覆盖真实认证 HTTP 流程 → WSS hello/welcome →
// 错误 Origin/token 拒绝 → pty.v1 create/list/attach/input/exit。
func TestE2EPluginsHandshakeTerminal(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-terminal")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 非配置 Origin：升级成功后由 httpapi 以 1008 permission.denied 关闭。
	t.Run("wrong origin", func(t *testing.T) {
		c, err := s.dial(ctx, "https://evil.example")
		if err != nil {
			t.Fatalf("dial with wrong origin: %v", err)
		}
		expectE2EClose(t, ctx, c, websocket.StatusPolicyViolation, "permission.denied")
	})

	// 未知但格式合法的 token → auth.expired 4408；格式非法 token → auth.failed 4401。
	t.Run("bad token", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			token      string
			wantCode   websocket.StatusCode
			wantReason string
		}{
			{
				name:       "unknown token",
				token:      base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32)),
				wantCode:   4408,
				wantReason: "auth.expired",
			},
			{
				name:       "malformed token",
				token:      "not-a-token",
				wantCode:   4401,
				wantReason: "auth.failed",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, err := s.dial(ctx, e2eOrigin)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				c.write(ctx, protocol.Header{
					V:            protocol.ProtocolVersion,
					Kind:         protocol.KindHello,
					Auth:         map[string]any{"deviceId": dev.id, "token": tc.token},
					Client:       map[string]any{"name": "kernel-e2e", "version": "1"},
					Capabilities: []string{"pty.v1", "fs.v1"},
				}, nil)
				expectE2EClose(t, ctx, c, tc.wantCode, tc.wantReason)
			})
		}
	})

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)

	// pty.v1/create：真实插件子进程启动 shell，返回实例与尺寸。
	create, _ := c.requestOK(ctx, "pty.v1", "create", "", map[string]any{
		"cols": 120, "rows": 40, "cwd": "work",
	}, nil)
	instanceID := e2eString(t, create["instanceId"])
	if instanceID == "" {
		t.Fatalf("pty create returned empty instanceId: %v", create)
	}
	if got := e2eString(t, create["state"]); got != "running" {
		t.Fatalf("pty create state = %q, want running", got)
	}
	if got := e2eString(t, create["cwd"]); got != "work" {
		t.Fatalf("pty create cwd = %q, want work", got)
	}
	if got := e2eInt(t, create["cols"]); got != 120 {
		t.Fatalf("pty create cols = %d, want 120", got)
	}
	if got := e2eInt(t, create["rows"]); got != 40 {
		t.Fatalf("pty create rows = %d, want 40", got)
	}
	if e2eInt(t, create["createdAtMs"]) <= 0 {
		t.Fatalf("pty create createdAtMs = %v, want > 0", create["createdAtMs"])
	}

	list, _ := c.requestOK(ctx, "pty.v1", "list", "", nil, nil)
	if !e2ePtyListContains(t, list, instanceID) {
		t.Fatalf("pty.list = %v, missing running instance %s", list, instanceID)
	}

	// pty.v1/attach：result 先到，随后是 output 流的 reset 空帧。
	attach, _ := c.requestOK(ctx, "pty.v1", "attach", instanceID, map[string]any{
		"cols": 100, "rows": 30,
	}, nil)
	if got := e2eInt(t, attach["cols"]); got != 100 {
		t.Fatalf("pty attach cols = %d, want 100", got)
	}
	if got := e2eInt(t, attach["rows"]); got != 30 {
		t.Fatalf("pty attach rows = %d, want 30", got)
	}
	outID, outDesc := e2eStreamDescriptor(t, attach, "output")
	if outDesc["direction"] != string(protocol.DirectionServerToClient) ||
		outDesc["content"] != "pty.output" || outDesc["ack"] != "cumulative" {
		t.Fatalf("output stream descriptor = %v", outDesc)
	}
	inID, inDesc := e2eStreamDescriptor(t, attach, "input")
	if inDesc["direction"] != string(protocol.DirectionClientToServer) ||
		inDesc["content"] != "pty.input" || inDesc["ack"] != "cumulative" {
		t.Fatalf("input stream descriptor = %v", inDesc)
	}
	first, firstPayload := c.read(ctx)
	if first.Kind != protocol.KindFrame || first.StreamID != outID || first.Seq != 1 ||
		first.Mode != protocol.ModeReset || first.Content != "pty.output" || len(firstPayload) != 0 {
		t.Fatalf("first output frame = %+v payload=%d, want reset/pty.output/empty seq=1", first, len(firstPayload))
	}
	c.ack(ctx, outID, first.Seq)

	// 通过 input 流发送命令；payload 原样进入 PTY shell。
	command := "printf 'hello-from-pty\\n'; exit\n"
	c.sendFrame(ctx, inID, 1, protocol.ModeDelta, "pty.input", "", []byte(command))

	var output bytes.Buffer
	sawInputAck := false
	lastOutSeq := uint64(1)
	var endPayload []byte
	var endSeq uint64
	ended := false
	for !ended {
		h, payload := c.read(ctx)
		switch {
		case h.Kind == protocol.KindAck:
			if h.StreamID != inID || h.Seq != 1 {
				t.Fatalf("unexpected ack while reading terminal output: %+v", h)
			}
			sawInputAck = true
		case h.Kind == protocol.KindFrame && h.StreamID == outID:
			if h.Seq != lastOutSeq+1 {
				t.Fatalf("output frame seq = %d, want %d", h.Seq, lastOutSeq+1)
			}
			lastOutSeq = h.Seq
			if h.Mode == protocol.ModeEnd {
				if h.Content != "pty.exit" {
					t.Fatalf("end frame content = %q, want pty.exit", h.Content)
				}
				if h.Error != nil {
					t.Fatalf("pty exit end frame has error: %+v", h.Error)
				}
				endPayload = payload
				endSeq = h.Seq
				ended = true
				continue
			}
			if h.Mode != protocol.ModeDelta {
				t.Fatalf("output frame mode = %q, want delta", h.Mode)
			}
			if h.Content != "pty.output" {
				t.Fatalf("output frame content = %q, want pty.output", h.Content)
			}
			output.Write(payload)
			c.ack(ctx, outID, h.Seq)
		default:
			t.Fatalf("unexpected frame while reading terminal output: %+v", h)
		}
	}
	c.ack(ctx, outID, endSeq)

	if !strings.Contains(output.String(), "hello-from-pty") {
		t.Fatalf("terminal output does not contain command result; output=%q endPayload=%s sawInputAck=%v lastOutSeq=%d",
			output.String(), endPayload, sawInputAck, lastOutSeq)
	}
	if !sawInputAck {
		// end 已到而 input ack 尚未到，允许短暂等待；仍没有则是真实缺陷。
		waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
		defer waitCancel()
		for !sawInputAck {
			h, _, err := c.readFrameErr(waitCtx)
			if err != nil {
				t.Fatalf("input ack not observed after terminal end: %v", err)
			}
			if h.Kind == protocol.KindAck && h.StreamID == inID && h.Seq == 1 {
				sawInputAck = true
				continue
			}
			t.Fatalf("unexpected frame after terminal end while waiting for input ack: %+v", h)
		}
	}
	var exitInfo struct {
		Reason   string  `json:"reason"`
		ExitCode *int    `json:"exitCode"`
		Signal   *string `json:"signal"`
	}
	if err := json.Unmarshal(endPayload, &exitInfo); err != nil {
		t.Fatalf("decode pty.exit payload %q: %v", endPayload, err)
	}
	if exitInfo.Reason != "exited" {
		t.Fatalf("pty.exit reason = %q, want exited", exitInfo.Reason)
	}
	if exitInfo.ExitCode == nil || *exitInfo.ExitCode != 0 {
		t.Fatalf("pty.exit exitCode = %v, want 0", exitInfo.ExitCode)
	}
	if exitInfo.Signal != nil {
		t.Fatalf("pty.exit signal = %v, want nil", *exitInfo.Signal)
	}

	// shell 自然退出后实例不在 running 列表。
	list, _ = c.requestOK(ctx, "pty.v1", "list", "", nil, nil)
	if e2ePtyListContains(t, list, instanceID) {
		t.Fatalf("pty.list still returns exited instance %s: %v", instanceID, list)
	}
}

func e2ePtyListContains(t *testing.T, result map[string]any, instanceID string) bool {
	t.Helper()
	instances := e2eList(t, result["instances"])
	for _, item := range instances {
		if got := e2eString(t, e2eMap(t, item)["instanceId"]); got == instanceID {
			return true
		}
	}
	return false
}

// TestE2EPluginsFilesInline 覆盖 fs.v1 的默认实例、list 根、内联 write/read
// （含 offset/limit）、stat、mkdir、rename、remove，并直接核对真实工作区磁盘。
func TestE2EPluginsFilesInline(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-files")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)

	instancesResult, _ := c.requestOK(ctx, "fs.v1", "instances", "", nil, nil)
	instances := e2eList(t, instancesResult["instances"])
	if len(instances) != 1 {
		t.Fatalf("fs.v1/instances = %v, want exactly one default instance", instances)
	}
	fsInstID := e2eString(t, e2eMap(t, instances[0])["instanceId"])
	if fsInstID == "" {
		t.Fatalf("fs instance has empty instanceId: %v", instances[0])
	}

	// 根 list：工作区里唯一预置项是 work/ 目录。
	list, _ := c.requestOK(ctx, "fs.v1", "list", fsInstID, map[string]any{"path": ""}, nil)
	if got := e2eString(t, list["path"]); got != "" {
		t.Fatalf("fs.v1/list root path = %q, want empty", got)
	}
	if list["nextCursor"] != nil {
		t.Fatalf("fs.v1/list root nextCursor = %v, want nil", list["nextCursor"])
	}
	entries := e2eList(t, list["entries"])
	if len(entries) != 1 {
		t.Fatalf("fs.v1/list root entries = %v, want only work", entries)
	}
	workEntry := e2eMap(t, entries[0])
	if got := e2eString(t, workEntry["name"]); got != "work" {
		t.Fatalf("fs.v1/list root entry name = %q, want work", got)
	}
	if got := e2eString(t, workEntry["kind"]); got != "dir" {
		t.Fatalf("fs.v1/list root entry kind = %q, want dir", got)
	}

	content := []byte("hello files e2e\n")
	write, _ := c.requestOK(ctx, "fs.v1", "write", fsInstID, map[string]any{
		"path": "work/hello.txt", "overwrite": true,
	}, content)
	if got := e2eString(t, write["path"]); got != "work/hello.txt" {
		t.Fatalf("fs.v1/write path = %q, want work/hello.txt", got)
	}
	if got := e2eInt(t, write["size"]); got != int64(len(content)) {
		t.Fatalf("fs.v1/write size = %d, want %d", got, len(content))
	}
	if e2eInt(t, write["mtimeMs"]) <= 0 {
		t.Fatalf("fs.v1/write mtimeMs = %v, want > 0", write["mtimeMs"])
	}
	onDisk, err := os.ReadFile(filepath.Join(s.workspace, "work", "hello.txt"))
	if err != nil {
		t.Fatalf("read written file from workspace: %v", err)
	}
	if !bytes.Equal(onDisk, content) {
		t.Fatalf("workspace file = %q, want %q", onDisk, content)
	}

	// 全量 read：payload 原样返回。
	read, readPayload := c.requestOK(ctx, "fs.v1", "read", fsInstID, map[string]any{
		"path": "work/hello.txt",
	}, nil)
	if got := e2eString(t, read["path"]); got != "work/hello.txt" {
		t.Fatalf("fs.v1/read path = %q", got)
	}
	if got := e2eInt(t, read["size"]); got != int64(len(content)) {
		t.Fatalf("fs.v1/read size = %d, want %d", got, len(content))
	}
	if got := e2eInt(t, read["offset"]); got != 0 {
		t.Fatalf("fs.v1/read offset = %d, want 0", got)
	}
	if !bytes.Equal(readPayload, content) {
		t.Fatalf("fs.v1/read payload = %q, want %q", readPayload, content)
	}

	// offset/limit read：只返回 [6,11) 的 "files"。
	read, readPayload = c.requestOK(ctx, "fs.v1", "read", fsInstID, map[string]any{
		"path": "work/hello.txt", "offset": 6, "limit": 5,
	}, nil)
	if got := e2eInt(t, read["offset"]); got != 6 {
		t.Fatalf("fs.v1/read offset = %d, want 6", got)
	}
	if got := e2eInt(t, read["size"]); got != int64(len(content)) {
		t.Fatalf("fs.v1/read size = %d, want %d", got, len(content))
	}
	if string(readPayload) != "files" {
		t.Fatalf("fs.v1/read offset payload = %q, want %q", readPayload, "files")
	}

	stat, _ := c.requestOK(ctx, "fs.v1", "stat", fsInstID, map[string]any{"path": "work/hello.txt"}, nil)
	if got := e2eString(t, stat["kind"]); got != "file" {
		t.Fatalf("fs.v1/stat kind = %q, want file", got)
	}
	if got := e2eInt(t, stat["size"]); got != int64(len(content)) {
		t.Fatalf("fs.v1/stat size = %d, want %d", got, len(content))
	}

	if _, _ = c.requestOK(ctx, "fs.v1", "mkdir", fsInstID, map[string]any{"path": "work/sub"}, nil); true {
		// result 为空对象；下一步用磁盘和 stat 验证目录真实存在。
	}
	if info, err := os.Stat(filepath.Join(s.workspace, "work", "sub")); err != nil || !info.IsDir() {
		t.Fatalf("mkdir did not create workspace/work/sub: info=%v err=%v", info, err)
	}
	stat, _ = c.requestOK(ctx, "fs.v1", "stat", fsInstID, map[string]any{"path": "work/sub"}, nil)
	if got := e2eString(t, stat["kind"]); got != "dir" {
		t.Fatalf("fs.v1/stat dir kind = %q, want dir", got)
	}

	if _, _ = c.requestOK(ctx, "fs.v1", "rename", fsInstID, map[string]any{
		"from": "work/hello.txt", "to": "work/sub/moved.txt",
	}, nil); true {
	}
	if _, err := os.Stat(filepath.Join(s.workspace, "work", "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("rename left source behind: err=%v", err)
	}
	moved, err := os.ReadFile(filepath.Join(s.workspace, "work", "sub", "moved.txt"))
	if err != nil {
		t.Fatalf("read renamed file from workspace: %v", err)
	}
	if !bytes.Equal(moved, content) {
		t.Fatalf("renamed file content = %q, want %q", moved, content)
	}
	stat, _ = c.requestOK(ctx, "fs.v1", "stat", fsInstID, map[string]any{"path": "work/sub/moved.txt"}, nil)
	if got := e2eString(t, stat["kind"]); got != "file" {
		t.Fatalf("fs.v1/stat renamed kind = %q, want file", got)
	}

	if _, _ = c.requestOK(ctx, "fs.v1", "remove", fsInstID, map[string]any{"path": "work/sub/moved.txt"}, nil); true {
	}
	if _, err := os.Stat(filepath.Join(s.workspace, "work", "sub", "moved.txt")); !os.IsNotExist(err) {
		t.Fatalf("remove left file behind: err=%v", err)
	}
	c.expectError(ctx, "fs.v1", "stat", fsInstID, map[string]any{"path": "work/sub/moved.txt"}, "fs.not_found")

	if _, _ = c.requestOK(ctx, "fs.v1", "remove", fsInstID, map[string]any{"path": "work/sub"}, nil); true {
	}
	if _, err := os.Stat(filepath.Join(s.workspace, "work", "sub")); !os.IsNotExist(err) {
		t.Fatalf("remove left directory behind: err=%v", err)
	}

	// 工作区根 list 仍然只暴露 work/；临时文件从不出现在 list 中。
	list, _ = c.requestOK(ctx, "fs.v1", "list", fsInstID, map[string]any{"path": "work"}, nil)
	if entries := e2eList(t, list["entries"]); len(entries) != 0 {
		t.Fatalf("fs.v1/list work entries = %v, want empty after cleanup", entries)
	}
}

func (c *e2eClient) fsInstanceID(ctx context.Context) string {
	c.t.Helper()
	result, _ := c.requestOK(ctx, "fs.v1", "instances", "", nil, nil)
	instances := e2eList(c.t, result["instances"])
	if len(instances) != 1 {
		c.t.Fatalf("fs.v1/instances = %v, want exactly one default instance", instances)
	}
	id := e2eString(c.t, e2eMap(c.t, instances[0])["instanceId"])
	if id == "" {
		c.t.Fatalf("fs instance has empty instanceId: %v", instances[0])
	}
	return id
}

// TestE2EPluginsDownloadUpload 覆盖真实 download 流（多块 delta + digest +
// end，result 先于 frame）与 upload 流（frames → ack → uploadCommit），
// 并验证上传临时文件不出现在 list/stat 中、提交后才原子出现目标文件。
func TestE2EPluginsDownloadUpload(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-files-stream")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)
	fsInstID := c.fsInstanceID(ctx)

	// 100000 字节 > 一个 chunk，会产生多条 delta 帧。
	big := make([]byte, 100000)
	for i := range big {
		big[i] = byte(i*31 + i/251)
	}
	if err := os.WriteFile(filepath.Join(s.workspace, "big.bin"), big, 0o600); err != nil {
		t.Fatalf("seed big.bin: %v", err)
	}

	download, _ := c.requestOK(ctx, "fs.v1", "download", fsInstID, map[string]any{
		"path": "big.bin",
	}, nil)
	if got := e2eString(t, download["path"]); got != "big.bin" {
		t.Fatalf("download path = %q", got)
	}
	if got := e2eInt(t, download["size"]); got != int64(len(big)) {
		t.Fatalf("download size = %d, want %d", got, len(big))
	}
	if e2eInt(t, download["mtimeMs"]) <= 0 {
		t.Fatalf("download mtimeMs = %v, want > 0", download["mtimeMs"])
	}
	dlID, dlDesc := e2eStreamDescriptor(t, download, "data")
	if dlDesc["direction"] != string(protocol.DirectionServerToClient) ||
		dlDesc["content"] != "fs.chunk" || dlDesc["ack"] != "cumulative" {
		t.Fatalf("download stream descriptor = %v", dlDesc)
	}

	// 先收到 download result，随后才读取该流的帧（顺序由 requestOK 保证）。
	var got bytes.Buffer
	var dlSeq uint64
	dlEnded := false
	for !dlEnded {
		h, payload := c.read(ctx)
		if h.Kind != protocol.KindFrame || h.StreamID != dlID {
			t.Fatalf("unexpected frame while reading download: %+v", h)
		}
		if h.Seq != dlSeq+1 {
			t.Fatalf("download frame seq = %d, want %d", h.Seq, dlSeq+1)
		}
		dlSeq = h.Seq
		if h.Mode == protocol.ModeEnd {
			if h.Content != "fs.chunk" {
				t.Fatalf("download end content = %q, want fs.chunk", h.Content)
			}
			if len(payload) != 0 || h.Error != nil || h.Digest != "" {
				t.Fatalf("download end frame = %+v payload=%d, want empty payload/no digest/no error", h, len(payload))
			}
			dlEnded = true
			continue
		}
		if h.Mode != protocol.ModeDelta || h.Content != "fs.chunk" {
			t.Fatalf("download frame = %+v, want delta/fs.chunk", h)
		}
		if h.Digest != e2eSHA256Hex(payload) {
			t.Fatalf("download frame seq %d digest = %q, want %q", h.Seq, h.Digest, e2eSHA256Hex(payload))
		}
		got.Write(payload)
		c.ack(ctx, dlID, h.Seq)
	}
	if dlSeq < 3 {
		t.Fatalf("download produced %d frames, want at least 3 (multiple deltas + end)", dlSeq)
	}
	if !bytes.Equal(got.Bytes(), big) {
		t.Fatalf("reassembled download = %d bytes, want %d", got.Len(), len(big))
	}
	c.ack(ctx, dlID, dlSeq)

	// upload：小文件分 3 块；结果先到，帧紧随 result 发出（不额外调用
	// stream.attach），因此同时覆盖 client->server 新流的自动附着。
	upContent := make([]byte, 20000)
	for i := range upContent {
		upContent[i] = byte(i*17 + 3)
	}
	upSHA := e2eSHA256Hex(upContent)
	upload, _ := c.requestOK(ctx, "fs.v1", "upload", fsInstID, map[string]any{
		"path": "uploaded.bin", "size": len(upContent), "sha256": upSHA, "overwrite": false,
	}, nil)
	uploadID := e2eString(t, upload["uploadId"])
	if !strings.HasPrefix(uploadID, "up-") {
		t.Fatalf("uploadId = %q, want up- prefix", uploadID)
	}
	if got := e2eString(t, upload["path"]); got != "uploaded.bin" {
		t.Fatalf("upload path = %q", got)
	}
	if got := e2eInt(t, upload["size"]); got != int64(len(upContent)) {
		t.Fatalf("upload size = %d, want %d", got, len(upContent))
	}
	if got := e2eInt(t, upload["offset"]); got != 0 {
		t.Fatalf("upload offset = %d, want 0", got)
	}
	upID, upDesc := e2eStreamDescriptor(t, upload, "data")
	if upDesc["direction"] != string(protocol.DirectionClientToServer) ||
		upDesc["content"] != "fs.chunk" || upDesc["ack"] != "cumulative" {
		t.Fatalf("upload stream descriptor = %v", upDesc)
	}

	const uploadChunk = 8192
	upSeq := uint64(0)
	for off := 0; off < len(upContent); off += uploadChunk {
		end := off + uploadChunk
		if end > len(upContent) {
			end = len(upContent)
		}
		chunk := upContent[off:end]
		upSeq++
		c.sendFrame(ctx, upID, upSeq, protocol.ModeDelta, "fs.chunk", e2eSHA256Hex(chunk), chunk)
	}
	upSeq++
	upEndSeq := upSeq
	c.sendFrame(ctx, upID, upEndSeq, protocol.ModeEnd, "fs.chunk", "", nil)

	// 服务端按应用顺序发累计 ack；end 被应用后才认为整文件已接收。
	// Generous timeout: TCG-emulated ARM64 VMs can be much slower than native
	// hosts while still validating the same protocol ordering.
	ackCtx, ackCancel := context.WithTimeout(ctx, 60*time.Second)
	defer ackCancel()
	wantAck := uint64(1)
	for wantAck <= upEndSeq {
		h, payload, err := c.readFrameErr(ackCtx)
		if err != nil {
			t.Fatalf("waiting for upload ack seq %d: %v", wantAck, err)
		}
		if h.Kind != protocol.KindAck || h.StreamID != upID {
			t.Fatalf("unexpected frame while waiting for upload ack: %+v payload=%d", h, len(payload))
		}
		if h.Seq != wantAck {
			t.Fatalf("upload ack seq = %d, want %d", h.Seq, wantAck)
		}
		wantAck++
	}

	// client->server 流的 stream.attach：fromSeq 由服务端 appliedSeq 决定，
	// 忽略客户端游标；end 已应用后服务端期望的下一序号是 endSeq+1。
	reattach, _ := c.requestOK(ctx, "platform.v1", "stream.attach", "", map[string]any{
		"streamId": upID, "cursor": 0,
	}, nil)
	if attached, ok := reattach["attached"].(bool); !ok || !attached {
		t.Fatalf("upload stream.attach attached = %v, want true", reattach["attached"])
	}
	if got := e2eInt(t, reattach["fromSeq"]); got != int64(upEndSeq+1) {
		t.Fatalf("upload stream.attach fromSeq = %d, want %d", got, upEndSeq+1)
	}

	// 提交前：目标不存在，list 不暴露上传临时文件。
	c.expectError(ctx, "fs.v1", "stat", fsInstID, map[string]any{"path": "uploaded.bin"}, "fs.not_found")
	list, _ := c.requestOK(ctx, "fs.v1", "list", fsInstID, map[string]any{"path": ""}, nil)
	for _, item := range e2eList(t, list["entries"]) {
		name := e2eString(t, e2eMap(t, item)["name"])
		if name == "uploaded.bin" || strings.HasPrefix(name, ".platform-upload-") {
			t.Fatalf("fs.v1/list exposes upload target/temp before commit: %q", name)
		}
	}
	if _, err := os.Stat(filepath.Join(s.workspace, "uploaded.bin")); !os.IsNotExist(err) {
		t.Fatalf("upload target exists before commit: err=%v", err)
	}

	commit, _ := c.requestOK(ctx, "fs.v1", "uploadCommit", fsInstID, map[string]any{"uploadId": uploadID}, nil)
	if got := e2eString(t, commit["path"]); got != "uploaded.bin" {
		t.Fatalf("uploadCommit path = %q", got)
	}
	if got := e2eInt(t, commit["size"]); got != int64(len(upContent)) {
		t.Fatalf("uploadCommit size = %d, want %d", got, len(upContent))
	}
	if e2eInt(t, commit["mtimeMs"]) <= 0 {
		t.Fatalf("uploadCommit mtimeMs = %v, want > 0", commit["mtimeMs"])
	}
	onDisk, err := os.ReadFile(filepath.Join(s.workspace, "uploaded.bin"))
	if err != nil {
		t.Fatalf("read committed upload: %v", err)
	}
	if !bytes.Equal(onDisk, upContent) {
		t.Fatalf("committed upload content mismatch: got %d bytes, want %d", len(onDisk), len(upContent))
	}
	// 提交后临时文件消失，目标出现在 list 中。
	dirEntries, err := os.ReadDir(s.workspace)
	if err != nil {
		t.Fatalf("read workspace dir: %v", err)
	}
	for _, de := range dirEntries {
		if strings.HasPrefix(de.Name(), ".platform-upload-") {
			t.Fatalf("upload temporary file left in workspace after commit: %s", de.Name())
		}
	}
	list, _ = c.requestOK(ctx, "fs.v1", "list", fsInstID, map[string]any{"path": ""}, nil)
	foundUploaded := false
	names := make([]string, 0)
	for _, item := range e2eList(t, list["entries"]) {
		name := e2eString(t, e2eMap(t, item)["name"])
		names = append(names, name)
		if name == "uploaded.bin" {
			foundUploaded = true
		}
		if strings.HasPrefix(name, ".platform-upload-") {
			t.Fatalf("fs.v1/list exposes upload temp after commit: %q", name)
		}
	}
	if !foundUploaded {
		t.Fatalf("fs.v1/list after commit = %v, missing uploaded.bin", names)
	}

	// 重复 commit 幂等：返回同一目标信息。
	again, _ := c.requestOK(ctx, "fs.v1", "uploadCommit", fsInstID, map[string]any{"uploadId": uploadID}, nil)
	if got := e2eString(t, again["path"]); got != "uploaded.bin" {
		t.Fatalf("repeated uploadCommit path = %q", got)
	}
	if got := e2eInt(t, again["size"]); got != int64(len(upContent)) {
		t.Fatalf("repeated uploadCommit size = %d, want %d", got, len(upContent))
	}
}

// TestE2EPluginsStreamRecovery 覆盖关闭 WSS 后同一设备 token 重连，使用
// platform.v1/stream.attach 按游标补发（fromSeq/seq 连续、内容无丢无重），
// 以及游标越界/不存在的错误语义。
func TestE2EPluginsStreamRecovery(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-recovery")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)
	fsInstID := c.fsInstanceID(ctx)

	recoverContent := make([]byte, 90000)
	for i := range recoverContent {
		recoverContent[i] = byte(i*13 + 7)
	}
	if err := os.WriteFile(filepath.Join(s.workspace, "recover.bin"), recoverContent, 0o600); err != nil {
		t.Fatalf("seed recover.bin: %v", err)
	}

	download, _ := c.requestOK(ctx, "fs.v1", "download", fsInstID, map[string]any{
		"path": "recover.bin",
	}, nil)
	dlID, _ := e2eStreamDescriptor(t, download, "data")
	first, firstPayload := c.read(ctx)
	if first.Kind != protocol.KindFrame || first.StreamID != dlID || first.Seq != 1 ||
		first.Mode != protocol.ModeDelta || first.Content != "fs.chunk" {
		t.Fatalf("first download frame = %+v", first)
	}
	if first.Digest != e2eSHA256Hex(firstPayload) {
		t.Fatalf("first download frame digest mismatch")
	}
	if len(firstPayload) == 0 {
		t.Fatal("first download frame has empty payload")
	}
	// 不 ack 第一帧；断开连接前只应用了 seq 1。
	if err := c.ws.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close first websocket: %v", err)
	}

	// 同一设备 token 重新握手；服务端流仍在保留窗口内。
	c2, welcome2 := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome2, s.session)

	attach, _ := c2.requestOK(ctx, "platform.v1", "stream.attach", "", map[string]any{
		"streamId": dlID, "cursor": 1,
	}, nil)
	if attached, ok := attach["attached"].(bool); !ok || !attached {
		t.Fatalf("stream.attach attached = %v, want true", attach["attached"])
	}
	if got := e2eInt(t, attach["fromSeq"]); got != 2 {
		t.Fatalf("stream.attach fromSeq = %d, want 2", got)
	}

	var replayed bytes.Buffer
	replayed.Write(firstPayload)
	var dlSeq uint64 = 1
	dlEnded := false
	for !dlEnded {
		h, payload := c2.read(ctx)
		if h.Kind != protocol.KindFrame || h.StreamID != dlID {
			t.Fatalf("unexpected frame while reading replayed download: %+v", h)
		}
		if h.Seq != dlSeq+1 {
			t.Fatalf("replayed frame seq = %d, want %d", h.Seq, dlSeq+1)
		}
		dlSeq = h.Seq
		if h.Mode == protocol.ModeEnd {
			if h.Content != "fs.chunk" || len(payload) != 0 || h.Error != nil {
				t.Fatalf("replayed end frame = %+v payload=%d", h, len(payload))
			}
			dlEnded = true
			continue
		}
		if h.Mode != protocol.ModeDelta || h.Content != "fs.chunk" {
			t.Fatalf("replayed frame = %+v", h)
		}
		if h.Digest != e2eSHA256Hex(payload) {
			t.Fatalf("replayed frame seq %d digest mismatch", h.Seq)
		}
		replayed.Write(payload)
		c2.ack(ctx, dlID, h.Seq)
	}
	if !bytes.Equal(replayed.Bytes(), recoverContent) {
		t.Fatalf("recovered download = %d bytes, want %d (first+replay must not lose/duplicate)", replayed.Len(), len(recoverContent))
	}
	c2.ack(ctx, dlID, dlSeq)

	// 新下载流在未 ack 的情况下读完 end；用高于已发送最大序号的 cursor
	// 附着必须得到 stream.expired。
	second, _ := c2.requestOK(ctx, "fs.v1", "download", fsInstID, map[string]any{
		"path": "recover.bin",
	}, nil)
	secondID, _ := e2eStreamDescriptor(t, second, "data")
	var secondSeq uint64
	secondEnded := false
	for !secondEnded {
		h, payload := c2.read(ctx)
		if h.Kind != protocol.KindFrame || h.StreamID != secondID || h.Seq != secondSeq+1 {
			t.Fatalf("unexpected frame while draining second download: %+v", h)
		}
		secondSeq = h.Seq
		if h.Mode == protocol.ModeEnd {
			if len(payload) != 0 {
				t.Fatalf("second download end payload = %d bytes, want 0", len(payload))
			}
			secondEnded = true
		}
	}
	c2.expectError(ctx, "platform.v1", "stream.attach", "", map[string]any{
		"streamId": secondID, "cursor": secondSeq + 100,
	}, "stream.expired")
	c2.expectError(ctx, "platform.v1", "stream.attach", "", map[string]any{
		"streamId": "stream-does-not-exist", "cursor": 0,
	}, "stream.not_found")
}

// TestE2EPluginsAuthRateLimitClose 验证真实 WSS 认证失败达到单设备限额后返回 4429。
// 使用独立栈/独立设备：配对流程消耗 3 次全局认证额度，20 次失败后全局仍远低于
// 60，因此第 21 次的 4429 只能来自设备级认证限额，而不是全局限额或其它错误。
func TestE2EPluginsAuthRateLimitClose(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-rate-limit")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 格式合法但从未签发的 token：限额内必须一直是 auth.expired（4408）。
	badToken := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))
	const allowedAttempts = 20
	for i := 1; i <= allowedAttempts; i++ {
		c, err := s.dial(ctx, e2eOrigin)
		if err != nil {
			t.Fatalf("attempt %d dial: %v", i, err)
		}
		c.write(ctx, e2eHelloHeader(dev.id, badToken), nil)
		expectE2EClose(t, ctx, c, 4408, "auth.expired")
	}
	c, err := s.dial(ctx, e2eOrigin)
	if err != nil {
		t.Fatalf("over-limit dial: %v", err)
	}
	c.write(ctx, e2eHelloHeader(dev.id, badToken), nil)
	// 第 21 次：设备级认证限额已满。Close code/reason 与前面的 4408 不同，
	// 排除了“碰巧由未知 token 或其它错误触发”的可能。
	expectE2EClose(t, ctx, c, 4429, "auth.rate_limited")

	// 另一设备不受该设备限额影响；同时证明 4429 不是全局认证额度耗尽或
	// 服务整体不可用（此时全局计数约 26，仍低于 60）。
	other := s.pairDevice("e2e-rate-limit-other")
	_, welcome := s.connect(ctx, other)
	assertE2EWelcome(t, welcome, s.session)
}

const (
	e2eHeartbeatIntervalMs = 100
	e2eHeartbeatTimeoutMs  = 300
)

// TestE2EPluginsHeartbeatTimeoutAndKeepalive 用低心跳配置验证：
//   - 不回复服务端协议 ping 的连接被以 1001 heartbeat timeout 关闭；
//   - 逐帧回复 ping 的连接跨过多个心跳周期后仍能继续处理真实能力请求。
func TestE2EPluginsHeartbeatTimeoutAndKeepalive(t *testing.T) {
	s := newE2EStackWithOptions(t, e2eStackOptions{configureConfig: func(cfg *config.Config) {
		cfg.Limits.HeartbeatIntervalMs = e2eHeartbeatIntervalMs
		cfg.Limits.HeartbeatTimeoutMs = e2eHeartbeatTimeoutMs
	}})
	dev := s.pairDevice("e2e-heartbeat")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if s.limits.HeartbeatIntervalMs != e2eHeartbeatIntervalMs || s.limits.HeartbeatTimeoutMs != e2eHeartbeatTimeoutMs {
		t.Fatalf("stack heartbeat limits = %d/%d, want %d/%d",
			s.limits.HeartbeatIntervalMs, s.limits.HeartbeatTimeoutMs,
			e2eHeartbeatIntervalMs, e2eHeartbeatTimeoutMs)
	}

	// 1) 连接后故意不回复任何服务端协议 ping。
	noPong, welcome := s.connect(ctx, dev)
	assertE2EWelcomeWithLimits(t, welcome, s.session, s.limits)
	noPong.autoPong = false
	start := time.Now()
	expectE2EClose(t, ctx, noPong, websocket.StatusGoingAway, "heartbeat timeout")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("heartbeat timeout close took %s, want <= 5s (interval %dms timeout %dms)",
			elapsed, e2eHeartbeatIntervalMs, e2eHeartbeatTimeoutMs)
	}

	// 2) 主动读取并逐帧回复 ping；跨过 3 个心跳周期后发一个真实能力请求。
	alive, welcome := s.connect(ctx, dev)
	assertE2EWelcomeWithLimits(t, welcome, s.session, s.limits)
	for pings := 0; pings < 3; {
		h, payload, err := alive.readRawFrame(ctx)
		if err != nil {
			t.Fatalf("waiting for server heartbeat ping %d: %v", pings+1, err)
		}
		if h.Kind != protocol.KindPing {
			t.Fatalf("unexpected frame while waiting for heartbeat ping: %+v payload=%d", h, len(payload))
		}
		if h.RequestID == "" {
			t.Fatalf("heartbeat ping missing requestId: %+v", h)
		}
		if h.SessionID != s.session.ID {
			t.Fatalf("heartbeat ping sessionId = %q, want %q", h.SessionID, s.session.ID)
		}
		alive.write(ctx, protocol.Header{
			V: protocol.ProtocolVersion, Kind: protocol.KindPong,
			SessionID: h.SessionID, RequestID: h.RequestID,
		}, nil)
		pings++
	}
	result, _ := alive.requestOK(ctx, "fs.v1", "instances", "", nil, nil)
	if got := len(e2eList(t, result["instances"])); got != 1 {
		t.Fatalf("fs.v1/instances after keeping heartbeat alive = %d, want 1", got)
	}
}

type e2ePtyExitInfo struct {
	Reason   string  `json:"reason"`
	ExitCode *int    `json:"exitCode"`
	Signal   *string `json:"signal"`
}

func e2eDecodePtyExit(t *testing.T, payload []byte) e2ePtyExitInfo {
	t.Helper()
	var info e2ePtyExitInfo
	if err := json.Unmarshal(payload, &info); err != nil {
		t.Fatalf("decode pty.exit payload %q: %v", payload, err)
	}
	if info.Reason == "" {
		t.Fatalf("pty.exit payload missing reason: %q", payload)
	}
	return info
}

// TestE2EPluginsPTYStopGrace 覆盖真实 pty.v1/stop：
//   - 输出流收到 content=pty.exit 的 end，reason=stopped；
//   - pty.list 不再返回实例；宽限期内 attach/resize 返回 instance.stopped；
//   - 重复 stop 幂等；
//   - 向已停止实例的 input 流 Apply 不会被确认，随后该输入流变为 stream.expired。
func TestE2EPluginsPTYStopGrace(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-pty-stop")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)

	create, _ := c.requestOK(ctx, "pty.v1", "create", "", map[string]any{
		"cols": 90, "rows": 30,
	}, nil)
	instanceID := e2eString(t, create["instanceId"])
	if instanceID == "" {
		t.Fatalf("pty create returned empty instanceId: %v", create)
	}
	attach, _ := c.requestOK(ctx, "pty.v1", "attach", instanceID, nil, nil)
	outID, _ := e2eStreamDescriptor(t, attach, "output")
	inID, _ := e2eStreamDescriptor(t, attach, "input")

	first, firstPayload := c.read(ctx)
	if first.Kind != protocol.KindFrame || first.StreamID != outID || first.Seq != 1 ||
		first.Mode != protocol.ModeReset || first.Content != "pty.output" || len(firstPayload) != 0 {
		t.Fatalf("first output frame = %+v payload=%d", first, len(firstPayload))
	}
	lastSeq := first.Seq
	c.ack(ctx, outID, lastSeq)

	// pty.v1/stop 期间输出 end 可能先于 stop result 到达，必须同时读取并区分
	// 两类帧，不能直接用只等 result 的 request helper。
	const stopReqID = "e2e-pty-stop-req"
	c.write(ctx, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindRequest,
		SessionID: c.sessionID, RequestID: stopReqID,
		Capability: "pty.v1", Op: "stop", InstanceID: instanceID,
	}, nil)
	stopResult := false
	endSeen := false
	var endPayload []byte
	for !stopResult || !endSeen {
		h, payload := c.read(ctx)
		switch {
		case h.Kind == protocol.KindResult && h.RequestID == stopReqID:
			if !h.IsOK() {
				t.Fatalf("pty.v1/stop failed: %+v", h.Error)
			}
			if stopped, ok := h.Result["stopped"].(bool); !ok || !stopped {
				t.Fatalf("pty.v1/stop result = %v, want stopped:true", h.Result)
			}
			stopResult = true
		case h.Kind == protocol.KindFrame && h.StreamID == outID:
			if h.Seq != lastSeq+1 {
				t.Fatalf("output frame seq = %d, want %d", h.Seq, lastSeq+1)
			}
			lastSeq = h.Seq
			switch h.Mode {
			case protocol.ModeEnd:
				if h.Content != "pty.exit" || h.Error != nil {
					t.Fatalf("stop end frame = %+v", h)
				}
				endPayload = payload
				endSeen = true
			case protocol.ModeDelta:
				if h.Content != "pty.output" {
					t.Fatalf("stop delta content = %q, want pty.output", h.Content)
				}
			default:
				t.Fatalf("unexpected output mode while stopping: %+v", h)
			}
			c.ack(ctx, outID, h.Seq)
		default:
			t.Fatalf("unexpected frame while stopping pty: %+v", h)
		}
	}
	exitInfo := e2eDecodePtyExit(t, endPayload)
	if exitInfo.Reason != "stopped" {
		t.Fatalf("pty.exit reason = %q, want stopped", exitInfo.Reason)
	}
	if exitInfo.ExitCode == nil && exitInfo.Signal == nil {
		t.Fatalf("pty.exit after stop missing exitCode/signal: %+v", exitInfo)
	}

	list, _ := c.requestOK(ctx, "pty.v1", "list", "", nil, nil)
	if e2ePtyListContains(t, list, instanceID) {
		t.Fatalf("pty.list still contains stopped instance %s: %v", instanceID, list)
	}

	// 宽限期内实例仍保留在插件元数据中；attach/resize 明确返回 instance.stopped。
	c.expectError(ctx, "pty.v1", "attach", instanceID, nil, "instance.stopped")
	c.expectError(ctx, "pty.v1", "resize", instanceID, map[string]any{
		"cols": 100, "rows": 40,
	}, "instance.stopped")

	// 重复 stop 幂等；若错误地重发 end，紧随其后的 list 请求会先读到意外帧。
	again, _ := c.requestOK(ctx, "pty.v1", "stop", instanceID, nil, nil)
	if stopped, ok := again["stopped"].(bool); !ok || !stopped {
		t.Fatalf("repeated pty.v1/stop result = %v, want stopped:true", again)
	}
	list, _ = c.requestOK(ctx, "pty.v1", "list", "", nil, nil)
	if e2ePtyListContains(t, list, instanceID) {
		t.Fatalf("pty.list contains stopped instance after repeated stop: %v", list)
	}

	// 向已停止实例的 input 流发送帧。P0 没有反向 error 帧：插件 Apply 返回
	// instance.stopped 后内核不 ack 并回收该流；客户端可见结果是后面
	// stream.attach 变为 stream.expired。
	c.sendFrame(ctx, inID, 1, protocol.ModeDelta, "pty.input", "", []byte("x"))
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, _ := c.request(ctx, protocol.Header{
			Capability: "platform.v1", Op: "stream.attach",
			Params: map[string]any{"streamId": inID, "cursor": 0},
		}, nil)
		if !h.IsOK() {
			if h.Error == nil || h.Error.Code != "stream.expired" {
				t.Fatalf("input stream.attach after stopped Apply = %+v, want stream.expired", h.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("input stream did not expire after Apply to stopped instance; last attach result=%v", h.Result)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// e2ePluginChildPID 在当前测试进程的直接子进程中按命令行标记查找插件子进程。
// 用于真实插件崩溃/重启用例；/proc 不可用时跳过（仅在 Linux 环境运行）。
func e2ePluginChildPID(t *testing.T, marker string) int {
	t.Helper()
	if _, err := os.Stat("/proc"); err != nil {
		t.Skipf("cannot inspect /proc to locate plugin child %q: %v", marker, err)
	}
	for _, pid := range e2eChildPIDs() {
		cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if err != nil {
			continue
		}
		if strings.Contains(strings.ReplaceAll(string(cmdline), "\x00", " "), marker) {
			return pid
		}
	}
	return 0
}

// TestE2EPluginsCrashRestart 用真实 SIGKILL 杀掉 PTY 插件子进程，验证内核/插件宿主
// 的故障清理与重启恢复：
//   - 未结束输出流收到带 capability.unavailable 的 end，输入流关闭（attach → stream.expired）；
//   - 插件停机窗口内能力请求返回 capability.unavailable；
//   - 退避后插件自动重启，旧实例已注销（attach → instance.not_found），新 create 成功。
//
// 这是可选覆盖；若实现/环境过于脆弱可按未覆盖记录，但本用例不做假成功。
func TestE2EPluginsCrashRestart(t *testing.T) {
	const restartBackoff = 2 * time.Second
	s := newE2EStackWithOptions(t, e2eStackOptions{configurePlugins: func(m *pluginhost.Manager) {
		m.SetRetryPolicy(pluginhost.RetryPolicy{
			InitialBackoff: restartBackoff,
			MaxBackoff:     restartBackoff,
			FailureWindow:  time.Minute,
			MaxFailures:    100,
			Jitter:         0,
		})
	}})
	dev := s.pairDevice("e2e-crash")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)

	create, _ := c.requestOK(ctx, "pty.v1", "create", "", map[string]any{
		"cols": 80, "rows": 24,
	}, nil)
	instanceID := e2eString(t, create["instanceId"])
	attach, _ := c.requestOK(ctx, "pty.v1", "attach", instanceID, nil, nil)
	outID, _ := e2eStreamDescriptor(t, attach, "output")
	inID, _ := e2eStreamDescriptor(t, attach, "input")
	first, firstPayload := c.read(ctx)
	if first.Kind != protocol.KindFrame || first.StreamID != outID || first.Seq != 1 ||
		first.Mode != protocol.ModeReset || first.Content != "pty.output" || len(firstPayload) != 0 {
		t.Fatalf("first output frame = %+v payload=%d", first, len(firstPayload))
	}
	lastSeq := first.Seq
	c.ack(ctx, outID, lastSeq)

	pid := e2ePluginChildPID(t, "TestHelperPluginPTY")
	if pid <= 0 {
		t.Fatalf("PTY helper child process not found among children %v", e2eChildPIDs())
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find PTY plugin process %d: %v", pid, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill PTY plugin process %d: %v", pid, err)
	}

	// 内核在插件 down 时应给该插件未结束的 server->client 流补发带 cause 的 end。
	endSeen := false
	for !endSeen {
		h, payload := c.read(ctx)
		switch {
		case h.Kind == protocol.KindFrame && h.StreamID == outID:
			if h.Seq != lastSeq+1 {
				t.Fatalf("output frame seq after crash = %d, want %d", h.Seq, lastSeq+1)
			}
			lastSeq = h.Seq
			switch h.Mode {
			case protocol.ModeDelta:
				if h.Content != "pty.output" {
					t.Fatalf("delta content after crash = %q", h.Content)
				}
			case protocol.ModeEnd:
				if h.Error == nil || h.Error.Code != "capability.unavailable" {
					t.Fatalf("crash end frame error = %+v, want capability.unavailable", h.Error)
				}
				if h.Content != "" {
					t.Fatalf("crash end frame content = %q, want empty", h.Content)
				}
				endSeen = true
			default:
				t.Fatalf("unexpected frame mode after plugin crash: %+v", h)
			}
			c.ack(ctx, outID, h.Seq)
		default:
			t.Fatalf("unexpected frame while waiting for plugin-down end: %+v payload=%d", h, len(payload))
		}
	}

	// client->server 方向在插件 down 时被关闭并记墓碑（P0 无 error 帧）。
	c.expectError(ctx, "platform.v1", "stream.attach", "", map[string]any{
		"streamId": inID, "cursor": 0,
	}, "stream.expired")

	// 插件处于重启退避窗口内：能力请求明确返回 capability.unavailable。
	c.expectError(ctx, "pty.v1", "list", "", nil, "capability.unavailable")

	// 等待自动重启恢复能力（上限受 ctx 约束，这里另设 10s）。
	deadline := time.Now().Add(10 * time.Second)
	for !s.plugins.Healthy("pty") {
		if time.Now().After(deadline) {
			t.Fatalf("PTY plugin did not become healthy after crash; status=%+v", s.plugins.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 旧实例不会在重启后恢复：kernel 实例注册表已清理。
	list, _ := c.requestOK(ctx, "pty.v1", "list", "", nil, nil)
	if e2ePtyListContains(t, list, instanceID) {
		t.Fatalf("restarted PTY plugin still returns crashed instance %s: %v", instanceID, list)
	}
	c.expectError(ctx, "pty.v1", "attach", instanceID, nil, "instance.not_found")

	// 重启后的插件可正常创建新实例。
	newCreate, _ := c.requestOK(ctx, "pty.v1", "create", "", map[string]any{
		"cols": 80, "rows": 24,
	}, nil)
	newID := e2eString(t, newCreate["instanceId"])
	if newID == "" || newID == instanceID {
		t.Fatalf("create after restart returned instanceId %q (old=%q)", newID, instanceID)
	}
	stopResult, _ := c.requestOK(ctx, "pty.v1", "stop", newID, nil, nil)
	if stopped, ok := stopResult["stopped"].(bool); !ok || !stopped {
		t.Fatalf("stop after restart result = %v, want stopped:true", stopResult)
	}
}

// TestE2EPluginsAdminSocketRevoke 用真实 adminrpc.Server/Client（内核作为 Backend）
// 覆盖 status/pair/devices list/revoke，并验证撤销设备会关闭其活跃 WSS 连接、
// 保留撤销记录、且旧 token 重连被 4403 auth.revoked 拒绝。
func TestE2EPluginsAdminSocketRevoke(t *testing.T) {
	s := newE2EStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	adminDir := t.TempDir()
	if err := os.Chmod(adminDir, 0o700); err != nil {
		t.Fatalf("chmod admin runtime dir: %v", err)
	}
	sock := filepath.Join(adminDir, "admin.sock")
	adminSrv := adminrpc.NewServer(sock, s.kernel)
	runCtx, stopAdmin := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- adminSrv.Run(runCtx) }()
	t.Cleanup(func() {
		stopAdmin()
		_ = adminSrv.Close()
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("admin server Run: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("admin server did not stop")
		}
		if _, err := os.Lstat(sock); !os.IsNotExist(err) {
			t.Errorf("admin socket left behind after shutdown: %v", err)
		}
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		if info, err := os.Lstat(sock); err == nil {
			if info.Mode()&os.ModeSocket == 0 {
				t.Fatalf("admin path is not a Unix socket: %v", info.Mode())
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("admin socket permissions = %04o, want 0600", perm)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin socket %s did not appear", sock)
		}
		time.Sleep(5 * time.Millisecond)
	}

	client := adminrpc.NewClient(sock)
	t.Cleanup(func() { _ = client.Close() })

	// status：内核作为真实 Backend，报告就绪、Session、健康插件能力。
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("admin Status: %v", err)
	}
	if !status.Ready || status.SessionID != s.session.ID {
		t.Fatalf("admin Status ready/session = %v/%q, want true/%q", status.Ready, status.SessionID, s.session.ID)
	}
	if len(status.Capabilities) != 2 || !e2eContains(status.Capabilities, "pty.v1") || !e2eContains(status.Capabilities, "fs.v1") {
		t.Fatalf("admin Status capabilities = %v, want pty.v1 and fs.v1", status.Capabilities)
	}
	statusPlugins := make(map[string]adminrpc.PluginStatus, len(status.Plugins))
	for _, p := range status.Plugins {
		statusPlugins[p.PluginID] = p
	}
	for _, id := range []string{"pty", "fs"} {
		p, ok := statusPlugins[id]
		if !ok || !p.Healthy || p.Failed || p.Disabled {
			t.Fatalf("admin Status plugin %s = %+v, want healthy", id, p)
		}
	}

	// pair：真实内核生成一次性码与带 fragment 的入口 URL。
	pairRes, err := client.Pair(ctx)
	if err != nil {
		t.Fatalf("admin Pair: %v", err)
	}
	if pairRes.Code == "" {
		t.Fatal("admin Pair returned empty code")
	}
	urlPrefix := e2eOrigin + "/#pair="
	if !strings.HasPrefix(pairRes.URL, urlPrefix) || strings.TrimPrefix(pairRes.URL, urlPrefix) != pairRes.Code {
		t.Fatalf("admin Pair URL does not embed generated code (prefix ok=%v, url length=%d, code length=%d)",
			strings.HasPrefix(pairRes.URL, urlPrefix), len(pairRes.URL), len(pairRes.Code))
	}
	if pairRes.ExpiresAtMs <= time.Now().UnixMilli() {
		t.Fatalf("admin Pair expiresAtMs = %d, want future", pairRes.ExpiresAtMs)
	}

	// 用管理通道返回的配对码完成真实 HTTP 配对 → WSS 登录。
	dev := s.pairDeviceWithCode("e2e-admin-revoke", pairRes.Code)
	active, err := client.ListDevices(ctx, false)
	if err != nil {
		t.Fatalf("admin ListDevices: %v", err)
	}
	found := false
	for _, d := range active {
		if d.DeviceID == dev.id {
			found = true
			if d.Name != "e2e-admin-revoke" {
				t.Fatalf("admin ListDevices name = %q, want e2e-admin-revoke", d.Name)
			}
		}
	}
	if !found {
		t.Fatalf("admin ListDevices = %+v, missing paired device", active)
	}

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)

	// 撤销：活跃 WSS 连接必须被 4403 auth.revoked 关闭；记录保留并带 revokedAtMs。
	// 真实客户端在撤销期间仍在读取，因此这里并发读取关闭帧；否则服务端 Close
	// 的关闭握手可能等待客户端应答，直到 5s 超时。
	closeErrCh := make(chan error, 1)
	go func() {
		_, _, err := c.readFrameErr(ctx)
		closeErrCh <- err
	}()
	if err := client.RevokeDevice(ctx, dev.id); err != nil {
		t.Fatalf("admin RevokeDevice: %v", err)
	}
	select {
	case err := <-closeErrCh:
		assertE2ECloseError(t, err, 4403, "auth.revoked")
	case <-time.After(5 * time.Second):
		t.Fatal("revoked device connection was not closed within 5s")
	}

	active, err = client.ListDevices(ctx, false)
	if err != nil {
		t.Fatalf("admin ListDevices after revoke: %v", err)
	}
	for _, d := range active {
		if d.DeviceID == dev.id {
			t.Fatalf("ListDevices(false) still contains revoked device: %+v", d)
		}
	}
	all, err := client.ListDevices(ctx, true)
	if err != nil {
		t.Fatalf("admin ListDevices --include-revoked: %v", err)
	}
	var revoked adminrpc.DeviceInfo
	found = false
	for _, d := range all {
		if d.DeviceID == dev.id {
			found = true
			revoked = d
		}
	}
	if !found {
		t.Fatalf("ListDevices(true) = %+v, missing revoked device", all)
	}
	if revoked.RevokedAtMs == 0 {
		t.Fatalf("revoked device %s record missing revokedAtMs: %+v", dev.id, revoked)
	}

	// 已撤销设备的旧 token 重连仍被 4403 auth.revoked 拒绝。
	revokedConn, err := s.dial(ctx, e2eOrigin)
	if err != nil {
		t.Fatalf("dial revoked device: %v", err)
	}
	revokedConn.write(ctx, e2eHelloHeader(dev.id, dev.token), nil)
	expectE2EClose(t, ctx, revokedConn, 4403, "auth.revoked")
}

// TestE2EAdminWorkspaceScopeReload exercises the runtime AdminService path
// with real fs/pty plugin processes: a forced scope reduction reloads both
// plugins, drops old instances/streams, and the new registry denies pty and
// exposes only the effective fs scope.
func TestE2EAdminWorkspaceScopeReload(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-admin-reload")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)

	created, _ := c.requestOK(ctx, "pty.v1", "create", "", map[string]any{"cols": 80, "rows": 24}, nil)
	ptyID := e2eString(t, created["instanceId"])
	if ptyID == "" {
		t.Fatalf("pty create result = %v", created)
	}
	fsBefore, _ := c.requestOK(ctx, "fs.v1", "instances", "", nil, nil)
	fsInstancesBefore := e2eList(t, fsBefore["instances"])
	if len(fsInstancesBefore) != 1 {
		t.Fatalf("fs instances before = %v", fsInstancesBefore)
	}
	oldFSID := e2eString(t, e2eMap(t, fsInstancesBefore[0])["instanceId"])

	res, err := s.kernel.AdminCall(ctx, adminrpc.Actor{Remote: false, Source: "test"}, "workspaces.update",
		json.RawMessage(`{"workspaceId":"ws-legacy","scopes":["fs.read"],"force":true}`))
	if err != nil {
		t.Fatalf("AdminCall workspaces.update: %v", err)
	}
	if rel, _ := res["reloadedPlugins"].([]string); len(rel) != 2 || rel[0] != "fs" || rel[1] != "pty" {
		t.Fatalf("reloadedPlugins = %v", res["reloadedPlugins"])
	}
	if stopped, _ := res["stoppedInstances"].(int); stopped < 2 {
		t.Fatalf("stoppedInstances = %v, want >= 2", res["stoppedInstances"])
	}
	// The old pty instance is gone and no new pty workspace is granted.
	list, _ := c.requestOK(ctx, "pty.v1", "list", "", nil, nil)
	if e2ePtyListContains(t, list, ptyID) {
		t.Fatalf("pty instance survived force reload: %v", list)
	}
	c.expectError(ctx, "pty.v1", "create", "", map[string]any{"cols": 80, "rows": 24}, "permission.denied")
	// fs restarted with the new scope set; old instance id is invalid and the new
	// instance advertises only fs.read.
	fsAfter, _ := c.requestOK(ctx, "fs.v1", "instances", "", nil, nil)
	fsInstancesAfter := e2eList(t, fsAfter["instances"])
	if len(fsInstancesAfter) != 1 {
		t.Fatalf("fs instances after = %v", fsInstancesAfter)
	}
	entry := e2eMap(t, fsInstancesAfter[0])
	newFSID := e2eString(t, entry["instanceId"])
	if newFSID == oldFSID {
		t.Fatalf("fs instance id did not change across reload: %s", oldFSID)
	}
	scopes := e2eList(t, entry["scopes"])
	if len(scopes) != 1 || scopes[0] != "fs.read" {
		t.Fatalf("fs effective scopes after reload = %v", entry["scopes"])
	}
	c.expectError(ctx, "fs.v1", "list", oldFSID, map[string]any{"path": ""}, "instance.not_found")
}
