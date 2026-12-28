package dshremote

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testSecret = func() []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(0x40 + i)
	}
	return b
}()

func writeTestCredentials(t *testing.T, secret []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".credentials.yaml")
	content := "version: 1\nrecords:\n  client-connection/browser-session:\n    kind: grant\n    payload:\n      version: 1\n      secret: " + base64.RawURLEncoding.EncodeToString(secret) + "\n"
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write credentials: %v", err)
	}
	return path
}

func expectedCookieFor(host string, secret []byte, now time.Time) (string, string) {
	authority := strings.ToLower(host)
	sum := sha256.Sum256([]byte(authority))
	name := "dsh-auth-" + base64.RawURLEncoding.EncodeToString(sum[:])
	payload, _ := json.Marshal(attachCookiePayloadForTest{
		Version:   1,
		Authority: authority,
		IssuedAt:  now.UnixMilli(),
		ExpiresAt: now.Add(12 * time.Hour).UnixMilli(),
	})
	body := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return name, "v1." + body + "." + sig
}

type attachCookiePayloadForTest struct {
	Version   int    `json:"version"`
	Authority string `json:"authority"`
	IssuedAt  int64  `json:"issuedAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

func cookieFromHeader(header, name string) string {
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, name+"=") {
			return strings.TrimPrefix(part, name+"=")
		}
	}
	return ""
}

func verifyTestRequest(r *http.Request, secret []byte) bool {
	if r.Host == "" || r.Header.Get("Origin") != "http://"+strings.ToLower(r.Host) {
		return false
	}
	name, _ := expectedCookieFor(r.Host, secret, time.Now())
	got := cookieFromHeader(r.Header.Get("Cookie"), name)
	if got == "" {
		return false
	}
	parts := strings.Split(got, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(parts[1]))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(parts[2]), []byte(wantSig)) {
		return false
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var payload attachCookiePayloadForTest
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return payload.Version == 1 && payload.Authority == strings.ToLower(r.Host) && payload.ExpiresAt > time.Now().UnixMilli()
}

func rpcJSON(rpcID string, value any) []byte {
	raw, _ := json.Marshal(map[string]any{
		"type":   "server-response",
		"rpcId":  rpcID,
		"result": map[string]any{"ok": true, "value": value},
	})
	return raw
}

func rpcErrorJSON(rpcID, code, message string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"type":  "server-response",
		"rpcId": rpcID,
		"result": map[string]any{
			"ok": false,
			"error": map[string]any{
				"code":    code,
				"message": message,
				"details": map[string]any{},
			},
		},
	})
	return raw
}

func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}
