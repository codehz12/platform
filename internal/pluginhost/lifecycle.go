package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

const (
	defaultHandshakeTimeout = 5 * time.Second
	defaultShutdownTimeout  = 5 * time.Second
	defaultPingTimeout      = 10 * time.Second
	defaultApplyTimeout     = 30 * time.Second
	defaultNotifyTimeout    = 5 * time.Second
	forceKillWait           = 5 * time.Second
	maxPluginLogLine        = 4096
)

// managedPlugin 是单个配置插件的运行状态。所有字段由 Manager.mu 保护。
type managedPlugin struct {
	id             string
	spec           Spec
	hostAPIAllowed map[string]bool // nil = builtin/legacy allow all; non-nil external allowlist

	// Per-plugin context (child of Manager.ctx). Cancelled by Reconcile removal
	// or manager shutdown; the supervisor always exits cleanly and closes
	// superDone. firstCh signals the first launch outcome for Start/Reconcile.
	ctx       context.Context
	cancel    context.CancelFunc
	firstCh   chan struct{}
	superDone chan struct{}

	run        *pluginRun
	healthy    bool
	failed     bool
	disabled   bool
	restarting bool
	code       string
	errMsg     string
	caps       []string
	failures   []time.Time // 滑动窗口内的失败时间

	// 干净重载（AdminService 在 grants/工作区变化后调用 RestartPlugin）：
	// reloadCh 只发信号，最多一个请求；reloadReq 非空表示请求排队或进行中。
	// 重载不进入崩溃/失败计数路径，但新进程实际启动失败仍按正常启动失败处理。
	reloadCh  chan struct{}
	reloadReq *reloadRequest
}

// reloadRequest 是一次 RestartPlugin 调用等待新进程健康/失败的响应通道。
// result 带缓冲（容量 1），即使调用方 ctx 已取消，监管循环也不会阻塞。
type reloadRequest struct {
	result chan error
}

// pluginRun 是一个已启动插件实例（进程 + 本地连接 + 监管辅助状态）。
type pluginRun struct {
	pluginID   string
	socketPath string
	listener   net.Listener
	cmd        *exec.Cmd
	conn       *rpc.Conn
	rawConn    net.Conn

	procDone chan struct{}
	procErr  error // 在 procDone 关闭前写入

	connDone chan struct{}
	connErr  error // 在 connDone 关闭前写入

	ctx    context.Context
	cancel context.CancelFunc

	downCh   chan *protocol.Error
	downOnce sync.Once

	wg sync.WaitGroup // 进程 Wait、读循环、ping 协程
}

// incompatiblePluginError 表示握手校验不匹配（插件身份/能力/版本/协议版本）。
// 这类失败禁用插件且不自动重启；其他启动失败按 RetryPolicy 重试。
type incompatiblePluginError struct {
	text string
}

func (e *incompatiblePluginError) Error() string { return e.text }

func newIncompatible(format string, args ...any) *incompatiblePluginError {
	return &incompatiblePluginError{text: fmt.Sprintf(format, args...)}
}

// builtinDisabledLocked reports whether a managed builtin was explicitly
// disabled before startup. Missing state means the managed default (enabled).
func (m *Manager) builtinDisabledLocked(id string) bool {
	v, ok := m.builtinDesired[id]
	return ok && !v
}

// Start 按配置启动并监管所有内置插件。
//
// 每个插件在独立 goroutine 中启动/监管；Start 等待每个插件的初次启动结果
// （健康、被禁用或首次启动失败并进入重试）后返回。单个插件握手不匹配或启动
// 失败不会使 Start 失败（除非 Manager 已停止或 ctx 取消）。
func (m *Manager) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.cfg == nil {
		return errors.New("pluginhost: config is nil")
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return protocol.NewError("capability.unavailable", "pluginhost: manager is stopped", true)
	}
	if m.started {
		m.mu.Unlock()
		return errors.New("pluginhost: Start already called")
	}
	m.started = true

	ids := make([]string, 0, len(m.cfg.Plugins))
	for id := range m.cfg.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) > 0 && strings.TrimSpace(m.cfg.RuntimeDir) == "" {
		// 运行目录是宿主级必需配置；缺失属于装配错误而不是单个插件故障。
		m.started = false
		m.mu.Unlock()
		return errors.New("pluginhost: runtime dir is not configured")
	}

	m.firstCh = make(chan string, len(ids))
	ordered := make([]*managedPlugin, 0, len(ids))
	for _, id := range ids {
		cfgSpec := m.cfg.Plugins[id]
		if cfgSpec.ID == "" {
			cfgSpec.ID = id
		}
		spec := specFromConfig(cfgSpec)
		spec.ID = id
		p := m.newManagedPlugin(spec, nil)
		m.plugins[id] = p
		if spec.Managed && m.builtinDisabledLocked(id) {
			// Disabled by persisted managed-builtin state before startup.
			p.disabled = true
			p.healthy = false
			p.failed = false
			p.restarting = false
			p.code = "capability.unavailable"
			p.errMsg = "plugin disabled"
			p.cancel()
			close(p.superDone)
			continue
		}
		ordered = append(ordered, p)
	}
	runtimeDir := m.cfg.RuntimeDir
	m.mu.Unlock()

	if len(ordered) == 0 {
		return nil
	}

	// 运行目录 <runtimeDir>/plugins 由宿主准备（0700）；单个插件的失败不影响启动。
	absRuntime, err := filepath.Abs(runtimeDir)
	if err != nil {
		return fmt.Errorf("pluginhost: resolve runtime dir: %w", err)
	}
	if err := ensurePrivateDir(filepath.Join(absRuntime, "plugins")); err != nil {
		return fmt.Errorf("pluginhost: prepare plugin runtime directory: %w", err)
	}

	// 在持有 Manager.mu 时启动监管 goroutine：与 Stop 对 stopping/wg 的
	// 判断互斥，避免 Stop 已返回后仍新起监管 goroutine。
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return protocol.NewError("capability.unavailable", "pluginhost: manager stopped during startup", true)
	}
	for _, p := range ordered {
		m.wg.Add(1)
		go m.supervise(p)
	}
	m.mu.Unlock()

	// 等待每个插件的初次启动结果；启动失败（已安排重试）也算完成初次结果。
	remaining := len(ordered)
	for remaining > 0 {
		select {
		case <-m.firstCh:
			remaining--
		case <-ctx.Done():
			return ctx.Err()
		case <-m.ctx.Done():
			return protocol.NewError("capability.unavailable", "pluginhost: manager stopped during startup", true)
		}
	}
	if m.isStopping() {
		return protocol.NewError("capability.unavailable", "pluginhost: manager stopped during startup", true)
	}
	return nil
}

