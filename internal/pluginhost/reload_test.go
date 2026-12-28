package pluginhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"platform/pkg/protocol"
)

// countMarkerLines is a test-hook-safe line counter: OnPluginDown may run on
// the supervisor goroutine, where calling t.Fatalf is not allowed.
func countMarkerLines(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func TestRestartPluginCleanReloadHookOrderingAndRepeated(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)
	// Small budget: successful reloads must not trip it or increment failures.
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    2,
	})

	var hookCount atomic.Int32
	var hookMu sync.Mutex
	hookSawLaunches := -1
	var hookCause *protocol.Error
	m.SetHooks(Hooks{OnPluginDown: func(pluginID string, cause *protocol.Error) {
		hookCount.Add(1)
		saw := countMarkerLines(marker)
		hookMu.Lock()
		hookSawLaunches = saw
		hookCause = cause
		hookMu.Unlock()
	}})

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	initial := readMarker(t, marker)
	if len(initial) != 1 {
		t.Fatalf("initial marker records = %d, want 1", len(initial))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.RestartPlugin(ctx, "pty"); err != nil {
		t.Fatalf("RestartPlugin: %v", err)
	}
	if !m.Healthy("pty") {
		t.Fatal("plugin not healthy after RestartPlugin returned")
	}
	after := readMarker(t, marker)
	if len(after) != 2 {
		t.Fatalf("marker records after reload = %d, want 2", len(after))
	}
	if after[1].PID == initial[0].PID {
		t.Fatalf("reload did not start a new process (pid %d)", after[1].PID)
	}
	if got := hookCount.Load(); got != 1 {
		t.Fatalf("OnPluginDown calls after one reload = %d, want 1", got)
	}
	hookMu.Lock()
	saw := hookSawLaunches
	cause := hookCause
	hookMu.Unlock()
	if saw != 1 {
		t.Fatalf("hook observed %d launched processes, want 1 (new process must launch after hook)", saw)
	}
	if cause == nil || cause.Code != "capability.unavailable" || cause.Details["reason"] != "reload" {
		t.Fatalf("reload hook cause = %+v, want capability.unavailable reason=reload", cause)
	}
	st := statusOf(t, m, "pty")
	if !st.Healthy || st.Failed || st.Disabled || st.Restarting {
		t.Fatalf("status after clean reload = %+v", st)
	}
	res, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "echo"})
	if err != nil || res.Error != nil {
		t.Fatalf("Call after reload = (%+v, %v)", res, err)
	}

	// More successful reloads than MaxFailures must not trip failure accounting.
	for i := 0; i < 4; i++ {
		if err := m.RestartPlugin(ctx, "pty"); err != nil {
			t.Fatalf("reload #%d: %v", i+2, err)
		}
	}
	if got := len(readMarker(t, marker)); got != 6 {
		t.Fatalf("marker records after 5 reloads = %d, want 6", got)
	}
	if got := hookCount.Load(); got != 5 {
		t.Fatalf("OnPluginDown calls after 5 reloads = %d, want 5", got)
	}
	st = statusOf(t, m, "pty")
	if !st.Healthy || st.Failed || st.Disabled || st.Restarting || st.Code != "" {
		t.Fatalf("status after repeated reloads = %+v", st)
	}
	m.mu.Lock()
	p := m.plugins["pty"]
	failureCount := 0
	if p != nil {
		failureCount = len(p.failures)
	}
	m.mu.Unlock()
	if failureCount != 0 {
		t.Fatalf("successful reloads recorded %d failures, want 0", failureCount)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := hookCount.Load(); got != 5 {
		t.Fatalf("OnPluginDown calls after Stop = %d, want 5", got)
	}
}

