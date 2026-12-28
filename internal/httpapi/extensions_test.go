package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type extensionProviderCall struct {
	extensionID     string
	version         string
	resourceVersion string
	relPath         string
}

type fakeExtensionProvider struct {
	calls    []extensionProviderCall
	data     []byte
	mimeType string
	err      error
}

func (p *fakeExtensionProvider) ReadExtensionResource(extensionID, version, resourceVersion, relPath string) ([]byte, string, error) {
	p.calls = append(p.calls, extensionProviderCall{extensionID: extensionID, version: version, resourceVersion: resourceVersion, relPath: relPath})
	if p.err != nil {
		return nil, "", p.err
	}
	return append([]byte(nil), p.data...), p.mimeType, nil
}

func TestExtensionResourceSuccessGETAndHEAD(t *testing.T) {
	provider := &fakeExtensionProvider{
		data:     []byte("<html>extension</html>"),
		mimeType: "text/html",
	}
	srv := New(Options{PWAOrigin: "https://pwa.test", ExtensionResources: provider})
	path := "/extensions/dev.example.ext/1.0.0/abc123/client/index.html"

	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body=%q", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "<html>extension</html>" {
		t.Fatalf("GET body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got, want := rec.Header().Get("Content-Security-Policy"), extensionResourceCSP; got != want {
		t.Fatalf("CSP = %q, want %q", got, want)
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "connect-src 'none'") {
		t.Fatalf("extension CSP is not the dedicated policy: %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("Referrer-Policy") != "no-referrer" ||
		rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("security/cache headers = %+v", rec.Header())
	}
	if len(provider.calls) != 1 || provider.calls[0] != (extensionProviderCall{
		extensionID: "dev.example.ext", version: "1.0.0", resourceVersion: "abc123", relPath: "client/index.html",
	}) {
		t.Fatalf("provider calls = %+v", provider.calls)
	}

	// HEAD still asks the provider for existence/headers but writes no body.
	hreq := httptest.NewRequest(http.MethodHead, path, nil)
	hrec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hrec, hreq)
	if hrec.Code != http.StatusOK || hrec.Body.Len() != 0 {
		t.Fatalf("HEAD status/body = %d/%q", hrec.Code, hrec.Body.String())
	}
	if hrec.Header().Get("Content-Type") != "text/html" ||
		hrec.Header().Get("Content-Security-Policy") != extensionResourceCSP ||
		hrec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("HEAD headers = %+v", hrec.Header())
	}
	if len(provider.calls) != 2 || provider.calls[1].relPath != "client/index.html" {
		t.Fatalf("HEAD provider calls = %+v", provider.calls)
	}
}

func TestExtensionResourceURLDecodedSegments(t *testing.T) {
	provider := &fakeExtensionProvider{data: []byte("x"), mimeType: "text/javascript"}
	srv := New(Options{ExtensionResources: provider})
	// Encoded path segments are decoded before reaching the provider; the
	// provider gets the decoded ID/relPath and the resourceVersion segment.
	req := httptest.NewRequest(http.MethodGet, "/extensions/dev%20ext/1.0.0/r%2Bv/client/a%20b.js", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("encoded GET status = %d", rec.Code)
	}
	if len(provider.calls) != 1 {
		t.Fatalf("provider calls = %+v", provider.calls)
	}
	call := provider.calls[0]
	if call.extensionID != "dev ext" || call.version != "1.0.0" || call.relPath != "client/a b.js" {
		t.Fatalf("decoded provider call = %+v", call)
	}
	if call.resourceVersion != "r+v" {
		t.Fatalf("resourceVersion = %q, want decoded r+v", call.resourceVersion)
	}
}

func TestExtensionResourceNotFoundAndErrors(t *testing.T) {
	path := "/extensions/dev.example.ext/1.0.0/abc123/client/index.html"
	validProvider := &fakeExtensionProvider{data: []byte("ok"), mimeType: "text/plain"}
	srv := New(Options{ExtensionResources: validProvider})
	for _, badPath := range []string{
		"/extensions/",
		"/extensions/a",
		"/extensions/a/b",
		"/extensions/a/b/c",
		"/extensions/a/b/c/client",
		"/extensions/a/b/c/", // missing relPath
		"/extensions/a/b/c/client/../secret.txt",
		"/extensions/a/b/c/notclient/index.html",
		"/extensions/a/b/c/client/./index.html",
		"/extensions/a/b/c/client//index.html",
	} {
		req := httptest.NewRequest(http.MethodGet, badPath, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", badPath, rec.Code)
		}
	}
	// Missing path segments must not reach the provider.
	if len(validProvider.calls) != 0 {
		t.Fatalf("invalid paths reached provider: %+v", validProvider.calls)
	}

	// Provider errors are collapsed into a generic 404 without leaking details.
	secretProvider := &fakeExtensionProvider{err: errors.New("secret /home/user/package/plugin-store")}
	secretSrv := New(Options{ExtensionResources: secretProvider})
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	secretSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("provider error status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "secret") || strings.Contains(body, "/home") || strings.Contains(body, "plugin-store") {
		t.Fatalf("provider error leaked details: %q", body)
	}
	if len(secretProvider.calls) != 1 {
		t.Fatalf("provider error calls = %+v", secretProvider.calls)
	}

	// Nil provider => 404 for valid path.
	nilSrv := New(Options{})
	req = httptest.NewRequest(http.MethodGet, path, nil)
	rec = httptest.NewRecorder()
	nilSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nil provider status = %d", rec.Code)
	}
}

func TestExtensionResourceMethodNotAllowed(t *testing.T) {
	provider := &fakeExtensionProvider{data: []byte("ok"), mimeType: "text/plain"}
	srv := New(Options{ExtensionResources: provider})
	path := "/extensions/dev.example.ext/1.0.0/abc123/client/index.html"
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req := httptest.NewRequest(method, path, strings.NewReader("body"))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 405", method, rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
			t.Fatalf("%s Allow = %q, want GET, HEAD", method, got)
		}
	}
	if len(provider.calls) != 0 {
		t.Fatalf("disallowed methods reached provider: %+v", provider.calls)
	}
}

func TestExtensionResourceUnauthenticatedAndNoOriginNeeded(t *testing.T) {
	provider := &fakeExtensionProvider{data: []byte("public static"), mimeType: "text/css"}
	srv := New(Options{PWAOrigin: "https://pwa.test", ExtensionResources: provider})
	req := httptest.NewRequest(http.MethodGet, "/extensions/dev.example.ext/1.0.0/abc123/client/style.css", nil)
	// No Origin, Cookie, Authorization or Content-Type is required.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "public static" {
		t.Fatalf("unauthenticated static GET = %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "text/css" {
		t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
}
