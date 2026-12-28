package webappproxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	tokenVersion      = "v1"
	tokenPartCount    = 3
	tokenSignatureLen = sha256.Size
	maxTokenBytes     = 4096
	// DefaultMaxTTL is the default maximum lifetime of a view token.
	DefaultMaxTTL  = 15 * time.Minute
	maxClaimLength = 512
)

var (
	// ErrInvalidToken means the token is malformed, its signature is invalid,
	// or its claims are malformed.
	ErrInvalidToken = errors.New("webappproxy: invalid token")
	// ErrTokenExpired means the token is outside its issued/expiry window.
	ErrTokenExpired = errors.New("webappproxy: token expired or not yet valid")
	// ErrTokenMismatch means the token is valid but bound to another app/view/
	// audience/workspace.
	ErrTokenMismatch = errors.New("webappproxy: token does not match expected binding")
	// ErrInvalidKey means the HMAC key is too short.
	ErrInvalidKey = errors.New("webappproxy: token key must be at least 32 bytes")
	// ErrInvalidClaims means an issuance request is missing required claims or
	// asks for an unsupported TTL.
	ErrInvalidClaims = errors.New("webappproxy: invalid token claims")
)

// Claims are the authenticated properties carried by a web application view
// token. They are intentionally readable (signed, not encrypted); they must not
// contain secrets or long-lived device identifiers.
type Claims struct {
	AppID       string `json:"app"`
	ViewID      string `json:"view"`
	Audience    string `json:"aud"`
	WorkspaceID string `json:"ws,omitempty"`
	Subject     string `json:"sub,omitempty"`
	TokenID     string `json:"jti,omitempty"`
	IssuedAt    int64  `json:"iat"`
	ExpiresAt   int64  `json:"exp"`
}

// IssueRequest describes a new view token. ViewID should be a random,
// server-allocated opaque id for one local View; it is never derived from
// client input.
type IssueRequest struct {
	AppID       string
	ViewID      string
	Audience    string
	WorkspaceID string
	Subject     string
	TokenID     string
	TTL         time.Duration
}

// Expected is the binding a request path/app is allowed to present. AppID,
// ViewID and Audience are mandatory. WorkspaceID is optional; when non-empty
// the token must carry exactly that workspace.
type Expected struct {
	AppID       string
	ViewID      string
	Audience    string
	WorkspaceID string
}

// TokenValidator is the narrow interface the proxy needs. The real gateway can
// replace the stateless HMAC POC manager with a server-side view registry while
// keeping the same request-time contract.
type TokenValidator interface {
	Validate(token string, expected Expected) (Claims, error)
}

// TokenManagerOption configures a TokenManager.
type TokenManagerOption func(*tokenManagerConfig)

type tokenManagerConfig struct {
	now    func() time.Time
	leeway time.Duration
	maxTTL time.Duration
}

// WithClock injects a clock for tests.
func WithClock(now func() time.Time) TokenManagerOption {
	return func(c *tokenManagerConfig) {
		if now != nil {
			c.now = now
		}
	}
}

// WithLeeway allows limited clock skew around iat/exp. Default is zero.
func WithLeeway(d time.Duration) TokenManagerOption {
	return func(c *tokenManagerConfig) {
		if d > 0 {
			c.leeway = d
		}
	}
}

// WithMaxTTL sets the maximum accepted token lifetime. Default is DefaultMaxTTL.
func WithMaxTTL(d time.Duration) TokenManagerOption {
	return func(c *tokenManagerConfig) {
		if d > 0 {
			c.maxTTL = d
		}
	}
}

// TokenManager issues and validates HMAC-SHA256 signed view tokens. The
// signature binds app, view, audience, workspace, subject, token id and time.
// In the real design the token should additionally be revocable and rotated;
// this POC validates only its HMAC, expiry and binding.
type TokenManager struct {
	key    []byte
	now    func() time.Time
	leeway time.Duration
	maxTTL time.Duration
}