// Stop 优雅停止全部插件：停止监管/禁止重启，向运行中插件发送 plugin.shutdown
// （受 PluginShutdown 超时约束），关闭连接，等待进程退出；超时 SIGTERM，再超时
// SIGKILL，回收子进程并清理 socket。可重复调用（后续调用等待首次结果）。
func (m *Manager) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if m.stopDone != nil {
		done := m.stopDone
		m.mu.Unlock()
		select {
		case <-done:
			m.mu.Lock()
			err := m.stopErr
			m.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.stopping = true
	m.stopDone = make(chan struct{})
	done := m.stopDone
	m.cancel()
	m.mu.Unlock()

	waitDone := make(chan struct{})
	go func() {
		m.wg.Wait()
		m.notifyWg.Wait()
		close(waitDone)
	}()

	var stopErr error
	select {
	case <-waitDone:
	case <-ctx.Done():
		// 调用方的关闭窗口已用尽：强制终止所有仍在运行的插件进程并等待回收。
		stopErr = ctx.Err()
		m.forceKillAll()
		timer := time.NewTimer(forceKillWait)
		select {
		case <-waitDone:
		case <-timer.C:
			stopErr = errors.Join(stopErr, errors.New("pluginhost: timed out waiting for plugin processes to exit"))
		}
		timer.Stop()
	}

	m.mu.Lock()
	for _, err := range m.stopErrs {
		stopErr = errors.Join(stopErr, err)
	}
	m.stopErr = stopErr
	m.mu.Unlock()
	close(done)
	return stopErr
}

// recordStopError 收集 Stop 期间单个插件的关闭错误（由监管 goroutine 在
// gracefulStopRun 中调用），Stop 最终用 errors.Join 合并返回。
// unregisterWebApps is the pluginhost-side cleanup hook for Web-app runtime
// plugins. It is idempotent and intentionally runs before process/session
// teardown so no app registration can outlive its owning plugin.
func (m *Manager) unregisterWebApps(pluginID string) {
	if m.host == nil || pluginID == "" {
		return
	}
	if h, ok := m.host.(WebAppHostAPI); ok {
		_ = h.WebAppUnregisterPlugin(pluginID)
	}
}

func (m *Manager) recordStopError(err error) {
	if err == nil {
		return
	}
	m.mu.Lock()
	m.stopErrs = append(m.stopErrs, err)
	m.mu.Unlock()
}

// forceKillAll 强制关闭所有当前运行实例的连接并 SIGKILL 其进程组。
func (m *Manager) forceKillAll() {
	m.mu.Lock()
	runs := make([]*pluginRun, 0, len(m.plugins))
	for _, p := range m.plugins {
		if p != nil && p.run != nil {
			runs = append(runs, p.run)
		}
	}
	m.mu.Unlock()

	for _, run := range runs {
		if run.conn != nil {
			_ = run.conn.Close()
		}
		if run.rawConn != nil {
			_ = run.rawConn.Close()
		}
		killProcessGroup(run.cmd, syscall.SIGKILL)
	}
}

// supervise 是单个插件的监管循环：启动/握手 → 等待故障/停止/重载 → 退避重启。
func (m *Manager) supervise(p *managedPlugin) {
	defer m.wg.Done()
	defer close(p.superDone)
	defer p.cancel()

	signaled := false
	signalFirst := func() {
		if signaled {
			return
		}
		signaled = true
		if m.firstCh != nil {
			select {
			case m.firstCh <- p.id:
			default:
			}
		}
		if p.firstCh != nil {
			select {
			case p.firstCh <- struct{}{}:
			default:
			}
		}
	}
	defer signalFirst()

	policy := m.retryPolicy()
	backoff := policy.InitialBackoff
	var run *pluginRun

	for {
		if run == nil && p.ctx.Err() != nil {
			m.failPendingReload(p, "pluginhost: plugin was removed")
			return
		}
		if run == nil {
			if m.isStopping() {
				m.failPendingReload(p, "pluginhost: manager is stopping")
				return
			}
			launched, err := m.launch(p)
			if err != nil {
				if m.isStopping() {
					signalFirst()
					return
				}
				if p.ctx.Err() != nil {
					signalFirst()
					return
				}
				var inc *incompatiblePluginError
				if errors.As(err, &inc) {
					m.markDisabled(p, inc.Error())
					m.logError("plugin handshake rejected; plugin disabled",
						"pluginId", p.id,
						"expectedCapabilities", p.spec.Capabilities,
						"expectedVersion", p.spec.Version,
						"error", err)
					signalFirst()
					return
				}

				if p.spec.RestartPolicy == "never" {
					m.mu.Lock()
					p.healthy = false
					p.failed = true
					p.restarting = false
					p.code = "capability.unavailable"
					p.errMsg = err.Error()
					p.caps = nil
					m.mu.Unlock()
					signalFirst()
					m.logError("plugin startup failed; automatic restart disabled", "pluginId", p.id, "error", err)
					return
				}
				failed := m.recordFailure(p, err.Error())
				signalFirst()
				if failed {
					m.logError("plugin failed repeatedly during startup; giving up automatic restart",
						"pluginId", p.id, "error", err)
					return
				}
				m.logWarn("plugin startup failed; will retry", "pluginId", p.id, "error", err, "backoff", backoff)
				if !m.sleepCtx(p.ctx, backoffWithJitter(backoff, policy)) {
					return
				}
				backoff = nextBackoff(backoff, policy)
				continue
			}

			if m.isStopping() {
				m.disposeRun(launched)
				signalFirst()
				return
			}
			if p.ctx.Err() != nil {
				m.disposeRun(launched)
				signalFirst()
				return
			}

			run = launched
			m.markHealthy(p, run)
			backoff = policy.InitialBackoff
			signalFirst()
		}

		cause, reload, stopped := m.waitRun(p, run)
		if stopped {
			m.failPendingReload(p, "pluginhost: manager is stopping")
			m.gracefulStopRun(run)
			m.markStopped(p, run)
			return
		}

		if reload {
			// 干净重载：先清理旧进程/连接并清掉运行指针，再同步通知内核清理
			// 旧实例/流（OnPluginDown），随后立即启动新进程（无退避、不增加
			// 失败计数、不设置 failed）。重载不需要 plugin.shutdown 往返；它
			// 与崩溃清理一样 dispose，但原因明确标记为 reload。
			oldRun := run
			m.disposeRun(oldRun)
			m.clearRun(p, oldRun)
			if m.isStopping() {
				m.failPendingReload(p, "pluginhost: manager is stopping")
				m.markStopped(p, oldRun)
				return
			}
			m.fireHookSync(p.id, reloadCause(p.id))
			if m.isStopping() {
				m.failPendingReload(p, "pluginhost: manager is stopping")
				m.markStopped(p, oldRun)
				return
			}

			newRun, err := m.launch(p)
			if err != nil {
				if m.isStopping() {
					m.completeReloadFailure(p, reloadProtocolError(p.id, err))
					m.markStopped(p, oldRun)
					return
				}
				var inc *incompatiblePluginError
				if errors.As(err, &inc) {
					m.markDisabled(p, inc.Error())
					m.completeReloadFailure(p, reloadProtocolError(p.id, err))
					m.logError("plugin reload handshake rejected; plugin disabled",
						"pluginId", p.id,
						"expectedCapabilities", p.spec.Capabilities,
						"expectedVersion", p.spec.Version,
						"error", err)
					return
				}
				// 新进程实际启动失败属于真实启动失败：走正常失败计数/退避，
				// 但重载调用方收到明确错误；之后监管循环仍按原策略重试。
				failed := m.recordFailure(p, err.Error())
				m.completeReloadFailure(p, reloadProtocolError(p.id, err))
				m.logWarn("plugin reload failed; will retry after backoff",
					"pluginId", p.id, "error", err, "backoff", backoff, "failed", failed)
				if failed {
					m.logError("plugin failed repeatedly after reload; giving up automatic restart",
						"pluginId", p.id, "error", err)
					return
				}
				if !m.sleepCtx(p.ctx, backoffWithJitter(backoff, policy)) {
					return
				}
				backoff = nextBackoff(backoff, policy)
				run = nil
				continue
			}
			if m.isStopping() {
				m.disposeRun(newRun)
				m.completeReloadFailure(p, reloadProtocolError(p.id, context.Canceled))
				m.markStopped(p, oldRun)
				return
			}

			run = newRun
			m.markHealthy(p, newRun)
			m.completeReloadSuccess(p)
			backoff = policy.InitialBackoff
			// 直接进入下一次 waitRun，不再重复 launch。
			continue
		}

		// 非预期故障：清理进程/连接/socket，标记不可用，通知内核并退避重启。
		m.disposeRun(run)
		if m.isStopping() {
			m.failPendingReload(p, "pluginhost: manager is stopping")
			m.markStopped(p, run)
			return
		}
		if cause == nil {
			cause = unavailableCause(p.id, "disconnected")
		}
		failed := m.markDown(p, run, cause)
		// 崩溃与重载请求并发时，崩溃优先：已排队/在途的重载请求失败并清掉。
		m.failPendingReload(p, "plugin "+p.id+" reload canceled: plugin became unavailable")
		m.logWarn("plugin became unavailable; restarting after backoff",
			"pluginId", p.id, "reason", cause.Details["reason"], "error", cause.Message, "backoff", backoff, "failed", failed)
		m.fireHook(p.id, cause)
		if p.spec.RestartPolicy == "never" {
			m.mu.Lock()
			p.failed = true
			p.restarting = false
			m.mu.Unlock()
			m.logError("plugin became unavailable; automatic restart disabled", "pluginId", p.id, "error", cause.Message)
			return
		}
		if failed {
			m.logError("plugin failed too many times; automatic restart disabled",
				"pluginId", p.id, "error", cause.Message)
			return
		}
		if !m.sleepCtx(p.ctx, backoffWithJitter(backoff, policy)) {
			return
		}
		backoff = nextBackoff(backoff, policy)
		run = nil
	}
}

// launch 准备 socket/数据目录、exec 进程、监听并完成 hello/welcome 握手，
// 返回已启动的运行实例。任何失败路径都会清理已产生的进程/文件。
func (m *Manager) launch(p *managedPlugin) (*pluginRun, error) {
	spec := p.spec
	if err := validatePluginID(p.id); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.Command) == "" {
		return nil, fmt.Errorf("plugin %q: command is empty", p.id)
	}
	if _, err := normalizeCapabilityList(spec.Capabilities); err != nil {
		return nil, fmt.Errorf("plugin %q: %w", p.id, err)
	}
	if spec.Version == "" {
		return nil, fmt.Errorf("plugin %q: version is empty", p.id)
	}

	socketPath, err := m.prepareSocketPath(p.id)
	if err != nil {
		return nil, err
	}
	dataDir, err := m.prepareDataDir(p.id)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: prepare data directory: %w", p.id, err)
	}
	var command string
	if spec.Builtin {
		command, err = resolveCommand(spec.Command)
	} else {
		err = validateExternalCommand(spec.Command)
		command = spec.Command
	}
	if err != nil {
		return nil, fmt.Errorf("plugin %q: %w", p.id, err)
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: listen %s: %w", p.id, socketPath, err)
	}
	listenerOpen := true
	closeListener := func() {
		if listenerOpen {
			listenerOpen = false
			_ = ln.Close()
		}
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		closeListener()
		removeSocketFile(socketPath)
		return nil, fmt.Errorf("plugin %q: chmod socket: %w", p.id, err)
	}

	args := make([]string, 0, len(spec.Args)+4)
	args = append(args, spec.Args...)
	args = append(args, "--socket", socketPath, "--data-dir", dataDir)
	cmd := exec.Command(command, args...)
	cmd.Env = m.externalEnv(spec)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	}
	cmd.Stdout = newPluginLogWriter(m.logger, p.id, "stdout")
	cmd.Stderr = newPluginLogWriter(m.logger, p.id, "stderr")
	// 独立进程组：崩溃/超时/关闭时按组终止，避免遗留子进程（如 PTY shell）。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		closeListener()
		removeSocketFile(socketPath)
		return nil, fmt.Errorf("plugin %q: start %q: %w", p.id, command, err)
	}

	run := &pluginRun{
		pluginID:   p.id,
		socketPath: socketPath,
		cmd:        cmd,
		procDone:   make(chan struct{}),
		connDone:   make(chan struct{}),
		downCh:     make(chan *protocol.Error, 1),
	}
	run.ctx, run.cancel = context.WithCancel(p.ctx)
	run.wg.Add(1)
	go func() {
		defer run.wg.Done()
		run.procErr = cmd.Wait()
		close(run.procDone)
	}()

	handshakeTimeout := m.handshakeTimeout()
	deadline := time.Now().Add(handshakeTimeout)

	conn, err := m.acceptPluginConnection(run, ln, deadline, handshakeTimeout)
	if err != nil {
		closeListener()
		m.disposeRun(run)
		return nil, err
	}
	// 插件连接建立后仍保留监听 socket（本宿主不再 Accept 新连接），使 socket
	// 文件在插件存活期间保持 0600 可诊断；清理时关闭监听并删除文件。
	listenerOpen = false
	run.listener = ln
	run.rawConn = conn

	hello, err := m.readHello(run, conn, deadline, handshakeTimeout)
	if err != nil {
		_ = conn.Close()
		m.disposeRun(run)
		return nil, err
	}
	if err := validateHello(spec, hello); err != nil {
		_ = conn.Close()
		m.disposeRun(run)
		return nil, err
	}

	// 校验通过：回 welcome（V=1，可选 limits）。
	limits := rpc.DefaultLimits()
	_ = conn.SetWriteDeadline(deadline)
	welcome := rpc.Message{
		V:    rpc.Version,
		Kind: rpc.KindWelcome,
		Limits: map[string]any{
			"maxHeader":  limits.MaxHeader,
			"maxPayload": limits.MaxPayload,
		},
	}
	if err := rpc.WriteMessage(conn, welcome, nil, limits); err != nil {
		_ = conn.Close()
		m.disposeRun(run)
		return nil, fmt.Errorf("plugin %q: write welcome: %w", p.id, err)
	}
	_ = conn.SetDeadline(time.Time{})

	readyCh := make(chan struct{}, 1)
	run.conn = rpc.NewConn(conn, &pluginHandler{
		host:           m.host,
		pluginID:       p.id,
		ready:          readyCh,
		allowedHostAPI: p.hostAPIAllowed,
		capabilities:   capabilitySet(spec.Capabilities),
	}, limits)
	run.wg.Add(1)
	go func() {
		defer run.wg.Done()
		// 连接生命周期由 Supervisor 通过 Close 控制；不使用 Manager ctx，
		// 以便 Stop 先发 plugin.shutdown 再关闭连接。
		run.connErr = run.conn.Start(context.Background())
		close(run.connDone)
	}()

	// 等待插件 Init 成功后的 plugin.ready notice；只完成握手不能标 healthy，
	// 否则启动/重载后的首批请求可能撞上“plugin is not initialized”。
	readyTimer := time.NewTimer(handshakeTimeout)
	select {
	case <-readyCh:
		readyTimer.Stop()
	case <-run.procDone:
		readyTimer.Stop()
		m.disposeRun(run)
		return nil, fmt.Errorf("plugin %q exited before ready", p.id)
	case <-run.connDone:
		readyTimer.Stop()
		m.disposeRun(run)
		return nil, fmt.Errorf("plugin %q closed the connection before ready", p.id)
	case <-p.ctx.Done():
		readyTimer.Stop()
		m.disposeRun(run)
		return nil, context.Canceled
	case <-readyTimer.C:
		m.disposeRun(run)
		return nil, fmt.Errorf("plugin %q timed out waiting for ready", p.id)
	}
	run.wg.Add(1)
	go m.pingLoop(run)

	return run, nil
}

