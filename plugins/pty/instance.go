package pty

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"sort"
	"sync"
	"syscall"
	"time"

	creackpty "github.com/creack/pty"

	"platform/pkg/pluginkit"
)

type instState int

const (
	stateStarting instState = iota
	stateRunning
	stateStopping
	stateExited
	stateStopped
)

type termKind int

const (
	termNatural termKind = iota
	termStop
	termRead
)

// naturalDrainTimeout 是自然退出后等待输出泵排空 PTY 缓冲的上限。
// 正常情况下 slave 关闭后 pump 立即返回；只有逃逸进程仍持有 slave 或
// 客户端长期不确认输出时才会等到上限。
var naturalDrainTimeout = 5 * time.Second

// outputStream 是一条已注册到实例广播集合的输出流。所有对同一流的
// host.StreamWrite（reset/delta/end）都在 os.mu 下串行；closed 置位后不再写入。
type outputStream struct {
	id     string
	mu     sync.Mutex
	closed bool
}

// inputBinding 把一个 pty.input 流映射到其所属实例。
type inputBinding struct {
	inst *instance
}

// instance 是一个 PTY + shell 进程组。字段分两类：
//   - 创建后不可变的 id/cwd/createdAtMs/cmd/pid/ptmx/通道；
//   - 受 plugin.mu 保护的 state/cols/rows/outputs 及终止元数据。
type instance struct {
	id          string
	workspaceID string
	cwd         string
	createdAtMs int64
	cmd         *exec.Cmd
	pid         int
	ptmx        *os.File

	waitCh     chan error
	termCh     chan termKind
	done       chan struct{}
	pumpDone   chan struct{}
	pumpCtx    context.Context
	pumpCancel context.CancelFunc
	// inputMu 串行化同一实例所有 View 的输入写入，保证单个 Apply 帧的字节不被
	// 其它并发 Apply 交错（帧内完整写入，不解析字节）。
	inputMu sync.Mutex

	// outMu 串行化“PTY 输出 → VT 屏幕模型 → 当前输出流集合”和 attach 的
	// “读取快照 → 登记新流”：pump 在同一锁内更新 VT 并复制输出流集合，
	// attach 在同一锁内取快照并登记新 outputStream；新流自己的 mu 在首帧
	// 写入前保持锁定，确保后续 delta 排在 snapshot/reset 之后。持锁期间
	// 不执行 host.StreamWrite 等阻塞调用。
	outMu sync.Mutex
	// screen 是 P1 可选的有界 VT 可见屏幕模型；只用于 attach 快照恢复，
	// 不是终端领域状态权威。所有访问必须在 outMu 下。
	screen *terminalScreen

	// 以下字段受 plugin.mu 保护。
	state          instState
	cols, rows     int
	outputs        map[string]*outputStream
	terminating    bool
	termKind       termKind
	readIOErr      bool
	ptyExitPayload []byte
	exitError      *pluginkit.Error
	graceTimer     *time.Timer
	removed        bool
	unregisterDone bool
}

func newInstanceID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "pty-" + hex.EncodeToString(b[:]), nil
}

