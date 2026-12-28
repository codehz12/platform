package dshremote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"platform/pkg/protocol"
)

type fakeProxy struct {
	server     *httptest.Server
	listCalls  atomic.Int64
	available  atomic.Bool
	malformed  atomic.Bool
	items      []any
	failStatus int
}

func newFakeProxy(t *testing.T) *fakeProxy {
	t.Helper()
	f := &fakeProxy{
		items: []any{
			map[string]any{"sessionId": "s-1", "updatedAt": int64(10), "running": false, "blank": false, "agentAvailable": true},
		},
	}
	f.available.Store(true)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session/list" {
			http.NotFound(w, r)
			return
		}
		f.listCalls.Add(1)
		if !f.available.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if f.malformed.Load() {
			_, _ = w.Write([]byte(`{"type":"server-response","rpcId":"1","result":{"ok":true,"value":{}}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rpcJSON("1", map[string]any{"items": f.items}))
	}))
	t.Cleanup(f.server.Close)
	return f
}

type fakeDshSource struct {
	mu         sync.Mutex
	registered atomic.Bool
	target     string
	observer   func(string)
}

func newFakeSource(target string) *fakeDshSource {
	return &fakeDshSource{target: target}
}

func (f *fakeDshSource) resolve(appID string) (string, string, bool) {
	if appID != "dsh" || !f.registered.Load() {
		return "", "", false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return "dsh", f.target, true
}

func (f *fakeDshSource) observe(fn func(string)) {
	f.mu.Lock()
	f.observer = fn
	f.mu.Unlock()
}

func (f *fakeDshSource) fire(appID string) {
	f.mu.Lock()
	fn := f.observer
	f.mu.Unlock()
	if fn != nil {
		fn(appID)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newTestService(t *testing.T, target *fakeDshSource) *Service {
	t.Helper()
	return NewService(ServiceOptions{
		Resolve:      target.resolve,
		Observe:      target.observe,
		ProbeTimeout: 300 * time.Millisecond,
		RetryMin:     5 * time.Millisecond,
		RetryMax:     20 * time.Millisecond,
	})
}

func TestServiceReadinessObserverNoPollingAndClose(t *testing.T) {
	proxy := newFakeProxy(t)
	src := newFakeSource(proxy.server.URL)
	svc := newTestService(t, src)
	defer svc.Close()

	time.Sleep(15 * time.Millisecond)
	if svc.Ready() || proxy.listCalls.Load() != 0 {
		t.Fatalf("service ready/listed before registration: ready=%v calls=%d", svc.Ready(), proxy.listCalls.Load())
	}
	// Wrong app events must not trigger a probe.
	src.fire("code-server")
	time.Sleep(10 * time.Millisecond)
	if proxy.listCalls.Load() != 0 {
		t.Fatalf("wrong app observer triggered %d list calls", proxy.listCalls.Load())
	}
	src.registered.Store(true)
	src.fire("dsh")
	waitFor(t, "service ready", svc.Ready)
	calls := proxy.listCalls.Load()
	if calls < 1 {
		t.Fatalf("list calls after ready = %d", calls)
	}
	// Ready() must not perform network I/O, and ready must not poll.
	for i := 0; i < 5; i++ {
		if !svc.Ready() {
			t.Fatal("ready became false without invalidation")
		}
	}
	time.Sleep(30 * time.Millisecond)
	if got := proxy.listCalls.Load(); got != calls {
		t.Fatalf("service polled while ready: calls %d -> %d", calls, got)
	}
	res, err := svc.List(context.Background(), 0, 20)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.Sessions) != 1 || res.Total != 1 {
		t.Fatalf("List result = %+v", res)
	}
	if _, err := svc.List(context.Background(), 20, 1); err != nil {
		t.Fatalf("empty page: %v", err)
	}
	if _, err := svc.List(context.Background(), -1, 20); err == nil {
		t.Fatal("invalid offset accepted")
	}
	if _, err := svc.List(context.Background(), 0, 51); err == nil {
		t.Fatal("invalid limit accepted")
	}
	if _, err := svc.Snapshot(context.Background(), "bad id", 20); err == nil {
		t.Fatal("invalid session id accepted")
	}
	if _, err := svc.Snapshot(context.Background(), "s-1", 51); err == nil {
		t.Fatal("invalid maxMessages accepted")
	}

	// Unregister must clear readiness; a new registration notification starts a
	// fresh probe.
	src.registered.Store(false)
	src.fire("dsh")
	waitFor(t, "service not ready", func() bool { return !svc.Ready() })
	time.Sleep(15 * time.Millisecond)
	src.registered.Store(true)
	src.fire("dsh")
	waitFor(t, "service recovered", svc.Ready)
	calls = proxy.listCalls.Load()
	// Close must stop the loop; a later registration event must not probe.
	svc.Close()
	if svc.Ready() {
		t.Fatal("ready after Close")
	}
	src.registered.Store(false)
	src.fire("dsh")
	src.registered.Store(true)
	src.fire("dsh")
	time.Sleep(20 * time.Millisecond)
	if got := proxy.listCalls.Load(); got != calls {
		t.Fatalf("probe after Close: calls %d -> %d", calls, got)
	}
	_, err = svc.List(context.Background(), 0, 20)
	if pe := protocolErrorCode(err); pe != "dshremote.unavailable" {
		t.Fatalf("List after Close error = %v code=%q", err, pe)
	}
	svc.Close() // idempotent
}

func TestServiceOperationFailureDegradesAndRecovers(t *testing.T) {
	proxy := newFakeProxy(t)
	src := newFakeSource(proxy.server.URL)
	svc := newTestService(t, src)
	defer svc.Close()
	src.registered.Store(true)
	src.fire("dsh")
	waitFor(t, "service ready", svc.Ready)
	// Make the next operation fail with 503; it must degrade and trigger a
	// background probe, then recover when the server is healthy again.
	proxy.available.Store(false)
	if _, err := svc.List(context.Background(), 0, 20); protocolErrorCode(err) != "dshremote.unavailable" {
		t.Fatalf("List during outage error=%v code=%q", err, protocolErrorCode(err))
	}
	waitFor(t, "service not ready after failure", func() bool { return !svc.Ready() })
	proxy.available.Store(true)
	waitFor(t, "service recovered after failure", svc.Ready)
	if _, err := svc.List(context.Background(), 0, 20); err != nil {
		t.Fatalf("List after recovery: %v", err)
	}
}

func TestServiceMalformedShapeStaysUnreadyUntilFixed(t *testing.T) {
	proxy := newFakeProxy(t)
	proxy.malformed.Store(true)
	src := newFakeSource(proxy.server.URL)
	svc := newTestService(t, src)
	defer svc.Close()
	src.registered.Store(true)
	src.fire("dsh")
	waitFor(t, "at least one probe", func() bool { return proxy.listCalls.Load() >= 1 })
	if svc.Ready() {
		t.Fatal("malformed DSH shape marked ready")
	}
	time.Sleep(25 * time.Millisecond)
	proxy.malformed.Store(false)
	waitFor(t, "service ready after fixing shape", svc.Ready)
}

func TestServiceNilResolverAndClose(t *testing.T) {
	svc := NewService(ServiceOptions{})
	if svc.Ready() {
		t.Fatal("nil resolver service ready")
	}
	if _, err := svc.List(context.Background(), 0, 20); protocolErrorCode(err) != "dshremote.unavailable" {
		t.Fatalf("List error=%v code=%q", err, protocolErrorCode(err))
	}
	svc.Close()
}

func TestProbeProxyRejectsBadOrigin(t *testing.T) {
	if _, err := ProbeProxy(context.Background(), "http://192.168.1.4:3080"); err == nil {
		t.Fatal("ProbeProxy accepted non-loopback proxy")
	}
	if _, err := ProbeProxy(context.Background(), "http://127.0.0.1:1"); err == nil {
		t.Fatal("ProbeProxy accepted unreachable proxy")
	}
}

func protocolErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var pe *protocol.Error
	if errorsAs(err, &pe) {
		return pe.Code
	}
	return ""
}

// errorsAs is a tiny local wrapper to keep imports explicit in this test.
func errorsAs(err error, target **protocol.Error) bool {
	for err != nil {
		if pe, ok := err.(*protocol.Error); ok {
			*target = pe
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

var _ = json.Marshal
