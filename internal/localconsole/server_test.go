package localconsole_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/internal/adminrpc"
	"platform/internal/localconsole"
	"platform/pkg/rpc"
)

type recordedAdminCall struct {
	actor  adminrpc.Actor
	op     string
	params json.RawMessage
}

type fakeAdmin struct {
	mu    sync.Mutex
	calls []recordedAdminCall

	blockOp      string
	blockEntered chan struct{}
	blockOnce    sync.Once
}

func (f *fakeAdmin) Pair(context.Context) (adminrpc.PairResult, error) {
	return adminrpc.PairResult{Code: "code", URL: "https://example.invalid/#pair=code"}, nil
}

func (f *fakeAdmin) ListDevices(context.Context, bool) ([]adminrpc.DeviceInfo, error) {
	return []adminrpc.DeviceInfo{}, nil
}

func (f *fakeAdmin) RevokeDevice(context.Context, string) error { return nil }

func (f *fakeAdmin) Status(context.Context) (adminrpc.Status, error) {
	return adminrpc.Status{Ready: true, SessionID: "s-test"}, nil
}

func (f *fakeAdmin) AdminCall(ctx context.Context, actor adminrpc.Actor, op string, params json.RawMessage) (map[string]any, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedAdminCall{actor: actor, op: op, params: append(json.RawMessage(nil), params...)})
	blockOp := f.blockOp
	f.mu.Unlock()

	if op == blockOp && blockOp != "" {
		f.blockOnce.Do(func() { close(f.blockEntered) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	switch op {
	case "status.get":
		return map[string]any{
			"ready": true, "sessionId": "s-test", "revision": uint64(3),
			"workspaces": []any{map[string]any{
				"workspaceId": "ws-legacy", "label": "Workspace", "state": "available",
				"scopes": []string{"fs.read"}, "hostRoot": "/home/test/workspace", "enabled": true, "default": true,
			}},
			"plugins": []any{}, "devices": map[string]any{"total": 2, "admin": 1},
		}, nil
	case "echo":
		var paramsValue any
		if len(params) > 0 {
			if err := json.Unmarshal(params, &paramsValue); err != nil {
				return nil, &rpc.Error{Code: "admin.invalid_request", Message: "bad params"}
			}
		}
		return map[string]any{
			"op": op, "params": paramsValue, "actor": actor, "secretForTest": "result-value",
		}, nil
	case "denied.op":
		return nil, &rpc.Error{Code: "permission.denied", Message: "not allowed"}
	case "localonly.op":
		return nil, &rpc.Error{Code: "admin.local_only", Message: "local only"}
	case "unavailable.op":
		return nil, &rpc.Error{Code: "unavailable", Message: "backend unavailable"}
	case "conflict.op":
		return nil, &rpc.Error{Code: "admin.conflict", Message: "conflict"}
	default:
		return map[string]any{"op": op}, nil
	}
}

func (f *fakeAdmin) callsSnapshot() []recordedAdminCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedAdminCall, len(f.calls))
	copy(out, f.calls)
	return out
}

// startAdminServer starts a real adminrpc.Server on a 0600 Unix socket inside
// a private temporary runtime directory.
func startAdminServer(t *testing.T, backend adminrpc.Backend) string {
	t.Helper()
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(runtimeDir, "admin.sock")
	srv := adminrpc.NewServer(socketPath, backend)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if info, err := os.Lstat(socketPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			_ = srv.Close()
			t.Fatal("admin.sock did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Errorf("adminrpc.Server.Run did not stop")
		}
	})
	return socketPath
}