// opCreate 实现 pty.v1/create。参数校验在获取创建名额之前完成；host 调用与
// shell 启动期间不持 plugin.mu。
func (p *plugin) opCreate(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	cols, _, sizeErr := dimension(req.Params, "cols", false, defaultCols)
	if sizeErr != nil {
		return pluginkit.Result{}, sizeErr
	}
	rows, _, sizeErr := dimension(req.Params, "rows", false, defaultRows)
	if sizeErr != nil {
		return pluginkit.Result{}, sizeErr
	}
	rawCwd, cwdErr := cwdParam(req.Params)
	if cwdErr != nil {
		return pluginkit.Result{}, cwdErr
	}

	p.mu.Lock()
	initialized := p.initialized
	aware := p.workspaceAware
	workspaceHost := p.workspaceHost
	wsID := req.WorkspaceID
	root := p.workspaceRoot
	if initialized && aware {
		if wsID == "" {
			wsID = p.defaultWorkspaceID
		}
		ws, ok := p.workspaces[wsID]
		if wsID == "" || !ok {
			p.mu.Unlock()
			return pluginkit.Result{}, errPermissionDenied()
		}
		root = ws.root
	} else if initialized && wsID != "" {
		// Legacy single-root hosts have no workspace identity; never let a
		// client label a terminal with a workspace the host does not support.
		p.mu.Unlock()
		return pluginkit.Result{}, errPermissionDenied()
	}
	p.mu.Unlock()
	if !initialized {
		return pluginkit.Result{}, errInternal("pty: plugin is not initialized")
	}
	relCwd, absCwd, err := resolveCwd(root, rawCwd)
	if err != nil {
		return pluginkit.Result{}, err
	}

	p.mu.Lock()
	if !p.initialized {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	if p.instanceCountLocked() >= maxInstances {
		p.mu.Unlock()
		return pluginkit.Result{}, errLimitExceeded()
	}
	p.creating++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.creating--
		p.cond.Broadcast()
		p.mu.Unlock()
	}()

	id, idErr := newInstanceID()
	if idErr != nil {
		return pluginkit.Result{}, errInternal("pty: failed to allocate instance id")
	}
	createdAtMs := clockNow().UnixMilli()

	cmd := exec.Command(shellPath())
	cmd.Env = shellEnv()
	cmd.Dir = absCwd
	ptmx, startErr := creackpty.StartWithSize(cmd, &creackpty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
	})
	if startErr != nil {
		return pluginkit.Result{}, errSpawnFailed()
	}

	pumpCtx, pumpCancel := context.WithCancel(p.broadcastCtx)
	inst := &instance{
		id:          id,
		workspaceID: wsID,
		cwd:         relCwd,
		createdAtMs: createdAtMs,
		cmd:         cmd,
		pid:         cmd.Process.Pid,
		ptmx:        ptmx,
		waitCh:      make(chan error, 1),
		termCh:      make(chan termKind, 1),
		done:        make(chan struct{}),
		pumpDone:    make(chan struct{}),
		pumpCtx:     pumpCtx,
		pumpCancel:  pumpCancel,
		state:       stateStarting,
		cols:        cols,
		rows:        rows,
		screen:      newTerminalScreen(cols, rows),
		outputs:     make(map[string]*outputStream),
	}

	var regErr error
	if aware {
		if workspaceHost == nil {
			regErr = errInternal("pty: workspace host is not available")
		} else {
			regErr = workspaceHost.InstanceRegisterInWorkspace(ctx, pluginCapability, id, wsID)
		}
	} else {
		regErr = p.host.InstanceRegister(ctx, pluginCapability, id)
	}
	if regErr != nil {
		p.discardSpawned(inst)
		return pluginkit.Result{}, hostError(regErr, "internal", "pty: failed to register terminal instance", false)
	}

	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		p.discardSpawned(inst)
		p.unregisterWithTimeout(inst)
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	inst.state = stateRunning
	p.instances[id] = inst
	// 在锁内快照 create 结果，避免返回前与并发 attach/resize 改尺寸发生数据竞争。
	createResult := instanceResult(inst)
	p.mu.Unlock()

	// 输出泵/退出回收 goroutine 在返回 create 结果前启动，但 create 不等待它们，
	// 也不会被它们阻塞。wait 结果通过带缓冲 channel 交给管理 goroutine 回收。
	// 所有 goroutine 计入 p.wg，Shutdown 会等待它们完全退出。
	p.wg.Add(3)
	go func() {
		defer p.wg.Done()
		inst.waitCh <- cmd.Wait()
	}()
	go func() {
		defer p.wg.Done()
		p.pump(inst)
	}()
	go func() {
		defer p.wg.Done()
		p.manage(inst)
	}()

	return pluginkit.Result{Result: createResult}, nil
}

