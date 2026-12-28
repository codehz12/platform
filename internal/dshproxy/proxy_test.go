package dshproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

type fakeUpstream struct {
	mu      sync.Mutex
	url     *url.URL
	cookie  string
	seen    []string
	cookies int
}

func (f *fakeUpstream) Ready() bool { return true }
func (f *fakeUpstream) UpstreamURL() *url.URL {
	u := *f.url
	return &u
}
func (f *fakeUpstream) CookieHeader() string { return "dsh_session=" + f.cookie }
func (f *fakeUpstream) UpdateCookies(resp *http.Response) {
	if resp == nil {
		return
	}
	f.mu.Lock()
	f.cookies += len(resp.Cookies())
	f.mu.Unlock()
}

func TestProxyInjectsDSHCookieAndStripsBrowserCredentials(t *testing.T) {
	f := &fakeUpstream{cookie: "secret-cookie"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, strings.Join([]string{
			r.Host, r.Header.Get("Cookie"), r.Header.Get("Authorization"),
			r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site"), r.Header.Get("X-Forwarded-For"),
		}, "|"))
		f.mu.Unlock()
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://"+r.Host+"/target", http.StatusFound)
			return
		}
		if r.URL.Path == "/set-cookie" {
			http.SetCookie(w, &http.Cookie{Name: "dsh_session", Value: "rotated", Path: "/"})
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	f.url = u

	proxy, err := New(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer proxy.Shutdown(t.Context())
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, proxy.URL()+"/set-cookie", nil)
	req.Header.Set("Cookie", "platform_webapp=platform-secret")
	req.Header.Set("Authorization", "Bearer browser-secret")
	req.Header.Set("Origin", "https://app.example.test:8443")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if got := resp.Header.Get("Set-Cookie"); got != "" {
		t.Fatalf("upstream Set-Cookie reached caller: %q", got)
	}
	f.mu.Lock()
	seen := append([]string(nil), f.seen...)
	cookieUpdates := f.cookies
	f.mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("upstream calls = %v", seen)
	}
	parts := strings.Split(seen[0], "|")
	if parts[0] != u.Host || parts[1] != "dsh_session=secret-cookie" || parts[2] != "" || parts[3] != upstream.URL || parts[4] != "same-origin" || parts[5] != "" {
		t.Fatalf("upstream request = %q", seen[0])
	}
	if cookieUpdates == 0 {
		t.Fatal("upstream Set-Cookie was not captured for rotation")
	}

	// Absolute upstream redirects are rewritten to the proxy origin.
	req, _ = http.NewRequest(http.MethodGet, proxy.URL()+"/redirect", nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != proxy.URL()+"/target" {
		t.Fatalf("Location = %q, want proxy target", loc)
	}
}

func TestProxyRejectsNonLoopbackRemote(t *testing.T) {
	proxy, _ := New(&fakeUpstream{url: &url.URL{Scheme: "http", Host: "127.0.0.1:1"}}, nil)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	req.RemoteAddr = "203.0.113.5:1234"
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback status = %d", rec.Code)
	}
}