// acceptPluginConnection 等待插件连接 socket，受握手截止时间、进程退出和
// Manager 停止约束。无论成功失败都会关闭监听（由调用方负责最终 close）。
func (m *Manager) acceptPluginConnection(run *pluginRun, ln net.Listener, deadline time.Time, timeout time.Duration) (net.Conn, error) {
	if ul, ok := ln.(*net.UnixListener); ok {
		_ = ul.SetDeadline(deadline)
	}
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptCh := make(chan acceptResult, 1)
	go func() {
		conn, err := ln.Accept()
		acceptCh <- acceptResult{conn: conn, err: err}
	}()
	closeAndDrain := func() acceptResult {
		_ = ln.Close()
		return <-acceptCh
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		ar := closeAndDrain()
		if ar.conn != nil {
			_ = ar.conn.Close()
		}
		return nil, fmt.Errorf("plugin %q: timed out waiting for local connection after %s", run.pluginID, timeout)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()

	select {
	case ar := <-acceptCh:
		if ar.err != nil {
			return nil, fmt.Errorf("plugin %q: accept local connection: %w", run.pluginID, ar.err)
		}
		return ar.conn, nil
	case <-run.procDone:
		ar := closeAndDrain()
		if ar.conn != nil {
			_ = ar.conn.Close()
		}
		return nil, fmt.Errorf("plugin %q: process exited before connecting (%v)", run.pluginID, run.procErr)
	case <-run.ctx.Done():
		ar := closeAndDrain()
		if ar.conn != nil {
			_ = ar.conn.Close()
		}
		return nil, context.Canceled
	case <-timer.C:
		ar := closeAndDrain()
		if ar.conn != nil {
			_ = ar.conn.Close()
		}
		return nil, fmt.Errorf("plugin %q: timed out waiting for local connection after %s", run.pluginID, timeout)
	}
}

// readHello 在握手截止时间内读取插件 hello；同时响应进程退出和 Manager 停止。
func (m *Manager) readHello(run *pluginRun, conn net.Conn, deadline time.Time, timeout time.Duration) (rpc.Message, error) {
	if err := conn.SetReadDeadline(deadline); err != nil {
		return rpc.Message{}, fmt.Errorf("plugin %q: set handshake deadline: %w", run.pluginID, err)
	}
	type helloResult struct {
		msg rpc.Message
		err error
	}
	helloCh := make(chan helloResult, 1)
	go func() {
		msg, _, err := rpc.ReadMessage(conn, rpc.DefaultLimits())
		helloCh <- helloResult{msg: msg, err: err}
	}()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		_ = conn.Close()
		<-helloCh
		return rpc.Message{}, fmt.Errorf("plugin %q: timed out waiting for hello after %s", run.pluginID, timeout)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()

	abort := func() helloResult {
		_ = conn.Close()
		return <-helloCh
	}

	select {
	case hr := <-helloCh:
		if hr.err != nil {
			var re *rpc.Error
			if errors.As(hr.err, &re) && re != nil {
				// 本地协议层握手失败（如版本不符/坏帧）属于不兼容，禁用而非重试。
				return rpc.Message{}, newIncompatible(
					"plugin %q: local RPC handshake failed: expected protocol version %d: %v",
					run.pluginID, rpc.Version, hr.err)
			}
			return rpc.Message{}, fmt.Errorf("plugin %q: read hello: %w", run.pluginID, hr.err)
		}
		return hr.msg, nil
	case <-run.procDone:
		abort()
		return rpc.Message{}, fmt.Errorf("plugin %q: process exited during handshake (%v)", run.pluginID, run.procErr)
	case <-run.ctx.Done():
		abort()
		return rpc.Message{}, context.Canceled
	case <-timer.C:
		abort()
		return rpc.Message{}, fmt.Errorf("plugin %q: timed out waiting for hello after %s", run.pluginID, timeout)
	}
}

// validateHello 严格校验 hello：pluginId、版本、能力集合（顺序无关，允许
// 多能力）必须与 Spec 完全一致；任何缺失/额外/重复能力都返回
// incompatiblePluginError（禁用插件）。
func validateHello(spec Spec, msg rpc.Message) error {
	if msg.Kind != rpc.KindHello {
		return newIncompatible("plugin %q: expected hello, got kind %q", spec.ID, msg.Kind)
	}
	if msg.V != rpc.Version {
		return newIncompatible("plugin %q: local RPC protocol version mismatch: expected %d, got %d", spec.ID, rpc.Version, msg.V)
	}
	if msg.PluginID != spec.ID {
		return newIncompatible("plugin %q: pluginId mismatch: expected %q, got %q", spec.ID, spec.ID, msg.PluginID)
	}
	if msg.Version != spec.Version {
		return newIncompatible("plugin %q: version mismatch: expected %q, got %q", spec.ID, spec.Version, msg.Version)
	}
	expected := capabilitySet(spec.Capabilities)
	got := make(map[string]bool, len(msg.Capabilities))
	for _, c := range msg.Capabilities {
		if c == "" || got[c] {
			return newIncompatible("plugin %q: capability mismatch: expected %v, got %v", spec.ID, spec.Capabilities, msg.Capabilities)
		}
		got[c] = true
	}
	if len(got) != len(expected) {
		return newIncompatible("plugin %q: capability mismatch: expected %v, got %v", spec.ID, spec.Capabilities, msg.Capabilities)
	}
	for c := range expected {
		if !got[c] {
			return newIncompatible("plugin %q: capability mismatch: expected %v, got %v", spec.ID, spec.Capabilities, msg.Capabilities)
		}
	}
	return nil
}

// waitRun 等待当前运行实例故障、重载请求或 Manager 停止。
// 返回 (cause, reload=false, stopped=false) 表示非预期故障；
// (nil, reload=true, false) 表示有排队的干净重载请求（信号已被消费）；
// (nil, false, true) 表示 Manager 正在停止（正常关闭路径，不触发崩溃 Hook）。
func (m *Manager) waitRun(p *managedPlugin, run *pluginRun) (cause *protocol.Error, reload bool, stopped bool) {
	for {
		select {
		case <-p.ctx.Done():
			return nil, false, true
		case c := <-run.downCh:
			if m.isStopping() {
				return nil, false, true
			}
			return c, false, false
		case <-run.connDone:
			if m.isStopping() {
				return nil, false, true
			}
			return unavailableCause(p.id, "disconnected"), false, false
		case <-run.procDone:
			if m.isStopping() {
				return nil, false, true
			}
			return unavailableCause(p.id, "process_exit"), false, false
		case <-p.reloadCh:
			m.mu.Lock()
			pending := p.reloadReq != nil
			m.mu.Unlock()
			if !pending {
				// 旧的/取消的信号：忽略并继续等待。
				continue
			}
			if m.isStopping() {
				return nil, false, true
			}
			return nil, true, false
		}
	}
}

// pingLoop 周期性调用 plugin.ping（间隔与超时都取 PluginPing）；失败即按插件
// 不健康处理（触发 down → 终止进程组并重启）。
func (m *Manager) pingLoop(run *pluginRun) {
	defer run.wg.Done()
	interval := m.pingTimeout()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-timer.C:
		}
		callCtx, cancel := context.WithTimeout(run.ctx, interval)
		_, err := run.conn.Call(callCtx, "plugin.ping", struct{}{}, nil)
		cancel()
		if err != nil {
			if run.ctx.Err() != nil {
				return
			}
			m.triggerDown(run, unavailableCause(run.pluginID, "ping_timeout"))
			return
		}
		timer.Reset(interval)
	}
}