func parseConsoleURL(t *testing.T, raw string) (baseURL, token string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse console URL: %v", err)
	}
	if u.Scheme != "http" || u.Path != "/" || u.RawQuery != "" || !strings.HasPrefix(u.Fragment, "token=") {
		t.Fatalf("console URL = %q, want http loopback /#token=<token>", raw)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host != "127.0.0.1" || port == "" || port == "0" {
		t.Fatalf("console URL host = %q (%v), want 127.0.0.1:<ephemeral>", u.Host, err)
	}
	token = strings.TrimPrefix(u.Fragment, "token=")
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) < 32 {
		t.Fatalf("bootstrap token must contain at least 256 random bits (decoded %d bytes, err %v)", len(decoded), err)
	}
	return u.Scheme + "://" + u.Host, token
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func doRequest(t *testing.T, client *http.Client, method, rawURL string, body []byte, mutate func(*http.Request)) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, data
}

func sessionExchange(t *testing.T, client *http.Client, baseURL, token, origin string) (*http.Cookie, string, *http.Response, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"token": token})
	resp, data := doRequest(t, client, http.MethodPost, baseURL+"/api/session", body, func(req *http.Request) {
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
	})
	if resp.StatusCode != http.StatusOK {
		return nil, "", resp, data
	}
	var out struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.CSRFToken == "" {
		t.Fatalf("session response = %s (err %v)", data, err)
	}
	var cookie *http.Cookie
	for _, candidate := range resp.Cookies() {
		if candidate.Name == "platform_console" {
			cookie = candidate
			break
		}
	}
	if cookie == nil {
		t.Fatalf("session response did not set platform_console cookie: %v", resp.Header.Values("Set-Cookie"))
	}
	return cookie, out.CSRFToken, resp, data
}

func adminRequest(t *testing.T, client *http.Client, baseURL string, cookie *http.Cookie, csrf string, body any, mutate func(*http.Request)) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return doRequest(t, client, http.MethodPost, baseURL+"/api/admin", raw, func(req *http.Request) {
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if mutate != nil {
			mutate(req)
		}
	})
}

func decodeObject(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("response is not a JSON object: %s (err %v)", data, err)
	}
	return out
}

