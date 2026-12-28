package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/pkg/protocol"
)

// ---- 测试替身：假时钟、假 Store、测试密钥与错误断言 ----

const testBaseMs int64 = 1766000000000

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.UnixMilli(testBaseMs)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeStore 是内存 Store，可注入 Load/Save 失败并记录调用次数；并发安全。
type fakeStore struct {
	mu           sync.Mutex
	devices      []Device
	loadErr      error
	saveErr      error
	saveDelay    time.Duration
	loadCalls    int
	saveCalls    int
	saveAttempts int
}

func newFakeStore(devices ...Device) *fakeStore {
	return &fakeStore{devices: cloneDevices(devices)}
}

func cloneDevices(devices []Device) []Device {
	out := make([]Device, len(devices))
	for i := range devices {
		out[i] = cloneDevice(devices[i])
	}
	return out
}

func (s *fakeStore) LoadDevices() ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadCalls++
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return cloneDevices(s.devices), nil
}

func (s *fakeStore) SaveDevices(devices []Device) error {
	s.mu.Lock()
	s.saveAttempts++
	err := s.saveErr
	delay := s.saveDelay
	s.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.devices = cloneDevices(devices)
	s.saveCalls++
	s.mu.Unlock()
	return nil
}

func (s *fakeStore) setLoadErr(err error) {
	s.mu.Lock()
	s.loadErr = err
	s.mu.Unlock()
}

func (s *fakeStore) setSaveErr(err error) {
	s.mu.Lock()
	s.saveErr = err
	s.mu.Unlock()
}

func (s *fakeStore) setSaveDelay(d time.Duration) {
	s.mu.Lock()
	s.saveDelay = d
	s.mu.Unlock()
}

func (s *fakeStore) savedDevices() []Device {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneDevices(s.devices)
}

func (s *fakeStore) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadCalls
}

func (s *fakeStore) saveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveCalls
}

func (s *fakeStore) saveAttemptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveAttempts
}

type testKey struct {
	priv      *ecdsa.PrivateKey
	publicJWK []byte
}

func newTestKey(t *testing.T) *testKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	return &testKey{priv: priv, publicJWK: jwkBytes(t, publicJWKMap(&priv.PublicKey))}
}

func publicJWKMap(pub *ecdsa.PublicKey) map[string]any {
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	return map[string]any{
		"kty": "EC",
		"crv": "P-256",
		"x":   base64.RawURLEncoding.EncodeToString(x),
		"y":   base64.RawURLEncoding.EncodeToString(y),
	}
}

func jwkWith(t *testing.T, key *testKey, mutate func(map[string]any)) []byte {
	t.Helper()
	m := publicJWKMap(&key.priv.PublicKey)
	mutate(m)
	return jwkBytes(t, m)
}

func jwkBytes(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}
	return raw
}

