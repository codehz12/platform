package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"platform/pkg/protocol"
)

// writeStaticFixture 创建最小 PWA 静态目录：入口 HTML、哈希资源与 manifest。
func writeStaticFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"index.html":            "<!doctype html><html><body><div id=app></div><script type=module src=/assets/app-abc123.js></script></body></html>",
		"assets/app-abc123.js":  "console.log('ok')",
		"manifest.webmanifest":  "{\"name\":\"Platform\"}",
		"assets/app-abc123.css": "body{color:#000}",
	}
	for name, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return dir
}

// parseCSP 把策略拆成 directive -> 源列表（按空白分隔）。
func parseCSP(t *testing.T, header string) map[string][]string {
	t.Helper()
	directives := map[string][]string{}
	for _, part := range strings.Split(header, ";") {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		if _, dup := directives[fields[0]]; dup {
			t.Fatalf("CSP declares %q more than once: %q", fields[0], header)
		}
		directives[fields[0]] = fields[1:]
	}
	return directives
}

func TestStaticResponsesSetStrictCSP(t *testing.T) {
	srv := New(Options{PWAOrigin: testOrigin, StaticDir: writeStaticFixture(t)})

	cases := []struct {
		path        string
		cache       string
		contentType string
	}{
		{"/", "no-cache", "text/html"},
		{"/assets/app-abc123.js", "public, max-age=31536000, immutable", "javascript"},
		{"/manifest.webmanifest", "no-cache", ""},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", tc.path, rr.Code)
			}
			header := rr.Header().Get("Content-Security-Policy")
			if header == "" {
				t.Fatalf("GET %s has no Content-Security-Policy", tc.path)
			}
			if got := rr.Header().Get("Cache-Control"); got != tc.cache {
				t.Errorf("Cache-Control = %q, want %q", got, tc.cache)
			}
			if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if tc.contentType != "" {
				if got := rr.Header().Get("Content-Type"); !strings.Contains(got, tc.contentType) {
					t.Errorf("Content-Type = %q, want contains %q", got, tc.contentType)
				}
			}

			d := parseCSP(t, header)
			wantExact := map[string][]string{
				"default-src":     {"'self'"},
				"script-src":      {"'self'"},
				"img-src":         {"'self'", "data:", "blob:"},
				"font-src":        {"'self'"},
				"connect-src":     {"'self'"},
				"worker-src":      {"'self'"},
				"manifest-src":    {"'self'"},
				"object-src":      {"'none'"},
				"base-uri":        {"'self'"},
				"frame-ancestors": {"'none'"},
				"form-action":     {"'self'"},
			}
			for name, want := range wantExact {
				got, ok := d[name]
				if !ok {
					t.Errorf("CSP is missing %s: %q", name, header)
					continue
				}
				if strings.Join(got, " ") != strings.Join(want, " ") {
					t.Errorf("%s = %v, want %v", name, got, want)
				}
			}
			// xterm.js 运行时动态插入 <style>（主题/尺寸），内容随运行时尺寸变化，
			// 无法用 hash/nonce；只允许 style 的内联，脚本/对象/连接保持严格。
			if got := strings.Join(d["style-src"], " "); got != "'self' 'unsafe-inline'" {
				t.Errorf("style-src = %q, want 'self' 'unsafe-inline'", got)
			}
			if strings.Contains(header, "unsafe-eval") {
				t.Errorf("CSP must not allow unsafe-eval: %q", header)
			}
			if strings.Contains(header, "http://") || strings.Contains(header, "https://") ||
				strings.Contains(header, "*") {
				t.Errorf("CSP must not allow network sources: %q", header)
			}
			for _, forbidden := range []string{"script-src-elem", "script-src-attr", "frame-src"} {
				if _, ok := d[forbidden]; ok {
					t.Errorf("CSP unexpectedly sets %s: %q", forbidden, header)
				}
			}
		})
	}
}

func TestStaticSecurityHeadersOnHeadAndMissingFiles(t *testing.T) {
	srv := New(Options{PWAOrigin: testOrigin, StaticDir: writeStaticFixture(t)})

	req := httptest.NewRequest(http.MethodHead, "/", nil)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("HEAD / status = %d, want 200", rr.Code)
	}
	if rr.Header().Get("Content-Security-Policy") == "" {
		t.Error("HEAD / has no Content-Security-Policy")
	}
	if rr.Body.Len() != 0 {
		t.Errorf("HEAD / body length = %d, want 0", rr.Body.Len())
	}

	// 404 仍带安全头，避免错误页被当成无策略内容。
	req = httptest.NewRequest(http.MethodGet, "/missing.html", nil)
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET /missing.html status = %d, want 404", rr.Code)
	}
	if rr.Header().Get("Content-Security-Policy") == "" {
		t.Error("404 static response has no Content-Security-Policy")
	}
}

func TestAPIAndWSResponsesDoNotInheritStaticCSP(t *testing.T) {
	a := &stubAuth{pairResult: "dev-1"}
	srv := New(Options{PWAOrigin: testOrigin, StaticDir: writeStaticFixture(t), Auth: a})

	rr := postJSON(t, srv, "/api/pair",
		`{"code":"pc","publicKey":{"kty":"EC","crv":"P-256","x":"a","y":"b"}}`,
		testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/pair status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Security-Policy"); got != "" {
		t.Errorf("API response must not carry static CSP, got %q", got)
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "" {
		t.Errorf("API response must not carry static nosniff header, got %q", got)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("API Cache-Control = %q, want no-store", got)
	}

	// /ws 无 Core 时返回 JSON 错误（未升级），同样不应带静态 CSP。
	req := httptest.NewRequest(http.MethodGet, "/ws", nil)
	req.Header.Set("Origin", testOrigin)
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /ws without core status = %d, want 503; body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Security-Policy"); got != "" {
		t.Errorf("/ws response must not carry static CSP, got %q", got)
	}
}

// 需要真实 auth 的配对端点不应被静态 CSP 包住；这个测试用一个总是返回
// auth.failed 的 stub 覆盖非 2xx API 响应。
func TestAPIErrorResponsesDoNotInheritStaticCSP(t *testing.T) {
	a := &stubAuth{pairErr: protocol.NewError("auth.failed", "pairing failed", false)}
	srv := New(Options{PWAOrigin: testOrigin, StaticDir: writeStaticFixture(t), Auth: a})
	rr := postJSON(t, srv, "/api/pair",
		`{"code":"pc","publicKey":{"kty":"EC","crv":"P-256","x":"a","y":"b"}}`,
		testOrigin, "application/json")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/pair status = %d, want 401", rr.Code)
	}
	if got := rr.Header().Get("Content-Security-Policy"); got != "" {
		t.Errorf("API error response must not carry static CSP, got %q", got)
	}
}

func TestStaticDirectoriesAreServedWithoutCSPBypass(t *testing.T) {
	// 目录请求会重定向/列目录？http.FileServer 对目录重定向到带斜杠的路径；
	// 无论最终响应如何，重定向与目录内容都先经过静态安全头设置。
	dir := writeStaticFixture(t)
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := New(Options{PWAOrigin: testOrigin, StaticDir: dir})
	req := httptest.NewRequest(http.MethodGet, "/assets", nil)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusMovedPermanently && rr.Code != http.StatusOK {
		t.Fatalf("GET /assets status = %d, want 301 or 200", rr.Code)
	}
	if rr.Header().Get("Content-Security-Policy") == "" {
		t.Error("directory response has no Content-Security-Policy")
	}
}
