package webappproxy

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func testTokenManager(t *testing.T, now *time.Time, opts ...TokenManagerOption) *TokenManager {
	t.Helper()
	all := []TokenManagerOption{WithClock(func() time.Time { return *now })}
	all = append(all, opts...)
	tm, err := NewTokenManager([]byte("0123456789abcdef0123456789abcdef"), all...)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	return tm
}

func TestTokenIssueValidateAndBinding(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm := testTokenManager(t, &now)
	token, claims, err := tm.Issue(IssueRequest{
		AppID: "dev.example.app", ViewID: "wa-view-1", Audience: "https://apps.example",
		WorkspaceID: "ws-1", Subject: "device-1", TokenID: "jti-1", TTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if token == "" || strings.Count(token, ".") != 2 || !strings.HasPrefix(token, "v1.") {
		t.Fatalf("unexpected token shape: %q", token)
	}
	expected := Expected{AppID: "dev.example.app", ViewID: "wa-view-1", Audience: "https://apps.example", WorkspaceID: "ws-1"}
	got, err := tm.Validate(token, expected)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got != claims {
		t.Fatalf("validated claims = %+v, want %+v", got, claims)
	}
	// A token without a workspace still validates when no workspace is expected
	// but must not satisfy a workspace-bound expectation.
	tokenNoWS, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm.Validate(tokenNoWS, Expected{AppID: "a", ViewID: "v", Audience: "aud"}); err != nil {
		t.Fatalf("token without workspace should validate without expected workspace: %v", err)
	}
	if _, err := tm.Validate(tokenNoWS, Expected{AppID: "a", ViewID: "v", Audience: "aud", WorkspaceID: "ws-1"}); !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("workspace mismatch error = %v, want ErrTokenMismatch", err)
	}
}

func TestTokenRejectsTamperAndMalformed(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm := testTokenManager(t, &now)
	token, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	expected := Expected{AppID: "a", ViewID: "v", Audience: "aud"}
	parts := strings.Split(token, ".")
	cases := map[string]string{
		"empty":         "",
		"missing part":  "v1." + parts[1],
		"wrong version": "v2." + parts[1] + "." + parts[2],
		"bad signature": "v1." + parts[1] + ".@@@",
		"tampered body": "v1." + parts[1] + "x." + parts[2],
	}
	for name, candidate := range cases {
		if _, err := tm.Validate(candidate, expected); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: error = %v, want ErrInvalidToken", name, err)
		}
	}
	// Flip one signature byte while keeping valid base64.
	sig := []byte(parts[2])
	if sig[0] == 'A' {
		sig[0] = 'B'
	} else {
		sig[0] = 'A'
	}
	if _, err := tm.Validate("v1."+parts[1]+"."+string(sig), expected); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("tampered signature error = %v, want ErrInvalidToken", err)
	}
	other, err := NewTokenManager([]byte("abcdefghijklmnopqrstuvwxyz012345"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Validate(token, expected); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("wrong key error = %v, want ErrInvalidToken", err)
	}
}

func TestTokenExpiryIssuedFutureAndLeeway(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm := testTokenManager(t, &now)
	token, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	expected := Expected{AppID: "a", ViewID: "v", Audience: "aud"}
	now = now.Add(61 * time.Second)
	if _, err := tm.Validate(token, expected); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired token error = %v, want ErrTokenExpired", err)
	}
	withLeeway := testTokenManager(t, &now, WithLeeway(2*time.Second))
	if _, err := withLeeway.Validate(token, expected); err != nil {
		t.Fatalf("token within leeway should validate: %v", err)
	}
	// Validate before iat (clock skew beyond leeway) rejects.
	now = time.Date(2026, 12, 20, 9, 58, 0, 0, time.UTC)
	if _, err := tm.Validate(token, expected); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("future-issued token error = %v, want ErrTokenExpired", err)
	}
}

func TestTokenBindingMismatch(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm := testTokenManager(t, &now)
	token, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", WorkspaceID: "ws", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	valid := Expected{AppID: "a", ViewID: "v", Audience: "aud", WorkspaceID: "ws"}
	if _, err := tm.Validate(token, valid); err != nil {
		t.Fatal(err)
	}
	for name, expected := range map[string]Expected{
		"app":       {AppID: "other", ViewID: "v", Audience: "aud", WorkspaceID: "ws"},
		"view":      {AppID: "a", ViewID: "other", Audience: "aud", WorkspaceID: "ws"},
		"audience":  {AppID: "a", ViewID: "v", Audience: "other", WorkspaceID: "ws"},
		"workspace": {AppID: "a", ViewID: "v", Audience: "aud", WorkspaceID: "other"},
	} {
		if _, err := tm.Validate(token, expected); !errors.Is(err, ErrTokenMismatch) {
			t.Errorf("%s mismatch error = %v, want ErrTokenMismatch", name, err)
		}
	}
}

func TestTokenIssueValidation(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	tm := testTokenManager(t, &now)
	if _, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", TTL: time.Minute}); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("missing audience error = %v", err)
	}
	if _, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", TTL: 0}); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("zero ttl error = %v", err)
	}
	if _, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", TTL: 20 * time.Minute}); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("over-max ttl error = %v", err)
	}
	if _, _, err := tm.Issue(IssueRequest{AppID: "a", ViewID: "v", Audience: "aud", TTL: 500 * time.Millisecond}); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("sub-second ttl error = %v", err)
	}
	if _, _, err := tm.Issue(IssueRequest{AppID: strings.Repeat("a", 513), ViewID: "v", Audience: "aud", TTL: time.Minute}); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("oversized claim error = %v", err)
	}
	if _, err := NewTokenManager([]byte("short")); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("short key error = %v", err)
	}
	if _, err := tm.Validate("token", Expected{}); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("missing expected binding error = %v", err)
	}
}
