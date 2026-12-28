package webapp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"platform/pkg/protocol"
)

type seenRequest struct {
	Method         string
	Path           string
	Host           string
	Origin         string
	SecFetchSite   string
	Cookie         string
	Authorization  string
	XForwardedFor  string
	XForwardedHost string
}

type fakeUpstream struct {
	mu     sync.Mutex
	server *httptest.Server
	url    *url.URL
	seen   []seenRequest
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, seenRequest{
			Method: r.Method, Path: r.URL.Path, Host: r.Host,
			Origin: r.Header.Get("Origin"), SecFetchSite: r.Header.Get("Sec-Fetch-Site"),
			Cookie: r.Header.Get("Cookie"), Authorization: r.Header.Get("Authorization"),
			XForwardedFor: r.Header.Get("X-Forwarded-For"), XForwardedHost: r.Header.Get("X-Forwarded-Host"),
		})
		f.mu.Unlock()
		if r.URL.Path == "/ws" {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			typ, data, err := c.Read(context.Background())
			if err == nil {
				_ = c.Write(context.Background(), typ, data)
			}
			return
		}
		if r.URL.Path == "/set-cookie" {
			http.SetCookie(w, &http.Cookie{Name: "upstream_session", Value: "rotated", Path: "/", HttpOnly: true})
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "UPSTREAM")
	}))
	f.server = srv
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.url = u
	t.Cleanup(srv.Close)
	return f
}

func (f *fakeUpstream) requests() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenRequest(nil), f.seen...)
}

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func newTestService(t *testing.T, fake *fakeUpstream, clock *testClock) *Service {
	t.Helper()
	if clock == nil {
		clock = &testClock{at: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	}
	svc, err := New(Options{
		PWAOrigin: "https://platform.test",
		Origin:    "https://platform.test:8443",
		Listen:    "127.0.0.1:0",
		Now:       clock.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	if fake != nil {
		if err := svc.RegisterApp("dsh", AppRegistration{
			AppID: "dsh", Name: "DSH", PluginID: "dsh", UpstreamURL: fake.url.String(),
		}); err != nil {
			t.Fatalf("RegisterApp: %v", err)
		}
	}
	return svc
}

func wantWebappCode(t *testing.T, err error, code string) {
	t.Helper()
	pe, ok := err.(*protocol.Error)
	if !ok || pe == nil || pe.Code != code {
		t.Fatalf("error = %#v, want code %q", err, code)
	}
}

func TestRegistryEmptyRegistrationConflictAndRemoval(t *testing.T) {
	fake := newFakeUpstream(t)
	svc := newTestService(t, nil, nil)
	if svc.Ready() {
		t.Fatal("empty registry reported ready")
	}
	list, err := svc.List("dev-a")
	if err != nil || list.Apps == nil || len(list.Apps) != 0 {
		t.Fatalf("empty List = %+v, %v", list, err)
	}
	if _, err := svc.Open("dev-a", "dsh"); err == nil {
		t.Fatal("Open on empty registry succeeded")
	} else {
		wantWebappCode(t, err, "webapp.app_not_found")
	}

	base := AppRegistration{AppID: "dsh", Name: "DSH", PluginID: "dsh", UpstreamURL: fake.url.String()}
	for _, tc := range []struct {
		name string
		reg  AppRegistration
		code string
	}{
		{"invalid app id", AppRegistration{AppID: "Bad", Name: "DSH", UpstreamURL: fake.url.String()}, "webapp.invalid_request"},
		{"empty name", AppRegistration{AppID: "dsh", Name: " ", UpstreamURL: fake.url.String()}, "webapp.invalid_request"},
		{"non-loopback upstream", AppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: "http://192.168.1.3:9000"}, "webapp.invalid_request"},
		{"upstream path", AppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: fake.url.String() + "/x"}, "webapp.invalid_request"},
		{"upstream no port", AppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: "http://127.0.0.1"}, "webapp.invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := svc.RegisterApp("dsh", tc.reg)
			if err == nil {
				t.Fatal("invalid registration accepted")
			}
			wantWebappCode(t, err, tc.code)
		})
	}

	if err := svc.RegisterApp("dsh", base); err != nil {
		t.Fatalf("RegisterApp: %v", err)
	}
	if !svc.Ready() {
		t.Fatal("registered service not ready")
	}
	list, err = svc.List("dev-a")
	if err != nil || len(list.Apps) != 1 || list.Apps[0].PluginID != "dsh" || list.Apps[0].State != "ready" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	// A1 allows exactly one root app; a second app conflicts.
	other := base
	other.AppID = "other"
	if err := svc.RegisterApp("dsh", other); err == nil {
		t.Fatal("second root app accepted")
	} else {
		wantWebappCode(t, err, "webapp.app_conflict")
	}
	// Different plugin cannot steal the same app id.
	if err := svc.RegisterApp("other-plugin", base); err == nil {
		t.Fatal("cross-plugin app registration accepted")
	} else {
		wantWebappCode(t, err, "webapp.app_conflict")
	}
	// Same plugin may idempotently refresh its registration.
	base.Name = "DSH 2"
	if err := svc.RegisterApp("dsh", base); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if err := svc.UnregisterApp("wrong-plugin", "dsh"); err == nil {
		t.Fatal("unregister by non-owner accepted")
	} else {
		wantWebappCode(t, err, "webapp.app_not_found")
	}
	if err := svc.UnregisterApp("dsh", "dsh"); err != nil {
		t.Fatalf("UnregisterApp: %v", err)
	}
	if svc.Ready() {
		t.Fatal("service ready after unregister")
	}
	if list, err = svc.List("dev-a"); err != nil || len(list.Apps) != 0 {
		t.Fatalf("List after unregister = %+v, %v", list, err)
	}
}