// discardSpawned 终止并回收一个尚未交给管理 goroutine 的 shell（注册失败或
// 插件关闭路径）。调用方不得已经启动 cmd.Wait 的 goroutine。
func (p *plugin) discardSpawned(inst *instance) {
	if inst == nil {
		return
	}
	if inst.pumpCancel != nil {
		inst.pumpCancel()
	}
	signalSession(inst.pid, syscall.SIGKILL)
	if inst.cmd != nil {
		_ = inst.cmd.Wait()
	}
	if inst.ptmx != nil {
		_ = inst.ptmx.Close()
	}
}

func (p *plugin) unregisterWithTimeout(inst *instance) {
	base := p.baseCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, hostUnregisterTimeout)
	defer cancel()
	_ = p.unregisterOnce(inst, ctx)
}

// instanceCountLocked 统计占用名额的实例：正在创建、运行中、终止中。
// exited/stopped 的宽限元数据不占名额。
func (p *plugin) instanceCountLocked() int {
	n := p.creating
	for _, inst := range p.instances {
		if inst.state == stateRunning || inst.state == stateStopping {
			n++
		}
	}
	return n
}

func instanceResult(inst *instance) map[string]any {
	return map[string]any{
		"instanceId":  inst.id,
		"workspaceId": inst.workspaceID,
		"state":       "running",
		"cwd":         inst.cwd,
		"cols":        inst.cols,
		"rows":        inst.rows,
		"createdAtMs": inst.createdAtMs,
	}
}

