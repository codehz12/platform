package kernel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"platform/internal/webtask"
	workspacepkg "platform/internal/workspace"
	"platform/pkg/protocol"
)

type fakeWebTask struct {
	mu     sync.Mutex
	calls  []string
	last   map[string]any
	result map[string]any
	err    error
}

func (f *fakeWebTask) Handle(_ context.Context, op string, params map[string]any) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, op)
	f.last = params
	if f.err != nil {
		return nil, f.err
	}
	if f.result != nil {
		return f.result, nil
	}
	return map[string]any{"op": op}, nil
}

func (f *fakeWebTask) setError(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *fakeWebTask) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeWebTask) lastParams() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

func TestE2EWebTaskCapabilityDispatchAndParamValidation(t *testing.T) {
	fake := &fakeWebTask{}
	s := newE2EStackWithOptions(t, e2eStackOptions{webTask: fake})
	dev := s.pairDevice("webtask-e2e")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if !e2eContains(welcome.Capabilities, "webtask.v1") {
		t.Fatalf("welcome capabilities = %v, want webtask.v1", welcome.Capabilities)
	}
	if e2eContains(welcome.Capabilities, webappRuntimeCapability) {
		t.Fatalf("welcome leaked internal runtime capability: %v", welcome.Capabilities)
	}

	if res, _ := c.requestOK(ctx, "webtask.v1", "probe", "", map[string]any{"url": "http://example.com/a"}, nil); res["op"] != "probe" {
		t.Fatalf("probe result = %v", res)
	}
	if got := fake.lastParams(); got["url"] != "http://example.com/a" {
		t.Fatalf("probe params = %v", got)
	}
	if _, _ = c.requestOK(ctx, "webtask.v1", "download", "", map[string]any{
		"url": "http://example.com/a", "workspaceId": "ws-legacy", "path": "a.bin",
	}, nil); fake.calls[len(fake.calls)-1] != "download" {
		t.Fatalf("download did not dispatch: %v", fake.calls)
	}
	if _, _ = c.requestOK(ctx, "webtask.v1", "status", "", map[string]any{"jobId": "job-1"}, nil); fake.calls[len(fake.calls)-1] != "status" {
		t.Fatalf("status did not dispatch: %v", fake.calls)
	}
	if _, _ = c.requestOK(ctx, "webtask.v1", "cancel", "", map[string]any{"jobId": "job-1"}, nil); fake.calls[len(fake.calls)-1] != "cancel" {
		t.Fatalf("cancel did not dispatch: %v", fake.calls)
	}
	if _, _ = c.requestOK(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": "job-1"}, nil); fake.calls[len(fake.calls)-1] != "retry" {
		t.Fatalf("retry did not dispatch: %v", fake.calls)
	}

	c.expectError(ctx, "webtask.v1", "probe", "", nil, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "probe", "", map[string]any{}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "probe", "", map[string]any{"url": 7}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "probe", "", map[string]any{"url": ""}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "probe", "", map[string]any{"url": "http://example.com/a", "extra": true}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "download", "", map[string]any{"url": "http://example.com/a", "workspaceId": "ws-legacy"}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "download", "", map[string]any{"url": "http://example.com/a", "workspaceId": "ws-legacy", "path": 3}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "download", "", map[string]any{"url": "http://example.com/a", "workspaceId": "ws-legacy", "path": "a.bin", "extra": "x"}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "status", "", nil, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "status", "", map[string]any{"jobId": 1}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "cancel", "", map[string]any{"jobId": ""}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "status", "", map[string]any{"jobId": "job-1", "extra": 1}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", nil, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": ""}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": 1}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": "job-1", "extra": true}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "nope", "", map[string]any{"jobId": "job-1"}, "protocol.unsupported")
	if got := fake.callCount(); got != 5 {
		t.Fatalf("fake web task calls = %d, want 5 (only valid dispatches): %v", got, fake.calls)
	}
}

