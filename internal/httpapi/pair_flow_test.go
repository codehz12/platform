package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"platform/internal/auth"
	"platform/internal/session"
	"platform/internal/store"
)

func newRealAuthServer(t *testing.T) (*Server, *auth.Manager, func()) {
	t.Helper()
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	workspace := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	st := store.New(stateDir, runtimeDir)
	if err := st.Lock(); err != nil {
		t.Fatalf("lock store: %v", err)
	}
	cleanup := func() {
		_ = st.Unlock()
		_ = st.Close()
	}
	t.Cleanup(cleanup)
	ctx := context.Background()
	sessions := session.NewManager(st)
	if _, err := sessions.LoadOrCreate(ctx); err != nil {
		cleanup()
		t.Fatalf("load session: %v", err)
	}
	if err := st.SaveDevices([]auth.Device{}); err != nil {
		cleanup()
		t.Fatalf("save empty devices: %v", err)
	}
	authMgr := auth.NewManager(st, nil)
	if err := authMgr.Init(ctx); err != nil {
		cleanup()
		t.Fatalf("auth init: %v", err)
	}
	srv := New(Options{PWAOrigin: testOrigin, Auth: authMgr})
	return srv, authMgr, cleanup
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestRealAuthHTTPSPairChallengeTokenFlow(t *testing.T) {
	srv, authMgr, _ := newRealAuthServer(t)
	ctx := context.Background()

	code, _, err := authMgr.NewPairingCode(5 * time.Minute)
	if err != nil {
		t.Fatalf("NewPairingCode: %v", err)
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubJWK := map[string]string{
		"kty": "EC",
		"crv": "P-256",
		"x":   b64url(priv.PublicKey.X.FillBytes(make([]byte, 32))),
		"y":   b64url(priv.PublicKey.Y.FillBytes(make([]byte, 32))),
	}
	jwkBytes, err := json.Marshal(pubJWK)
	if err != nil {
		t.Fatal(err)
	}
	pairBody := `{"code":` + mustJSONString(code) + `,"name":"test-tablet","publicKey":` + string(jwkBytes) + `}`
	rr := postJSON(t, srv, "/api/pair", pairBody, testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("pair status = %d body = %s", rr.Code, rr.Body.String())
	}
	var pair pairResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &pair); err != nil {
		t.Fatalf("decode pair response: %v", err)
	}
	if pair.DeviceID == "" {
		t.Fatal("pair response has empty deviceId")
	}

	// The pairing code is one-time; a second registration must fail with auth.failed.
	if rr2 := postJSON(t, srv, "/api/pair", pairBody, testOrigin, "application/json"); rr2.Code != http.StatusUnauthorized {
		t.Fatalf("second pair status = %d, want 401; body=%s", rr2.Code, rr2.Body.String())
	}

	challengeBody := `{"deviceId":` + mustJSONString(pair.DeviceID) + `}`
	rr = postJSON(t, srv, "/api/auth/challenge", challengeBody, testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("challenge status = %d body = %s", rr.Code, rr.Body.String())
	}
	var challenge challengeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &challenge); err != nil {
		t.Fatalf("decode challenge response: %v", err)
	}
	nonceBytes, err := base64.RawURLEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatalf("decode nonce: %v", err)
	}
	msg := append([]byte("platform-auth-v1"), 0)
	msg = append(msg, nonceBytes...)
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	tokenBody := `{"deviceId":` + mustJSONString(pair.DeviceID) +
		`,"nonce":` + mustJSONString(challenge.Nonce) +
		`,"signature":` + mustJSONString(b64url(sig)) + `}`
	rr = postJSON(t, srv, "/api/auth/token", tokenBody, testOrigin, "application/json")
	if rr.Code != http.StatusOK {
		t.Fatalf("token status = %d body = %s", rr.Code, rr.Body.String())
	}
	var tok tokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &tok); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if tok.Token == "" || tok.ExpiresAtMs <= 0 {
		t.Fatalf("invalid token response: %+v", tok)
	}
	if _, err := authMgr.Authenticate(ctx, pair.DeviceID, tok.Token); err != nil {
		t.Fatalf("Authenticate issued token: %v", err)
	}

	// Replaying the consumed challenge must fail with auth.expired (401).
	if rr := postJSON(t, srv, "/api/auth/token", tokenBody, testOrigin, "application/json"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("replayed challenge status = %d, want 401", rr.Code)
	}

	// Revoked devices are distinguishable from unknown devices at the challenge endpoint.
	if err := authMgr.Revoke(ctx, pair.DeviceID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	rr = postJSON(t, srv, "/api/auth/challenge", challengeBody, testOrigin, "application/json")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("challenge after revoke status = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
	if env := decodeErrorBody(t, rr); env.Error.Code != "auth.revoked" {
		t.Fatalf("challenge after revoke code = %q, want auth.revoked", env.Error.Code)
	}
}

func mustJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}