func TestRestartPluginRejectsInvalidStates(t *testing.T) {
	t.Run("manager_not_started", func(t *testing.T) {
		root := t.TempDir()
		cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
			helperSpec("pty", "pty.v1", "normal"))
		m := newTestManager(t, cfg, newFakeHostAPI())
		err := m.RestartPlugin(context.Background(), "pty")
		if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" {
			t.Fatalf("RestartPlugin before Start code = %q", pe.Code)
		}
	})

	t.Run("unknown_and_empty_and_stopped", func(t *testing.T) {
		root := t.TempDir()
		cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
			helperSpec("pty", "pty.v1", "normal"))
		m := newTestManager(t, cfg, newFakeHostAPI())
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		for _, id := range []string{"nope", ""} {
			err := m.RestartPlugin(context.Background(), id)
			if pe := protocolErrOf(t, err); pe.Code != "capability.not_found" || pe.Retryable {
				t.Fatalf("RestartPlugin(%q) code/retryable = %q/%v, want capability.not_found false", id, pe.Code, pe.Retryable)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := m.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		err := m.RestartPlugin(context.Background(), "pty")
		if pe := protocolErrOf(t, err); pe.Code != "capability.unavailable" || !pe.Retryable {
			t.Fatalf("RestartPlugin after Stop code/retryable = %q/%v", pe.Code, pe.Retryable)
		}
	})

	t.Run("disabled_plugin", func(t *testing.T) {
		root := t.TempDir()
		// The helper advertises a mismatched version, so validateHello disables it.
		cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
			helperSpec("pty", "pty.v1", "normal", "--version=9.9.9"))
		m := newTestManager(t, cfg, newFakeHostAPI())
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitFor(t, 3*time.Second, "plugin to become disabled", func() bool {
			return statusOf(t, m, "pty").Disabled
		})
		err := m.RestartPlugin(context.Background(), "pty")
		pe := protocolErrOf(t, err)
		if pe.Code != "capability.unavailable" || pe.Details["reason"] != "disabled" {
			t.Fatalf("RestartPlugin disabled = %q/%v", pe.Code, pe.Details["reason"])
		}
		if st := statusOf(t, m, "pty"); !st.Disabled {
			t.Fatalf("disabled status changed: %+v", st)
		}
	})

	t.Run("failed_plugin", func(t *testing.T) {
		root := t.TempDir()
		cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
			helperSpec("pty", "pty.v1", "exit"))
		cfg.Timeouts.PluginHandshake = time.Second
		m := newTestManager(t, cfg, newFakeHostAPI())
		m.SetRetryPolicy(RetryPolicy{
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
			FailureWindow:  2 * time.Second,
			MaxFailures:    1,
		})
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitFor(t, 3*time.Second, "plugin to fail", func() bool { return statusOf(t, m, "pty").Failed })
		err := m.RestartPlugin(context.Background(), "pty")
		pe := protocolErrOf(t, err)
		if pe.Code != "capability.unavailable" || pe.Details["reason"] != "failed" {
			t.Fatalf("RestartPlugin failed plugin = %q/%v", pe.Code, pe.Details["reason"])
		}
	})

	t.Run("crash_restarting_plugin", func(t *testing.T) {
		root := t.TempDir()
		cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
			helperSpec("pty", "pty.v1", "normal"))
		m := newTestManager(t, cfg, newFakeHostAPI())
		m.SetRetryPolicy(RetryPolicy{
			InitialBackoff: 500 * time.Millisecond,
			MaxBackoff:     500 * time.Millisecond,
			FailureWindow:  2 * time.Second,
			MaxFailures:    5,
		})
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := m.Call(ctx, "pty", PluginRequest{SessionID: "s-test", Capability: "pty.v1", Op: "crash"}); err == nil {
			t.Fatal("crash call returned nil error")
		}
		waitFor(t, 3*time.Second, "plugin to enter crash restart backoff", func() bool {
			st := statusOf(t, m, "pty")
			return !st.Healthy && st.Restarting && !st.Failed
		})
		err := m.RestartPlugin(ctx, "pty")
		pe := protocolErrOf(t, err)
		if pe.Code != "capability.unavailable" {
			t.Fatalf("RestartPlugin while restarting code = %q", pe.Code)
		}
		if pe.Details["reason"] != "not_running" && pe.Details["reason"] != "failed" && pe.Details["reason"] != "disabled" {
			t.Fatalf("RestartPlugin while restarting reason = %v", pe.Details["reason"])
		}
	})
}

