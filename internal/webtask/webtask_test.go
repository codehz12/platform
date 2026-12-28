package webtask

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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

	"platform/internal/workspace"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestService(t *testing.T, opts Options) *Service {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger = discardLogger()
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := svc.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return svc
}

func testRegistry(t *testing.T, root string) *workspace.Registry {
	t.Helper()
	reg, err := workspace.NewLegacyRegistry(root, "Workspace", nil, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("NewLegacyRegistry: %v", err)
	}
	return reg
}

func request(t *testing.T, svc *Service, op string, params map[string]any) (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return svc.Handle(ctx, op, params)
}

func mustRequestOK(t *testing.T, svc *Service, op string, params map[string]any) map[string]any {
	t.Helper()
	res, err := request(t, svc, op, params)
	if err != nil {
		t.Fatalf("%s failed: %v", op, err)
	}
	return res
}

func requireErrorCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got nil", code)
	}
	var werr *Error
	if !errors.As(err, &werr) {
		t.Fatalf("error %v is not *webtask.Error", err)
	}
	if werr.Code != code {
		t.Fatalf("error code = %q, want %q (message %q)", werr.Code, code, werr.Message)
	}
}

func statusOf(t *testing.T, svc *Service, jobID string) map[string]any {
	t.Helper()
	res, err := request(t, svc, "status", map[string]any{"jobId": jobID})
	if err != nil {
		t.Fatalf("status(%s): %v", jobID, err)
	}
	return res
}