func signMessageRaw(key *testKey, msg []byte) ([]byte, error) {
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, key.priv, digest[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

// authMessageBytes 构造签名消息 ASCII(prefix) || 0x00 || nonceBytes。
func authMessageBytes(nonce, prefix string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil {
		return nil, err
	}
	msg := make([]byte, 0, len(prefix)+1+len(raw))
	msg = append(msg, prefix...)
	msg = append(msg, 0x00)
	msg = append(msg, raw...)
	return msg, nil
}

func signNonceRaw(key *testKey, nonce, prefix string) ([]byte, error) {
	msg, err := authMessageBytes(nonce, prefix)
	if err != nil {
		return nil, err
	}
	return signMessageRaw(key, msg)
}

func signNonce(t *testing.T, key *testKey, nonce string) []byte {
	t.Helper()
	sig, err := signNonceRaw(key, nonce, authMessagePrefix)
	if err != nil {
		t.Fatalf("sign challenge: %v", err)
	}
	return sig
}

func signNonceDER(t *testing.T, key *testKey, nonce string) []byte {
	t.Helper()
	msg, err := authMessageBytes(nonce, authMessagePrefix)
	if err != nil {
		t.Fatalf("build auth message: %v", err)
	}
	digest := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, key.priv, digest[:])
	if err != nil {
		t.Fatalf("sign challenge (DER): %v", err)
	}
	return sig
}

// testEnv 组合 Manager、假 Store 与假时钟。
type testEnv struct {
	t     *testing.T
	m     *Manager
	store *fakeStore
	clock *fakeClock
}

func newTestEnv(t *testing.T, devices ...Device) *testEnv {
	t.Helper()
	clock := newFakeClock()
	store := newFakeStore(devices...)
	return &testEnv{t: t, m: NewManager(store, clock.Now), store: store, clock: clock}
}

// pair 生成配对码并注册设备，返回 deviceID 与所用配对码。
func (e *testEnv) pair(name string, key *testKey) (deviceID, code string) {
	e.t.Helper()
	var err error
	code, _, err = e.m.NewPairingCode(0)
	if err != nil {
		e.t.Fatalf("NewPairingCode: %v", err)
	}
	deviceID, err = e.m.Pair(context.Background(), code, name, key.publicJWK)
	if err != nil {
		e.t.Fatalf("Pair: %v", err)
	}
	return deviceID, code
}

func (e *testEnv) challenge(deviceID string) string {
	e.t.Helper()
	nonce, _, err := e.m.Challenge(context.Background(), deviceID)
	if err != nil {
		e.t.Fatalf("Challenge(%q): %v", deviceID, err)
	}
	return nonce
}

func (e *testEnv) issueToken(deviceID, nonce string, key *testKey) string {
	e.t.Helper()
	token, _, err := e.m.IssueToken(context.Background(), deviceID, nonce, signNonce(e.t, key, nonce))
	if err != nil {
		e.t.Fatalf("IssueToken(%q): %v", deviceID, err)
	}
	return token
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func requireErrorCode(t *testing.T, err error, want string) *protocol.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want code %q", want)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v (%T) is not *protocol.Error, want code %q", err, err, want)
	}
	if pe.Code != want {
		t.Fatalf("error code = %q, want %q (message %q)", pe.Code, want, pe.Message)
	}
	return pe
}