func TestE2EWebTaskErrorMapping(t *testing.T) {
	fake := &fakeWebTask{}
	s := newE2EStackWithOptions(t, e2eStackOptions{webTask: fake})
	dev := s.pairDevice("webtask-errors")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _ := s.connect(ctx, dev)

	cases := []struct {
		name      string
		err       error
		code      string
		retryable bool
		message   string
	}{
		{
			name:      "webtask error",
			err:       &webtask.Error{Code: "webtask.private_address", Message: "not public", Retryable: false},
			code:      "webtask.private_address",
			retryable: false,
			message:   "not public",
		},
		{
			name:      "wrapped webtask error",
			err:       &wrappedError{err: &webtask.Error{Code: "webtask.network", Message: "down", Retryable: true}},
			code:      "webtask.network",
			retryable: true,
			message:   "down",
		},
		{
			name:      "protocol error pass-through",
			err:       protocol.NewError("webtask.too_large", "too big", false),
			code:      "webtask.too_large",
			retryable: false,
			message:   "too big",
		},
		{
			name:      "context deadline",
			err:       context.DeadlineExceeded,
			code:      "webtask.timeout",
			retryable: true,
			message:   "web task timed out",
		},
		{
			name:      "context canceled",
			err:       context.Canceled,
			code:      "webtask.canceled",
			retryable: false,
			message:   "web task was canceled",
		},
		{
			name:      "unknown error",
			err:       errors.New("internal detail with http://secret.example/path"),
			code:      "internal",
			retryable: false,
			message:   "webtask: internal error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake.setError(tc.err)
			h, payload := c.request(ctx, protocol.Header{
				Capability: "webtask.v1", Op: "probe", Params: map[string]any{"url": "http://example.com/a"},
			}, nil)
			if h.IsOK() {
				t.Fatalf("expected error, got ok: %v", h.Result)
			}
			if h.Error == nil {
				t.Fatal("missing protocol error")
			}
			if h.Error.Code != tc.code || h.Error.Retryable != tc.retryable || h.Error.Message != tc.message {
				t.Fatalf("error = %+v, want code %q retryable %v message %q", h.Error, tc.code, tc.retryable, tc.message)
			}
			if len(payload) != 0 {
				t.Fatalf("error result payload = %d bytes", len(payload))
			}
		})
	}
}

type wrappedError struct{ err error }

func (e *wrappedError) Error() string { return "wrapped: " + e.err.Error() }
func (e *wrappedError) Unwrap() error { return e.err }

func TestE2EWebTaskListDispatchAndParams(t *testing.T) {
	fake := &fakeWebTask{result: map[string]any{"jobs": []map[string]any{}}}
	s := newE2EStackWithOptions(t, e2eStackOptions{webTask: fake})
	dev := s.pairDevice("webtask-list")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if !e2eContains(welcome.Capabilities, "webtask.v1") {
		t.Fatalf("welcome capabilities = %v, want webtask.v1", welcome.Capabilities)
	}

	// Absent params and an exact empty object are both accepted.
	if _, _ = c.requestOK(ctx, "webtask.v1", "list", "", nil, nil); fake.calls[len(fake.calls)-1] != "list" {
		t.Fatalf("list with absent params did not dispatch: %v", fake.calls)
	}
	if _, _ = c.requestOK(ctx, "webtask.v1", "list", "", map[string]any{}, nil); fake.calls[len(fake.calls)-1] != "list" {
		t.Fatalf("list with empty params did not dispatch: %v", fake.calls)
	}
	if got := fake.lastParams(); len(got) != 0 {
		t.Fatalf("list params reached service = %v, want empty", got)
	}

	// Any params are rejected before dispatch.
	c.expectError(ctx, "webtask.v1", "list", "", map[string]any{"extra": true}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "list", "", map[string]any{"jobId": "job-1"}, "webtask.invalid_request")
	if got := fake.callCount(); got != 2 {
		t.Fatalf("fake web task calls = %d, want 2 valid list dispatches: %v", got, fake.calls)
	}
}

func TestE2EWebTaskNilHidesCapability(t *testing.T) {
	s := newE2EStackWithOptions(t, e2eStackOptions{})
	dev := s.pairDevice("webtask-nil")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if e2eContains(welcome.Capabilities, "webtask.v1") {
		t.Fatalf("nil service advertised webtask.v1: %v", welcome.Capabilities)
	}
	c.expectError(ctx, "webtask.v1", "probe", "", map[string]any{"url": "http://example.com/a"}, "webtask.unavailable")
	c.expectError(ctx, "webtask.v1", "list", "", nil, "webtask.unavailable")
}