func waitTerminal(t *testing.T, svc *Service, jobID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		res := statusOf(t, svc, jobID)
		switch res["state"] {
		case StateSucceeded, StateFailed, StateCanceled:
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s did not terminate; last status %v", jobID, res)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForBytes(t *testing.T, svc *Service, jobID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		res := statusOf(t, svc, jobID)
		if n, _ := res["bytes"].(int64); n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s made no progress; last status %v", jobID, res)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tempFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, reservedTempPrefix+"*"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	return matches
}

func downloadJob(t *testing.T, svc *Service, url, workspaceID, path string) string {
	t.Helper()
	res, err := request(t, svc, "download", map[string]any{
		"url": url, "workspaceId": workspaceID, "path": path,
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	jobID, _ := res["jobId"].(string)
	if jobID == "" {
		t.Fatalf("download result = %v, want jobId", res)
	}
	return jobID
}

func TestProbePublicOnlyURLSafety(t *testing.T) {
	svc := newTestService(t, Options{})
	cases := []struct {
		url    string
		reason string
	}{
		{"http://127.0.0.1/x", "private_address"},
		{"http://10.0.0.1/x", "private_address"},
		{"http://172.16.0.1/x", "private_address"},
		{"http://192.168.1.1/x", "private_address"},
		{"http://169.254.169.254/latest", "private_address"},
		{"http://100.64.0.1/x", "private_address"},
		{"http://224.0.0.1/x", "private_address"},
		{"http://0.0.0.0/x", "private_address"},
		{"http://[::1]/x", "private_address"},
		{"http://[fc00::1]/x", "private_address"},
		{"http://[fe80::1]/x", "private_address"},
		{"http://[ff02::1]/x", "private_address"},
		{"http://[::]/x", "private_address"},
		{"http://[::ffff:127.0.0.1]/x", "private_address"},
		{"http://[2001:db8::1]/x", "private_address"},
		{"ftp://example.com/file", "unsupported_url"},
		{"file:///etc/passwd", "unsupported_url"},
		{"javascript:alert(1)", "unsupported_url"},
		{"//example.com/file", "unsupported_url"},
		{"http:///file", "unsupported_url"},
		{"http://user:pass@example.com/file", "unsupported_url"},
		{"http://example.com:99999/file", "unsupported_url"},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%02d_%s", i, tc.url), func(t *testing.T) {
			res, err := request(t, svc, "probe", map[string]any{"url": tc.url})
			if err != nil {
				t.Fatalf("probe(%s) RPC error: %v", tc.url, err)
			}
			if res["direct"] != false {
				t.Fatalf("probe(%s) direct = %v", tc.url, res["direct"])
			}
			if res["reason"] != tc.reason {
				t.Fatalf("probe(%s) reason = %v, want %q", tc.url, res["reason"], tc.reason)
			}
			for _, key := range []string{"direct", "reason", "status", "contentType", "filename", "size", "finalUrl"} {
				if _, ok := res[key]; !ok {
					t.Fatalf("probe(%s) missing field %q: %v", tc.url, key, res)
				}
			}
		})
	}
}

func TestProbeHostnamePrivateAndDNSFailure(t *testing.T) {
	svc := newTestService(t, Options{})
	svc.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "private.test" {
			return []net.IPAddr{{IP: net.ParseIP("10.1.2.3")}}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	res := mustRequestOK(t, svc, "probe", map[string]any{"url": "http://private.test/file"})
	if res["reason"] != "private_address" {
		t.Fatalf("private hostname reason = %v", res["reason"])
	}
	res = mustRequestOK(t, svc, "probe", map[string]any{"url": "http://missing.test/file"})
	if res["reason"] != "network" {
		t.Fatalf("DNS failure reason = %v", res["reason"])
	}
}

func TestProbeDirectMetadataAndClassification(t *testing.T) {
	payload := []byte("binary-data-1234567890")
	var rangeHeader atomic.Value
	var cookieHeader atomic.Value
	var authHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader.Store(r.Header.Get("Range"))
		cookieHeader.Store(r.Header.Get("Cookie"))
		authHeader.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		case "/attachment":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="report.html"`)
			_, _ = w.Write([]byte("<html>ignored</html>"))
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>login</html>"))
		case "/xhtml":
			w.Header().Set("Content-Type", "application/xhtml+xml")
			_, _ = w.Write([]byte("<html/>"))
		case "/filename-star":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename*=UTF-8''%E4%B8%AD%E6%96%87.txt`)
			_, _ = w.Write(payload)
		case "/redirect":
			http.Redirect(w, r, "/binary", http.StatusFound)
		case "/401":
			w.WriteHeader(http.StatusUnauthorized)
		case "/403":
			w.WriteHeader(http.StatusForbidden)
		case "/407":
			w.WriteHeader(http.StatusProxyAuthRequired)
		case "/404":
			w.WriteHeader(http.StatusNotFound)
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html/>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{AllowPrivate: true})

	binaryRes := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/binary"})
	if binaryRes["direct"] != true || binaryRes["reason"] != "content_type" {
		t.Fatalf("binary probe = %v", binaryRes)
	}
	if binaryRes["status"] != http.StatusOK || binaryRes["contentType"] != "application/octet-stream" {
		t.Fatalf("binary metadata = %v", binaryRes)
	}
	if binaryRes["filename"] != "binary" || binaryRes["finalUrl"] != srv.URL+"/binary" {
		t.Fatalf("binary filename/finalUrl = %v", binaryRes)
	}
	if binaryRes["size"] != int64(len(payload)) {
		t.Fatalf("binary size = %v, want %d", binaryRes["size"], len(payload))
	}
	if rangeHeader.Load() != "bytes=0-0" {
		t.Fatalf("probe Range header = %v, want bytes=0-0", rangeHeader.Load())
	}
	if cookieHeader.Load() != "" || authHeader.Load() != "" {
		t.Fatalf("probe sent credentials: cookie=%v auth=%v", cookieHeader.Load(), authHeader.Load())
	}

	attachmentRes := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/attachment"})
	if attachmentRes["direct"] != true || attachmentRes["reason"] != "attachment" || attachmentRes["filename"] != "report.html" {
		t.Fatalf("attachment probe = %v", attachmentRes)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/html"}); res["direct"] != false || res["reason"] != "html_page" {
		t.Fatalf("html probe = %v", res)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/xhtml"}); res["direct"] != false || res["reason"] != "html_page" {
		t.Fatalf("xhtml probe = %v", res)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/filename-star"}); res["direct"] != true || res["filename"] != "中文.txt" {
		t.Fatalf("filename* probe = %v", res)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/"}); res["direct"] != false || res["reason"] != "html_page" || res["filename"] != "download" {
		t.Fatalf("fallback filename probe = %v", res)
	}
	for _, path := range []string{"/401", "/403", "/407"} {
		res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + path})
		if res["direct"] != false || res["reason"] != "auth_required" {
			t.Fatalf("%s probe = %v", path, res)
		}
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/404"}); res["direct"] != false || res["reason"] != "http_status" || res["status"] != http.StatusNotFound {
		t.Fatalf("404 probe = %v", res)
	}
	redirectRes := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/redirect"})
	if redirectRes["direct"] != true || redirectRes["finalUrl"] != srv.URL+"/binary" || redirectRes["filename"] != "binary" {
		t.Fatalf("redirect probe = %v", redirectRes)
	}
}

