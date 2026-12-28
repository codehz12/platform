// Package pty 实现 pty.v1 终端能力的首方插件。
//
// 依赖方向（docs/impl/README.md）：本包只依赖 pkg/pluginkit、标准库与
// github.com/creack/pty，不直接 import internal/*、pkg/protocol 或 pkg/rpc。
//
// 每个终端实例是一个 PTY master + 一个以 Setsid 启动的交互式 shell；实例的
// 输出由唯一的 pump goroutine 读取并广播到各 View 的独立输出流，终止由唯一的
// manage goroutine 协调进程组回收、pty.exit end 帧和宽限期注销。
package pty

import (
	"context"
	"sync"
	"time"

	"platform/pkg/pluginkit"
)

// 插件身份常量，必须与 internal/config 的内置插件声明一致。
const (
	pluginID         = "pty"
	pluginVersion    = "1.1.0"
	pluginCapability = "pty.v1"
)

const (
	contentOutput = "pty.output"
	contentInput  = "pty.input"
	contentExit   = "pty.exit"
	ackCumulative = "cumulative"

	defaultCols = 80
	defaultRows = 24

	minDimension = 1
	maxDimension = 1000

	// outputRetentionBytes 是输出流向 Host API 声明的保留窗口。
	outputRetentionBytes = 1 << 20
	// outputReadChunk 是单次读取 PTY 的上限（32 KiB），保证单帧不超过协议
	// maxPayload（64 KiB）。
	outputReadChunk = 32 * 1024
	// maxPayloadBytes 对应协议 P0 的 limits.maxPayload。
	maxPayloadBytes = 64 * 1024
)

// maxSnapshotBytes 是单帧 snapshot 的上限；超过时 attach 回退 reset。
// 可调以便测试回退路径，默认等于协议单帧最大 payload。
var maxSnapshotBytes = maxPayloadBytes

// 协议/流常量；通过 pluginkit 别名使用协议类型。
const (
	modeDelta    pluginkit.Mode = "delta"
	modeReset    pluginkit.Mode = "reset"
	modeSnapshot pluginkit.Mode = "snapshot"
	modeEnd      pluginkit.Mode = "end"

	dirServerToClient pluginkit.Direction = "server->client"
	dirClientToServer pluginkit.Direction = "client->server"
)

// 包内可调参数：默认值按设计；测试可在同包内调整。
var (
	// maxInstances 是每个 Session（P0 单 Session）运行中终端实例上限。
	maxInstances = 16
	// gracePeriod 是 exited/stopped 实例保留元数据与内核注册的宽限期。
	gracePeriod = 5 * time.Minute
	// terminateGrace 是 stop/读结束终止时 SIGHUP+SIGTERM 后等待 SIGKILL 的宽限期。
	terminateGrace = 2 * time.Second
	// hostUnregisterTimeout 是宽限期到期/创建清理时注销调用的超时。
	hostUnregisterTimeout = 5 * time.Second
	// cleanupWriteTimeout 是失败 attach 清理端帧时的尽力写入超时。
	cleanupWriteTimeout = 2 * time.Second
	// shutdownEndTimeout 是 Shutdown 期间写 pty.exit end 帧的最长尝试时间，
	// 避免慢/阻塞的流无限拖住关闭；传入 Shutdown 的 ctx 更短时以它为准。
	shutdownEndTimeout = 2 * time.Second
	// clockNow 提供 createdAtMs；测试可替换以固定排序时间。
	clockNow = time.Now
)

// plugin 是 pty.v1 插件的内部实现。
type ptyWorkspace struct {
	root string // resolved host path; plugin-internal only
}

type plugin struct {
	// mu 保护实例表、流映射与实例元数据；持有时绝不执行 host.StreamWrite、
	// pty.Read、cmd.Wait 等阻塞调用。
	mu   sync.Mutex
	cond *sync.Cond

	host               pluginkit.Host
	sessionID          string
	workspaceRoot      string // legacy P0 single-root fallback, resolved
	workspaceAware     bool
	workspaceHost      pluginkit.WorkspaceHost
	workspaces         map[string]ptyWorkspace
	defaultWorkspaceID string
	initialized        bool
	shuttingDown       bool
	shutdownCtx        context.Context
	shutdownDone       chan struct{}
	baseCtx            context.Context
	baseCancel         context.CancelFunc
	broadcastCtx       context.Context
	broadcastCancel    context.CancelFunc
	// endCtx 用于正常 stop/自然退出的 pty.exit 写入；Shutdown 开始时取消以解除
	// 可能在背压上阻塞的旧 end 写入（Shutdown 自己触发的收尾改用 shutdownCtx）。
	endCtx    context.Context
	endCancel context.CancelFunc

	instances map[string]*instance
	inputs    map[string]*inputBinding
	creating  int

	// bgWG 跟踪在 Shutdown 开始前已经启动的宽限期注销回调。
	bgWG sync.WaitGroup
	// wg 跟踪所有实例的 wait/pump/manage goroutine；Shutdown 等待它们全部退出。
	wg sync.WaitGroup
}