// disposeRun 清理一个已故障/启动失败的实例：取消 ping、关闭连接、终止进程组
// （SIGTERM → SIGKILL）、回收进程、清理 socket，并等待辅助 goroutine 退出。
func (m *Manager) disposeRun(run *pluginRun) {
	m.unregisterWebApps(run.pluginID)
	run.cancel()
	if run.listener != nil {
		_ = run.listener.Close()
	}
	if run.conn != nil {
		_ = run.conn.Close()
	}
	if run.rawConn != nil {
		_ = run.rawConn.Close()
	}
	grace := m.shutdownTimeout()
	if !run.exited() {
		killProcessGroup(run.cmd, syscall.SIGTERM)
		waitProc(run, grace)
	}
	if !run.exited() {
		killProcessGroup(run.cmd, syscall.SIGKILL)
		waitProc(run, grace)
	}
	// 清理遗留进程组中的子进程（例如 PTY shell），避免孤儿。
	killProcessGroup(run.cmd, syscall.SIGKILL)
	removeSocketFile(run.socketPath)
	run.wg.Wait()
}

// gracefulStopRun 在 Manager 停止时优雅关闭一个运行实例：先发 plugin.shutdown
// （受 PluginShutdown 超时约束），关闭连接，等待进程退出；超时 SIGTERM，
// 再超时 SIGKILL；最后清理 socket 并等待辅助 goroutine 退出。
func (m *Manager) gracefulStopRun(run *pluginRun) {
	m.unregisterWebApps(run.pluginID)
	run.cancel() // 停止 ping
	if run.listener != nil {
		_ = run.listener.Close()
	}
	grace := m.shutdownTimeout()

	if run.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), grace)
		_, err := run.conn.Call(ctx, "plugin.shutdown", struct{}{}, nil)
		cancel()
		if err != nil {
			m.logDebug("plugin shutdown request failed", "pluginId", run.pluginID, "error", err)
			m.recordStopError(fmt.Errorf("plugin %q: shutdown request failed: %w", run.pluginID, err))
		}
		_ = run.conn.Close()
	}
	if run.rawConn != nil {
		_ = run.rawConn.Close()
	}

	if !waitProc(run, grace) {
		killProcessGroup(run.cmd, syscall.SIGTERM)
		if !waitProc(run, grace) {
			killProcessGroup(run.cmd, syscall.SIGKILL)
			if !waitProc(run, grace) {
				m.logError("plugin did not exit after SIGKILL", "pluginId", run.pluginID)
				m.recordStopError(fmt.Errorf("plugin %q: did not exit after SIGKILL", run.pluginID))
			}
		}
	}
	// 清理进程组残留（孤儿 shell 等）。
	killProcessGroup(run.cmd, syscall.SIGKILL)
	removeSocketFile(run.socketPath)
	run.wg.Wait()
}