func TestProbeTooLargeAndTimeout(t *testing.T) {
	large := bytes.Repeat([]byte("x"), 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(large)))
			_, _ = w.Write(large)
		case "/range":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-0/999999")
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		case "/range-small":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", "bytes 0-0/20")
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case "/slowbody":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	svc := newTestService(t, Options{AllowPrivate: true, MaxDownloadBytes: 100})
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/large"}); res["direct"] != false || res["reason"] != "too_large" {
		t.Fatalf("large probe = %v", res)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": srv.URL + "/range"}); res["direct"] != false || res["reason"] != "too_large" {
		t.Fatalf("range probe = %v", res)
	}
	// A 206 response carries the total size in Content-Range, not the one-byte
	// Content-Length of the requested range.
	small := newTestService(t, Options{AllowPrivate: true, MaxDownloadBytes: 1000})
	if res := mustRequestOK(t, small, "probe", map[string]any{"url": srv.URL + "/range-small"}); res["direct"] != true || res["size"] != int64(20) {
		t.Fatalf("small range probe = %v", res)
	}
	timeoutSvc := newTestService(t, Options{AllowPrivate: true, ProbeTimeout: 60 * time.Millisecond})
	if res := mustRequestOK(t, timeoutSvc, "probe", map[string]any{"url": srv.URL + "/slow"}); res["direct"] != false || res["reason"] != "timeout" {
		t.Fatalf("timeout probe = %v", res)
	}
	if res := mustRequestOK(t, timeoutSvc, "probe", map[string]any{"url": srv.URL + "/slowbody"}); res["direct"] != false || res["reason"] != "timeout" {
		t.Fatalf("slow body timeout probe = %v", res)
	}
}

func roundTripFunc(fn func(*http.Request) (*http.Response, error)) http.RoundTripper {
	return roundTripper(fn)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func redirectResponse(req *http.Request, location string) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusFound,
		Status:        "302 Found",
		Header:        http.Header{"Location": []string{location}},
		Body:          io.NopCloser(strings.NewReader("")),
		ContentLength: 0,
		Request:       req,
	}
}

func TestProbeRedirectRevalidation(t *testing.T) {
	svc := newTestService(t, Options{})
	svc.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "public.test":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		case "private.test":
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.7")}}, nil
		default:
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
	}
	svc.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/private":
			return redirectResponse(r, "http://private.test/secret"), nil
		case "/scheme":
			return redirectResponse(r, "file:///etc/passwd"), nil
		case "/loop":
			return redirectResponse(r, "http://public.test/loop"), nil
		default:
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
		}
	})

	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": "http://public.test/private"}); res["direct"] != false || res["reason"] != "private_address" {
		t.Fatalf("private redirect probe = %v", res)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": "http://public.test/scheme"}); res["direct"] != false || res["reason"] != "unsupported_url" {
		t.Fatalf("scheme redirect probe = %v", res)
	}
	if res := mustRequestOK(t, svc, "probe", map[string]any{"url": "http://public.test/loop"}); res["direct"] != false || res["reason"] != "network" {
		t.Fatalf("redirect loop probe = %v", res)
	}
}

