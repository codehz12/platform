package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func staticFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><title>pwa</title>"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestStaticCSPUnchangedWithoutFrameSources(t *testing.T) {
	srv := New(Options{StaticDir: staticFixture(t)})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != staticCSP {
		t.Fatalf("CSP = %q, want unchanged %q", got, staticCSP)
	}
}

func TestStaticCSPAddsOnlyFrameSrcOrigin(t *testing.T) {
	srv := New(Options{StaticDir: staticFixture(t), FrameSources: []string{"https://app.test:8443"}})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	got := rec.Header().Get("Content-Security-Policy")
	want := staticCSP + "; frame-src 'self' https://app.test:8443"
	if got != want {
		t.Fatalf("CSP = %q, want %q", got, want)
	}
	for _, directive := range []string{"script-src 'self'", "connect-src 'self'", "frame-ancestors 'none'", "object-src 'none'"} {
		if !strings.Contains(got, directive) {
			t.Fatalf("CSP missing %q: %s", directive, got)
		}
	}
}

func TestStaticCSPAddsMultipleFrameSources(t *testing.T) {
	srv := New(Options{StaticDir: staticFixture(t), FrameSources: []string{"https://app.test:8443", "https://app.test:8444"}})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	got := rec.Header().Get("Content-Security-Policy")
	want := staticCSP + "; frame-src 'self' https://app.test:8443 https://app.test:8444"
	if got != want {
		t.Fatalf("CSP = %q, want %q", got, want)
	}
}

func TestStaticCSPIgnoresInvalidFrameSources(t *testing.T) {
	invalid := []string{
		"http://app.test:8443",
		"https://app.test:8443/path",
		"https://app.test:8443?x=1",
		"https://app.test:8443#frag",
		"https://user:pass@app.test:8443",
		"https://app.test:8443'; script-src 'unsafe-inline",
		"https://app.test:8443 https://evil.test",
		"javascript:alert(1)",
		"//app.test:8443",
	}
	srv := New(Options{StaticDir: staticFixture(t), FrameSources: invalid})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Security-Policy"); got != staticCSP {
		t.Fatalf("invalid frame sources changed CSP: %q", got)
	}
}