// run.exited 报告进程 Wait 是否已结束。
func (r *pluginRun) exited() bool {
	select {
	case <-r.procDone:
		return true
	default:
		return false
	}
}

// waitProc 等待进程退出（procDone 关闭）或超时。
func waitProc(run *pluginRun, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-run.procDone:
		return true
	case <-timer.C:
		return false
	}
}

// reloadCause 是干净重载时交给 OnPluginDown 的哨兵原因，便于内核/审计
// 区分正常重载与崩溃（不增加失败计数）。
func reloadCause(pluginID string) *protocol.Error {
	return &protocol.Error{
		Code:      "capability.unavailable",
		Message:   "plugin " + pluginID + " is reloading",
		Retryable: true,
		Details:   map[string]any{"reason": "reload", "pluginId": pluginID},
	}
}

// reloadProtocolError 把重载的新进程启动失败映射为对调用方的明确协议错误；
// 不泄露宿主内部路径/命令细节。
func reloadProtocolError(pluginID string, err error) *protocol.Error {
	var inc *incompatiblePluginError
	if errors.As(err, &inc) {
		return &protocol.Error{
			Code:      "capability.version",
			Message:   "plugin " + pluginID + " reload failed: incompatible plugin",
			Retryable: false,
			Details:   map[string]any{"reason": "reload_incompatible", "pluginId": pluginID},
		}
	}
	return &protocol.Error{
		Code:      "capability.unavailable",
		Message:   "plugin " + pluginID + " reload failed",
		Retryable: true,
		Details:   map[string]any{"reason": "reload_failed", "pluginId": pluginID},
	}
}