func TestProbeParams(t *testing.T) {
	svc := newTestService(t, Options{})
	for _, tc := range []struct {
		params map[string]any
		code   string
	}{
		{nil, CodeInvalidRequest},
		{map[string]any{}, CodeInvalidRequest},
		{map[string]any{"url": 7}, CodeInvalidRequest},
		{map[string]any{"url": ""}, CodeInvalidRequest},
		{map[string]any{"url": "http://127.0.0.1/", "extra": true}, CodeInvalidRequest},
	} {
		_, err := request(t, svc, "probe", tc.params)
		requireErrorCode(t, err, tc.code)
	}
	if _, err := request(t, svc, "nope", nil); err == nil {
		t.Fatal("unknown op returned nil error")
	}
}

func TestDownloadSuccessAtomic(t *testing.T) {
	root := t.TempDir()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseJob()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		half := len(payload) / 2
		_, _ = w.Write(payload[:half])
		w.(http.Flusher).Flush()
		once.Do(func() { close(started) })
		<-release
		_, _ = w.Write(payload[half:])
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	jobID := downloadJob(t, svc, srv.URL+"/file.bin", workspace.LegacyWorkspaceID, "dir/sub/file.bin")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start streaming")
	}
	waitForBytes(t, svc, jobID)

	target := filepath.Join(root, "dir", "sub", "file.bin")
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists before download completed: %v", err)
	}
	if temps := tempFiles(t, filepath.Dir(target)); len(temps) != 1 {
		t.Fatalf("temp files while running = %v, want exactly one", temps)
	}
	releaseJob()
	status := waitTerminal(t, svc, jobID)
	if status["state"] != StateSucceeded || status["error"] != "" {
		t.Fatalf("final status = %v", status)
	}
	if status["bytes"] != int64(len(payload)) || status["total"] != int64(len(payload)) || status["path"] != "dir/sub/file.bin" {
		t.Fatalf("final progress = %v", status)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("target content mismatch (%d bytes)", len(data))
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("target mode = %v, want 0644", info.Mode().Perm())
	}
	if temps := tempFiles(t, filepath.Dir(target)); len(temps) != 0 {
		t.Fatalf("temp files after success = %v", temps)
	}
}

func TestDownloadExists(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "exists.bin"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	_, err := request(t, svc, "download", map[string]any{
		"url": "http://127.0.0.1:1/new.bin", "workspaceId": workspace.LegacyWorkspaceID, "path": "exists.bin",
	})
	requireErrorCode(t, err, CodeExists)
	data, _ := os.ReadFile(filepath.Join(root, "exists.bin"))
	if string(data) != "old" {
		t.Fatalf("existing target was modified: %q", data)
	}
}

func TestDownloadRejectsNonDirect(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>login</html>"))
		case "/auth":
			w.WriteHeader(http.StatusUnauthorized)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	for _, tc := range []struct {
		path string
		url  string
		code string
	}{
		{"html/out.bin", srv.URL + "/html", CodeNotDirect},
		{"auth/out.bin", srv.URL + "/auth", CodeAuthRequired},
		{"missing/out.bin", srv.URL + "/missing", CodeNotFound},
	} {
		jobID := downloadJob(t, svc, tc.url, workspace.LegacyWorkspaceID, tc.path)
		status := waitTerminal(t, svc, jobID)
		if status["state"] != StateFailed || status["error"] != tc.code {
			t.Fatalf("%s status = %v, want failed %s", tc.path, status, tc.code)
		}
		target := filepath.Join(root, filepath.FromSlash(tc.path))
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s target exists after failure: %v", tc.path, err)
		}
		if temps := tempFiles(t, filepath.Dir(target)); len(temps) != 0 {
			t.Fatalf("%s temp files after failure = %v", tc.path, temps)
		}
	}
}

