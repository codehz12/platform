package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"platform/internal/auth"
	"platform/pkg/protocol"
)

// stubAuth 记录 handler 是否真的调到了 auth.Auth 的方法。
type stubAuth struct {
	pairCalls    int
	pairCode     string
	pairName     string
	pairPubKey   []byte
	pairResult   string
	pairErr      error
	challengeID  string
	challengeN   string
	challengeErr error
	issueID      string
	issueNonce   string
	issueSig     []byte
	issueToken   string
	issueErr     error
}

var _ auth.Auth = (*stubAuth)(nil)

func (s *stubAuth) NewPairingCode(time.Duration) (string, int64, error) {
	return "", 0, protocol.NewError("internal", "stub: not used", false)
}

func (s *stubAuth) Pair(_ context.Context, code, name string, publicKeyJWK []byte) (string, error) {
	s.pairCalls++
	s.pairCode = code
	s.pairName = name
	s.pairPubKey = append([]byte(nil), publicKeyJWK...)
	if s.pairErr != nil {
		return "", s.pairErr
	}
	return s.pairResult, nil
}

func (s *stubAuth) Challenge(_ context.Context, deviceID string) (string, int64, error) {
	s.challengeID = deviceID
	if s.challengeErr != nil {
		return "", 0, s.challengeErr
	}
	return s.challengeN, 1234, nil
}

func (s *stubAuth) IssueToken(_ context.Context, deviceID, nonce string, signature []byte) (string, int64, error) {
	s.issueID = deviceID
	s.issueNonce = nonce
	s.issueSig = append([]byte(nil), signature...)
	if s.issueErr != nil {
		return "", 0, s.issueErr
	}
	return s.issueToken, 5678, nil
}

func (s *stubAuth) Authenticate(context.Context, string, string) (auth.Device, error) {
	return auth.Device{}, protocol.NewError("internal", "stub: not used", false)
}

func (s *stubAuth) Revoke(context.Context, string) error {
	return protocol.NewError("internal", "stub: not used", false)
}

func (s *stubAuth) ListDevices(bool) ([]auth.Device, error) {
	return nil, nil
}

func (s *stubAuth) OnRevoke(func(string)) {}

const testOrigin = "https://platform.example"

func newTestServer(t *testing.T, a auth.Auth) *Server {
	t.Helper()
	return New(Options{PWAOrigin: testOrigin, Auth: a, Core: nil})
}

func postJSON(t *testing.T, srv *Server, path, body, origin, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	return rr
}

// decoderError 解析统一的 {"error":{...}} 错误体。
func decodeErrorBody(t *testing.T, rr *httptest.ResponseRecorder) errorEnvelope {
	t.Helper()
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var env errorEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error body %q: %v", rr.Body.String(), err)
	}
	if env.Error.Details == nil {
		t.Fatalf("error body is missing details: %s", rr.Body.String())
	}
	return env
}

func TestPairHandlerCallsAuthAndWritesErrorEnvelope(t *testing.T) {
	sentinel := protocol.NewError("auth.failed", "pairing failed", false)
	a := &stubAuth{pairErr: sentinel}
	srv := newTestServer(t, a)

	rr := postJSON(t, srv, "/api/pair",
		`{"code":"pc-1","name":"tablet","publicKey":{"kty":"EC","crv":"P-256","x":"a","y":"b"}}`,
		testOrigin, "application/json")

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rr.Code, rr.Body.String())
	}
	env := decodeErrorBody(t, rr)
	if env.Error.Code != sentinel.Code || env.Error.Message != sentinel.Message {
		t.Fatalf("error = %+v, want code=%q message=%q", env.Error, sentinel.Code, sentinel.Message)
	}
	if a.pairCalls != 1 {
		t.Fatalf("auth.Pair calls = %d, want 1", a.pairCalls)
	}
	if a.pairCode != "pc-1" || a.pairName != "tablet" {
		t.Fatalf("auth.Pair args = code=%q name=%q", a.pairCode, a.pairName)
	}
	var jwk map[string]any
	if err := json.Unmarshal(a.pairPubKey, &jwk); err != nil {
		t.Fatalf("auth.Pair publicKey is not JSON: %v", err)
	}
	if jwk["kty"] != "EC" || jwk["crv"] != "P-256" {
		t.Fatalf("publicKey JWK = %v", jwk)
	}
}

func TestPairHandlerSuccess(t *testing.T) {
	a := &stubAuth{pairResult: "dev-new"}
	srv := newTestServer(t, a)
	rr := postJSON(t, srv, "/api/pair",
		`{"code":"pc-1","publicKey":{"kty":"EC","crv":"P-256","x":"a","y":"b"}}`,
		testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var got pairResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode pair response: %v", err)
	}
	if got.DeviceID != "dev-new" {
		t.Fatalf("deviceId = %q, want dev-new", got.DeviceID)
	}
}

func TestAPIMethodOriginAndContentTypeChecks(t *testing.T) {
	a := &stubAuth{pairErr: protocol.NewError("auth.failed", "should not be called", false)}
	srv := newTestServer(t, a)

	// 非 POST
	req := httptest.NewRequest(http.MethodGet, "/api/pair", nil)
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/pair status = %d, want 405", rr.Code)
	}
	if env := decodeErrorBody(t, rr); env.Error.Code != "auth.invalid_request" {
		t.Fatalf("method error code = %q", env.Error.Code)
	}

	// Origin 不匹配
	rr = postJSON(t, srv, "/api/pair", `{"code":"c","publicKey":{}}`, "https://evil.example", "application/json")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("bad origin status = %d, want 403", rr.Code)
	}
	if env := decodeErrorBody(t, rr); env.Error.Code != "permission.denied" {
		t.Fatalf("origin error code = %q", env.Error.Code)
	}

	// Content-Type 不是 JSON
	rr = postJSON(t, srv, "/api/pair", `{"code":"c","publicKey":{}}`, testOrigin, "text/plain")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bad content type status = %d, want 400", rr.Code)
	}

	if a.pairCalls != 0 {
		t.Fatalf("auth.Pair was called %d times for invalid requests", a.pairCalls)
	}
}

func TestTokenHandlerDecodesSignatureAndCallsAuth(t *testing.T) {
	a := &stubAuth{issueToken: "tok-1"}
	srv := newTestServer(t, a)
	sig := []byte{0x01, 0x02, 0x03, 0x04}
	body := `{"deviceId":"dev-1","nonce":"nonce-1","signature":"` +
		base64.RawURLEncoding.EncodeToString(sig) + `"}`

	rr := postJSON(t, srv, "/api/auth/token", body, testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if a.issueID != "dev-1" || a.issueNonce != "nonce-1" || string(a.issueSig) != string(sig) {
		t.Fatalf("auth.IssueToken args = id=%q nonce=%q sig=%v", a.issueID, a.issueNonce, a.issueSig)
	}
	var got tokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if got.Token != "tok-1" || got.ExpiresAtMs != 5678 {
		t.Fatalf("token response = %+v", got)
	}
}

func TestChallengeHandlerCallsAuth(t *testing.T) {
	a := &stubAuth{challengeN: "nonce-xyz"}
	srv := newTestServer(t, a)
	rr := postJSON(t, srv, "/api/auth/challenge", `{"deviceId":"dev-1"}`, testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if a.challengeID != "dev-1" {
		t.Fatalf("auth.Challenge deviceId = %q, want dev-1", a.challengeID)
	}
	var got challengeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode challenge response: %v", err)
	}
	if got.Nonce != "nonce-xyz" || got.ExpiresAtMs != 1234 {
		t.Fatalf("challenge response = %+v", got)
	}
}