func protocolCode(err error) string {
	if err == nil {
		return ""
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return "non-protocol:" + err.Error()
}

func testDevice(id, name string, publicJWK []byte, createdAtMs int64) Device {
	return Device{DeviceID: id, Name: name, PublicKey: publicJWK, CreatedAtMs: createdAtMs}
}

// ---- 契约 JSON ----

func TestDeviceJSONFieldNames(t *testing.T) {
	dev := Device{
		DeviceID:    "d-1",
		Name:        "tablet",
		PublicKey:   json.RawMessage(`{"kty":"EC","crv":"P-256","x":"x","y":"y"}`),
		CreatedAtMs: 1766000000000,
		LastSeenMs:  1766000001000,
		RevokedAtMs: 1766000002000,
		Role:        RoleAdmin,
	}
	raw, err := json.Marshal(dev)
	if err != nil {
		t.Fatalf("marshal Device: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal Device: %v", err)
	}
	for _, key := range []string{"deviceId", "name", "publicKey", "createdAtMs", "lastSeenMs", "revokedAtMs", "role"} {
		if _, ok := got[key]; !ok {
			t.Errorf("Device JSON missing key %q: %s", key, raw)
		}
	}

	// name/lastSeenMs/revokedAtMs 为可选字段；publicKey 必须始终存在。
	raw, err = json.Marshal(Device{DeviceID: "d-2", PublicKey: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("marshal minimal Device: %v", err)
	}
	got = nil
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal minimal Device: %v", err)
	}
	for _, key := range []string{"name", "lastSeenMs", "revokedAtMs", "role"} {
		if _, ok := got[key]; ok {
			t.Errorf("minimal Device JSON should omit %q: %s", key, raw)
		}
	}
	for _, key := range []string{"deviceId", "publicKey", "createdAtMs"} {
		if _, ok := got[key]; !ok {
			t.Errorf("minimal Device JSON missing key %q: %s", key, raw)
		}
	}
}

// ---- 配对码与 Pair ----

func TestNewPairingCode(t *testing.T) {
	env := newTestEnv(t)
	start := env.clock.Now()

	code, expiresAtMs, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	raw, err := base64.RawURLEncoding.DecodeString(code)
	requireNoError(t, err)
	if len(raw)*8 < 128 {
		t.Errorf("pairing code entropy = %d bits, want >= 128", len(raw)*8)
	}
	if strings.ContainsAny(code, "=+/") {
		t.Errorf("pairing code %q must be unpadded base64url", code)
	}
	if want := start.Add(DefaultPairingCodeTTL).UnixMilli(); expiresAtMs != want {
		t.Errorf("default expiresAtMs = %d, want %d", expiresAtMs, want)
	}

	env.clock.Advance(2 * time.Second)
	code2, expiresAtMs2, err := env.m.NewPairingCode(30 * time.Second)
	requireNoError(t, err)
	if code2 == code {
		t.Error("two generated pairing codes must differ")
	}
	if want := env.clock.Now().Add(30 * time.Second).UnixMilli(); expiresAtMs2 != want {
		t.Errorf("custom TTL expiresAtMs = %d, want %d", expiresAtMs2, want)
	}

	// NewPairingCode 不需要访问 Store（可为 nil），便于管理员在本机生成码。
	clock := newFakeClock()
	m := NewManager(nil, clock.Now)
	if _, exp, err := m.NewPairingCode(0); err != nil || exp != clock.Now().Add(DefaultPairingCodeTTL).UnixMilli() {
		t.Errorf("NewPairingCode on nil-store manager = (exp=%d, err=%v), want default TTL and nil error", exp, err)
	}
}

func TestPairSuccessAndSingleUse(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	other := newTestKey(t)
	ctx := context.Background()

	code, codeExpiresAt, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	if want := env.clock.Now().Add(DefaultPairingCodeTTL).UnixMilli(); codeExpiresAt != want {
		t.Fatalf("pairing code expiresAtMs = %d, want %d", codeExpiresAt, want)
	}
	now := env.clock.Now()

	id, err := env.m.Pair(ctx, code, "tablet", key.publicJWK)
	requireNoError(t, err)
	if !strings.HasPrefix(id, "dev-") || len(id) <= len("dev-") {
		t.Errorf("deviceID = %q, want dev-<random>", id)
	}

	stored := env.store.savedDevices()
	if len(stored) != 1 {
		t.Fatalf("stored devices = %d, want 1", len(stored))
	}
	dev := stored[0]
	if dev.DeviceID != id || dev.Name != "tablet" {
		t.Errorf("stored device = %+v, want id=%q name=tablet", dev, id)
	}
	if dev.CreatedAtMs != now.UnixMilli() {
		t.Errorf("CreatedAtMs = %d, want %d", dev.CreatedAtMs, now.UnixMilli())
	}
	if dev.LastSeenMs != 0 || dev.RevokedAtMs != 0 {
		t.Errorf("new device has LastSeenMs=%d RevokedAtMs=%d, want 0/0", dev.LastSeenMs, dev.RevokedAtMs)
	}

	// 存储的公钥必须是合法 P-256 公钥且不含私钥参数。
	var jwkMembers map[string]json.RawMessage
	requireNoError(t, json.Unmarshal(dev.PublicKey, &jwkMembers))
	if _, ok := jwkMembers["d"]; ok {
		t.Errorf("stored publicKey contains private parameter d: %s", dev.PublicKey)
	}
	pub, _, err := parsePublicKeyJWK(dev.PublicKey)
	requireNoError(t, err)
	if pub.X.Cmp(key.priv.PublicKey.X) != 0 || pub.Y.Cmp(key.priv.PublicKey.Y) != 0 {
		t.Error("stored public key does not match generated key")
	}

	// 同一配对码不能再次使用（统一 auth.failed，不泄露原因）。
	savesBefore := env.store.saveCount()
	id2, err := env.m.Pair(ctx, code, "again", other.publicJWK)
	requireErrorCode(t, err, "auth.failed")
	if id2 != "" {
		t.Errorf("second Pair returned deviceID %q, want empty", id2)
	}
	if got := env.store.saveCount(); got != savesBefore {
		t.Errorf("rejected Pair wrote to Store: saves %d -> %d", savesBefore, got)
	}

	// 未知配对码与已用配对码返回同一个错误码。
	if _, err := env.m.Pair(ctx, "definitely-not-a-code", "again", other.publicJWK); err == nil {
		t.Fatal("Pair with unknown code succeeded")
	} else {
		requireErrorCode(t, err, "auth.failed")
	}

	// 空设备名合法（name 可选）。
	code2, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	id3, err := env.m.Pair(ctx, code2, "", other.publicJWK)
	requireNoError(t, err)
	stored = env.store.savedDevices()
	if len(stored) != 2 {
		t.Fatalf("stored devices = %d, want 2", len(stored))
	}
	foundEmptyName := false
	for _, d := range stored {
		if d.DeviceID == id3 {
			foundEmptyName = true
			if d.Name != "" {
				t.Errorf("device with empty name stored name %q", d.Name)
			}
		}
	}
	if !foundEmptyName {
		t.Error("second device not found in store")
	}
}

func TestPairingCodeNewCodeInvalidatesOld(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()

	code1, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	code2, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	if code1 == code2 {
		t.Fatal("pairing codes must differ")
	}

	idOld, err := env.m.Pair(ctx, code1, "old", key.publicJWK)
	if err == nil {
		t.Fatalf("Pair with replaced code succeeded: deviceID=%q", idOld)
	}
	requireErrorCode(t, err, "auth.failed")
	if idOld != "" {
		t.Errorf("Pair with replaced code returned deviceID %q", idOld)
	}
	if _, err := env.m.Pair(ctx, "another-unknown-code", "old", key.publicJWK); err == nil {
		t.Fatal("Pair with unknown code succeeded")
	} else {
		requireErrorCode(t, err, "auth.failed")
	}
	id, err := env.m.Pair(ctx, code2, "new", key.publicJWK)
	requireNoError(t, err)
	if id == "" {
		t.Fatal("Pair with current code returned empty deviceID")
	}
	if got := len(env.store.savedDevices()); got != 1 {
		t.Errorf("stored devices = %d, want 1", got)
	}
}

func TestPairingCodeExpiry(t *testing.T) {
	ctx := context.Background()

	t.Run("valid just before expiry", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		code, _, err := env.m.NewPairingCode(time.Minute)
		requireNoError(t, err)
		env.clock.Advance(time.Minute - time.Nanosecond)
		if _, err := env.m.Pair(ctx, code, "tablet", key.publicJWK); err != nil {
			t.Fatalf("Pair just before expiry: %v", err)
		}
	})

	t.Run("expired at boundary", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		code, _, err := env.m.NewPairingCode(time.Minute)
		requireNoError(t, err)
		env.clock.Advance(time.Minute)
		id, err := env.m.Pair(ctx, code, "tablet", key.publicJWK)
		requireErrorCode(t, err, "auth.failed")
		if id != "" {
			t.Errorf("expired Pair returned deviceID %q", id)
		}
		if got := len(env.store.savedDevices()); got != 0 {
			t.Errorf("expired Pair stored %d devices, want 0", got)
		}

		// 过期旧码不阻塞新码。
		code2, _, err := env.m.NewPairingCode(0)
		requireNoError(t, err)
		if _, err := env.m.Pair(ctx, code2, "tablet", key.publicJWK); err != nil {
			t.Fatalf("Pair with refreshed code after expiry: %v", err)
		}
	})
}

func TestPairNameValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("empty allowed", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		code, _, _ := env.m.NewPairingCode(0)
		if _, err := env.m.Pair(ctx, code, "", key.publicJWK); err != nil {
			t.Fatalf("Pair with empty name: %v", err)
		}
	})

	t.Run("max runes", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		name := strings.Repeat("界", MaxDeviceNameRunes)
		code, _, _ := env.m.NewPairingCode(0)
		id, err := env.m.Pair(ctx, code, name, key.publicJWK)
		requireNoError(t, err)
		stored := env.store.savedDevices()
		if len(stored) != 1 || stored[0].DeviceID != id || stored[0].Name != name {
			t.Fatalf("stored device name not preserved at max rune length: %+v", stored)
		}
	})

	t.Run("too long", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		code, _, _ := env.m.NewPairingCode(0)
		name := strings.Repeat("界", MaxDeviceNameRunes+1)
		if _, err := env.m.Pair(ctx, code, name, key.publicJWK); err == nil {
			t.Fatal("Pair with too-long name succeeded")
		} else {
			requireErrorCode(t, err, "auth.invalid_request")
		}
		if got := len(env.store.savedDevices()); got != 0 {
			t.Fatalf("invalid name persisted %d devices", got)
		}
		// 格式错误不应消耗配对码。
		if _, err := env.m.Pair(ctx, code, "ok", key.publicJWK); err != nil {
			t.Fatalf("Pair with same code after name error: %v", err)
		}
	})

	t.Run("invalid utf8", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		code, _, _ := env.m.NewPairingCode(0)
		name := string([]byte{0xff, 0xfe})
		id, err := env.m.Pair(ctx, code, name, key.publicJWK)
		requireErrorCode(t, err, "auth.invalid_request")
		if id != "" {
			t.Errorf("Pair with invalid UTF-8 name returned deviceID %q", id)
		}
		if _, err := env.m.Pair(ctx, code, "ok", key.publicJWK); err != nil {
			t.Fatalf("Pair with same code after invalid name: %v", err)
		}
	})
}

