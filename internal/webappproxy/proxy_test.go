package webappproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const testWebappKey = "0123456789abcdef0123456789abcdef"

type fakeValidator struct {
	mu      sync.Mutex
	claims  Claims
	err     error
	calls   int
	lastExp Expected
	lastTok string
}

func (f *fakeValidator) Validate(token string, expected Expected) (Claims, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastTok = token
	f.lastExp = expected
	if f.err != nil {
		return Claims{}, f.err
	}
	return f.claims, nil
}

func issuedToken(t *testing.T, appID, viewID, audience, workspace string) string {
	t.Helper()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm, err := NewTokenManager([]byte(testWebappKey), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := tm.Issue(IssueRequest{AppID: appID, ViewID: viewID, Audience: audience, WorkspaceID: workspace, TTL: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func testProxyConfig(upstream *url.URL, tokens TokenValidator) Config {
	return Config{
		Upstream:        upstream,
		Tokens:          tokens,
		AppID:           "code-server",
		ViewID:          "wa-view-1",
		Audience:        "https://apps.example",
		AllowedOrigin:   "https://apps.example",
		Prefix:          "/apps/code-server/view-1",
		TokenCookieName: "platform_webapp",
	}
}

func parseUpstream(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestProxyAuthenticatesStripsCredentialsAndRewrites(t *testing.T) {
	observed := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.Clone(r.Context())
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.Header().Add("Set-Cookie", "app_session=abc; Path=/; HttpOnly; SameSite=Lax")
		w.Header().Add("Set-Cookie", "platform_webapp=evil; Path=/; HttpOnly")
		w.Header().Set("Location", "/login")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "upstream-body")
	}))
	defer upstream.Close()

	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{
		AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example",
		IssuedAt: 1, ExpiresAt: 2,
	}}
	cfg := testProxyConfig(parseUpstream(t, upstream.URL), fv)
	cfg.PublicOrigin = "https://apps.example"
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()

	req, err := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/hello/world?x=1&y=2", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Cookie", "app_other=1")
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Real-IP", "203.0.113.2")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "upstream-body" {
		t.Fatalf("body = %q", body)
	}
	select {
	case got := <-observed:
		if got.URL.Path != "/hello/world" || got.URL.RawQuery != "x=1&y=2" {
			t.Fatalf("upstream URL = %q?%q", got.URL.Path, got.URL.RawQuery)
		}
		if got.Host != strings.TrimPrefix(upstream.URL, "http://") {
			t.Fatalf("upstream Host = %q", got.Host)
		}
		if got.Header.Get("Authorization") != "" {
			t.Fatalf("platform bearer leaked upstream: %q", got.Header.Get("Authorization"))
		}
		if got.Header.Get("Cookie") != "app_other=1" {
			t.Fatalf("upstream Cookie = %q, want app_other only", got.Header.Get("Cookie"))
		}
		for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Real-IP"} {
			if got.Header.Get(h) != "" {
				t.Fatalf("client spoofed header %s leaked upstream", h)
			}
		}
	default:
		t.Fatal("upstream did not receive request")
	}
	if got := resp.Header.Get("Location"); got != "/apps/code-server/view-1/login" {
		t.Fatalf("Location = %q", got)
	}
	cookies := resp.Header.Values("Set-Cookie")
	if len(cookies) != 1 || !strings.HasPrefix(cookies[0], "app_session=abc") {
		t.Fatalf("Set-Cookie = %v, want only app cookie", cookies)
	}
	if !strings.Contains(cookies[0], "Path=/apps/code-server/view-1/") {
		t.Fatalf("cookie path was not rewritten: %q", cookies[0])
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "default-src 'self'" {
		t.Fatalf("upstream CSP was not preserved: %q", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
	if strings.Contains(string(body), token) {
		t.Fatal("response body leaked the token")
	}
	if fv.calls != 1 || fv.lastExp.AppID != "code-server" || fv.lastExp.ViewID != "wa-view-1" {
		t.Fatalf("validator calls = %d, expected = %+v", fv.calls, fv.lastExp)
	}
}

func TestProxyCookieAuthPreservesAppAuthorization(t *testing.T) {
	observed := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.Clone(r.Context())
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()

	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req.Header.Set("Cookie", "platform_webapp="+token+"; app_session=xyz")
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	req.Header.Set("Origin", "https://apps.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	select {
	case got := <-observed:
		if got.Header.Get("Cookie") != "app_session=xyz" {
			t.Fatalf("upstream Cookie = %q, want only app_session", got.Header.Get("Cookie"))
		}
		if got.Header.Get("Authorization") != "Basic dXNlcjpwYXNz" {
			t.Fatalf("app Authorization was not preserved: %q", got.Header.Get("Authorization"))
		}
		if got.URL.Path != "/" {
			t.Fatalf("upstream path = %q, want /", got.URL.Path)
		}
	default:
		t.Fatal("upstream did not receive request")
	}
}

func TestProxyRejectsMissingExpiredAndMismatchedTokens(t *testing.T) {
	var upstreamCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		_, _ = io.WriteString(w, "should not happen")
	}))
	defer upstream.Close()

	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm, err := NewTokenManager([]byte(testWebappKey), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	expired, _, err := tm.Issue(IssueRequest{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	other, _, err := tm.Issue(IssueRequest{AppID: "other-app", ViewID: "wa-view-1", Audience: "https://apps.example", TTL: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	valid, _, err := tm.Issue(IssueRequest{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example", TTL: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), tm))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()

	tests := []struct {
		name   string
		token  string
		header string
	}{
		{name: "missing"},
		{name: "expired", token: expired},
		{name: "wrong app", token: other},
		{name: "malformed", token: "not-a-token"},
		{name: "wrong signature", token: valid + "x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.header != "" {
				req.Header.Set(tc.header, tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%q", resp.StatusCode, body)
			}
			if (tc.token != "" && strings.Contains(string(body), tc.token)) || strings.Contains(string(body), "Bearer") {
				t.Fatalf("error response leaked token material: %q", body)
			}
		})
	}
	if upstreamCalls != 0 {
		t.Fatalf("upstream called %d times for rejected tokens", upstreamCalls)
	}
}

func TestProxyOriginRestrictions(t *testing.T) {
	var upstreamCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()

	tests := []struct {
		name   string
		method string
		origin string
		want   int
	}{
		{name: "GET no origin", method: http.MethodGet, want: http.StatusNoContent},
		{name: "GET foreign origin", method: http.MethodGet, origin: "https://evil.example", want: http.StatusForbidden},
		{name: "POST no origin", method: http.MethodPost, want: http.StatusForbidden},
		{name: "POST foreign origin", method: http.MethodPost, origin: "https://evil.example", want: http.StatusForbidden},
		{name: "POST allowed origin", method: http.MethodPost, origin: "https://apps.example", want: http.StatusNoContent},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, proxy.URL+"/apps/code-server/view-1/x", strings.NewReader("body"))
			req.Header.Set("Authorization", "Bearer "+token)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
	if upstreamCalls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (GET no origin + POST allowed origin)", upstreamCalls)
	}
}

func TestProxyPathPrefixScoping(t *testing.T) {
	var upstreamPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPath = r.URL.Path
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()

	for _, path := range []string{"/apps/code-server/view-10/x", "/apps/code-server/view-1x", "/another"} {
		req, _ := http.NewRequest(http.MethodGet, proxy.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("path %q status = %d, want 404", path, resp.StatusCode)
		}
	}
	if upstreamPath != "" {
		t.Fatalf("upstream should not have been called, got path %q", upstreamPath)
	}

	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || upstreamPath != "/" {
		t.Fatalf("prefix root: status=%d upstreamPath=%q", resp.StatusCode, upstreamPath)
	}
}

func TestProxyValidatesConfig(t *testing.T) {
	upstream, _ := url.Parse("http://127.0.0.1:3000")
	base := testProxyConfig(upstream, &fakeValidator{})
	if _, err := NewHandler(Config{}); err == nil {
		t.Fatal("empty config should fail")
	}
	tests := []struct {
		name string
		edit func(*Config)
	}{
		{name: "no tokens", edit: func(c *Config) { c.Tokens = nil }},
		{name: "no upstream", edit: func(c *Config) { c.Upstream = nil }},
		{name: "remote upstream", edit: func(c *Config) {
			u, _ := url.Parse("http://example.com:3000")
			c.Upstream = u
		}},
		{name: "https upstream", edit: func(c *Config) {
			u, _ := url.Parse("https://127.0.0.1:3000")
			c.Upstream = u
		}},
		{name: "upstream userinfo", edit: func(c *Config) {
			u, _ := url.Parse("http://user:pass@127.0.0.1:3000")
			c.Upstream = u
		}},
		{name: "upstream path", edit: func(c *Config) {
			u, _ := url.Parse("http://127.0.0.1:3000/base")
			c.Upstream = u
		}},
		{name: "upstream no port", edit: func(c *Config) {
			u, _ := url.Parse("http://127.0.0.1")
			c.Upstream = u
		}},
		{name: "no allowed origin", edit: func(c *Config) { c.AllowedOrigin = "" }},
		{name: "bad allowed origin", edit: func(c *Config) { c.AllowedOrigin = "https://apps.example/path" }},
		{name: "bad prefix", edit: func(c *Config) { c.Prefix = "/apps//x" }},
		{name: "bad prefix traversal", edit: func(c *Config) { c.Prefix = "/../x" }},
		{name: "bad cookie", edit: func(c *Config) { c.TokenCookieName = "bad cookie" }},
		{name: "no app", edit: func(c *Config) { c.AppID = "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if _, err := NewHandler(cfg); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
	// localhost and IPv6 loopback are accepted.
	for _, raw := range []string{"http://localhost:3000", "http://[::1]:3000"} {
		u, _ := url.Parse(raw)
		cfg := base
		cfg.Upstream = u
		if _, err := NewHandler(cfg); err != nil {
			t.Fatalf("loopback upstream %q rejected: %v", raw, err)
		}
	}
}

func TestProxyUpstreamFailureIsGeneric(t *testing.T) {
	upstream, _ := url.Parse("http://127.0.0.1:1")
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(upstream, fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if strings.Contains(string(body), token) || strings.Contains(string(body), "127.0.0.1") {
		t.Fatalf("generic error leaked details: %q", body)
	}
}

func TestProxyWebSocket(t *testing.T) {
	type observation struct {
		path   string
		query  string
		auth   string
		cookie string
		origin string
	}
	obs := make(chan observation, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		obs <- observation{
			path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), cookie: r.Header.Get("Cookie"),
			origin: r.Header.Get("Origin"),
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		typ, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		_ = c.Write(r.Context(), typ, append([]byte("echo:"), data...))
	}))
	defer upstream.Close()

	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/apps/code-server/view-1/socket?token=ignored"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Authorization": {"Bearer " + token},
		"Origin":        {"https://apps.example"},
		"Cookie":        {"platform_webapp=" + token + "; app=1"},
	}})
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("websocket read: %v", err)
	}
	if string(data) != "echo:ping" {
		t.Fatalf("websocket echo = %q", data)
	}
	select {
	case got := <-obs:
		if got.path != "/socket" || got.query != "token=ignored" {
			t.Fatalf("upstream ws URL = %q?%q", got.path, got.query)
		}
		if got.auth != "" {
			t.Fatalf("platform bearer leaked to upstream ws: %q", got.auth)
		}
		if got.cookie != "app=1" {
			t.Fatalf("upstream ws Cookie = %q, want app=1", got.cookie)
		}
		if got.origin != "https://apps.example" {
			t.Fatalf("upstream ws Origin = %q", got.origin)
		}
	default:
		t.Fatal("upstream ws handler not observed")
	}
}

func TestProxyWebSocketRejectsMissingOrigin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + "/apps/code-server/view-1/socket"
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Authorization": {"Bearer " + token},
	}})
	if err == nil {
		t.Fatal("websocket without Origin should fail")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("websocket missing-origin status = %v, want 403", resp)
	}
}