func TestConsoleCSPAuthAndAdminProxy(t *testing.T) {
	backend := &fakeAdmin{}
	socketPath := startAdminServer(t, backend)
	console, err := localconsole.Start(socketPath)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = console.Close(context.Background())
	})
	baseURL, token := parseConsoleURL(t, console.URL())
	client := newHTTPClient()

	// HTML and strict security headers; a fresh nonce is generated per response.
	resp, html := doRequest(t, client, http.MethodGet, baseURL+"/", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("GET / Content-Type = %q", got)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'",
		"script-src 'nonce-",
		"style-src 'nonce-",
		"connect-src 'self'",
		"img-src 'self' data:",
		"base-uri 'none'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP = %q, missing %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "*") || strings.Contains(csp, "http") {
		t.Fatalf("CSP is not strict: %q", csp)
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"Cache-Control":          "no-store",
		"X-Frame-Options":        "DENY",
	} {
		if got := resp.Header.Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
	for _, header := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Access-Control-Allow-Headers"} {
		if got := resp.Header.Get(header); got != "" {
			t.Fatalf("unexpected CORS header %s: %q", header, got)
		}
	}
	noncePattern := regexp.MustCompile(`nonce-([A-Za-z0-9_-]+)`)
	nonces := noncePattern.FindAllStringSubmatch(csp, -1)
	if len(nonces) < 2 || nonces[0][1] != nonces[1][1] {
		t.Fatalf("script/style nonces not unified: %v", nonces)
	}
	nonce := nonces[0][1]
	if !strings.Contains(string(html), `nonce="`+nonce+`"`) {
		t.Fatal("HTML does not carry the per-response CSP nonce")
	}
	page := string(html)
	for _, want := range []string{
		`id="status-summary"`, `id="operation-output"`, `id="error-panel"`,
		`id="workspace-create-form"`, `id="workspace-update-form"`, `name="workspaceId"`,
		`name="root"`, `name="enabled"`, `name="setScopes"`, `id="workspace-force"`,
		`id="load-workspaces"`, `id="grants-set-form"`, `name="pluginId"`,
		`id="load-devices"`, `id="pair-operator"`, `id="pair-admin"`,
		`id="load-plugins"`, `id="load-grants"`, `id="refresh-status"`,
		`id="plugins-section"`, `id="plugins-table"`, `id="plugin-trust-banner"`,
		`id="plugin-error-panel"`, `id="plugin-operation"`, `id="plugin-reconnect-hint"`,
		`id="refresh-plugins"`, `id="load-plugin-available"`, `id="load-plugin-jobs"`,
		`id="plugin-market-search"`, `id="plugin-market-repo"`, `id="plugin-market-count"`,
		`id="plugin-market-list"`, `id="plugin-public-market"`, `id="plugin-jobs"`,
		`'plugins.list'`, `'plugins.available'`, `'plugins.install'`, `'plugins.update'`,
		`'plugins.enable'`, `'plugins.disable'`, `'plugins.remove'`, `'plugins.rollback'`,
		`'plugins.operation'`, `'jobs.list'`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("console HTML missing %q", want)
		}
	}
	if strings.Contains(page, token) {
		t.Fatal("console HTML must not contain the bootstrap token")
	}
	for _, forbidden := range []string{"http://", "https://", "innerHTML", "onclick=", "onload=", "<script src", "<link", "url("} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("console HTML contains forbidden content %q", forbidden)
		}
	}
	for _, forbidden := range []string{`name="url"`, `name="publicKey"`, `name="publicKeys"`, `name="indexUrl"`, `type="url"`, `id="plugin-repo-url"`} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("console plugin UI contains forbidden repository input %q", forbidden)
		}
	}
	if !strings.Contains(page, "公共插件市场未开放") || !strings.Contains(page, "同 UID") || !strings.Contains(page, "无 OS 沙箱") {
		t.Fatal("console plugin UI missing trust/public-market warnings")
	}
	// A second page load gets a different nonce.
	resp2, html2 := doRequest(t, client, http.MethodGet, baseURL+"/", nil, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second GET / status = %d", resp2.StatusCode)
	}
	csp2 := resp2.Header.Get("Content-Security-Policy")
	nonces2 := noncePattern.FindAllStringSubmatch(csp2, -1)
	if len(nonces2) == 0 || nonces2[0][1] == nonce {
		t.Fatal("CSP nonce was reused across responses")
	}
	if strings.Contains(string(html2), `nonce="`+nonce+`"`) {
		t.Fatal("old nonce reused in page body")
	}

	// Host and Origin rejection happen before route processing; a rejected
	// exchange must not consume the valid one-time token.
	resp, _ = doRequest(t, client, http.MethodGet, baseURL+"/", nil, func(req *http.Request) {
		req.Host = "evil.example"
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad Host GET / status = %d, want 403", resp.StatusCode)
	}
	resp, _ = doRequest(t, client, http.MethodGet, baseURL+"/", nil, func(req *http.Request) {
		req.Header.Set("Origin", "http://127.0.0.1:1")
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad Origin GET / status = %d, want 403", resp.StatusCode)
	}
	badOrigin := "http://127.0.0.1:1"
	body, _ := json.Marshal(map[string]string{"token": token})
	resp, data := doRequest(t, client, http.MethodPost, baseURL+"/api/session", body, func(req *http.Request) {
		req.Header.Set("Origin", badOrigin)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad Origin session status = %d, want 403", resp.StatusCode)
	}
	if obj := decodeObject(t, data); obj["ok"] != false {
		t.Fatalf("bad Origin session body = %s", data)
	}

	// Wrong token does not consume the real token.
	resp, data = doRequest(t, client, http.MethodPost, baseURL+"/api/session", []byte(`{"token":"wrong-token"}`), func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}
	if strings.Contains(string(data), token) {
		t.Fatal("error response echoed bootstrap token")
	}

	cookie, csrf, exchangeResp, exchangeBody := sessionExchange(t, client, baseURL, token, baseURL)
	if cookie.HttpOnly != true || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Secure {
		t.Fatalf("session cookie = %+v, want HttpOnly SameSite=Strict Path=/ without Secure", cookie)
	}
	setCookie := strings.Join(exchangeResp.Header.Values("Set-Cookie"), "\n")
	for _, want := range []string{"platform_console=", "HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(setCookie, want) {
			t.Fatalf("Set-Cookie = %q, missing %q", setCookie, want)
		}
	}
	if strings.Contains(setCookie, "Secure") {
		t.Fatalf("Set-Cookie unexpectedly sets Secure: %q", setCookie)
	}
	if strings.Contains(string(exchangeBody), token) || strings.Contains(string(exchangeBody), cookie.Value) {
		t.Fatal("session response leaked bootstrap token or cookie")
	}

	// One-time token cannot be exchanged twice.
	resp, _ = doRequest(t, client, http.MethodPost, baseURL+"/api/session", body, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused token status = %d, want 401", resp.StatusCode)
	}

	// Session cookie and CSRF are both required.
	resp, _ = adminRequest(t, client, baseURL, nil, "", map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin without cookie status = %d, want 403", resp.StatusCode)
	}
	resp, _ = adminRequest(t, client, baseURL, cookie, "", map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin without CSRF status = %d, want 403", resp.StatusCode)
	}
	resp, _ = adminRequest(t, client, baseURL, cookie, "wrong-csrf", map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin with wrong CSRF status = %d, want 403", resp.StatusCode)
	}
	// Bad Host/Origin rejected even with valid credentials.
	resp, _ = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", badOrigin)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin bad Origin status = %d, want 403", resp.StatusCode)
	}
	resp, _ = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Host = "evil.example"
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin bad Host status = %d, want 403", resp.StatusCode)
	}

	// Successful call goes through adminrpc.Client.AdminCall with a local actor
	// and the params/result pass through unchanged.
	resp, data = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin status.get status = %d, body=%s", resp.StatusCode, data)
	}
	var success struct {
		OK     bool           `json:"ok"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(data, &success); err != nil || !success.OK || success.Result["ready"] != true || success.Result["sessionId"] != "s-test" {
		t.Fatalf("admin status.get body = %s (err %v)", data, err)
	}
	if strings.Contains(string(data), token) || strings.Contains(string(data), cookie.Value) {
		t.Fatal("admin response leaked credentials")
	}
	resp, data = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{
		"op": "echo", "params": map[string]any{"workspaceId": "ws-x", "count": 7},
	}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin echo status = %d, body=%s", resp.StatusCode, data)
	}
	var echo struct {
		OK     bool           `json:"ok"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(data, &echo); err != nil || !echo.OK {
		t.Fatalf("echo body = %s (err %v)", data, err)
	}
	if echo.Result["op"] != "echo" || echo.Result["secretForTest"] != "result-value" {
		t.Fatalf("echo result = %+v", echo.Result)
	}
	paramsMap, _ := echo.Result["params"].(map[string]any)
	if paramsMap["workspaceId"] != "ws-x" || paramsMap["count"] != float64(7) {
		t.Fatalf("echo params = %+v", echo.Result["params"])
	}
	actorMap, _ := echo.Result["actor"].(map[string]any)
	if actorMap["Remote"] != false || actorMap["Source"] != "local" {
		t.Fatalf("admin actor = %+v, want local non-remote", actorMap)
	}

	// Error mapping preserves admin codes and keeps credentials out of bodies.
	resp, data = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "denied.op"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("denied op status = %d, want 403", resp.StatusCode)
	}
	obj := decodeObject(t, data)
	if obj["ok"] != false {
		t.Fatalf("denied op body = %s", data)
	}
	errObj, _ := obj["error"].(map[string]any)
	if errObj["code"] != "permission.denied" || errObj["message"] != "not allowed" {
		t.Fatalf("denied op error = %+v", errObj)
	}
	for _, forbidden := range []string{socketPath, token, cookie.Value, csrf} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("error response leaked %q: %s", forbidden, data)
		}
	}
	resp, data = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "localonly.op"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden || decodeObject(t, data)["ok"] != false {
		t.Fatalf("localonly status = %d body=%s", resp.StatusCode, data)
	}
	resp, data = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "unavailable.op"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("unavailable op status = %d, want 502 (body=%s)", resp.StatusCode, data)
	}
	resp, data = adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "conflict.op"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("conflict op status = %d, want 409 (body=%s)", resp.StatusCode, data)
	}

	// GET must never proxy admin operations or act as a state-changing endpoint.
	before := len(backend.callsSnapshot())
	resp, _ = doRequest(t, client, http.MethodGet, baseURL+"/api/admin?op=status.get", nil, func(req *http.Request) {
		req.AddCookie(cookie)
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/admin status = %d, want 405", resp.StatusCode)
	}
	resp, _ = doRequest(t, client, http.MethodGet, baseURL+"/api/session", nil, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/session status = %d, want 405", resp.StatusCode)
	}
	if got := len(backend.callsSnapshot()); got != before {
		t.Fatalf("GET admin endpoints reached backend (%d calls before, %d after)", before, got)
	}

	// The local actor is always Remote=false/Source=local and the op/params
	// reach AdminCall exactly.
	calls := backend.callsSnapshot()
	if len(calls) == 0 {
		t.Fatal("backend did not receive admin calls")
	}
	for _, call := range calls {
		if call.actor.Remote || call.actor.Source != "local" || call.actor.DeviceID != "" {
			t.Fatalf("unexpected actor = %+v", call.actor)
		}
	}
	foundDenied := false
	for i := range calls {
		if calls[i].op == "denied.op" {
			foundDenied = true
		}
	}
	if !foundDenied {
		t.Fatalf("denied.op call missing: %+v", calls)
	}

	// Close closes the listener and is idempotent; the bootstrap URL never
	// appears in any response body.
	if err := console.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := console.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	resp, err = client.Get(baseURL + "/")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("HTTP request still succeeded after Close: status=%d", resp.StatusCode)
	}
}