func TestE2EWebTaskRealServiceProbeDownloadStatusCancel(t *testing.T) {
	s := newE2EStack(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/file.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("kernel-e2e-payload"))
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>login</html>"))
		case "/slow.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			for {
				select {
				case <-r.Context().Done():
					return
				default:
				}
				if _, err := w.Write([]byte("0123456789abcdef")); err != nil {
					return
				}
				flusher.Flush()
				time.Sleep(2 * time.Millisecond)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reg, err := workspacepkg.NewLegacyRegistry(s.workspace, "Workspace", nil, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("seed webtask workspace registry: %v", err)
	}
	svc, err := webtask.New(webtask.Options{
		Workspaces:   reg,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("webtask.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := svc.Shutdown(ctx); err != nil {
			t.Errorf("webtask shutdown: %v", err)
		}
	})
	// Install the real core service before the connection so the welcome
	// advertises webtask.v1 without going through any plugin.
	s.kernel.deps.WebTask = svc

	dev := s.pairDevice("webtask-real")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if !e2eContains(welcome.Capabilities, "webtask.v1") {
		t.Fatalf("welcome capabilities = %v, want webtask.v1", welcome.Capabilities)
	}

	probe, _ := c.requestOK(ctx, "webtask.v1", "probe", "", map[string]any{"url": srv.URL + "/file.bin"}, nil)
	if probe["direct"] != true {
		t.Fatalf("probe result = %v", probe)
	}
	htmlProbe, _ := c.requestOK(ctx, "webtask.v1", "probe", "", map[string]any{"url": srv.URL + "/html"}, nil)
	if htmlProbe["direct"] != false || htmlProbe["reason"] != "html_page" {
		t.Fatalf("html probe result = %v", htmlProbe)
	}

	download, _ := c.requestOK(ctx, "webtask.v1", "download", "", map[string]any{
		"url": srv.URL + "/file.bin", "workspaceId": workspacepkg.LegacyWorkspaceID, "path": "work/webtask/e2e.bin",
	}, nil)
	jobID, _ := download["jobId"].(string)
	if jobID == "" {
		t.Fatalf("download result = %v", download)
	}
	var final map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _ := c.requestOK(ctx, "webtask.v1", "status", "", map[string]any{"jobId": jobID}, nil)
		if status["state"] == "succeeded" {
			final = status
			break
		}
		if status["state"] == "failed" || status["state"] == "canceled" {
			t.Fatalf("download job ended unexpectedly: %v", status)
		}
		if time.Now().After(deadline) {
			t.Fatalf("download job did not finish: %v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if final["error"] != "" || final["path"] != "work/webtask/e2e.bin" {
		t.Fatalf("final status = %v", final)
	}
	data, err := os.ReadFile(filepath.Join(s.workspace, "work", "webtask", "e2e.bin"))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(data) != "kernel-e2e-payload" {
		t.Fatalf("downloaded content = %q", data)
	}

	// Cancel a running kernel-dispatched job and verify cleanup.
	slow, _ := c.requestOK(ctx, "webtask.v1", "download", "", map[string]any{
		"url": srv.URL + "/slow.bin", "workspaceId": workspacepkg.LegacyWorkspaceID, "path": "work/webtask/cancel.bin",
	}, nil)
	slowID, _ := slow["jobId"].(string)
	if slowID == "" {
		t.Fatalf("slow download result = %v", slow)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		status, _ := c.requestOK(ctx, "webtask.v1", "status", "", map[string]any{"jobId": slowID}, nil)
		if n, _ := status["bytes"].(interface{ Int64() (int64, error) }); n != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slow job made no progress: %v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelRes, _ := c.requestOK(ctx, "webtask.v1", "cancel", "", map[string]any{"jobId": slowID}, nil)
	if cancelRes["state"] != "canceled" {
		t.Fatalf("cancel result = %v", cancelRes)
	}
	if _, err := os.Stat(filepath.Join(s.workspace, "work", "webtask", "cancel.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled target exists: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(s.workspace, "work", "webtask", ".platform-webtask-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temp files after kernel cancel = %v", matches)
	}

	// list routes through the real service and exposes metadata without URLs.
	list, _ := c.requestOK(ctx, "webtask.v1", "list", "", map[string]any{}, nil)
	entries, ok := list["jobs"].([]any)
	if !ok || len(entries) < 2 {
		t.Fatalf("webtask list = %v, want at least 2 retained jobs", list)
	}
	found := false
	for _, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("webtask list job = %T, want object", raw)
		}
		if _, leaked := entry["url"]; leaked {
			t.Fatalf("webtask list leaked URL: %v", entry)
		}
		if entry["jobId"] == jobID {
			found = true
			if entry["state"] != "succeeded" || entry["path"] != "work/webtask/e2e.bin" || entry["error"] != "" {
				t.Fatalf("webtask list e2e job = %v", entry)
			}
		}
	}
	if !found {
		t.Fatalf("webtask list missing completed job %q: %v", jobID, entries)
	}
}

func TestE2EWebTaskRetryRouteAndListShape(t *testing.T) {
	s := newE2EStack(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("kernel-retry-payload"))
	}))
	defer srv.Close()

	reg, err := workspacepkg.NewLegacyRegistry(s.workspace, "Workspace", nil, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("seed webtask workspace registry: %v", err)
	}
	svc, err := webtask.New(webtask.Options{
		Workspaces:   reg,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("webtask.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := svc.Shutdown(ctx); err != nil {
			t.Errorf("webtask shutdown: %v", err)
		}
	})
	s.kernel.deps.WebTask = svc

	dev := s.pairDevice("webtask-retry")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _ := s.connect(ctx, dev)

	waitState := func(jobID, want string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			st, _ := c.requestOK(ctx, "webtask.v1", "status", "", map[string]any{"jobId": jobID}, nil)
			if st["state"] == want {
				return st
			}
			if time.Now().After(deadline) {
				t.Fatalf("job %s state = %v, want %s", jobID, st["state"], want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	listEntry := func(jobID string) map[string]any {
		t.Helper()
		list, _ := c.requestOK(ctx, "webtask.v1", "list", "", map[string]any{}, nil)
		entries, ok := list["jobs"].([]any)
		if !ok {
			t.Fatalf("webtask list = %v", list)
		}
		for _, raw := range entries {
			if entry, ok := raw.(map[string]any); ok && entry["jobId"] == jobID {
				return entry
			}
		}
		t.Fatalf("webtask list missing job %q: %v", jobID, entries)
		return nil
	}

	download, _ := c.requestOK(ctx, "webtask.v1", "download", "", map[string]any{
		"url": srv.URL + "/file.bin", "workspaceId": workspacepkg.LegacyWorkspaceID, "path": "retry/out.bin",
	}, nil)
	oldID, _ := download["jobId"].(string)
	if oldID == "" {
		t.Fatalf("download result = %v", download)
	}
	if st := waitState(oldID, "failed"); st["error"] != "webtask.not_direct" {
		t.Fatalf("failed job status = %v", st)
	}
	oldEntry := listEntry(oldID)
	if oldEntry["retryable"] != true {
		t.Fatalf("failed job list entry = %v, want retryable true", oldEntry)
	}
	for _, key := range []string{"url", "workspaceId", "cookie", "authorization"} {
		if _, leaked := oldEntry[key]; leaked {
			t.Fatalf("list leaked %q: %v", key, oldEntry)
		}
	}

	// Kernel param validation for retry before dispatch.
	c.expectError(ctx, "webtask.v1", "retry", "", nil, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{}, "webtask.invalid_request")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": "missing"}, "webtask.not_found")
	c.expectError(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": oldID, "extra": true}, "webtask.invalid_request")

	retry, _ := c.requestOK(ctx, "webtask.v1", "retry", "", map[string]any{"jobId": oldID}, nil)
	newID, _ := retry["jobId"].(string)
	if newID == "" || newID == oldID {
		t.Fatalf("retry result = %v, want a new jobId", retry)
	}
	if st := waitState(newID, "succeeded"); st["path"] != "retry/out.bin" || st["error"] != "" {
		t.Fatalf("retried job status = %v", st)
	}
	if old := waitState(oldID, "failed"); old["path"] != "retry/out.bin" {
		t.Fatalf("old job changed after retry: %v", old)
	}
	if entry := listEntry(oldID); entry["retryable"] != true || entry["state"] != "failed" {
		t.Fatalf("old job list entry after retry = %v", entry)
	}
	if entry := listEntry(newID); entry["retryable"] != false || entry["state"] != "succeeded" ||
		entry["path"] != "retry/out.bin" || entry["error"] != "" {
		t.Fatalf("new job list entry = %v", entry)
	}
	// Status keeps its original six-field shape (no retryable).
	status, _ := c.requestOK(ctx, "webtask.v1", "status", "", map[string]any{"jobId": newID}, nil)
	for _, key := range []string{"jobId", "state", "bytes", "total", "path", "error"} {
		if _, ok := status[key]; !ok {
			t.Fatalf("status missing %q: %v", key, status)
		}
	}
	if len(status) != 6 {
		t.Fatalf("status fields = %v, want exactly 6", status)
	}
	data, err := os.ReadFile(filepath.Join(s.workspace, "retry", "out.bin"))
	if err != nil || string(data) != "kernel-retry-payload" {
		t.Fatalf("retried target = %q, %v", data, err)
	}
}
