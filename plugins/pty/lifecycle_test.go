package pty

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"platform/pkg/pluginkit"
)

func TestPTYNaturalExitFrameAndGrace(t *testing.T) {
	ptestWithVar(t, &gracePeriod, 500*time.Millisecond)
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)

	ptestMustApply(t, p, att.inID, "exit 7\n")
	end := ptestWaitEnd(t, h, att.outID, 5*time.Second)
	if end.Content != contentExit || end.Error != nil {
		t.Fatalf("unexpected exit end frame: %#v", end)
	}
	info := ptestDecodeExit(t, end.Payload)
	if info.Reason != "exited" || info.ExitCode == nil || *info.ExitCode != 7 || info.Signal != nil {
		t.Fatalf("exit payload = reason %q code %v signal %v", info.Reason, info.ExitCode, info.Signal)
	}
	// end 是输出流最后一帧；此后不再有该流写入。
	for _, w := range h.snapshotWrites() {
		if w.StreamID == att.outID && w.Seq > end.Seq {
			// 允许其他流，但同流不允许新写入；end 后无 delta。
			t.Fatalf("write after end on output stream: %#v", w)
		}
	}
	// list 不再返回 exited 实例，宽限期内元数据仍在、未注销。
	res := ptestMustRequest(t, p, "list", "", nil)
	if n := len(res["instances"].([]map[string]any)); n != 0 {
		t.Fatalf("list after exit = %d", n)
	}
	if h.unregisterCount(id) != 0 {
		t.Fatalf("exited instance unregistered before grace")
	}
	if inst := ptestGetInstance(p, id); inst == nil {
		t.Fatalf("exited instance metadata missing during grace")
	}
	_, err := ptestRequest(p, "attach", id, nil)
	ptestRequireErrorCode(t, err, "instance.stopped")
	_, err = ptestRequest(p, "resize", id, map[string]any{"cols": 80, "rows": 24})
	ptestRequireErrorCode(t, err, "instance.stopped")
	err = ptestApplyInput(p, att.inID, []byte("echo still-there\n"))
	ptestRequireErrorCode(t, err, "instance.stopped")
	// 宽限期内重复 stop 返回成功，且不重复发送 end。
	res = ptestMustRequest(t, p, "stop", id, nil)
	if res["stopped"] != true {
		t.Fatalf("stop during grace = %#v", res)
	}
	endCount := 0
	for _, w := range h.snapshotWrites() {
		if w.StreamID == att.outID && w.Mode == modeEnd {
			endCount++
		}
	}
	if endCount != 1 {
		t.Fatalf("end frame count after grace stop = %d", endCount)
	}

	// 宽限期到期后才注销一次；之后任何操作 instance.not_found。
	h.waitFor(t, 5*time.Second, "instance unregistered after grace", func(h *ptestHost) bool {
		return h.unregisterCountLocked(id) == 1
	})
	if got := h.unregisterCount(id); got != 1 {
		t.Fatalf("unregister count = %d, want 1", got)
	}
	if ptestGetInstance(p, id) != nil {
		t.Fatalf("instance metadata not removed after grace")
	}
	_, err = ptestRequest(p, "attach", id, nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
	_, err = ptestRequest(p, "resize", id, map[string]any{"cols": 80, "rows": 24})
	ptestRequireErrorCode(t, err, "instance.not_found")
	_, err = ptestRequest(p, "stop", id, nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
	err = ptestApplyInput(p, att.inID, []byte("x"))
	ptestRequireErrorCode(t, err, "stream.not_found")
}

// unregisterCountLocked 供 waitFor predicate 在持锁时调用。
func (h *ptestHost) unregisterCountLocked(id string) int {
	n := 0
	for _, x := range h.unregisters {
		if x == id {
			n++
		}
	}
	return n
}

func TestPTYNaturalExitBySignal(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, att.inID, "kill -KILL $$\n")
	end := ptestWaitEnd(t, h, att.outID, 5*time.Second)
	info := ptestDecodeExit(t, end.Payload)
	if info.Reason != "exited" || info.ExitCode != nil || info.Signal == nil || *info.Signal != "SIGKILL" {
		t.Fatalf("signal exit payload = reason %q code %v signal %v", info.Reason, info.ExitCode, info.Signal)
	}
}