func TestPairJWKValidation(t *testing.T) {
	ctx := context.Background()
	base := newTestKey(t)

	tests := []struct {
		name string
		jwk  func(t *testing.T) []byte
	}{
		{
			name: "private d included",
			jwk: func(t *testing.T) []byte {
				d := make([]byte, 32)
				base.priv.D.FillBytes(d)
				return jwkWith(t, base, func(m map[string]any) {
					m["d"] = base64.RawURLEncoding.EncodeToString(d)
				})
			},
		},
		{
			name: "private d null",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["d"] = nil })
			},
		},
		{
			name: "private dp included",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["dp"] = "AAAA" })
			},
		},
		{
			name: "missing crv",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { delete(m, "crv") })
			},
		},
		{
			name: "missing x",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { delete(m, "x") })
			},
		},
		{
			name: "wrong kty",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["kty"] = "RSA" })
			},
		},
		{
			name: "wrong crv",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["crv"] = "P-384" })
			},
		},
		{
			name: "padded x",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["x"] = m["x"].(string) + "=" })
			},
		},
		{
			name: "invalid base64 x",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["x"] = "***" })
			},
		},
		{
			name: "short x",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) {
					m["x"] = base64.RawURLEncoding.EncodeToString(make([]byte, 31))
				})
			},
		},
		{
			name: "long y",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) {
					m["y"] = base64.RawURLEncoding.EncodeToString(make([]byte, 33))
				})
			},
		},
		{
			name: "point not on curve",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) {
					m["x"] = base64.RawURLEncoding.EncodeToString([]byte{1})
					m["y"] = base64.RawURLEncoding.EncodeToString([]byte{1})
				})
			},
		},
		{
			name: "unknown member",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) { m["extra"] = "x" })
			},
		},
		{
			name: "not an object",
			jwk:  func(t *testing.T) []byte { return []byte(`[1,2,3]`) },
		},
		{
			name: "malformed json",
			jwk:  func(t *testing.T) []byte { return []byte(`{`) },
		},
		{
			name: "oversized",
			jwk: func(t *testing.T) []byte {
				return jwkWith(t, base, func(m map[string]any) {
					m["kid"] = strings.Repeat("A", maxPublicKeyJWKBytes)
				})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			key := newTestKey(t)
			code, _, err := env.m.NewPairingCode(0)
			requireNoError(t, err)
			id, err := env.m.Pair(ctx, code, "tablet", tc.jwk(t))
			requireErrorCode(t, err, "auth.invalid_request")
			if id != "" {
				t.Errorf("invalid JWK Pair returned deviceID %q", id)
			}
			if got := len(env.store.savedDevices()); got != 0 {
				t.Fatalf("invalid JWK persisted %d devices", got)
			}
			// 格式错误不应消耗配对码。
			if _, err := env.m.Pair(ctx, code, "tablet", key.publicJWK); err != nil {
				t.Fatalf("Pair with same code after invalid JWK: %v", err)
			}
		})
	}
}