// 编译期确认 plugin 实现 pluginkit.Plugin 接口。
var _ pluginkit.Plugin = (*plugin)(nil)

// New 返回 pty.v1 插件实例。
func New() pluginkit.Plugin {
	return &plugin{}
}

// PluginID 返回插件 ID "pty"。
func (*plugin) PluginID() string { return pluginID }

// Version 返回插件版本 "1.0.0"。
func (*plugin) Version() string { return pluginVersion }

// Capabilities 返回本插件声明提供的能力 ["pty.v1"]。
func (*plugin) Capabilities() []string { return []string{pluginCapability} }

// Init stores the Host and either discovers granted workspaces through the
// optional WorkspaceHost interface (P1) or falls back to the P0 SessionGet
// single-root behavior for legacy hosts/tests.
func (p *plugin) Init(ctx context.Context, host pluginkit.Host) error {
	if host == nil {
		return errInternal("pty: host is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	already := p.initialized
	p.mu.Unlock()
	if already {
		return errInternal("pty: plugin is already initialized")
	}

	var (
		sessionID      string
		legacyRoot     string
		workspaceAware bool
		workspaceHost  pluginkit.WorkspaceHost
		workspaces     = make(map[string]ptyWorkspace)
		defaultID      string
	)
	if wh, ok := host.(pluginkit.WorkspaceHost); ok {
		workspaceAware = true
		workspaceHost = wh
		infos, err := wh.Workspaces(ctx)
		if err != nil {
			return hostError(err, "internal", "pty: failed to list workspaces", false)
		}
		for _, info := range infos {
			hasExec := false
			for _, scope := range info.Scopes {
				if scope == "pty.exec" {
					hasExec = true
					break
				}
			}
			if !hasExec {
				continue
			}
			if info.Default {
				defaultID = info.WorkspaceID
			}
			resolved, rootErr := resolveWorkspaceRoot(info.Root)
			if rootErr != nil {
				// A missing/inaccessible workspace is skipped; the registry
				// reports it as missing to clients and other roots stay usable.
				continue
			}
			workspaces[info.WorkspaceID] = ptyWorkspace{root: resolved}
		}
	} else {
		sid, root, err := host.SessionGet(ctx)
		if err != nil {
			return hostError(err, "internal", "pty: failed to obtain session", false)
		}
		if sid == "" {
			return errInternal("pty: session id is empty")
		}
		resolvedRoot, rootErr := resolveWorkspaceRoot(root)
		if rootErr != nil {
			return rootErr
		}
		sessionID = sid
		legacyRoot = resolvedRoot
	}

	p.mu.Lock()
	if p.initialized {
		p.mu.Unlock()
		return errInternal("pty: plugin is already initialized")
	}
	p.host = host
	p.sessionID = sessionID
	p.workspaceRoot = legacyRoot
	p.workspaceAware = workspaceAware
	p.workspaceHost = workspaceHost
	p.workspaces = workspaces
	p.defaultWorkspaceID = defaultID
	p.instances = make(map[string]*instance)
	p.inputs = make(map[string]*inputBinding)
	p.cond = sync.NewCond(&p.mu)
	p.baseCtx, p.baseCancel = context.WithCancel(context.Background())
	p.broadcastCtx, p.broadcastCancel = context.WithCancel(context.Background())
	p.endCtx, p.endCancel = context.WithCancel(context.Background())
	p.initialized = true
	p.mu.Unlock()
	return nil
}

// checkReady 校验插件已初始化、未关闭且 Session 匹配。请求未携带 SessionID
// （例如单测直接调用）时不做会话拒绝。
func (p *plugin) checkReady(sessionID string) *pluginkit.Error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.initialized {
		return errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		return errInternal("pty: plugin is shutting down")
	}
	if sessionID != "" && p.sessionID != "" && sessionID != p.sessionID {
		return errPermissionDenied()
	}
	return nil
}

// HandleRequest 处理内核转发的 pty.v1 操作。未知 op 返回 protocol.unsupported。
func (p *plugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.checkReady(req.SessionID); err != nil {
		return pluginkit.Result{}, err
	}
	if req.InstanceID != "" {
		p.mu.Lock()
		inst := p.instances[req.InstanceID]
		allowed := true
		if inst != nil && p.workspaceAware {
			_, ok := p.workspaces[inst.workspaceID]
			allowed = ok
			if allowed && req.WorkspaceID != "" && inst.workspaceID != "" && req.WorkspaceID != inst.workspaceID {
				allowed = false
			}
		}
		p.mu.Unlock()
		if inst != nil && !allowed {
			return pluginkit.Result{}, errPermissionDenied()
		}
	}
	switch req.Op {
	case "create":
		return p.opCreate(ctx, req)
	case "list":
		return p.opList()
	case "attach":
		return p.opAttach(ctx, req)
	case "resize":
		return p.opResize(req)
	case "stop":
		return p.opStop(req)
	default:
		return pluginkit.Result{}, errProtocolUnsupported("pty: unsupported operation")
	}
}

// Apply 应用一条 pty.input 流帧。只接受属于某个实例的输入流且实例必须
// running；mode:"end" 在终端输入上没有语义，明确返回 protocol.bad_frame。
// payload 原样完整写入 PTY master，不做回显、解析或修改。
func (p *plugin) Apply(ctx context.Context, frame pluginkit.ApplyFrame) error {
	p.mu.Lock()
	if !p.initialized {
		p.mu.Unlock()
		return errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		p.mu.Unlock()
		return errInternal("pty: plugin is shutting down")
	}
	binding := p.inputs[frame.StreamID]
	if binding == nil || binding.inst == nil {
		p.mu.Unlock()
		return &pluginkit.Error{
			Code:      "stream.not_found",
			Message:   "pty: input stream not found",
			Retryable: false,
		}
	}
	inst := binding.inst
	if inst.state != stateRunning {
		p.mu.Unlock()
		return errInstanceStopped()
	}
	ptmx := inst.ptmx
	p.mu.Unlock()

	if frame.Mode == modeEnd {
		return errProtocolBadFrame("pty: pty.input does not accept end frames")
	}
	if len(frame.Payload) == 0 {
		return nil
	}
	inst.inputMu.Lock()
	err := writeAll(ptmx, frame.Payload)
	inst.inputMu.Unlock()
	if err != nil {
		p.mu.Lock()
		state := inst.state
		p.mu.Unlock()
		if state != stateRunning {
			return errInstanceStopped()
		}
		return errPTYIO("pty: failed to write terminal input")
	}
	return nil
}

// Shutdown 停止所有实例的 shell 进程组/PTY、回收进程、尽量写 end 帧、注销
// 全部已注册实例并清理状态。幂等；并发的第二次调用等待第一次完成。
func (p *plugin) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.shuttingDown {
		done := p.shutdownDone
		p.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	if !p.initialized {
		p.mu.Unlock()
		return nil
	}
	p.shuttingDown = true
	shutdownCtx, shutdownEndCancel := context.WithTimeout(ctx, shutdownEndTimeout)
	defer shutdownEndCancel()
	p.shutdownCtx = shutdownCtx
	done := make(chan struct{})
	p.shutdownDone = done

	// 等待正在进行中的 create 落定（它们看到 shuttingDown 后会自行回收/注销）。
	for p.creating > 0 {
		p.cond.Wait()
	}
	insts := make([]*instance, 0, len(p.instances))
	for _, inst := range p.instances {
		if inst.graceTimer != nil {
			inst.graceTimer.Stop()
			inst.graceTimer = nil
		}
		insts = append(insts, inst)
	}
	for _, inst := range insts {
		if inst.state == stateRunning {
			p.requestStopLocked(inst)
		}
	}
	p.mu.Unlock()

	// 解除输出泵可能阻塞在 host.StreamWrite 上的写入；同时取消此前正常退出/
	// stop 路径上可能阻塞的 end 写入。Shutdown 触发的收尾 end 使用 shutdown ctx。
	if p.broadcastCancel != nil {
		p.broadcastCancel()
	}
	if p.endCancel != nil {
		p.endCancel()
	}
	for _, inst := range insts {
		<-inst.done
	}
	// done 只表示实例已完成收尾；再等 wait/pump/manage goroutine 完全退出。
	p.wg.Wait()
	shutdownEndCancel()
	// 等在 shuttingDown 置位前已开始的宽限期注销回调结束。
	p.bgWG.Wait()

	p.mu.Lock()
	for _, inst := range p.instances {
		if inst.graceTimer != nil {
			inst.graceTimer.Stop()
			inst.graceTimer = nil
		}
	}
	p.instances = make(map[string]*instance)
	p.inputs = make(map[string]*inputBinding)
	p.mu.Unlock()

	for _, inst := range insts {
		_ = p.unregisterOnce(inst, ctx)
	}
	if p.baseCancel != nil {
		p.baseCancel()
	}
	p.mu.Lock()
	close(done)
	p.mu.Unlock()
	return nil
}