func TestPTYStopTerminatesSessionAndGrace(t *testing.T) {
	ptestWithVar(t, &gracePeriod, 500*time.Millisecond)
	ptestWithVar(t, &terminateGrace, 200*time.Millisecond)
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	inst := ptestGetInstance(p, id)
	shellPid := inst.pid

	// 启动一个后台子进程（可能位于独立进程组、同一 session），稍后验证它被回收。
	ptestMustApply(t, p, att.inID, "sleep 30 & echo BG:$!\n")
	bgRe := regexp.MustCompile(`BG:(\d+)`)
	var bgPid int
	h.waitFor(t, 5*time.Second, "background child pid", func(h *ptestHost) bool {
		var buf bytes.Buffer
		for _, w := range h.writes {
			if w.StreamID == att.outID && w.Mode == modeDelta {
				buf.Write(w.Payload)
			}
		}
		m := bgRe.FindSubmatch(buf.Bytes())
		if len(m) != 2 {
			return false
		}
		var pid int
		for _, c := range string(m[1]) {
			pid = pid*10 + int(c-'0')
		}
		bgPid = pid
		return pid > 0
	})
	if err := syscall.Kill(bgPid, 0); err != nil {
		t.Fatalf("background child %d not alive before stop: %v", bgPid, err)
	}

	res := ptestMustRequest(t, p, "stop", id, nil)
	if res["stopped"] != true {
		t.Fatalf("stop result = %#v", res)
	}
	end := ptestWaitEnd(t, h, att.outID, 5*time.Second)
	info := ptestDecodeExit(t, end.Payload)
	if info.Reason != "stopped" {
		t.Fatalf("stop end reason = %q", info.Reason)
	}
	if info.ExitCode == nil && info.Signal == nil {
		t.Fatalf("stop end missing exit info: %#v", info)
	}
	if end.Error != nil {
		t.Fatalf("stop end carried error: %#v", end.Error)
	}
	// end 是该流最后一帧。
	for _, w := range h.snapshotWrites() {
		if w.StreamID == att.outID && w.Seq > end.Seq {
			t.Fatalf("write after end on output stream: %#v", w)
		}
	}
	ptestWaitNoProcess(t, shellPid, 5*time.Second)
	ptestWaitNoProcess(t, bgPid, 5*time.Second)
	// 宽限期内不注销；重复 stop 成功；attach/resize/apply 明确 instance.stopped。
	if got := h.unregisterCount(id); got != 0 {
		t.Fatalf("stopped instance unregistered before grace: %d", got)
	}
	res = ptestMustRequest(t, p, "stop", id, nil)
	if res["stopped"] != true {
		t.Fatalf("repeat stop result = %#v", res)
	}
	_, err := ptestRequest(p, "attach", id, nil)
	ptestRequireErrorCode(t, err, "instance.stopped")
	_, err = ptestRequest(p, "resize", id, map[string]any{"cols": 80, "rows": 24})
	ptestRequireErrorCode(t, err, "instance.stopped")
	err = ptestApplyInput(p, att.inID, []byte("x"))
	ptestRequireErrorCode(t, err, "instance.stopped")

	h.waitFor(t, 5*time.Second, "unregister after stop grace", func(h *ptestHost) bool {
		return h.unregisterCountLocked(id) == 1
	})
	_, err = ptestRequest(p, "attach", id, nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
	_, err = ptestRequest(p, "resize", id, map[string]any{"cols": 80, "rows": 24})
	ptestRequireErrorCode(t, err, "instance.not_found")
	_, err = ptestRequest(p, "stop", id, nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
	err = ptestApplyInput(p, att.inID, []byte("x"))
	ptestRequireErrorCode(t, err, "stream.not_found")
}

func TestPTYStopWithoutViews(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	res := ptestMustRequest(t, p, "stop", id, nil)
	if res["stopped"] != true {
		t.Fatalf("stop result = %#v", res)
	}
	if writes := h.snapshotWrites(); len(writes) != 0 {
		t.Fatalf("stop without views wrote frames: %#v", writes)
	}
	_, err := ptestRequest(p, "stop", "missing", nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
	_, err = ptestRequest(p, "stop", "", nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
}

func TestPTYStopEscalatesToSIGKILL(t *testing.T) {
	ptestWithVar(t, &terminateGrace, 50*time.Millisecond)
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, att.inID, "trap '' HUP TERM; printf 'TRAP-%s\\n' READY\n")
	ptestWaitOutputContains(t, h, att.outID, "TRAP-READY", 5*time.Second)
	res := ptestMustRequest(t, p, "stop", id, nil)
	if res["stopped"] != true {
		t.Fatalf("stop result = %#v", res)
	}
	end := ptestWaitEnd(t, h, att.outID, 5*time.Second)
	info := ptestDecodeExit(t, end.Payload)
	if info.Reason != "stopped" || info.Signal == nil || *info.Signal != "SIGKILL" {
		t.Fatalf("SIGKILL exit payload = reason %q code %v signal %v", info.Reason, info.ExitCode, info.Signal)
	}
}

func TestPTYConcurrentStopReturnsStoppedOnce(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	start := make(chan struct{})
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := ptestRequest(p, "stop", id, nil)
			if err == nil && res["stopped"] != true {
				err = errors.New("stop result missing stopped:true")
			}
			errCh <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent stop: %v", err)
		}
	}
	ptestWaitEnd(t, h, att.outID, 5*time.Second)
	endCount := 0
	for _, w := range h.snapshotWrites() {
		if w.StreamID == att.outID && w.Mode == modeEnd {
			endCount++
		}
	}
	if endCount != 1 {
		t.Fatalf("end frame count = %d, want 1", endCount)
	}
}

func TestPTYShutdownStopsAllAndUnregisters(t *testing.T) {
	p, h := newPtestPlugin(t)
	baselineGoroutines := runtime.NumGoroutine()
	id1 := ptestCreateInstance(t, p, nil)
	att1 := ptestMustAttach(t, p, id1, nil)
	inst1 := ptestGetInstance(p, id1)
	pid1 := inst1.pid
	id2 := ptestCreateInstance(t, p, nil)
	att2 := ptestMustAttach(t, p, id2, nil)
	inst2 := ptestGetInstance(p, id2)
	pid2 := inst2.pid

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for _, pair := range []struct {
		id    string
		outID string
		pid   int
	}{
		{id1, att1.outID, pid1},
		{id2, att2.outID, pid2},
	} {
		end := ptestWaitEnd(t, h, pair.outID, 2*time.Second)
		info := ptestDecodeExit(t, end.Payload)
		if info.Reason != "stopped" {
			t.Fatalf("Shutdown end reason = %q", info.Reason)
		}
		if got := h.unregisterCount(pair.id); got != 1 {
			t.Fatalf("Shutdown unregister count for %s = %d, want 1", pair.id, got)
		}
		ptestWaitNoProcess(t, pair.pid, 2*time.Second)
	}
	p.mu.Lock()
	ni, ns := len(p.instances), len(p.inputs)
	shutting := p.shuttingDown
	p.mu.Unlock()
	if ni != 0 || ns != 0 {
		t.Fatalf("state after Shutdown: instances=%d inputs=%d", ni, ns)
	}
	if !shutting {
		t.Fatal("shuttingDown not set")
	}

	// 幂等：第二次 Shutdown 不再重复注销或写帧。
	writesBefore := len(h.snapshotWrites())
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if got := len(h.snapshotWrites()); got != writesBefore {
		t.Fatalf("second Shutdown wrote frames: %d -> %d", writesBefore, got)
	}
	if got := h.unregisterCount(id1); got != 1 {
		t.Fatalf("second Shutdown duplicated unregister: %d", got)
	}
	if _, err := ptestRequest(p, "list", "", nil); err == nil {
		t.Fatal("list after Shutdown should fail")
	} else {
		ptestRequireErrorCode(t, err, "internal")
	}
	if _, err := ptestRequest(p, "create", "", nil); err == nil {
		t.Fatal("create after Shutdown should fail")
	} else {
		ptestRequireErrorCode(t, err, "internal")
	}

	// 清理后内部 goroutine（pump/manage/wait）应回落。
	tolerance := baselineGoroutines + 4
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= tolerance {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines after Shutdown = %d, baseline = %d", n, baselineGoroutines)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPTYShutdownUnblocksBlockedOutputWrite(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)

	started := make(chan struct{}, 1)
	h.setWriteFn(func(ctx context.Context, req pluginkit.WriteRequest) error {
		if req.StreamID == att.outID && req.Mode == modeDelta {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	ptestMustApply(t, p, att.inID, "printf 'BLOCKED-FOR-%s\\n' SHUTDOWN\n")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked write")
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- p.Shutdown(ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown blocked on slow output stream")
	}
	if got := h.unregisterCount(id); got != 1 {
		t.Fatalf("unregister count = %d", got)
	}
}

func TestPTYUnknownOpAndPermission(t *testing.T) {
	p, h := newPtestPlugin(t)
	_, err := ptestRequest(p, "bogus", "", nil)
	ptestRequireErrorCode(t, err, "protocol.unsupported")
	_, err = p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "other-session",
		Op:        "list",
	})
	ptestRequireErrorCode(t, err, "permission.denied")
	// 空 SessionID 的单元调用允许。
	if _, err := p.HandleRequest(context.Background(), pluginkit.Request{Op: "list"}); err != nil {
		t.Fatalf("list with empty session id: %v", err)
	}
	_ = h
}

type ptestRPCError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *ptestRPCError) Error() string { return e.Code + ": " + e.Message }

func TestPTYHostErrorMapping(t *testing.T) {
	p, h := newPtestPlugin(t)
	h.setRegisterErr(&ptestRPCError{Code: "instance.exists", Message: "duplicate", Retryable: false})
	_, err := ptestRequest(p, "create", "", nil)
	pe := ptestRequireErrorCode(t, err, "instance.exists")
	if pe.Message != "duplicate" || pe.Retryable {
		t.Fatalf("mapped host error = %#v", pe)
	}
	p.mu.Lock()
	n := len(p.instances)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("failed registration left %d instances", n)
	}
	h.setRegisterErr(nil)

	id := ptestCreateInstance(t, p, nil)
	h.setOpenFn(func(spec pluginkit.StreamSpec) error {
		if spec.Content == contentInput {
			return &pluginkit.Error{Code: "stream.not_found", Message: "gone", Retryable: false}
		}
		return nil
	})
	_, err = ptestRequest(p, "attach", id, nil)
	ptestRequireErrorCode(t, err, "stream.not_found")
	opens := h.snapshotOpens()
	if len(opens) != 1 || opens[0].Spec.Content != contentOutput {
		t.Fatalf("opens after input failure = %#v", opens)
	}
	// 输入流打开失败时尽力 end 输出流。
	end := ptestWaitEnd(t, h, opens[0].StreamID, 2*time.Second)
	if end.Mode != modeEnd {
		t.Fatalf("cleanup frame = %#v", end)
	}
	// 失败的 attach 不留悬挂状态，后续 attach 正常。
	h.setOpenFn(nil)
	att := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, att.inID, "printf 'OK-AFTER-%s\\n' FAIL\n")
	ptestWaitOutputContains(t, h, att.outID, "OK-AFTER-FAIL", 5*time.Second)
	_ = h
}