func TestPairAcceptsPublicJWKMetadata(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	code, _, _ := env.m.NewPairingCode(0)
	jwk := jwkWith(t, key, func(m map[string]any) {
		m["key_ops"] = []string{"verify"}
		m["ext"] = true
		m["use"] = "sig"
		m["alg"] = "ES256"
		m["kid"] = "device-key-1"
	})
	if _, err := env.m.Pair(context.Background(), code, "tablet", jwk); err != nil {
		t.Fatalf("Pair with standard public JWK metadata: %v", err)
	}
	stored := env.store.savedDevices()
	if len(stored) != 1 {
		t.Fatalf("stored devices = %d, want 1", len(stored))
	}
	var members map[string]json.RawMessage
	requireNoError(t, json.Unmarshal(stored[0].PublicKey, &members))
	for _, required := range []string{"kty", "crv", "x", "y"} {
		if _, ok := members[required]; !ok {
			t.Errorf("stored publicKey missing %q: %s", required, stored[0].PublicKey)
		}
	}
	if _, ok := members["d"]; ok {
		t.Errorf("stored publicKey contains private parameter d: %s", stored[0].PublicKey)
	}
}

func TestPairSaveFailureKeepsStateConsistent(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	code, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)

	env.store.setSaveErr(errors.New("simulated disk full"))
	id, err := env.m.Pair(ctx, code, "tablet", key.publicJWK)
	requireErrorCode(t, err, "unavailable")
	if id != "" {
		t.Errorf("failed Pair returned deviceID %q", id)
	}
	if got := len(env.store.savedDevices()); got != 0 {
		t.Fatalf("failed Pair persisted %d devices", got)
	}
	if got := env.store.saveAttemptCount(); got != 1 {
		t.Errorf("save attempts = %d, want 1", got)
	}
	// 内存中不能出现半成品设备，配对码也不能被作废。
	devices, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(devices) != 0 {
		t.Fatalf("failed Pair left devices in memory: %+v", devices)
	}

	env.store.setSaveErr(nil)
	id2, err := env.m.Pair(ctx, code, "tablet", key.publicJWK)
	requireNoError(t, err)
	if id2 == "" {
		t.Fatal("retry Pair after SaveDevices failure returned empty deviceID")
	}
	if got := len(env.store.savedDevices()); got != 1 {
		t.Errorf("retry Pair stored %d devices, want 1", got)
	}
}

// ---- Init / 加载校验 ----