func newBlockingHookManager(t *testing.T) (*Manager, string, chan struct{}, chan struct{}, *atomic.Int32) {
	t.Helper()
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker))
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	m := newTestManager(t, cfg, newFakeHostAPI())
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	m.SetHooks(Hooks{OnPluginDown: func(string, *protocol.Error) {
		calls.Add(1)
		once.Do(func() {
			entered <- struct{}{}
			<-release
		})
	}})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return m, marker, entered, release, &calls
}

func TestRestartPluginConcurrentBusy(t *testing.T) {
	m, marker, entered, release, hookCalls := newBlockingHookManager(t)
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHook()

	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		first <- m.RestartPlugin(ctx, "pty")
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("reload hook did not start")
	}

	// While the first reload is in flight, a second call must fail fast with busy.
	busyCtx, busyCancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := m.RestartPlugin(busyCtx, "pty")
	busyCancel()
	pe := protocolErrOf(t, err)
	if pe.Code != "capability.unavailable" || pe.Details["reason"] != "reloading" {
		t.Fatalf("concurrent RestartPlugin = %q/%v, want capability.unavailable reloading", pe.Code, pe.Details["reason"])
	}
	st := statusOf(t, m, "pty")
	if st.Healthy || !st.Restarting || st.Failed {
		t.Fatalf("status while reloading = %+v", st)
	}

	releaseHook()
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first RestartPlugin: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first RestartPlugin did not complete")
	}
	waitFor(t, 3*time.Second, "plugin healthy after concurrent reload", func() bool { return m.Healthy("pty") })
	if got := len(readMarker(t, marker)); got != 2 {
		t.Fatalf("launches after busy+reload = %d, want 2", got)
	}
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("hook calls after busy+reload = %d, want 1", got)
	}
}

func TestRestartPluginContextExpiryCompletesInBackground(t *testing.T) {
	m, marker, entered, release, hookCalls := newBlockingHookManager(t)
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHook()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	err := m.RestartPlugin(ctx, "pty")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RestartPlugin ctx expiry = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-entered:
	default:
		// hook may not have been observed, but supervisor is past the deadline;
		// wait for it to enter to make the test deterministic.
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("reload hook did not start")
		}
	}
	releaseHook()
	waitFor(t, 3*time.Second, "plugin healthy after ctx-expired reload", func() bool { return m.Healthy("pty") })
	if got := len(readMarker(t, marker)); got != 2 {
		t.Fatalf("launches after ctx-expired reload = %d, want 2", got)
	}
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("hook calls after ctx-expired reload = %d, want 1", got)
	}
	// The manager is not wedged: a later reload with a live context succeeds.
	okCtx, okCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer okCancel()
	if err := m.RestartPlugin(okCtx, "pty"); err != nil {
		t.Fatalf("RestartPlugin after ctx-expired reload: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 3 {
		t.Fatalf("launches after subsequent reload = %d, want 3", got)
	}
	if got := hookCalls.Load(); got != 2 {
		t.Fatalf("hook calls after subsequent reload = %d, want 2", got)
	}
}