func TestPTYHostPlainErrorSanitized(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	h.setOpenFn(func(pluginkit.StreamSpec) error {
		return errors.New("failure at " + h.workspaceRoot + "\nstack")
	})
	_, err := ptestRequest(p, "attach", id, nil)
	pe := ptestRequireErrorCode(t, err, "internal")
	if bytes.Contains([]byte(pe.Message), []byte(h.workspaceRoot)) {
		t.Fatalf("attach error leaked workspace root: %q", pe.Message)
	}
}

func TestPTYStopDoesNotWaitForBlockedOutputBackpressure(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)

	started := make(chan struct{}, 1)
	h.setWriteFn(func(ctx context.Context, req pluginkit.WriteRequest) error {
		if req.StreamID == att.outID && req.Mode == modeDelta {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	ptestMustApply(t, p, att.inID, "printf 'BLOCK-%s\\n' STOP\n")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked delta write")
	}

	done := make(chan struct {
		res map[string]any
		err error
	}, 1)
	go func() {
		res, err := ptestRequest(p, "stop", id, nil)
		done <- struct {
			res map[string]any
			err error
		}{res, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("stop: %v", got.err)
		}
		if got.res["stopped"] != true {
			t.Fatalf("stop result = %#v", got.res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop blocked on slow output stream")
	}
	end := ptestWaitEnd(t, h, att.outID, 2*time.Second)
	info := ptestDecodeExit(t, end.Payload)
	if info.Reason != "stopped" {
		t.Fatalf("end reason = %q", info.Reason)
	}
}

func TestPTYShutdownBoundsBlockedEndWrites(t *testing.T) {
	ptestWithVar(t, &shutdownEndTimeout, 100*time.Millisecond)
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	h.setWriteFn(func(ctx context.Context, req pluginkit.WriteRequest) error {
		if req.StreamID == att.outID && req.Mode == modeEnd {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Shutdown took %s with blocked end write", elapsed)
	}
	if got := h.unregisterCount(id); got != 1 {
		t.Fatalf("unregister count = %d, want 1", got)
	}
}

func TestPTYShutdownUnregistersExitedGraceInstance(t *testing.T) {
	ptestWithVar(t, &gracePeriod, 5*time.Minute)
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, att.inID, "exit 3\n")
	end := ptestWaitEnd(t, h, att.outID, 5*time.Second)
	if info := ptestDecodeExit(t, end.Payload); info.Reason != "exited" {
		t.Fatalf("end reason = %q", info.Reason)
	}
	if h.unregisterCount(id) != 0 {
		t.Fatal("exited instance unregistered before grace")
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := h.unregisterCount(id); got != 1 {
		t.Fatalf("unregister count after Shutdown = %d, want 1", got)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if got := h.unregisterCount(id); got != 1 {
		t.Fatalf("second Shutdown duplicated unregister: %d", got)
	}
}

// TestPTYNaturalExitDeliversTrailingOutput 回归：shell 自然退出与输出泵读取
// 存在竞争；已经写进 PTY 的尾部输出必须先于 pty.exit end 帧送出，不能因为
// 管理协程抢先更新实例状态而丢失。多轮执行以放大调度差异。
func TestPTYNaturalExitDeliversTrailingOutput(t *testing.T) {
	p, h := newPtestPlugin(t)
	// 真实宿主里每次 host.stream.write 都是一次本地 RPC，有可观测延迟。这里给
	// delta 写入加一点延迟，让 shell 在输出泵写上一块时已经打印结果并退出，
	// 从而稳定覆盖“退出与排空竞争”的窗口。
	h.setWriteFn(func(ctx context.Context, req pluginkit.WriteRequest) error {
		if req.Mode != modeDelta {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
			return nil
		}
	})
	for i := 0; i < 5; i++ {
		id := ptestCreateInstance(t, p, nil)
		att := ptestMustAttach(t, p, id, nil)
		marker := fmt.Sprintf("TRAIL-%02d", i)
		ptestMustApply(t, p, att.inID, "printf '"+marker+"\\n'; exit\n")
		end := ptestWaitEnd(t, h, att.outID, 5*time.Second)
		info := ptestDecodeExit(t, end.Payload)
		if info.Reason != "exited" || info.ExitCode == nil || *info.ExitCode != 0 {
			t.Fatalf("iteration %d: exit payload = reason %q exitCode %v signal %v", i, info.Reason, info.ExitCode, info.Signal)
		}
		if !bytes.Contains(ptestStreamOutput(h, att.outID), []byte(marker)) {
			t.Fatalf("iteration %d: pty.exit end arrived without trailing output %q; output=%q", i, marker, ptestStreamOutput(h, att.outID))
		}
	}
}