func TestServiceOpenRenewCloseDeviceBinding(t *testing.T) {
	fake := newFakeUpstream(t)
	svc := newTestService(t, fake, nil)
	if !svc.Ready() {
		t.Fatal("service not ready")
	}
	open, err := svc.Open("dev-a", "dsh")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if open.Origin != "https://platform.test:8443" || open.Audience != open.Origin ||
		open.BootstrapPath != BootstrapPath || open.AppPath != "/" || open.Token == "" || open.ViewID == "" {
		t.Fatalf("Open result = %+v", open)
	}
	if _, err := svc.Renew("dev-b", open.ViewID); err == nil {
		t.Fatal("cross-device Renew succeeded")
	} else {
		wantWebappCode(t, err, "webapp.view_not_found")
	}
	if closed, err := svc.Close("dev-b", open.ViewID); err != nil || !closed.Closed {
		t.Fatalf("cross-device Close = %+v, %v", closed, err)
	}
	renewed, err := svc.Renew("dev-a", open.ViewID)
	if err != nil || renewed.ViewID != open.ViewID || renewed.Token == open.Token {
		t.Fatalf("Renew = %+v, %v", renewed, err)
	}
	if _, err := svc.ConsumeBootstrap(open.Token); err == nil {
		t.Fatal("old bootstrap token accepted after renew")
	}
	session, err := svc.ConsumeBootstrap(renewed.Token)
	if err != nil || session == "" {
		t.Fatalf("ConsumeBootstrap = %q, %v", session, err)
	}
	if _, err := svc.ConsumeBootstrap(renewed.Token); err == nil {
		t.Fatal("one-time bootstrap token replayed")
	}
	if ok, err := svc.ValidateSession(session); err != nil || !ok {
		t.Fatalf("ValidateSession = %v, %v", ok, err)
	}
	if closed, err := svc.Close("dev-a", open.ViewID); err != nil || !closed.Closed {
		t.Fatalf("Close = %+v, %v", closed, err)
	}
	if ok, _ := svc.ValidateSession(session); ok {
		t.Fatal("session valid after Close")
	}
	if _, err := svc.Renew("dev-a", open.ViewID); err == nil {
		t.Fatal("Renew after Close succeeded")
	} else {
		wantWebappCode(t, err, "webapp.view_not_found")
	}
}