func TestConsoleMissingAdminSocketAndClose(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(runtimeDir, "missing.sock")
	console, err := localconsole.Start(missing)
	if err != nil {
		t.Fatalf("Start with missing admin.sock: %v", err)
	}
	baseURL, token := parseConsoleURL(t, console.URL())
	client := newHTTPClient()
	cookie, csrf, _, _ := sessionExchange(t, client, baseURL, token, baseURL)
	resp, data := adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("admin call without admin.sock status = %d, want 502 (body=%s)", resp.StatusCode, data)
	}
	obj := decodeObject(t, data)
	if obj["ok"] != false {
		t.Fatalf("missing admin.sock body = %s", data)
	}
	if strings.Contains(string(data), missing) {
		t.Fatalf("error leaked admin socket path: %s", data)
	}
	if err := console.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestConsoleMalformedRequestsAndBadSession(t *testing.T) {
	backend := &fakeAdmin{}
	socketPath := startAdminServer(t, backend)
	console, err := localconsole.Start(socketPath)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	baseURL, token := parseConsoleURL(t, console.URL())
	client := newHTTPClient()

	// Malformed token requests are 400 and do not consume the token.
	body, _ := json.Marshal(map[string]string{"token": token})
	resp, data := doRequest(t, client, http.MethodPost, baseURL+"/api/session", []byte(`{"token":`), func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed session JSON status = %d, body=%s", resp.StatusCode, data)
	}
	// Trailing JSON data and unknown fields are rejected too.
	resp, _ = doRequest(t, client, http.MethodPost, baseURL+"/api/session", append(body, []byte(`{"extra":1}`)...), func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("trailing session JSON status = %d", resp.StatusCode)
	}
	// The token is still valid after malformed attempts.
	cookie, csrf, _, _ := sessionExchange(t, client, baseURL, token, baseURL)
	// Malformed admin JSON is 400 after session/CSRF checks and never reaches AdminCall.
	before := len(backend.callsSnapshot())
	resp, data = doRequest(t, client, http.MethodPost, baseURL+"/api/admin", []byte(`{"op":`), func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
		req.AddCookie(cookie)
		req.Header.Set("X-CSRF-Token", csrf)
	})
	if resp.StatusCode != http.StatusBadRequest || decodeObject(t, data)["ok"] != false {
		t.Fatalf("malformed admin JSON = %d %s", resp.StatusCode, data)
	}
	if got := len(backend.callsSnapshot()); got != before {
		t.Fatalf("malformed admin request reached backend (%d before, %d after)", before, got)
	}
	// Unknown API route is 404 JSON.
	resp, data = doRequest(t, client, http.MethodGet, baseURL+"/api/nope", nil, nil)
	if resp.StatusCode != http.StatusNotFound || decodeObject(t, data)["ok"] != false {
		t.Fatalf("unknown API route = %d %s", resp.StatusCode, data)
	}
	// A random cookie must not authorize.
	resp, _ = adminRequest(t, client, baseURL, &http.Cookie{Name: "platform_console", Value: "forged"}, csrf, map[string]any{"op": "status.get"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("forged cookie status = %d, want 403", resp.StatusCode)
	}
	// An invalid token is never accepted.
	resp, _ = doRequest(t, client, http.MethodPost, baseURL+"/api/session", []byte(`{"token":"not-the-token"}`), func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d, want 401", resp.StatusCode)
	}
	if err := console.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestConsoleCloseCancelsActiveAdminRequest(t *testing.T) {
	backend := &fakeAdmin{blockOp: "slow.op", blockEntered: make(chan struct{})}
	socketPath := startAdminServer(t, backend)
	console, err := localconsole.Start(socketPath)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	baseURL, token := parseConsoleURL(t, console.URL())
	client := newHTTPClient()
	cookie, csrf, _, _ := sessionExchange(t, client, baseURL, token, baseURL)

	type result struct {
		status int
		err    error
	}
	finished := make(chan result, 1)
	go func() {
		resp, err := adminRequestNoFatal(client, baseURL, cookie, csrf, map[string]any{"op": "slow.op"})
		if err != nil {
			finished <- result{err: err}
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		finished <- result{status: resp.StatusCode}
	}()
	select {
	case <-backend.blockEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("admin backend did not receive slow.op")
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if err := console.Close(closeCtx); err != nil {
		t.Fatalf("Close while request active: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %v with an active request", elapsed)
	}
	select {
	case res := <-finished:
		// The connection may close without a complete response, or receive a
		// 502 error after context cancellation; both mean the request ended.
		if res.err == nil && res.status == http.StatusOK {
			t.Fatalf("active admin request unexpectedly succeeded after Close: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("active admin HTTP request was not closed by Close")
	}
}

// adminRequestNoFatal is the goroutine-safe counterpart of adminRequest used
// by the close-cancellation test (t.Fatalf must not be called off the test
// goroutine).
func adminRequestNoFatal(client *http.Client, baseURL string, cookie *http.Cookie, csrf string, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/admin", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	return client.Do(req)
}

func TestConsolePluginSectionBootstrapAndAdminOps(t *testing.T) {
	backend := &fakeAdmin{}
	socketPath := startAdminServer(t, backend)
	console, err := localconsole.StartWithOptions(socketPath, localconsole.Options{InitialSection: localconsole.SectionPlugins})
	if err != nil {
		t.Fatalf("StartWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = console.Close(context.Background()) })
	if _, err := localconsole.StartWithOptions(socketPath, localconsole.Options{InitialSection: "bogus"}); err == nil {
		t.Fatal("StartWithOptions accepted an unknown initial section")
	}

	u, err := url.Parse(console.URL())
	if err != nil {
		t.Fatalf("parse console URL: %v", err)
	}
	if u.Scheme != "http" || u.Path != "/" || u.RawQuery != "" {
		t.Fatalf("console URL = %q", console.URL())
	}
	fragment, err := url.ParseQuery(strings.TrimPrefix(u.Fragment, "#"))
	if err != nil {
		t.Fatalf("parse fragment: %v", err)
	}
	token := fragment.Get("token")
	if token == "" || fragment.Get("section") != "plugins" {
		t.Fatalf("bootstrap fragment = %q, want token and section=plugins", u.Fragment)
	}
	baseURL := u.Scheme + "://" + u.Host
	client := newHTTPClient()

	// Plugin bootstrap still uses the same one-time token/cookie/CSRF flow.
	// Missing session or CSRF must not reach AdminService for plugin ops.
	before := len(backend.callsSnapshot())
	resp, _ := adminRequest(t, client, baseURL, nil, "", map[string]any{"op": "plugins.list"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("plugin op without session status = %d, want 403", resp.StatusCode)
	}
	if got := len(backend.callsSnapshot()); got != before {
		t.Fatalf("unauthenticated plugin op reached backend (%d before, %d after)", before, got)
	}
	cookie, csrf, _, _ := sessionExchange(t, client, baseURL, token, baseURL)
	resp, _ = adminRequest(t, client, baseURL, cookie, "", map[string]any{"op": "plugins.list"}, func(req *http.Request) {
		req.Header.Set("Origin", baseURL)
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("plugin op without CSRF status = %d, want 403", resp.StatusCode)
	}
	if got := len(backend.callsSnapshot()); got != before {
		t.Fatalf("CSRF-less plugin op reached backend (%d before, %d after)", before, got)
	}

	ops := []struct {
		op     string
		params map[string]any
	}{
		{"plugins.list", map[string]any{}},
		{"plugins.available", map[string]any{}},
		{"plugins.install", map[string]any{"repoId": "curated", "pluginId": "dev.example.echo", "version": "1.0.0", "enable": true}},
		{"plugins.update", map[string]any{"pluginId": "dev.example.echo", "version": "1.0.1", "repoId": "curated"}},
		{"plugins.enable", map[string]any{"pluginId": "dev.example.echo", "version": "1.0.0"}},
		{"plugins.disable", map[string]any{"pluginId": "dev.example.echo"}},
		{"plugins.remove", map[string]any{"pluginId": "dev.example.echo"}},
		{"plugins.rollback", map[string]any{"pluginId": "dev.example.echo", "version": "1.0.0"}},
		{"plugins.operation", map[string]any{"operationId": "op-1"}},
		{"jobs.list", map[string]any{}},
	}
	for _, entry := range ops {
		resp, data := adminRequest(t, client, baseURL, cookie, csrf, map[string]any{"op": entry.op, "params": entry.params}, func(req *http.Request) {
			req.Header.Set("Origin", baseURL)
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("console %s status = %d, body=%s", entry.op, resp.StatusCode, data)
		}
		if obj := decodeObject(t, data); obj["ok"] != true {
			t.Fatalf("console %s body = %s", entry.op, data)
		}
	}
	calls := backend.callsSnapshot()
	if len(calls) != len(ops) {
		t.Fatalf("backend plugin calls = %d, want %d: %+v", len(calls), len(ops), calls)
	}
	for i, entry := range ops {
		if calls[i].op != entry.op {
			t.Fatalf("call %d op = %q, want %q", i, calls[i].op, entry.op)
		}
		if calls[i].actor.Remote || calls[i].actor.Source != "local" {
			t.Fatalf("plugin op actor = %+v, want local", calls[i].actor)
		}
	}
	if !strings.Contains(string(calls[2].params), `"enable":true`) || !strings.Contains(string(calls[2].params), `"repoId":"curated"`) {
		t.Fatalf("plugins.install params = %s", calls[2].params)
	}
}