func TestInitLoadsAndValidates(t *testing.T) {
	ctx := context.Background()
	key := newTestKey(t)
	devices := []Device{testDevice("dev-1", "one", key.publicJWK, 1000)}

	t.Run("init then idempotent", func(t *testing.T) {
		env := newTestEnv(t, devices...)
		requireNoError(t, env.m.Init(ctx))
		if got := env.store.loadCount(); got != 1 {
			t.Errorf("load calls = %d, want 1", got)
		}
		requireNoError(t, env.m.Init(ctx))
		if got := env.store.loadCount(); got != 1 {
			t.Errorf("second Init triggered loads: %d", got)
		}
		list, err := env.m.ListDevices(false)
		requireNoError(t, err)
		if len(list) != 1 || list[0].DeviceID != "dev-1" {
			t.Errorf("ListDevices after Init = %+v", list)
		}
		if got := env.store.saveAttemptCount(); got != 0 {
			t.Errorf("Init wrote to Store: save attempts = %d", got)
		}
	})

	t.Run("lazy load", func(t *testing.T) {
		env := newTestEnv(t, devices...)
		list, err := env.m.ListDevices(false)
		requireNoError(t, err)
		if len(list) != 1 || list[0].DeviceID != "dev-1" {
			t.Errorf("lazy-loaded ListDevices = %+v", list)
		}
		if got := env.store.loadCount(); got != 1 {
			t.Errorf("lazy load count = %d, want 1", got)
		}
	})

	t.Run("not found is an error and never resets", func(t *testing.T) {
		clock := newFakeClock()
		store := newFakeStore()
		store.setLoadErr(ErrDevicesNotFound)
		m := NewManager(store, clock.Now)

		err := m.Init(ctx)
		if err == nil {
			t.Fatal("Init succeeded with ErrDevicesNotFound")
		}
		if !errors.Is(err, ErrDevicesNotFound) {
			t.Errorf("Init error %v does not wrap ErrDevicesNotFound", err)
		}

		// 普通懒加载遇到 ErrNotFound 同样返回错误，不静默变为空设备列表。
		list, err := m.ListDevices(false)
		if err == nil || list != nil {
			t.Fatalf("ListDevices with ErrDevicesNotFound = (%v, %v), want error", list, err)
		}
		requireErrorCode(t, err, "unavailable")
		if got := store.saveAttemptCount(); got != 0 {
			t.Errorf("missing devices triggered %d saves, want 0", got)
		}
		// 仍允许在 Store 恢复后重试（未缓存失败）。
		store.setLoadErr(nil)
		list, err = m.ListDevices(false)
		requireNoError(t, err)
		if len(list) != 0 {
			t.Errorf("recovered ListDevices = %+v, want empty", list)
		}
	})

	t.Run("nil store", func(t *testing.T) {
		clock := newFakeClock()
		m := NewManager(nil, clock.Now)
		if err := m.Init(ctx); err == nil {
			t.Fatal("Init with nil store succeeded")
		}
		if _, err := m.ListDevices(false); err == nil {
			t.Fatal("ListDevices with nil store succeeded")
		}
	})
}

func TestInitRejectsCorruptDevices(t *testing.T) {
	ctx := context.Background()
	key := newTestKey(t)

	withPrivateKey := jwkWith(t, key, func(m map[string]any) {
		d := make([]byte, 32)
		key.priv.D.FillBytes(d)
		m["d"] = base64.RawURLEncoding.EncodeToString(d)
	})
	offCurve := jwkWith(t, key, func(m map[string]any) {
		m["x"] = base64.RawURLEncoding.EncodeToString([]byte{1})
		m["y"] = base64.RawURLEncoding.EncodeToString([]byte{1})
	})
	valid := testDevice("dev-a", "a", key.publicJWK, 1000)

	negativeCreated := valid
	negativeCreated.DeviceID = "dev-b"
	negativeCreated.CreatedAtMs = -1
	negativeRevoked := valid
	negativeRevoked.DeviceID = "dev-b"
	negativeRevoked.RevokedAtMs = -1
	longName := valid
	longName.DeviceID = "dev-b"
	longName.Name = strings.Repeat("x", MaxDeviceNameRunes+1)

	tests := []struct {
		name    string
		devices []Device
	}{
		{name: "duplicate device ids", devices: []Device{valid, valid}},
		{name: "empty device id", devices: []Device{testDevice("", "a", key.publicJWK, 1)}},
		{name: "invalid public key with d", devices: []Device{testDevice("dev-a", "a", withPrivateKey, 1)}},
		{name: "public key off curve", devices: []Device{testDevice("dev-a", "a", offCurve, 1)}},
		{name: "name too long", devices: []Device{longName}},
		{name: "negative createdAtMs", devices: []Device{negativeCreated}},
		{name: "negative revokedAtMs", devices: []Device{negativeRevoked}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, tc.devices...)
			if err := env.m.Init(ctx); err == nil {
				t.Fatal("Init accepted corrupt devices")
			}
			if got := env.store.saveAttemptCount(); got != 0 {
				t.Errorf("Init with corrupt devices attempted %d saves", got)
			}
			// 懒加载同样拒绝，且不会静默清空 Store。
			if _, err := env.m.ListDevices(false); err == nil {
				t.Fatal("ListDevices accepted corrupt devices")
			} else {
				requireErrorCode(t, err, "unavailable")
			}
			if got := len(env.store.savedDevices()); got != len(tc.devices) {
				t.Errorf("store changed after rejected load: %d -> %d devices", len(tc.devices), got)
			}
		})
	}
}