// opList 只返回 running 实例，按 createdAtMs 升序、同时间按 instanceId 升序。
func (p *plugin) opList() (pluginkit.Result, error) {
	p.mu.Lock()
	if !p.initialized {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	running := make([]*instance, 0, len(p.instances))
	for _, inst := range p.instances {
		if inst.state == stateRunning {
			running = append(running, inst)
		}
	}
	sort.Slice(running, func(i, j int) bool {
		if running[i].createdAtMs != running[j].createdAtMs {
			return running[i].createdAtMs < running[j].createdAtMs
		}
		return running[i].id < running[j].id
	})
	views := make([]map[string]any, 0, len(running))
	for _, inst := range running {
		views = append(views, instanceResult(inst))
	}
	p.mu.Unlock()
	return pluginkit.Result{Result: map[string]any{"instances": views}}, nil
}

func parseAttachSizes(params map[string]any) (*int, *int, *pluginkit.Error) {
	var cols, rows *int
	if _, ok := params["cols"]; ok {
		v, _, err := dimension(params, "cols", true, 0)
		if err != nil {
			return nil, nil, err
		}
		cols = &v
	}
	if _, ok := params["rows"]; ok {
		v, _, err := dimension(params, "rows", true, 0)
		if err != nil {
			return nil, nil, err
		}
		rows = &v
	}
	return cols, rows, nil
}

func streamDescriptor(streamID, direction, content string) map[string]any {
	return map[string]any{
		"streamId":  streamID,
		"direction": direction,
		"content":   content,
		"ack":       ackCumulative,
	}
}

// opAttach 为一个新 View 打开一对新流。输出流的首帧固定是 reset；在 reset
// 完成并重新确认实例仍 running 之前，流不会进入广播集合。
func (p *plugin) opAttach(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	p.mu.Lock()
	if !p.initialized {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	inst := p.instances[req.InstanceID]
	if inst == nil {
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	switch inst.state {
	case stateRunning:
		// 继续。
	case stateStopping, stateExited, stateStopped:
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceStopped()
	default:
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	p.mu.Unlock()

	colsOpt, rowsOpt, sizeErr := parseAttachSizes(req.Params)
	if sizeErr != nil {
		return pluginkit.Result{}, sizeErr
	}
	restoreSnapshot := attachRestoreSnapshot(req.Params)

	outID, err := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability:     pluginCapability,
		InstanceID:     req.InstanceID,
		Direction:      dirServerToClient,
		Content:        contentOutput,
		RetentionBytes: outputRetentionBytes,
	})
	if err != nil {
		return pluginkit.Result{}, hostError(err, "internal", "pty: failed to open output stream", false)
	}
	inID, err := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability: pluginCapability,
		InstanceID: req.InstanceID,
		Direction:  dirClientToServer,
		Content:    contentInput,
	})
	if err != nil {
		p.endAbandonedOutput(outID, nil, nil)
		return pluginkit.Result{}, hostError(err, "internal", "pty: failed to open input stream", false)
	}

	os := &outputStream{id: outID}

	// Serialize VT snapshot capture, output-stream registration and pump
	// updates with instance.outMu. The new stream's own mutex stays locked
	// until its first frame is written, so any pump delta for later chunks
	// queues behind snapshot/reset instead of racing ahead of it.
	inst.outMu.Lock()
	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		inst.outMu.Unlock()
		p.endAbandonedOutput(outID, marshalExitPayload("stopped", ptyExitInfo{}), nil)
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	if p.instances[req.InstanceID] != inst {
		p.mu.Unlock()
		inst.outMu.Unlock()
		p.endAbandonedOutput(outID, marshalExitPayload("stopped", ptyExitInfo{}), nil)
		return pluginkit.Result{}, errInstanceNotFound()
	}
	if inst.state != stateRunning {
		state := inst.state
		payload, endErr := p.abandonedEndLocked(inst)
		p.mu.Unlock()
		inst.outMu.Unlock()
		p.endAbandonedOutput(outID, payload, endErr)
		if state == stateStopping || state == stateExited || state == stateStopped {
			return pluginkit.Result{}, errInstanceStopped()
		}
		return pluginkit.Result{}, errInstanceNotFound()
	}

	newCols, newRows := inst.cols, inst.rows
	if colsOpt != nil {
		newCols = *colsOpt
	}
	if rowsOpt != nil {
		newRows = *rowsOpt
	}
	if newCols != inst.cols || newRows != inst.rows {
		if err := creackpty.Setsize(inst.ptmx, &creackpty.Winsize{
			Rows: uint16(newRows),
			Cols: uint16(newCols),
		}); err != nil {
			p.mu.Unlock()
			inst.outMu.Unlock()
			p.endAbandonedOutput(outID, marshalExitPayload("stopped", ptyExitInfo{}), nil)
			return pluginkit.Result{}, errPTYIO("pty: failed to apply terminal size")
		}
		inst.cols, inst.rows = newCols, newRows
		if inst.screen != nil {
			inst.screen.resize(newCols, newRows)
		}
	}

	// Lock the new stream before it becomes visible to pump, then register it.
	os.mu.Lock()
	inst.outputs[outID] = os
	p.inputs[inID] = &inputBinding{inst: inst}
	resultCols, resultRows := inst.cols, inst.rows
	p.mu.Unlock()

	firstMode := modeReset
	var firstPayload []byte
	if restoreSnapshot && inst.screen != nil {
		if snap, ok := inst.screen.snapshot(maxSnapshotBytes); ok {
			firstMode = modeSnapshot
			firstPayload = snap
		}
	}
	inst.outMu.Unlock()

	if _, err := p.host.StreamWrite(ctx, pluginkit.WriteRequest{
		StreamID: outID,
		Mode:     firstMode,
		Content:  contentOutput,
		Payload:  firstPayload,
	}); err != nil {
		os.closed = true
		p.mu.Lock()
		if cur, ok := inst.outputs[outID]; ok && cur == os {
			delete(inst.outputs, outID)
		}
		if b := p.inputs[inID]; b != nil && b.inst == inst {
			delete(p.inputs, inID)
		}
		p.mu.Unlock()
		os.mu.Unlock()
		p.endAbandonedOutput(outID, marshalExitPayload("stopped", ptyExitInfo{}), nil)
		return pluginkit.Result{}, hostError(err, "internal", "pty: failed to initialize output stream", false)
	}
	os.mu.Unlock()

	return pluginkit.Result{Result: map[string]any{
		"cols": resultCols,
		"rows": resultRows,
		"streams": map[string]any{
			"output": streamDescriptor(outID, string(dirServerToClient), contentOutput),
			"input":  streamDescriptor(inID, string(dirClientToServer), contentInput),
		},
	}}, nil
}