func TestDownloadCancelCleanup(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		chunk := bytes.Repeat([]byte("x"), 4096)
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			if _, err := w.Write(chunk); err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(2 * time.Millisecond)
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	jobID := downloadJob(t, svc, srv.URL+"/stream.bin", workspace.LegacyWorkspaceID, "cancel/out.bin")
	waitForBytes(t, svc, jobID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := svc.Handle(ctx, "cancel", map[string]any{"jobId": jobID})
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if res["state"] != StateCanceled {
		t.Fatalf("cancel result = %v", res)
	}
	status := statusOf(t, svc, jobID)
	if status["state"] != StateCanceled || status["error"] != "" {
		t.Fatalf("status after cancel = %v", status)
	}
	if _, err := os.Stat(filepath.Join(root, "cancel", "out.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists after cancel: %v", err)
	}
	if temps := tempFiles(t, filepath.Join(root, "cancel")); len(temps) != 0 {
		t.Fatalf("temp files after cancel = %v", temps)
	}
}

func TestDownloadMaxSize(t *testing.T) {
	root := t.TempDir()
	body := bytes.Repeat([]byte("z"), 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.URL.Path == "/known" {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		for i := 0; i < len(body); i += 64 {
			end := i + 64
			if end > len(body) {
				end = len(body)
			}
			_, _ = w.Write(body[i:end])
			flusher.Flush()
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true, MaxDownloadBytes: 256})
	for _, path := range []string{"/known", "/chunked"} {
		targetPath := "too-large" + strings.ReplaceAll(path, "/", "-") + ".bin"
		jobID := downloadJob(t, svc, srv.URL+path, workspace.LegacyWorkspaceID, targetPath)
		status := waitTerminal(t, svc, jobID)
		if status["state"] != StateFailed || status["error"] != CodeTooLarge {
			t.Fatalf("%s status = %v, want failed %s", path, status, CodeTooLarge)
		}
		if _, err := os.Stat(filepath.Join(root, targetPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s target exists after too_large: %v", path, err)
		}
		if temps := tempFiles(t, root); len(temps) != 0 {
			t.Fatalf("%s temp files after too_large = %v", path, temps)
		}
	}
}

func TestDownloadWorkspaceUnavailable(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("unused"))
	}))
	defer srv.Close()

	disabled := testRegistry(t, root)
	disabled.Workspaces[0].Enabled = false
	disabled.DefaultWorkspaceID = ""
	cases := []struct {
		name string
		opts Options
	}{
		{"nil registry", Options{AllowPrivate: true}},
		{"missing workspace", Options{Workspaces: testRegistry(t, root), AllowPrivate: true}},
		{"disabled workspace", Options{Workspaces: disabled, AllowPrivate: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(t, tc.opts)
			workspaceID := workspace.LegacyWorkspaceID
			if tc.name == "missing workspace" {
				workspaceID = "ws-missing"
			}
			_, err := request(t, svc, "download", map[string]any{
				"url": srv.URL + "/x", "workspaceId": workspaceID, "path": "out.bin",
			})
			requireErrorCode(t, err, CodeWorkspaceUnavailable)
		})
	}
	missingRoot := testRegistry(t, root)
	missingRoot.Workspaces[0].HostRoot = filepath.Join(root, "does-not-exist")
	svc := newTestService(t, Options{Workspaces: missingRoot, AllowPrivate: true})
	_, err := request(t, svc, "download", map[string]any{
		"url": srv.URL + "/x", "workspaceId": workspace.LegacyWorkspaceID, "path": "out.bin",
	})
	requireErrorCode(t, err, CodeWorkspaceUnavailable)
}

func TestDownloadPathTraversalReservedAndSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plain.bin"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})

	for _, bad := range []string{
		"", "/absolute.bin", "../escape.bin", "a/../b.bin", "..", ".",
		reservedTempPrefix + "x", "sub/" + reservedTempPrefix + "x.tmp", "sub/" + reservedTempPrefix + "x/file.bin",
		"escape/file.bin", "plain.bin/child.bin",
	} {
		t.Run(bad, func(t *testing.T) {
			_, err := request(t, svc, "download", map[string]any{
				"url": "http://127.0.0.1:1/never.bin", "workspaceId": workspace.LegacyWorkspaceID, "path": bad,
			})
			if err == nil {
				t.Fatalf("path %q was accepted", bad)
			}
			if bad == "escape/file.bin" || bad == "plain.bin/child.bin" {
				requireErrorCode(t, err, CodeInvalidRequest)
			} else {
				requireErrorCode(t, err, CodeInvalidRequest)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(outside, "file.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink escape created outside file: %v", err)
	}
	// An existing target that happens to be a symlink is an existing target,
	// not a target to follow or overwrite.
	if err := os.Symlink(filepath.Join(outside, "target.bin"), filepath.Join(root, "target-link.bin")); err != nil {
		t.Fatal(err)
	}
	_, err := request(t, svc, "download", map[string]any{
		"url": "http://127.0.0.1:1/x.bin", "workspaceId": workspace.LegacyWorkspaceID, "path": "target-link.bin",
	})
	requireErrorCode(t, err, CodeExists)
}

func TestDownloadURLSafety(t *testing.T) {
	root := t.TempDir()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root)})
	for _, tc := range []struct {
		url  string
		code string
	}{
		{"http://127.0.0.1:8080/x", CodePrivateAddress},
		{"http://[::1]/x", CodePrivateAddress},
		{"ftp://example.com/x", CodeUnsupportedURL},
		{"http://user:pass@example.com/x", CodeUnsupportedURL},
	} {
		_, err := request(t, svc, "download", map[string]any{
			"url": tc.url, "workspaceId": workspace.LegacyWorkspaceID, "path": "unsafe.bin",
		})
		requireErrorCode(t, err, tc.code)
	}
}

func TestDownloadRedirectToPrivateFailsJob(t *testing.T) {
	root := t.TempDir()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root)})
	svc.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "public.test":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		case "private.test":
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.7")}}, nil
		default:
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
	}
	svc.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "public.test" {
			return redirectResponse(r, "http://private.test/secret"), nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader("secret")), Request: r}, nil
	})
	jobID := downloadJob(t, svc, "http://public.test/start.bin", workspace.LegacyWorkspaceID, "out.bin")
	status := waitTerminal(t, svc, jobID)
	if status["state"] != StateFailed || status["error"] != CodePrivateAddress {
		t.Fatalf("redirect-to-private status = %v", status)
	}
	if _, err := os.Stat(filepath.Join(root, "out.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists after private redirect: %v", err)
	}
	if temps := tempFiles(t, root); len(temps) != 0 {
		t.Fatalf("temp files after private redirect = %v", temps)
	}
}

func TestDownloadExistingTargetAppearingDuringTransfer(t *testing.T) {
	root := t.TempDir()
	payload := bytes.Repeat([]byte("q"), 64*1024)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseJob()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		half := len(payload) / 2
		_, _ = w.Write(payload[:half])
		w.(http.Flusher).Flush()
		once.Do(func() { close(started) })
		<-release
		_, _ = w.Write(payload[half:])
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	jobID := downloadJob(t, svc, srv.URL+"/race.bin", workspace.LegacyWorkspaceID, "race.bin")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start streaming")
	}
	waitForBytes(t, svc, jobID)
	if err := os.WriteFile(filepath.Join(root, "race.bin"), []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	releaseJob()
	status := waitTerminal(t, svc, jobID)
	if status["state"] != StateFailed || status["error"] != CodeExists {
		t.Fatalf("race status = %v, want failed exists", status)
	}
	data, _ := os.ReadFile(filepath.Join(root, "race.bin"))
	if string(data) != "keep-me" {
		t.Fatalf("existing target was overwritten: %q", data)
	}
	if temps := tempFiles(t, root); len(temps) != 0 {
		t.Fatalf("temp files after race = %v", temps)
	}
}