func TestProxyUsesFakeValidatorBinding(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req.Header.Set("Authorization", "Bearer fake-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if fv.lastTok != "fake-token" || fv.lastExp != (Expected{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}) {
		t.Fatalf("validator saw token=%q expected=%+v", fv.lastTok, fv.lastExp)
	}
	fv.err = ErrTokenExpired
	req2, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req2.Header.Set("Authorization", "Bearer fake-token")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("validator error status = %d, want 401", resp2.StatusCode)
	}
	// A fake validator returning claims for another app must not bypass handler
	// binding checks.
	fv.err = nil
	fv.claims.AppID = "other"
	req3, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req3.Header.Set("Authorization", "Bearer fake-token")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("mismatched fake claims status = %d, want 401", resp3.StatusCode)
	}
}

func TestProxyRejectsConnectAndTrace(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	for _, method := range []string{http.MethodConnect, http.MethodTrace} {
		req, _ := http.NewRequest(method, proxy.URL+"/apps/code-server/view-1/", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			// CONNECT may be rejected by the test client/server before the
			// handler; accept that as rejected as well.
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestProxyAbsoluteRedirectRewrite(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://"+r.Host+"/after?z=1")
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	cfg := testProxyConfig(parseUpstream(t, upstream.URL), fv)
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/go", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Location"); got != "https://apps.example/apps/code-server/view-1/after?z=1" {
		t.Fatalf("Location = %q", got)
	}
}

func TestProxyRewritesAbsoluteRedirectWithoutPrefix(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://"+r.Host+"/after")
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	cfg := testProxyConfig(parseUpstream(t, upstream.URL), fv)
	cfg.Prefix = ""
	cfg.TokenCookieName = ""
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/go", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Location"); got != "https://apps.example/after" {
		t.Fatalf("Location = %q", got)
	}
}

func TestProxyDoesNotAcceptQueryToken(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream must not receive unauthenticated request")
	}))
	defer upstream.Close()
	token := issuedToken(t, "code-server", "wa-view-1", "https://apps.example", "")
	fv := &fakeValidator{claims: Claims{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example"}}
	handler, err := NewHandler(testProxyConfig(parseUpstream(t, upstream.URL), fv))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/?token="+token, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query token status = %d, want 401", resp.StatusCode)
	}
}

func TestProxyWorkspaceBinding(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm, err := NewTokenManager([]byte(testWebappKey), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := tm.Issue(IssueRequest{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example", WorkspaceID: "ws-other", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	cfg := testProxyConfig(parseUpstream(t, upstream.URL), tm)
	cfg.WorkspaceID = "ws-1"
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	req, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req.Header.Set("Authorization", "Bearer "+other)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("workspace mismatch status = %d, want 401", resp.StatusCode)
	}
	good, _, err := tm.Issue(IssueRequest{AppID: "code-server", ViewID: "wa-view-1", Audience: "https://apps.example", WorkspaceID: "ws-1", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	req2, _ := http.NewRequest(http.MethodGet, proxy.URL+"/apps/code-server/view-1/", nil)
	req2.Header.Set("Authorization", "Bearer "+good)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("matching workspace status = %d, want 200", resp2.StatusCode)
	}
}