// attachRestoreSnapshot reports whether the caller explicitly asked for a
// visible-screen snapshot. Missing or unknown values keep P0 default "live"
// (reset first frame) behavior.
func attachRestoreSnapshot(params map[string]any) bool {
	if params == nil {
		return false
	}
	v, ok := params["restore"]
	if !ok {
		return false
	}
	s, ok := v.(string)
	return ok && s == "snapshot"
}

// abandonedEndLocked 返回给 attach 中未能登记的输出流收尾用的 pty.exit
// payload；调用方不得持锁执行 host 调用。
func (p *plugin) abandonedEndLocked(inst *instance) ([]byte, *pluginkit.Error) {
	if inst != nil && len(inst.ptyExitPayload) > 0 {
		return inst.ptyExitPayload, inst.exitError
	}
	reason := "stopped"
	if inst != nil && inst.state == stateExited {
		reason = "exited"
	}
	return marshalExitPayload(reason, ptyExitInfo{}), nil
}

// endAbandonedOutput 结束一条从未登记到实例广播集合的输出流（attach 失败后的
// 清理）。Host API 没有单独的 stream close 方法，只能尽力写 end。
func (p *plugin) endAbandonedOutput(streamID string, payload []byte, endErr *pluginkit.Error) {
	if streamID == "" || p.host == nil {
		return
	}
	base := p.baseCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, cleanupWriteTimeout)
	defer cancel()
	_, _ = p.host.StreamWrite(ctx, pluginkit.WriteRequest{
		StreamID: streamID,
		Mode:     modeEnd,
		Content:  contentExit,
		Payload:  payload,
		Error:    endErr,
	})
}