// NewTokenManager validates the key and builds a token manager. The key is
// copied; at least 32 bytes of high-entropy key material is required.
func NewTokenManager(key []byte, opts ...TokenManagerOption) (*TokenManager, error) {
	if len(key) < 32 {
		return nil, ErrInvalidKey
	}
	cfg := tokenManagerConfig{
		now:    time.Now,
		maxTTL: DefaultMaxTTL,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.leeway < 0 {
		cfg.leeway = 0
	}
	if cfg.maxTTL <= 0 {
		cfg.maxTTL = DefaultMaxTTL
	}
	return &TokenManager{
		key:    append([]byte(nil), key...),
		now:    cfg.now,
		leeway: cfg.leeway,
		maxTTL: cfg.maxTTL,
	}, nil
}

// Issue creates a signed token for the request's app/view/audience. The
// returned Claims are the exact values placed in the token.
func (m *TokenManager) Issue(req IssueRequest) (string, Claims, error) {
	if m == nil || len(m.key) < 32 {
		return "", Claims{}, ErrInvalidKey
	}
	if req.AppID == "" || req.ViewID == "" || req.Audience == "" {
		return "", Claims{}, fmt.Errorf("%w: app, view and audience are required", ErrInvalidClaims)
	}
	if req.TTL <= 0 || req.TTL > m.maxTTL {
		return "", Claims{}, fmt.Errorf("%w: ttl must be > 0 and <= %s", ErrInvalidClaims, m.maxTTL)
	}
	if req.TTL < time.Second {
		return "", Claims{}, fmt.Errorf("%w: ttl must be at least 1s (unix-second token clock)", ErrInvalidClaims)
	}
	now := m.now().UTC()
	claims := Claims{
		AppID:       req.AppID,
		ViewID:      req.ViewID,
		Audience:    req.Audience,
		WorkspaceID: req.WorkspaceID,
		Subject:     req.Subject,
		TokenID:     req.TokenID,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Add(req.TTL).Unix(),
	}
	if err := validateClaimShape(claims); err != nil {
		return "", Claims{}, err
	}
	if claims.ExpiresAt <= claims.IssuedAt || claims.ExpiresAt-claims.IssuedAt > int64(m.maxTTL/time.Second) {
		return "", Claims{}, fmt.Errorf("%w: token lifetime exceeds maximum", ErrInvalidClaims)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", Claims{}, fmt.Errorf("%w: encode claims", ErrInvalidClaims)
	}
	body := tokenVersion + "." + base64.RawURLEncoding.EncodeToString(payload)
	sig := m.sign(body)
	token := body + "." + base64.RawURLEncoding.EncodeToString(sig)
	if len(token) > maxTokenBytes {
		return "", Claims{}, fmt.Errorf("%w: token too large", ErrInvalidClaims)
	}
	return token, claims, nil
}

// Validate verifies the token signature, timestamps and binding. Verification
// order is: shape, HMAC, JSON claims, time window, expected binding.
func (m *TokenManager) Validate(token string, expected Expected) (Claims, error) {
	if m == nil || len(m.key) < 32 {
		return Claims{}, ErrInvalidKey
	}
	if expected.AppID == "" || expected.ViewID == "" || expected.Audience == "" {
		return Claims{}, fmt.Errorf("%w: expected app, view and audience are required", ErrInvalidClaims)
	}
	if token == "" || len(token) > maxTokenBytes {
		return Claims{}, ErrInvalidToken
	}
	parts := strings.Split(token, ".")
	if len(parts) != tokenPartCount || parts[0] != tokenVersion || parts[1] == "" || parts[2] == "" {
		return Claims{}, ErrInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(payload) == 0 {
		return Claims{}, ErrInvalidToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != tokenSignatureLen {
		return Claims{}, ErrInvalidToken
	}
	want := m.sign(parts[0] + "." + parts[1])
	if !hmac.Equal(sig, want) {
		return Claims{}, ErrInvalidToken
	}
	var claims Claims
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&claims); err != nil {
		return Claims{}, ErrInvalidToken
	}
	// Reject trailing JSON values after the first object.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Claims{}, ErrInvalidToken
	}
	if err := validateClaimShape(claims); err != nil {
		return Claims{}, ErrInvalidToken
	}
	now := m.now().UTC().Unix()
	if claims.IssuedAt > now+int64(m.leeway/time.Second) {
		return Claims{}, ErrTokenExpired
	}
	if claims.ExpiresAt <= now-int64(m.leeway/time.Second) {
		return Claims{}, ErrTokenExpired
	}
	if claims.ExpiresAt <= claims.IssuedAt || claims.ExpiresAt-claims.IssuedAt > int64(m.maxTTL/time.Second) {
		return Claims{}, ErrTokenExpired
	}
	if claims.AppID != expected.AppID || claims.ViewID != expected.ViewID || claims.Audience != expected.Audience {
		return Claims{}, ErrTokenMismatch
	}
	if expected.WorkspaceID != "" && claims.WorkspaceID != expected.WorkspaceID {
		return Claims{}, ErrTokenMismatch
	}
	return claims, nil
}

func (m *TokenManager) sign(body string) []byte {
	mac := hmac.New(sha256.New, m.key)
	_, _ = mac.Write([]byte(body))
	return mac.Sum(nil)
}

func validateClaimShape(c Claims) error {
	for name, value := range map[string]string{
		"app": c.AppID, "view": c.ViewID, "aud": c.Audience,
		"ws": c.WorkspaceID, "sub": c.Subject, "jti": c.TokenID,
	} {
		if len(value) > maxClaimLength || strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("%w: %s is invalid", ErrInvalidClaims, name)
		}
	}
	if c.AppID == "" || c.ViewID == "" || c.Audience == "" {
		return fmt.Errorf("%w: app, view and audience are required", ErrInvalidClaims)
	}
	if c.IssuedAt <= 0 || c.ExpiresAt <= 0 {
		return fmt.Errorf("%w: timestamps are required", ErrInvalidClaims)
	}
	return nil
}