// ---- ListDevices ----

func TestListDevicesFilterAndSort(t *testing.T) {
	key := newTestKey(t)
	pub := key.publicJWK
	devices := []Device{
		{DeviceID: "dev-c", Name: "c", PublicKey: pub, CreatedAtMs: 2000},
		{DeviceID: "dev-a", Name: "a", PublicKey: pub, CreatedAtMs: 1000},
		{DeviceID: "dev-b", Name: "b", PublicKey: pub, CreatedAtMs: 2000, LastSeenMs: 2500},
		{DeviceID: "dev-d", Name: "d", PublicKey: pub, CreatedAtMs: 3000, RevokedAtMs: 4000},
		{DeviceID: "dev-e", Name: "e", PublicKey: pub, CreatedAtMs: 5000, RevokedAtMs: 6000},
	}
	env := newTestEnv(t, devices...)
	requireNoError(t, env.m.Init(context.Background()))

	active, err := env.m.ListDevices(false)
	requireNoError(t, err)
	gotIDs := make([]string, len(active))
	for i, d := range active {
		gotIDs[i] = d.DeviceID
	}
	wantActive := []string{"dev-a", "dev-b", "dev-c"}
	if fmt.Sprint(gotIDs) != fmt.Sprint(wantActive) {
		t.Errorf("active device order = %v, want %v", gotIDs, wantActive)
	}

	all, err := env.m.ListDevices(true)
	requireNoError(t, err)
	gotIDs = gotIDs[:0]
	for _, d := range all {
		gotIDs = append(gotIDs, d.DeviceID)
	}
	wantAll := []string{"dev-a", "dev-b", "dev-c", "dev-d", "dev-e"}
	if fmt.Sprint(gotIDs) != fmt.Sprint(wantAll) {
		t.Errorf("all device order = %v, want %v", gotIDs, wantAll)
	}
	byID := make(map[string]Device, len(all))
	for _, d := range all {
		byID[d.DeviceID] = d
	}
	if byID["dev-d"].RevokedAtMs != 4000 || byID["dev-e"].RevokedAtMs != 6000 {
		t.Errorf("revokedAtMs not preserved: d=%d e=%d", byID["dev-d"].RevokedAtMs, byID["dev-e"].RevokedAtMs)
	}
	if byID["dev-b"].LastSeenMs != 2500 {
		t.Errorf("lastSeenMs = %d, want 2500", byID["dev-b"].LastSeenMs)
	}

	// 返回的是副本：修改结果不影响内部状态。
	if len(active) == 0 || len(active[0].PublicKey) == 0 {
		t.Fatal("unexpected empty active list/public key")
	}
	originalName := active[0].Name
	originalFirstByte := active[0].PublicKey[0]
	active[0].Name = "mutated"
	active[0].PublicKey[0] ^= 0xff
	again, err := env.m.ListDevices(false)
	requireNoError(t, err)
	if again[0].Name != originalName || again[0].PublicKey[0] != originalFirstByte {
		t.Error("ListDevices returned aliased device data")
	}

	// 只包含 Device 的公开字段，不返回 token/nonce/配对码等秘密。
	allowedKeys := map[string]bool{
		"deviceId": true, "name": true, "publicKey": true,
		"createdAtMs": true, "lastSeenMs": true, "revokedAtMs": true, "role": true,
	}
	for _, d := range all {
		raw, err := json.Marshal(d)
		requireNoError(t, err)
		var members map[string]json.RawMessage
		requireNoError(t, json.Unmarshal(raw, &members))
		for k := range members {
			if !allowedKeys[k] {
				t.Errorf("device JSON contains unexpected field %q: %s", k, raw)
			}
		}
	}
}

// 编译期确认测试替身满足 Store。
var _ Store = (*fakeStore)(nil)