// sendReloadResult 向等待中的 RestartPlugin 非阻塞投递结果（result 容量 1）。
func sendReloadResult(req *reloadRequest, err error) {
	if req == nil || req.result == nil {
		return
	}
	select {
	case req.result <- err:
	default:
	}
}

// completeReloadSuccess 清除重载请求并唤醒RestartPlugin（新进程已健康）。
func (m *Manager) completeReloadSuccess(p *managedPlugin) {
	m.mu.Lock()
	req := p.reloadReq
	p.reloadReq = nil
	m.mu.Unlock()
	sendReloadResult(req, nil)
}

// completeReloadFailure 清除重载请求并返回新进程启动失败的错误。
// 调用方已完成正常失败状态更新（markDisabled/recordFailure/markStopped）。
func (m *Manager) completeReloadFailure(p *managedPlugin, err error) {
	m.mu.Lock()
	req := p.reloadReq
	p.reloadReq = nil
	m.mu.Unlock()
	sendReloadResult(req, err)
}

// failPendingReload 在崩溃/停止等路径取消尚未完成的重载请求，并清掉可能
// 残留的信号，避免下一次健康运行误触发旧重载。调用方负责设置插件状态。
func (m *Manager) failPendingReload(p *managedPlugin, msg string) {
	m.mu.Lock()
	req := p.reloadReq
	p.reloadReq = nil
	select {
	case <-p.reloadCh:
	default:
	}
	m.mu.Unlock()
	if req != nil {
		sendReloadResult(req, &protocol.Error{
			Code:      "capability.unavailable",
			Message:   msg,
			Retryable: true,
			Details:   map[string]any{"reason": "reload_canceled", "pluginId": p.id},
		})
	}
}