func TestServiceOpenReplacesOldViewAndExpiry(t *testing.T) {
	fake := newFakeUpstream(t)
	clock := &testClock{at: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	svc := newTestService(t, fake, clock)
	first, err := svc.Open("dev-a", "dsh")
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Open("dev-a", "dsh")
	if err != nil {
		t.Fatal(err)
	}
	if first.ViewID == second.ViewID {
		t.Fatal("Open did not replace view")
	}
	if _, err := svc.ConsumeBootstrap(first.Token); err == nil {
		t.Fatal("old token accepted after replacement")
	}
	if _, err := svc.Renew("dev-a", first.ViewID); err == nil {
		t.Fatal("old view renew accepted after replacement")
	}
	if _, err := svc.ConsumeBootstrap(second.Token); err != nil {
		t.Fatalf("new token: %v", err)
	}
	clock.advance(BootstrapTTL + time.Second)
	third, err := svc.Open("dev-b", "dsh")
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(BootstrapTTL + time.Second)
	if _, err := svc.ConsumeBootstrap(third.Token); err == nil {
		t.Fatal("expired bootstrap token accepted")
	}
	clock.advance(SessionTTL)
	if _, err := svc.Renew("dev-a", second.ViewID); err == nil {
		t.Fatal("expired view renew accepted")
	} else {
		wantWebappCode(t, err, "webapp.view_not_found")
	}
}

func TestServiceUnregisterRevokesViewsAndSessions(t *testing.T) {
	fake := newFakeUpstream(t)
	svc := newTestService(t, fake, nil)
	open, err := svc.Open("dev-a", "dsh")
	if err != nil {
		t.Fatal(err)
	}
	session, err := svc.ConsumeBootstrap(open.Token)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.UnregisterApp("dsh", "dsh"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := svc.ValidateSession(session); ok {
		t.Fatal("session valid after app unregister")
	}
	if _, err := svc.Renew("dev-a", open.ViewID); err == nil {
		t.Fatal("renew after app unregister succeeded")
	} else {
		wantWebappCode(t, err, "webapp.unavailable")
	}
	if _, err := svc.Open("dev-a", "dsh"); err == nil {
		t.Fatal("open after app unregister succeeded")
	} else {
		wantWebappCode(t, err, "webapp.app_not_found")
	}
	// RevokeDevice remains valid for a registered app.
	if err := svc.RegisterApp("dsh", AppRegistration{AppID: "dsh", Name: "DSH", PluginID: "dsh", UpstreamURL: fake.url.String()}); err != nil {
		t.Fatal(err)
	}
	open2, err := svc.Open("dev-b", "dsh")
	if err != nil {
		t.Fatal(err)
	}
	svc.RevokeDevice("dev-b")
	if _, err := svc.Renew("dev-b", open2.ViewID); err == nil {
		t.Fatal("renew after RevokeDevice succeeded")
	}
}

// ---- gateway ---------------------------------------------------------------

type gatewayHarness struct {
	t      *testing.T
	svc    *Service
	fake   *fakeUpstream
	clock  *testClock
	client *http.Client
	base   string
	pwa    string
	app    string
	host   string
}

func newGatewayHarness(t *testing.T) *gatewayHarness {
	t.Helper()
	fake := newFakeUpstream(t)
	clock := &testClock{at: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	svc := newTestService(t, fake, clock)
	return &gatewayHarness{
		t: t, svc: svc, fake: fake, clock: clock,
		client: &http.Client{Timeout: 10 * time.Second},
		base:   "http://" + svc.Addr(),
		pwa:    "https://platform.test",
		app:    "https://platform.test:8443",
		host:   "platform.test:8443",
	}
}

func (h *gatewayHarness) request(method, path, body, origin, cookie string) *http.Response {
	h.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.base+path, reader)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Host = h.host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func closeBody(resp *http.Response) { _ = resp.Body.Close() }

func (h *gatewayHarness) openAndSession(device string) (OpenResult, string) {
	h.t.Helper()
	open, err := h.svc.Open(device, "dsh")
	if err != nil {
		h.t.Fatal(err)
	}
	resp := h.request(http.MethodPost, SessionPath, fmt.Sprintf(`{"token":%q}`, open.Token), h.app, "")
	defer closeBody(resp)
	if resp.StatusCode != http.StatusNoContent {
		h.t.Fatalf("session status = %d", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		h.t.Fatalf("session cookies = %v", cookies)
	}
	c := cookies[0]
	if c.Name != CookieName || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge != int(SessionTTL/time.Second) || c.Domain != "" {
		h.t.Fatalf("session cookie = %+v", c)
	}
	return open, c.Name + "=" + c.Value
}

func TestGatewayBootstrapSessionAndProxy(t *testing.T) {
	h := newGatewayHarness(t)
	resp := h.request(http.MethodGet, BootstrapPath, "", "", "")
	body, _ := io.ReadAll(resp.Body)
	closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", resp.StatusCode)
	}
	text := string(body)
	for _, want := range []string{"platform.webapp.ready", "platform.webapp.token", "https://platform.test", "会话已过期"} {
		if !strings.Contains(text, want) {
			t.Errorf("bootstrap body missing %q", want)
		}
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors https://platform.test") || !strings.Contains(csp, "connect-src 'self'") {
		t.Errorf("bootstrap CSP = %q", csp)
	}
	if strings.Contains(text, "platform_webapp") || strings.Contains(text, "upstream_session") {
		t.Fatal("bootstrap leaked cookie names")
	}

	open, cookie := h.openAndSession("dev-a")
	if open.ViewID == "" {
		t.Fatal("missing viewId")
	}
	replay := h.request(http.MethodPost, SessionPath, fmt.Sprintf(`{"token":%q}`, open.Token), h.app, "")
	closeBody(replay)
	if replay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replay status = %d", replay.StatusCode)
	}

	resp = h.request(http.MethodGet, "/", "", "", cookie)
	_, _ = io.ReadAll(resp.Body)
	closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != "frame-ancestors https://platform.test" {
		t.Fatalf("proxy CSP = %q", got)
	}
	seen := h.fake.requests()
	if len(seen) == 0 {
		t.Fatal("upstream not called")
	}
	s := seen[len(seen)-1]
	if s.Host != h.fake.url.Host || s.SecFetchSite != "same-origin" || s.Cookie != "" || s.Authorization != "" {
		t.Fatalf("upstream request = %+v", s)
	}

	resp = h.request(http.MethodPost, "/api", `{"x":1}`, h.app, cookie)
	_, _ = io.ReadAll(resp.Body)
	closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST proxy status = %d", resp.StatusCode)
	}
	s = h.fake.requests()[len(h.fake.requests())-1]
	if s.Origin != "http://"+h.fake.url.Host {
		t.Fatalf("upstream Origin = %q, want %q", s.Origin, "http://"+h.fake.url.Host)
	}
	if s.SecFetchSite != "same-origin" {
		t.Fatalf("upstream Sec-Fetch-Site = %q", s.SecFetchSite)
	}

	before := len(h.fake.requests())
	resp = h.request(http.MethodPost, "/api", `{}`, "https://evil.example", cookie)
	closeBody(resp)
	if resp.StatusCode != http.StatusForbidden || len(h.fake.requests()) != before {
		t.Fatalf("foreign origin status=%d upstream calls=%d", resp.StatusCode, len(h.fake.requests())-before)
	}
	req, _ := http.NewRequest(http.MethodGet, h.base+"/", nil)
	req.Host = "evil.example"
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign Host status = %d", resp.StatusCode)
	}
	resp = h.request(http.MethodGet, "/", "", "", "")
	closeBody(resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no cookie status = %d", resp.StatusCode)
	}
	resp = h.request(http.MethodGet, "/", "", "", "platform_webapp=invalid")
	closeBody(resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid cookie status = %d", resp.StatusCode)
	}
	resp = h.request(http.MethodGet, "/__platform/unknown", "", "", "")
	closeBody(resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown platform path status = %d", resp.StatusCode)
	}

	// The gateway no longer holds/injects an app cookie; upstream Set-Cookie
	// must be stripped and never appear as a browser cookie.
	resp = h.request(http.MethodGet, "/set-cookie", "", "", cookie)
	closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set-cookie proxy status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Set-Cookie"); got != "" {
		t.Fatalf("upstream Set-Cookie reached browser: %q", got)
	}
	resp = h.request(http.MethodGet, "/", "", "", cookie+"; upstream_session=rotated")
	closeBody(resp)
	if got := h.fake.requests()[len(h.fake.requests())-1].Cookie; got != "" {
		t.Fatalf("browser app cookie reached upstream: %q", got)
	}
}