func TestRestartPluginStopDuringReload(t *testing.T) {
	m, marker, entered, release, hookCalls := newBlockingHookManager(t)
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHook()

	restartCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		restartCh <- m.RestartPlugin(ctx, "pty")
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("reload hook did not start")
	}

	stopCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopCh <- m.Stop(ctx)
	}()
	waitFor(t, time.Second, "manager stopping flag", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.stopping
	})
	releaseHook()

	select {
	case err := <-restartCh:
		if err == nil {
			t.Fatal("RestartPlugin succeeded even though Stop interrupted the reload")
		}
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe == nil || pe.Code != "capability.unavailable" {
			t.Fatalf("RestartPlugin during Stop error = %v, want capability.unavailable", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RestartPlugin did not return after Stop")
	}
	select {
	case err := <-stopCh:
		if err != nil {
			t.Fatalf("Stop during reload: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop hung during reload")
	}
	if got := len(readMarker(t, marker)); got != 1 {
		t.Fatalf("launches while stopping = %d, want 1 (no post-stop launch)", got)
	}
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("hook calls during stop reload = %d, want 1", got)
	}
}

func TestRestartPluginLaunchFailureUsesNormalRetry(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	failFile := filepath.Join(root, "fail-next-launch")
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"),
		helperSpec("pty", "pty.v1", "normal", "--marker="+marker, "--fail-if-exists="+failFile))
	cfg.Timeouts.PluginShutdown = 200 * time.Millisecond
	m := newTestManager(t, cfg, newFakeHostAPI())
	m.SetRetryPolicy(RetryPolicy{
		InitialBackoff: 200 * time.Millisecond,
		MaxBackoff:     200 * time.Millisecond,
		FailureWindow:  2 * time.Second,
		MaxFailures:    2,
	})
	var hookCalls atomic.Int32
	m.SetHooks(Hooks{OnPluginDown: func(string, *protocol.Error) { hookCalls.Add(1) }})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := len(readMarker(t, marker)); got != 1 {
		t.Fatalf("initial launches = %d, want 1", got)
	}
	if err := os.WriteFile(failFile, []byte("fail\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := m.RestartPlugin(ctx, "pty")
	if err == nil {
		t.Fatal("RestartPlugin with failing new launch returned nil")
	}
	pe := protocolErrOf(t, err)
	if pe.Code != "capability.unavailable" || !pe.Retryable {
		t.Fatalf("reload launch failure = %q retryable=%v, want capability.unavailable retryable", pe.Code, pe.Retryable)
	}
	// The old healthy process went down once (hook), the new launch failed once;
	// the reload itself must not add a second failure.
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("hook calls after failed reload = %d, want 1", got)
	}
	m.mu.Lock()
	p := m.plugins["pty"]
	failuresAfterReload := len(p.failures)
	m.mu.Unlock()
	if failuresAfterReload != 1 {
		t.Fatalf("recorded failures after one failed launch = %d, want 1", failuresAfterReload)
	}
	st := statusOf(t, m, "pty")
	if st.Healthy || st.Failed {
		t.Fatalf("status after failed reload = %+v, want not healthy and not failed (below threshold)", st)
	}

	if err := os.Remove(failFile); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "normal retry to make plugin healthy", func() bool { return m.Healthy("pty") })
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("hook calls after successful retry = %d, want 1", got)
	}
	m.mu.Lock()
	failuresAfterRetry := len(m.plugins["pty"].failures)
	m.mu.Unlock()
	if failuresAfterRetry != 1 {
		t.Fatalf("recorded failures after retry success = %d, want 1", failuresAfterRetry)
	}

	// A subsequent clean reload succeeds and still does not consume fail budget.
	if err := m.RestartPlugin(ctx, "pty"); err != nil {
		t.Fatalf("clean reload after retry: %v", err)
	}
	if got := hookCalls.Load(); got != 2 {
		t.Fatalf("hook calls after clean reload = %d, want 2", got)
	}
	m.mu.Lock()
	failuresAfterClean := len(m.plugins["pty"].failures)
	m.mu.Unlock()
	if failuresAfterClean != 1 || statusOf(t, m, "pty").Failed {
		t.Fatalf("clean reload changed failures=%d status=%+v", failuresAfterClean, statusOf(t, m, "pty"))
	}
}