func TestJobTTLAndNotFound(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("done"))
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true, JobTTL: 60 * time.Millisecond, CleanupInterval: time.Hour})
	jobID := downloadJob(t, svc, srv.URL+"/file.bin", workspace.LegacyWorkspaceID, "ttl.bin")
	if status := waitTerminal(t, svc, jobID); status["state"] != StateSucceeded {
		t.Fatalf("status = %v", status)
	}
	time.Sleep(150 * time.Millisecond)
	_, err := request(t, svc, "status", map[string]any{"jobId": jobID})
	requireErrorCode(t, err, CodeNotFound)
	_, err = request(t, svc, "cancel", map[string]any{"jobId": jobID})
	requireErrorCode(t, err, CodeNotFound)
}

func TestServiceShutdownCancelsJobs(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			if _, err := w.Write(bytes.Repeat([]byte("x"), 4096)); err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(2 * time.Millisecond)
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	jobID := downloadJob(t, svc, srv.URL+"/stream.bin", workspace.LegacyWorkspaceID, "shutdown/out.bin")
	waitForBytes(t, svc, jobID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	svc.mu.Lock()
	j := svc.jobs[jobID]
	state := ""
	if j != nil {
		state = j.state
	}
	svc.mu.Unlock()
	if state != StateCanceled {
		t.Fatalf("job state after shutdown = %q, want canceled", state)
	}
	if _, err := os.Stat(filepath.Join(root, "shutdown", "out.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists after shutdown: %v", err)
	}
	if temps := tempFiles(t, filepath.Join(root, "shutdown")); len(temps) != 0 {
		t.Fatalf("temp files after shutdown = %v", temps)
	}
	_, err := request(t, svc, "probe", map[string]any{"url": "http://127.0.0.1/"})
	requireErrorCode(t, err, CodeUnavailable)
}

func TestCancelCompletedAndMissing(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("done"))
	}))
	defer srv.Close()
	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	jobID := downloadJob(t, svc, srv.URL+"/file.bin", workspace.LegacyWorkspaceID, "done.bin")
	if status := waitTerminal(t, svc, jobID); status["state"] != StateSucceeded {
		t.Fatalf("status = %v", status)
	}
	res, err := request(t, svc, "cancel", map[string]any{"jobId": jobID})
	if err != nil {
		t.Fatalf("cancel completed: %v", err)
	}
	if res["state"] != StateSucceeded {
		t.Fatalf("cancel completed state = %v", res["state"])
	}
	_, err = request(t, svc, "status", map[string]any{"jobId": "wt-does-not-exist"})
	requireErrorCode(t, err, CodeNotFound)
	_, err = request(t, svc, "cancel", map[string]any{"jobId": "wt-does-not-exist"})
	requireErrorCode(t, err, CodeNotFound)
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"report.pdf":             "report.pdf",
		"../../etc/passwd":       "passwd",
		`..\..\windows\system32`: "system32",
		"..":                     "download",
		".":                      "download",
		"":                       "download",
		"a/b/c.txt":              "c.txt",
		"  spaced name.txt  ":    "spaced name.txt",
		"bad\x00name.txt":        "badname.txt",
		"line\nbreak":            "linebreak",
		"中文.txt":                 "中文.txt",
		strings.Repeat("a", 300): strings.Repeat("a", 300),
	}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Fatalf("sanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}