// clearRun 在清理旧进程后清除运行指针（不改变失败计数/状态；重载继续走
// 自己的状态转换）。
func (m *Manager) clearRun(p *managedPlugin, run *pluginRun) {
	m.mu.Lock()
	if p.run == run {
		p.run = nil
	}
	m.mu.Unlock()
}

// fireHookSync 在重载路径同步调用 OnPluginDown（不持有 Manager 锁），保证
// 内核在启动新进程前清理旧实例/流。回调恐慌被隔离；回调不得调用
// Manager.Stop（会等待监管 goroutine 退出）或重入 RestartPlugin（会返回 busy）。
func (m *Manager) fireHookSync(pluginID string, cause *protocol.Error) {
	m.mu.Lock()
	hook := m.hooks.OnPluginDown
	m.mu.Unlock()
	if hook == nil {
		return
	}
	defer func() { _ = recover() }()
	hook(pluginID, cause)
}

// ---- 状态维护（均在 Manager.mu 下） ----

func (m *Manager) isStopping() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopping
}

func (m *Manager) retryPolicy() RetryPolicy {
	m.mu.Lock()
	defer m.mu.Unlock()
	return normalizeRetryPolicy(m.retry)
}

func (m *Manager) markHealthy(p *managedPlugin, run *pluginRun) {
	m.mu.Lock()
	p.run = run
	p.healthy = true
	p.failed = false
	p.disabled = false
	p.restarting = false
	p.code = ""
	p.errMsg = ""
	p.caps = append([]string(nil), p.spec.Capabilities...)
	m.mu.Unlock()
}

func (m *Manager) markDisabled(p *managedPlugin, msg string) {
	m.mu.Lock()
	p.run = nil
	p.healthy = false
	p.failed = true
	p.disabled = true
	p.restarting = false
	p.code = "capability.version"
	p.errMsg = msg
	p.caps = nil
	m.mu.Unlock()
}

func (m *Manager) markStopped(p *managedPlugin, run *pluginRun) {
	m.mu.Lock()
	if p.run == run {
		p.run = nil
	}
	p.healthy = false
	p.restarting = false
	p.code = "capability.unavailable"
	p.errMsg = "plugin stopped"
	p.caps = nil
	m.mu.Unlock()
}

// markDown 记录一次非预期故障并按窗口统计是否达到失败阈值。
func (m *Manager) markDown(p *managedPlugin, run *pluginRun, cause *protocol.Error) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.run == run {
		p.run = nil
	}
	msg := "plugin became unavailable"
	if cause != nil && cause.Message != "" {
		msg = cause.Message
	}
	return m.recordFailureLocked(p, msg)
}

// recordFailure 记录一次启动失败并按窗口统计是否达到失败阈值。
func (m *Manager) recordFailure(p *managedPlugin, msg string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordFailureLocked(p, msg)
}