// opResize 设置实例的行列数并触发 PTY 窗口变化通知（SIGWINCH）。操作幂等。
func (p *plugin) opResize(req pluginkit.Request) (pluginkit.Result, error) {
	p.mu.Lock()
	if !p.initialized {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	inst := p.instances[req.InstanceID]
	if inst == nil {
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	switch inst.state {
	case stateRunning:
		// 继续。
	case stateStopping, stateExited, stateStopped:
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceStopped()
	default:
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	p.mu.Unlock()

	cols, _, colsErr := dimension(req.Params, "cols", true, 0)
	if colsErr != nil {
		return pluginkit.Result{}, colsErr
	}
	rows, _, rowsErr := dimension(req.Params, "rows", true, 0)
	if rowsErr != nil {
		return pluginkit.Result{}, rowsErr
	}

	inst.outMu.Lock()
	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		inst.outMu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	if p.instances[req.InstanceID] != inst {
		p.mu.Unlock()
		inst.outMu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	if inst.state != stateRunning {
		state := inst.state
		p.mu.Unlock()
		inst.outMu.Unlock()
		if state == stateStopping || state == stateExited || state == stateStopped {
			return pluginkit.Result{}, errInstanceStopped()
		}
		return pluginkit.Result{}, errInstanceNotFound()
	}
	if err := creackpty.Setsize(inst.ptmx, &creackpty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
	}); err != nil {
		p.mu.Unlock()
		inst.outMu.Unlock()
		return pluginkit.Result{}, errPTYIO("pty: failed to resize terminal")
	}
	inst.cols, inst.rows = cols, rows
	if inst.screen != nil {
		inst.screen.resize(cols, rows)
	}
	p.mu.Unlock()
	inst.outMu.Unlock()

	return pluginkit.Result{Result: map[string]any{"cols": cols, "rows": rows}}, nil
}

// opStop 显式终止实例：终止整个 shell session/进程组、回收进程、关闭 PTY
// master，并由管理 goroutine 向已附着输出流写 pty.exit end 帧、进入宽限期。
func (p *plugin) opStop(req pluginkit.Request) (pluginkit.Result, error) {
	p.mu.Lock()
	if !p.initialized {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is not initialized")
	}
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("pty: plugin is shutting down")
	}
	inst := p.instances[req.InstanceID]
	if inst == nil {
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	switch inst.state {
	case stateRunning:
		p.requestStopLocked(inst)
		p.mu.Unlock()
		<-inst.done
	case stateStopping:
		// 若实例正处于自然退出的输出排空窗口，取消泵写入以解除慢流背压，
		// 让 stop 能像其它终止路径一样完成；end 原因仍由 manage 捕获的
		// termNatural 决定。
		if inst.termKind == termNatural && inst.pumpCancel != nil {
			inst.pumpCancel()
		}
		p.mu.Unlock()
		<-inst.done
	case stateExited, stateStopped:
		p.mu.Unlock()
	default:
		p.mu.Unlock()
		return pluginkit.Result{}, errInstanceNotFound()
	}
	return pluginkit.Result{Result: map[string]any{"stopped": true}}, nil
}

// requestStopLocked 原子地从 running 转入 stopping 并唤醒管理 goroutine。
// 调用方必须持有 plugin.mu。
func (p *plugin) requestStopLocked(inst *instance) {
	if inst.state != stateRunning {
		return
	}
	inst.state = stateStopping
	inst.terminating = true
	inst.termKind = termStop
	select {
	case inst.termCh <- termStop:
	default:
	}
}

// acceptOutputLocked 报告输出泵在当前状态下是否仍应把读到的数据写成 delta。
// 自然退出（termNatural）时 shell 已退出，但 PTY 缓冲里可能还有尚未被读取的
// 输出；manage 会保持 stateStopping/termNatural 直到 pump 排空，再写 pty.exit
// end。stop、shutdown 与 PTY 读错误路径不再接受新输出。
// 调用方必须持有 p.mu。
func (p *plugin) acceptOutputLocked(inst *instance) bool {
	if p.shuttingDown {
		return false
	}
	if inst.state == stateRunning {
		return true
	}
	return inst.state == stateStopping && inst.terminating && inst.termKind == termNatural
}

// pump 是每个实例唯一的 PTY 读取/输出广播 goroutine。读取块固定不超过 32 KiB
// （协议 maxPayload 为 64 KiB）。广播时不持 plugin.mu；每个输出流由自己的
// mutex 串行化写入。没有输出流时继续读取并丢弃，避免无 View 时阻塞 shell。
func (p *plugin) pump(inst *instance) {
	defer close(inst.pumpDone)
	buf := make([]byte, outputReadChunk)
	for {
		n, err := inst.ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			// Apply the chunk to the optional VT model and snapshot the
			// current output set atomically. attach holds the same outMu while
			// taking a snapshot and registering its new stream, so a new View
			// sees every chunk before its snapshot exactly once via the
			// snapshot, and every later chunk via deltas.
			inst.outMu.Lock()
			p.mu.Lock()
			running := p.acceptOutputLocked(inst)
			var outs []*outputStream
			if running {
				if inst.screen != nil {
					inst.screen.write(chunk)
				}
				outs = make([]*outputStream, 0, len(inst.outputs))
				for _, o := range inst.outputs {
					outs = append(outs, o)
				}
			}
			p.mu.Unlock()
			inst.outMu.Unlock()
			if !running {
				return
			}
			for _, o := range outs {
				p.writeDelta(inst, o, chunk)
			}
		}
		if err != nil {
			fatal := !isHangupError(err)
			p.triggerReadExit(inst, fatal)
			return
		}
	}
}

func isHangupError(err error) bool {
	// Linux PTY master 在 slave 全部关闭（shell 退出）时通常返回 EIO；
	// 某些平台返回 EOF。其余读错误视为 pty.io（end 帧带 error）。
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.EIO)
}

func (p *plugin) triggerReadExit(inst *instance, fatal bool) {
	p.mu.Lock()
	if inst.state == stateRunning {
		inst.state = stateStopping
		inst.terminating = true
		inst.termKind = termRead
		inst.readIOErr = fatal
		select {
		case inst.termCh <- termRead:
		default:
		}
	}
	p.mu.Unlock()
}

func (p *plugin) writeDelta(inst *instance, o *outputStream, chunk []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	p.mu.Lock()
	running := p.acceptOutputLocked(inst)
	p.mu.Unlock()
	if !running {
		return
	}
	if _, err := p.host.StreamWrite(inst.pumpCtx, pluginkit.WriteRequest{
		StreamID: o.id,
		Mode:     modeDelta,
		Content:  contentOutput,
		Payload:  chunk,
	}); err != nil {
		p.mu.Lock()
		term := p.shuttingDown || inst.state != stateRunning
		p.mu.Unlock()
		if term {
			// 终止/关闭时取消泵写入以解除背压阻塞；把流留给收尾流程写 end。
			return
		}
		o.closed = true
		p.removeOutput(inst, o.id, o)
	}
}

func (p *plugin) removeOutput(inst *instance, id string, o *outputStream) {
	p.mu.Lock()
	if cur, ok := inst.outputs[id]; ok && cur == o {
		delete(inst.outputs, id)
	}
	p.mu.Unlock()
}

// manage 是每个实例唯一的终止/回收协调 goroutine：等待自然退出、stop 或 PTY
// 读结束触发，终止进程组、发送 end 帧、安排宽限期注销。不持 plugin.mu 做任何
// 阻塞调用。
func (p *plugin) manage(inst *instance) {
	defer close(inst.done)

	var (
		waitErr error
		reaped  bool
		kind    termKind
	)
	select {
	case waitErr = <-inst.waitCh:
		reaped = true
		p.mu.Lock()
		if inst.state == stateRunning {
			inst.state = stateStopping
			inst.terminating = true
			inst.termKind = termNatural
		}
		kind = inst.termKind
		p.mu.Unlock()
	case k := <-inst.termCh:
		p.mu.Lock()
		if inst.state == stateRunning {
			inst.state = stateStopping
			inst.terminating = true
			inst.termKind = k
		}
		kind = inst.termKind
		p.mu.Unlock()
	}
	// 终止已确定：自然退出时先不取消输出泵的写入上下文，它还要把 PTY
	// 缓冲里已经产生的尾部输出送完（见 acceptOutputLocked）。stop、读错误
	// 与 shutdown 仍立即取消，以解除慢流背压并尽快收尾。
	if kind != termNatural && inst.pumpCancel != nil {
		inst.pumpCancel()
	}
	if !reaped {
		select {
		case waitErr = <-inst.waitCh:
			reaped = true
		default:
		}
	}
	if !reaped {
		// 交互式 shell 常忽略 SIGTERM；先发 SIGHUP（终端挂断）与 SIGTERM，
		// 超过宽限期仍未退出则 SIGKILL。
		signalSession(inst.pid, syscall.SIGHUP)
		signalSession(inst.pid, syscall.SIGTERM)
		timer := time.NewTimer(terminateGrace)
		select {
		case waitErr = <-inst.waitCh:
			reaped = true
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
			signalSession(inst.pid, syscall.SIGKILL)
			waitErr = <-inst.waitCh
			reaped = true
		}
	}
	// shell 已被回收；清理同一 session 内可能残留的后台/前台子进程，避免孤儿。
	signalSession(inst.pid, syscall.SIGKILL)
	info := exitInfoFromWait(waitErr)

	// 自然退出：先等输出泵把 PTY 缓冲排空并在 slave 全部关闭后自然退出，再
	// 更新最终状态并写 pty.exit。否则 shell 刚打印完就退出时，管理协程可能
	// 抢先置 stateStopping，pump 会把已经产生的尾部输出当作非 running 丢掉。
	// 等待有上限：异常环境（逃逸进程仍持有 slave 或客户端长期不确认输出）下
	// 取消泵写入并关闭 master，保证实例收尾和 Shutdown 不被永久拖住。
	if kind == termNatural {
		timer := time.NewTimer(naturalDrainTimeout)
		select {
		case <-inst.pumpDone:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
			if inst.pumpCancel != nil {
				inst.pumpCancel()
			}
			if inst.ptmx != nil {
				_ = inst.ptmx.Close()
			}
			<-inst.pumpDone
		}
		p.mu.Lock()
		if inst.pumpCancel != nil {
			inst.pumpCancel()
		}
		p.mu.Unlock()
	}

	p.mu.Lock()
	finalState := stateExited
	reason := "exited"
	if kind == termStop {
		finalState = stateStopped
		reason = "stopped"
	}
	var endErr *pluginkit.Error
	if kind == termRead && inst.readIOErr {
		endErr = errPTYIO("")
	}
	payload := marshalExitPayload(reason, info)
	outs := make([]*outputStream, 0, len(inst.outputs))
	for id, o := range inst.outputs {
		outs = append(outs, o)
		delete(inst.outputs, id)
	}
	inst.ptyExitPayload = payload
	inst.exitError = endErr
	inst.state = finalState
	endCtx := p.endCtx
	if p.shuttingDown && p.shutdownCtx != nil {
		endCtx = p.shutdownCtx
	}
	p.mu.Unlock()

	// 关闭 master：解除输出泵的 Read 阻塞（同时 hangup 前台进程组）。
	if inst.ptmx != nil {
		_ = inst.ptmx.Close()
	}

	for _, o := range outs {
		p.writeEnd(o, endCtx, payload, endErr)
	}
	// 确保输出泵已经退出，不会再产生任何 delta/end 后写。
	<-inst.pumpDone

	p.mu.Lock()
	if !p.shuttingDown {
		inst.graceTimer = time.AfterFunc(gracePeriod, func() {
			p.handleGrace(inst)
		})
	}
	p.mu.Unlock()
}

// writeEnd 在输出流上写最后一帧 pty.exit。os.mu 保证在 pump 的在途 delta 之后，
// 且 closed 置位后不会再有任何写入。
func (p *plugin) writeEnd(o *outputStream, ctx context.Context, payload []byte, endErr *pluginkit.Error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.closed = true
	if ctx == nil {
		ctx = context.Background()
	}
	_, _ = p.host.StreamWrite(ctx, pluginkit.WriteRequest{
		StreamID: o.id,
		Mode:     modeEnd,
		Content:  contentExit,
		Payload:  payload,
		Error:    endErr,
	})
}

// handleGrace 在宽限期到期后移除元数据、清理输入流映射并注销实例。
// 宽限期内绝不提前 InstanceUnregister。
func (p *plugin) handleGrace(inst *instance) {
	p.mu.Lock()
	if p.shuttingDown || p.instances[inst.id] != inst || inst.removed {
		p.mu.Unlock()
		return
	}
	inst.removed = true
	inst.graceTimer = nil
	delete(p.instances, inst.id)
	p.removeInputsLocked(inst)
	p.bgWG.Add(1)
	p.mu.Unlock()
	defer p.bgWG.Done()

	base := p.baseCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, hostUnregisterTimeout)
	defer cancel()
	_ = p.unregisterOnce(inst, ctx)
}

func (p *plugin) removeInputsLocked(inst *instance) {
	for id, b := range p.inputs {
		if b != nil && b.inst == inst {
			delete(p.inputs, id)
		}
	}
}

// unregisterOnce 保证一个实例最多调用一次 host.InstanceUnregister。
func (p *plugin) unregisterOnce(inst *instance, ctx context.Context) error {
	p.mu.Lock()
	if inst.unregisterDone {
		p.mu.Unlock()
		return nil
	}
	inst.unregisterDone = true
	host := p.host
	p.mu.Unlock()
	if host == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return host.InstanceUnregister(ctx, inst.id)
}

// writeAll 把 data 完整写入 PTY master。
func writeAll(f *os.File, data []byte) error {
	for len(data) > 0 {
		n, err := f.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