func TestGatewayNoAppAndUnregister(t *testing.T) {
	h := newGatewayHarness(t)
	_, cookie := h.openAndSession("dev-a")
	if err := h.svc.UnregisterApp("dsh", "dsh"); err != nil {
		t.Fatal(err)
	}
	resp := h.request(http.MethodGet, "/", "", "", cookie)
	closeBody(resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("proxy without app status = %d, want 404", resp.StatusCode)
	}
	resp = h.request(http.MethodGet, BootstrapPath, "", "", "")
	closeBody(resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bootstrap without app status = %d, want 404", resp.StatusCode)
	}
	resp = h.request(http.MethodPost, SessionPath, `{"token":"x"}`, h.app, "")
	closeBody(resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("session without app status = %d, want 401", resp.StatusCode)
	}
}

func TestGatewayWebSocketUpgrade(t *testing.T) {
	h := newGatewayHarness(t)
	_, cookie := h.openAndSession("dev-ws")
	tr := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, h.svc.Addr())
	}}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+h.host+"/ws", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr},
		HTTPHeader: http.Header{"Origin": []string{h.app}, "Cookie": []string{cookie}},
	})
	if err != nil {
		t.Fatalf("Dial WS through gateway: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	if err := ws.Write(ctx, websocket.MessageText, []byte("hello-over-gateway")); err != nil {
		t.Fatalf("WS write: %v", err)
	}
	typ, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("WS read: %v", err)
	}
	if typ != websocket.MessageText || string(data) != "hello-over-gateway" {
		t.Fatalf("WS echo = (%v, %q)", typ, data)
	}
	seen := h.fake.requests()
	var wsSeen *seenRequest
	for i := range seen {
		if seen[i].Path == "/ws" {
			wsSeen = &seen[i]
		}
	}
	if wsSeen == nil {
		t.Fatal("upstream WS request not recorded")
	}
	if wsSeen.Host != h.fake.url.Host || wsSeen.Cookie != "" ||
		wsSeen.Origin != "http://"+h.fake.url.Host || wsSeen.SecFetchSite != "same-origin" {
		t.Fatalf("upstream WS request = %+v", *wsSeen)
	}
	if wsSeen.XForwardedFor != "" || wsSeen.XForwardedHost != "" {
		t.Fatalf("forwarding headers leaked: %+v", *wsSeen)
	}
}

func TestMergeFrameAncestorsPreservesUpstreamCSP(t *testing.T) {
	upstream := "default-src 'self'; worker-src 'self' blob:; connect-src 'self' ws: wss:; frame-ancestors https://evil.test"
	got := mergeFrameAncestors(upstream, "https://platform.test")
	if !strings.Contains(got, "worker-src 'self' blob:") || !strings.Contains(got, "connect-src 'self' ws: wss:") || !strings.Contains(got, "frame-ancestors https://platform.test") {
		t.Fatalf("merged CSP = %q", got)
	}
	if strings.Contains(got, "evil.test") || strings.Count(got, "frame-ancestors") != 1 {
		t.Fatalf("frame-ancestors not replaced exactly once: %q", got)
	}
	if got := mergeFrameAncestors("", "https://platform.test"); got != "frame-ancestors https://platform.test" {
		t.Fatalf("empty upstream CSP = %q", got)
	}
}
