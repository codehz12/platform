package pty

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestPTYConcurrentOperationsRace(t *testing.T) {
	p, h := newPtestPlugin(t)
	const n = 4

	ids := make([]string, n)
	createErrs := make(chan error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res, err := ptestRequest(p, "create", "", map[string]any{"cols": 80 + i, "rows": 24 + i})
			if err == nil {
				ids[i], _ = res["instanceId"].(string)
				if ids[i] == "" {
					err = errInternal("missing instanceId")
				}
			}
			createErrs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(createErrs)
	for err := range createErrs {
		if err != nil {
			t.Fatalf("concurrent create: %v", err)
		}
	}

	atts := make([]ptestAttachInfo, n)
	attachErrs := make(chan error, n)
	start = make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res, err := ptestRequest(p, "attach", ids[i], nil)
			if err == nil {
				atts[i] = ptestParseAttachResult(t, res)
			}
			attachErrs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(attachErrs)
	for err := range attachErrs {
		if err != nil {
			t.Fatalf("concurrent attach: %v", err)
		}
	}

	pids := make([]int, n)
	for i, id := range ids {
		inst := ptestGetInstance(p, id)
		if inst == nil {
			t.Fatalf("instance %s missing", id)
		}
		pids[i] = inst.pid
	}

	// 并发混合操作：resize/attach/list/apply 与 stop 竞争同一实例。
	var ops sync.WaitGroup
	start = make(chan struct{})
	for i := 0; i < n; i++ {
		i := i
		ops.Add(4)
		go func() {
			defer ops.Done()
			<-start
			for k := 0; k < 5; k++ {
				_, _ = ptestRequest(p, "list", "", nil)
			}
		}()
		go func() {
			defer ops.Done()
			<-start
			for k := 0; k < 3; k++ {
				_, _ = ptestRequest(p, "resize", ids[i], map[string]any{"cols": 100 + k, "rows": 30 + k})
			}
		}()
		go func() {
			defer ops.Done()
			<-start
			for k := 0; k < 3; k++ {
				res, err := ptestRequest(p, "attach", ids[i], nil)
				if err == nil {
					info := ptestParseAttachResult(t, res)
					_ = ptestApplyInput(p, info.inID, []byte("printf 'CONCURRENT-%s\\n' OK\n"))
				}
			}
		}()
		go func() {
			defer ops.Done()
			<-start
			_, _ = ptestRequest(p, "stop", ids[i], nil)
		}()
	}
	close(start)
	done := make(chan struct{})
	go func() {
		ops.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent operations timed out")
	}

	// 并发 Shutdown 幂等，且每个实例只注销一次。
	shutdownErrs := make(chan error, 2)
	start = make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			shutdownErrs <- p.Shutdown(ctx)
		}()
	}
	close(start)
	wg.Wait()
	close(shutdownErrs)
	for err := range shutdownErrs {
		if err != nil {
			t.Fatalf("concurrent Shutdown: %v", err)
		}
	}
	for i, id := range ids {
		if got := h.unregisterCount(id); got != 1 {
			t.Fatalf("instance %s unregistered %d times, want 1", id, got)
		}
		ptestWaitNoProcess(t, pids[i], 5*time.Second)
	}
}

func TestPTYConcurrentCreateRespectsLimit(t *testing.T) {
	ptestWithVar(t, &maxInstances, 3)
	p, h := newPtestPlugin(t)
	const n = 8
	ids := make([]string, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res, err := ptestRequest(p, "create", "", nil)
			if err == nil {
				ids[i], _ = res["instanceId"].(string)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	created := 0
	for _, id := range ids {
		if id != "" {
			created++
		}
	}
	if created > 3 {
		t.Fatalf("concurrent create exceeded limit: created %d", created)
	}
	if got := len(h.snapshotRegisters()); got != created {
		t.Fatalf("register count %d != created %d", got, created)
	}
	p.mu.Lock()
	running := 0
	for _, inst := range p.instances {
		if inst.state == stateRunning {
			running++
		}
	}
	p.mu.Unlock()
	if running > 3 {
		t.Fatalf("running instances %d > limit 3", running)
	}
	// 所有成功创建都应最终可被 stop 正常清理。
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := ptestRequest(p, "stop", id, nil); err != nil {
			ptestRequireErrorCode(t, err, "instance.not_found")
		}
	}
}