// recordFailureLocked 把一次失败加入滑动窗口并更新状态。
// 失败计数只按 FailureWindow 滑出而清除；成功启动不清空历史，避免“启动后立刻
// 崩溃”的循环绕过失败阈值。
func (m *Manager) recordFailureLocked(p *managedPlugin, msg string) bool {
	policy := normalizeRetryPolicy(m.retry)
	now := time.Now()
	cutoff := now.Add(-policy.FailureWindow)
	kept := p.failures[:0]
	for _, t := range p.failures {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	p.failures = append(kept, now)
	p.failed = len(p.failures) >= policy.MaxFailures
	p.healthy = false
	p.restarting = !p.failed
	p.code = "capability.unavailable"
	p.errMsg = msg
	p.caps = nil
	return p.failed
}

// fireHook 异步调用 OnPluginDown（不持有 Manager 锁）。
func (m *Manager) fireHook(pluginID string, cause *protocol.Error) {
	m.mu.Lock()
	hook := m.hooks.OnPluginDown
	m.mu.Unlock()
	if hook == nil {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		hook(pluginID, cause)
	}()
}

// ---- 退避 ----

func normalizeRetryPolicy(p RetryPolicy) RetryPolicy {
	d := DefaultRetryPolicy()
	if p.InitialBackoff > 0 {
		d.InitialBackoff = p.InitialBackoff
	}
	if p.MaxBackoff > 0 {
		d.MaxBackoff = p.MaxBackoff
	}
	if p.FailureWindow > 0 {
		d.FailureWindow = p.FailureWindow
	}
	if p.MaxFailures > 0 {
		d.MaxFailures = p.MaxFailures
	}
	// Jitter 为 0 表示不抖动（默认策略自带 0.1）；负数非法，按 0 处理。
	if p.Jitter < 0 {
		d.Jitter = 0
	} else {
		d.Jitter = p.Jitter
	}
	if d.Jitter > 1 {
		d.Jitter = 1
	}
	if d.MaxBackoff < d.InitialBackoff {
		d.MaxBackoff = d.InitialBackoff
	}
	return d
}

func nextBackoff(current time.Duration, policy RetryPolicy) time.Duration {
	if current <= 0 {
		current = policy.InitialBackoff
	}
	next := current * 2
	if next <= 0 || next > policy.MaxBackoff {
		next = policy.MaxBackoff
	}
	return next
}

func backoffWithJitter(base time.Duration, policy RetryPolicy) time.Duration {
	if base <= 0 {
		base = policy.InitialBackoff
	}
	if policy.Jitter > 0 {
		factor := 1 + policy.Jitter*(rand.Float64()*2-1)
		if adjusted := time.Duration(float64(base) * factor); adjusted > 0 {
			base = adjusted
		}
	}
	if base > policy.MaxBackoff {
		base = policy.MaxBackoff
	}
	return base
}

// sleep 等待 d 或 Manager 停止。
func (m *Manager) sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (m *Manager) sleep(d time.Duration) bool {
	if d <= 0 {
		select {
		case <-m.ctx.Done():
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-m.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// unavailableCause 构造内核可识别的能力不可用错误（含 reason 细节）。
func unavailableCause(pluginID, reason string) *protocol.Error {
	detail := "plugin " + pluginID + " is unavailable"
	switch reason {
	case "ping_timeout":
		detail += ": health check timed out"
	case "process_exit":
		detail += ": process exited"
	case "timeout":
		detail += ": stream apply timed out"
	case "apply_timeout":
		detail += ": stream apply timed out"
	default:
		detail += ": local connection closed"
	}
	return &protocol.Error{
		Code:      "capability.unavailable",
		Message:   detail,
		Retryable: true,
		Details:   map[string]any{"reason": reason, "pluginId": pluginID},
	}
}

// ---- 超时/开关读取 ----

func (m *Manager) handshakeTimeout() time.Duration {
	if m.cfg != nil && m.cfg.Timeouts.PluginHandshake > 0 {
		return m.cfg.Timeouts.PluginHandshake
	}
	return defaultHandshakeTimeout
}

func (m *Manager) shutdownTimeout() time.Duration {
	if m.cfg != nil && m.cfg.Timeouts.PluginShutdown > 0 {
		return m.cfg.Timeouts.PluginShutdown
	}
	return defaultShutdownTimeout
}

func (m *Manager) pingTimeout() time.Duration {
	if m.cfg != nil && m.cfg.Timeouts.PluginPing > 0 {
		return m.cfg.Timeouts.PluginPing
	}
	return defaultPingTimeout
}

func (m *Manager) applyTimeout() time.Duration {
	if m.cfg != nil {
		if m.cfg.Limits.PluginApplyTimeout > 0 {
			return m.cfg.Limits.PluginApplyTimeout
		}
		if m.cfg.Timeouts.ControlRequest > 0 {
			return m.cfg.Timeouts.ControlRequest
		}
	}
	return defaultApplyTimeout
}

// ---- 日志辅助 ----

func (m *Manager) logDebug(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Debug(msg, args...)
	}
}

func (m *Manager) logWarn(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Warn(msg, args...)
	}
}

func (m *Manager) logError(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Error(msg, args...)
	}
}

// SetBuiltinEnabled enables or disables a managed built-in plugin. Before
// Start it only records the desired state; after Start it performs the process
// transition. Non-managed builtins are rejected. The manager owns no persisted
// state here; pluginmgr persists the successful managed-builtin state.
func (m *Manager) SetBuiltinEnabled(ctx context.Context, pluginID string, enabled bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	m.mu.Lock()
	spec, ok := m.specForBuiltinLocked(pluginID)
	if !ok || !spec.Managed {
		m.mu.Unlock()
		return protocol.NewError("protocol.unsupported", "pluginhost: builtin is not managed", false)
	}
	m.builtinDesired[pluginID] = enabled
	started := m.started
	stopping := m.stopping || m.stopDone != nil
	p := m.plugins[pluginID]
	m.mu.Unlock()
	if !started || stopping {
		if !started {
			return nil
		}
		return protocol.NewError("capability.unavailable", "pluginhost: manager is stopping", true)
	}
	if !enabled {
		return m.disableBuiltin(ctx, pluginID, p)
	}
	return m.enableBuiltin(ctx, pluginID, spec, p)
}

func (m *Manager) specForBuiltinLocked(pluginID string) (Spec, bool) {
	if p := m.plugins[pluginID]; p != nil {
		return p.spec, true
	}
	if m.cfg != nil {
		if cs, ok := m.cfg.Plugins[pluginID]; ok {
			if cs.ID == "" {
				cs.ID = pluginID
			}
			return specFromConfig(cs), true
		}
	}
	return Spec{}, false
}

func (m *Manager) disableBuiltin(ctx context.Context, pluginID string, p *managedPlugin) error {
	if p == nil {
		return nil
	}
	// Cancel the supervisor (if any) and wait for graceful cleanup. A
	// pre-start-disabled placeholder has an already-closed superDone.
	p.cancel()
	select {
	case <-p.superDone:
	case <-ctx.Done():
		return ctx.Err()
	case <-m.ctx.Done():
		return protocol.NewError("capability.unavailable", "pluginhost: manager is stopping", true)
	}
	m.mu.Lock()
	if cur := m.plugins[pluginID]; cur == p {
		p.healthy = false
		p.failed = false
		p.restarting = false
		p.disabled = true
		p.run = nil
		p.code = "capability.unavailable"
		p.errMsg = "plugin disabled"
		p.caps = nil
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) enableBuiltin(ctx context.Context, pluginID string, spec Spec, p *managedPlugin) error {
	m.mu.Lock()
	healthy := p != nil && p.healthy && !p.disabled && !p.failed && p.run != nil
	if healthy {
		m.mu.Unlock()
		return nil
	}
	if p != nil {
		// Stop any residual supervisor/process before replacing the managed
		// instance. A failed grant is retried with a fresh process.
		p.cancel()
	}
	m.mu.Unlock()
	if p != nil {
		select {
		case <-p.superDone:
		case <-ctx.Done():
			return ctx.Err()
		case <-m.ctx.Done():
			return protocol.NewError("capability.unavailable", "pluginhost: manager is stopping", true)
		}
	}
	m.mu.Lock()
	if m.stopping || m.stopDone != nil {
		m.mu.Unlock()
		return protocol.NewError("capability.unavailable", "pluginhost: manager stopping", true)
	}
	np := m.newManagedPlugin(spec, nil)
	m.plugins[pluginID] = np
	m.wg.Add(1)
	go m.supervise(np)
	m.mu.Unlock()
	if err := m.waitFirstStarted(ctx, np); err != nil {
		return err
	}
	return m.pluginStartStateError(pluginID)
}
