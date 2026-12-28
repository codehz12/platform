package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// ---- Challenge ----

func TestChallengeIssuanceAndValidation(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	now := env.clock.Now()

	nonce, expiresAtMs, err := env.m.Challenge(ctx, id)
	requireNoError(t, err)
	raw, err := base64.RawURLEncoding.DecodeString(nonce)
	requireNoError(t, err)
	if len(raw) != challengeNonceBytes {
		t.Errorf("nonce decodes to %d bytes, want %d", len(raw), challengeNonceBytes)
	}
	if strings.ContainsAny(nonce, "=+/") {
		t.Errorf("nonce %q must be unpadded base64url", nonce)
	}
	if want := now.Add(ChallengeTTL).UnixMilli(); expiresAtMs != want {
		t.Errorf("challenge expiresAtMs = %d, want %d", expiresAtMs, want)
	}

	// 同一设备允许多个并发挑战，nonce 互不相同，且并行存在的挑战都可分别签发 token。
	nonce2, _, err := env.m.Challenge(ctx, id)
	requireNoError(t, err)
	if nonce2 == nonce {
		t.Error("two challenges for the same device must use distinct nonces")
	}
	if token, _, err := env.m.IssueToken(ctx, id, nonce, signNonce(t, key, nonce)); err != nil || token == "" {
		t.Fatalf("first concurrent challenge could not issue token: token=%q err=%v", token, err)
	}
	if token, _, err := env.m.IssueToken(ctx, id, nonce2, signNonce(t, key, nonce2)); err != nil || token == "" {
		t.Fatalf("second concurrent challenge could not issue token: token=%q err=%v", token, err)
	}

	// 未知设备 → auth.failed。
	n, exp, err := env.m.Challenge(ctx, "dev-unknown")
	if err == nil {
		t.Fatalf("Challenge for unknown device succeeded: nonce=%q expiresAtMs=%d", n, exp)
	}
	requireErrorCode(t, err, "auth.failed")
	if n != "" || exp != 0 {
		t.Errorf("failed Challenge returned nonce=%q expiresAtMs=%d", n, exp)
	}

	// 已撤销设备 → auth.revoked。
	requireNoError(t, env.m.Revoke(ctx, id))
	n, exp, err = env.m.Challenge(ctx, id)
	if err == nil {
		t.Fatalf("Challenge for revoked device succeeded: nonce=%q expiresAtMs=%d", n, exp)
	}
	requireErrorCode(t, err, "auth.revoked")
	if n != "" || exp != 0 {
		t.Errorf("revoked Challenge returned nonce=%q expiresAtMs=%d", n, exp)
	}

	// 撤销只清除该设备的挑战；别的设备仍可申请。
	key2 := newTestKey(t)
	id2, _ := env.pair("phone", key2)
	if _, _, err := env.m.Challenge(ctx, id2); err != nil {
		t.Fatalf("Challenge for other device after revoke: %v", err)
	}
}

func TestChallengeMultipleAndEviction(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)

	first := env.challenge(id)
	for i := 1; i < maxChallengesPerDevice; i++ {
		env.challenge(id)
	}
	// 第 maxChallengesPerDevice+1 个挑战淘汰最旧的。
	newest := env.challenge(id)

	// 被淘汰的旧 nonce 即使签名正确也视为未知（auth.expired）。
	if token, _, err := env.m.IssueToken(ctx, id, first, signNonce(t, key, first)); err != nil {
		requireErrorCode(t, err, "auth.expired")
		if token != "" {
			t.Errorf("evicted challenge issued token %q", token)
		}
	} else {
		t.Fatalf("IssueToken with evicted challenge succeeded: token=%q", token)
	}
	// 最新挑战仍可用。
	token, _, err := env.m.IssueToken(ctx, id, newest, signNonce(t, key, newest))
	requireNoError(t, err)
	if token == "" {
		t.Fatal("IssueToken with newest challenge returned empty token")
	}
	if _, err := env.m.Authenticate(ctx, id, token); err != nil {
		t.Fatalf("Authenticate with token from newest challenge: %v", err)
	}
}

func TestChallengeExpiry(t *testing.T) {
	ctx := context.Background()

	t.Run("valid just before expiry", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		nonce := env.challenge(id)
		env.clock.Advance(ChallengeTTL - time.Nanosecond)
		token, _, err := env.m.IssueToken(ctx, id, nonce, signNonce(t, key, nonce))
		requireNoError(t, err)
		if token == "" {
			t.Fatal("empty token")
		}
	})

	t.Run("expired at boundary", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		nonce := env.challenge(id)
		env.clock.Advance(ChallengeTTL)
		token, _, err := env.m.IssueToken(ctx, id, nonce, signNonce(t, key, nonce))
		requireErrorCode(t, err, "auth.expired")
		if token != "" {
			t.Errorf("expired challenge issued token %q", token)
		}
	})

	t.Run("unknown nonce", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		token, _, err := env.m.IssueToken(ctx, id, "not-a-real-nonce", make([]byte, 64))
		if err == nil {
			t.Fatalf("IssueToken with unknown nonce succeeded: token=%q", token)
		}
		requireErrorCode(t, err, "auth.expired")
		if token != "" {
			t.Errorf("unknown nonce issued token %q", token)
		}
	})
}

// ---- IssueToken：成功路径与 token 规则 ----

func TestIssueTokenSuccessAndTokenRules(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()

	code, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	id, err := env.m.Pair(ctx, code, "tablet", key.publicJWK)
	requireNoError(t, err)
	nonce := env.challenge(id)
	sig := signNonce(t, key, nonce)

	token, expiresAtMs, err := env.m.IssueToken(ctx, id, nonce, sig)
	requireNoError(t, err)
	rawToken, err := base64.RawURLEncoding.DecodeString(token)
	requireNoError(t, err)
	if len(rawToken)*8 < 256 {
		t.Errorf("token entropy = %d bits, want >= 256", len(rawToken)*8)
	}
	if strings.ContainsAny(token, "=+/") {
		t.Errorf("token %q must be unpadded base64url", token)
	}
	if want := env.clock.Now().Add(TokenTTL).UnixMilli(); expiresAtMs != want {
		t.Errorf("token expiresAtMs = %d, want %d", expiresAtMs, want)
	}

	// 挑战是一次性的：同一 nonce 不能再次签发。
	if token2, _, err := env.m.IssueToken(ctx, id, nonce, sig); err != nil {
		requireErrorCode(t, err, "auth.expired")
		if token2 != "" {
			t.Errorf("reused challenge issued token %q", token2)
		}
	} else {
		t.Fatalf("IssueToken with reused challenge succeeded: token=%q", token2)
	}
	// 配对码已作废。
	if id2, err := env.m.Pair(ctx, code, "again", key.publicJWK); err != nil {
		requireErrorCode(t, err, "auth.failed")
		if id2 != "" {
			t.Errorf("reused pairing code returned deviceID %q", id2)
		}
	} else {
		t.Fatalf("Pair with used code succeeded: deviceID=%q", id2)
	}

	// 成功认证并返回设备记录；LastSeenMs 以内存当前时间更新。
	dev, err := env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	stored := env.store.savedDevices()
	if len(stored) != 1 {
		t.Fatalf("stored devices = %d, want 1", len(stored))
	}
	if dev.DeviceID != id || dev.Name != "tablet" || dev.CreatedAtMs != stored[0].CreatedAtMs {
		t.Errorf("Authenticate returned %+v, stored %+v", dev, stored[0])
	}
	if !bytes.Equal(dev.PublicKey, stored[0].PublicKey) {
		t.Errorf("Authenticate PublicKey = %s, want stored %s", dev.PublicKey, stored[0].PublicKey)
	}
	if want := env.clock.Now().UnixMilli(); dev.LastSeenMs != want {
		t.Errorf("LastSeenMs = %d, want %d", dev.LastSeenMs, want)
	}
	if dev.RevokedAtMs != 0 {
		t.Errorf("active device RevokedAtMs = %d", dev.RevokedAtMs)
	}

	// token 可重复用于认证（bearer 凭据，非一次性）。
	again, err := env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	// 返回值是副本：修改它不影响内部状态。
	again.Name = "mutated"
	if len(again.PublicKey) > 0 {
		again.PublicKey[0] ^= 0xff
	}
	fresh, err := env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	if fresh.Name != "tablet" || !bytes.Equal(fresh.PublicKey, stored[0].PublicKey) {
		t.Error("Authenticate returned aliased device data")
	}

	// 明文秘密不落盘：Store 中只有 Device 记录，不含配对码/nonce/token/签名。
	rawStore, err := json.Marshal(env.store.savedDevices())
	requireNoError(t, err)
	secretCandidates := map[string]string{
		"pairing code": code,
		"nonce":        nonce,
		"token":        token,
		"signature":    base64.RawURLEncoding.EncodeToString(sig),
	}
	for name, secret := range secretCandidates {
		if bytes.Contains(rawStore, []byte(secret)) {
			t.Errorf("fake Store devices contain plaintext %s", name)
		}
	}

	// 内存 token 表只保存哈希、设备与过期时间。
	wantHash := sha256.Sum256([]byte(token))
	env.m.mu.Lock()
	if len(env.m.tokens) != 1 {
		t.Errorf("in-memory token records = %d, want 1", len(env.m.tokens))
	}
	for hash, rec := range env.m.tokens {
		if hash != wantHash {
			t.Errorf("in-memory token key is not SHA-256(token)")
		}
		if rec == nil {
			t.Fatal("nil token record")
		}
		if rec.deviceID != id {
			t.Errorf("token record deviceID = %q, want %q", rec.deviceID, id)
		}
		wantExpiry := env.clock.Now().Add(TokenTTL)
		if !rec.expiresAt.Equal(wantExpiry) {
			t.Errorf("token record expiresAt = %v, want %v", rec.expiresAt, wantExpiry)
		}
	}
	env.m.mu.Unlock()

	// 配对码在内存中只保存哈希，不保存明文。
	code2, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	env.m.mu.Lock()
	pc := env.m.pairing
	env.m.mu.Unlock()
	if pc == nil {
		t.Fatal("active pairing code not stored")
	}
	if pc.hash != sha256.Sum256([]byte(code2)) {
		t.Error("stored pairing state is not SHA-256(code)")
	}
	if strings.Contains(fmt.Sprintf("%+v", *pc), code2) {
		t.Error("pairing state appears to contain the plaintext code")
	}

	// 旧 token 文件/内存中都没有明文 token 字段（结构体只含设备与过期时间）。
	if strings.Contains(fmt.Sprintf("%+v", env.m.tokens), token) {
		t.Error("token map formatting contains plaintext token")
	}
}

// ---- IssueToken：签名格式/域前缀/失败不消耗 nonce ----

func TestIssueTokenSignatureFailuresKeepNonce(t *testing.T) {
	ctx := context.Background()
	cases := []string{
		"DER signature",
		"wrong domain prefix",
		"wrong private key",
		"tampered signature",
		"zero signature",
		"short signature",
		"long signature",
		"zero r",
		"zero s",
		"r out of range",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			env := newTestEnv(t)
			key := newTestKey(t)
			other := newTestKey(t)
			id, _ := env.pair("tablet", key)
			nonce := env.challenge(id)
			good := signNonce(t, key, nonce)

			var bad []byte
			switch tc {
			case "DER signature":
				bad = signNonceDER(t, key, nonce)
				if len(bad) == 64 {
					t.Fatalf("test expects DER signature length != 64, got %d", len(bad))
				}
			case "wrong domain prefix":
				sig, err := signNonceRaw(key, nonce, "platform-auth-v2")
				requireNoError(t, err)
				bad = sig
			case "wrong private key":
				bad = signNonce(t, other, nonce)
			case "tampered signature":
				bad = append([]byte(nil), good...)
				bad[len(bad)-1] ^= 0x01
			case "zero signature":
				bad = make([]byte, 64)
			case "short signature":
				bad = append([]byte(nil), good[:63]...)
			case "long signature":
				bad = append(append([]byte(nil), good...), 0x00)
			case "zero r":
				bad = append([]byte(nil), good...)
				for i := 0; i < 32; i++ {
					bad[i] = 0
				}
			case "zero s":
				bad = append([]byte(nil), good...)
				for i := 32; i < 64; i++ {
					bad[i] = 0
				}
			case "r out of range":
				bad = append([]byte(nil), good...)
				for i := 0; i < 32; i++ {
					bad[i] = 0xff
				}
			default:
				t.Fatalf("unknown case %q", tc)
			}

			token, _, err := env.m.IssueToken(ctx, id, nonce, bad)
			requireErrorCode(t, err, "auth.failed")
			if token != "" {
				t.Errorf("invalid signature issued token %q", token)
			}
			if msg := err.Error(); strings.Contains(msg, nonce) || strings.Contains(msg, base64.RawURLEncoding.EncodeToString(bad)) {
				t.Errorf("signature error message leaked challenge/signature: %q", msg)
			}

			// 失败不消耗 nonce：随后正确签名仍可签发。
			token2, _, err := env.m.IssueToken(ctx, id, nonce, good)
			requireNoError(t, err)
			if token2 == "" {
				t.Fatal("valid signature after a failed attempt issued empty token")
			}
		})
	}
}

func TestIssueTokenDeviceAndNonceBinding(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown device", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		nonce := env.challenge(id)
		sig := signNonce(t, key, nonce)

		token, _, err := env.m.IssueToken(ctx, "dev-unknown", nonce, sig)
		if err == nil {
			t.Fatalf("IssueToken for unknown device succeeded: token=%q", token)
		}
		requireErrorCode(t, err, "auth.failed")
		if token != "" {
			t.Errorf("unknown device issued token %q", token)
		}
		// nonce 仍属于原设备，可正常使用。
		if _, _, err := env.m.IssueToken(ctx, id, nonce, sig); err != nil {
			t.Fatalf("IssueToken for owning device after unknown-device attempt: %v", err)
		}
	})

	t.Run("revoked device", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		nonce := env.challenge(id)
		sig := signNonce(t, key, nonce)
		requireNoError(t, env.m.Revoke(ctx, id))

		token, _, err := env.m.IssueToken(ctx, id, nonce, sig)
		if err == nil {
			t.Fatalf("IssueToken for revoked device succeeded: token=%q", token)
		}
		requireErrorCode(t, err, "auth.revoked")
		if token != "" {
			t.Errorf("revoked device issued token %q", token)
		}
	})

	t.Run("nonce bound to another device", func(t *testing.T) {
		env := newTestEnv(t)
		keyA := newTestKey(t)
		keyB := newTestKey(t)
		idA, _ := env.pair("tablet-a", keyA)
		idB, _ := env.pair("tablet-b", keyB)
		nonceA := env.challenge(idA)

		// 用设备 B 的密钥签名 nonceA，再以 B 的身份提交：nonce 绑定的不是 B。
		tokenB, _, err := env.m.IssueToken(ctx, idB, nonceA, signNonce(t, keyB, nonceA))
		if err == nil {
			t.Fatalf("IssueToken with nonce bound to another device succeeded: token=%q", tokenB)
		}
		requireErrorCode(t, err, "auth.expired")
		if tokenB != "" {
			t.Errorf("cross-device nonce issued token %q", tokenB)
		}
		// nonceA 并未因此被消耗，原设备仍可用。
		token, _, err := env.m.IssueToken(ctx, idA, nonceA, signNonce(t, keyA, nonceA))
		requireNoError(t, err)
		if token == "" {
			t.Fatal("empty token")
		}
	})
}

// ---- Authenticate ----

func TestAuthenticateSuccessAndLastSeen(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	token := env.issueToken(id, env.challenge(id), key)

	env.clock.Advance(5 * time.Second)
	savesBefore := env.store.saveCount()
	dev, err := env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	if want := env.clock.Now().UnixMilli(); dev.LastSeenMs != want {
		t.Errorf("LastSeenMs = %d, want %d", dev.LastSeenMs, want)
	}
	// LastSeenMs 只在内存更新；Store 未因认证被写入。
	if got := env.store.saveCount(); got != savesBefore {
		t.Errorf("Authenticate wrote to Store (saves %d -> %d)", savesBefore, got)
	}
}

func TestAuthenticateMalformedTokens(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	_ = env.issueToken(id, env.challenge(id), key)

	nonzero := make([]byte, 32)
	nonzero[0] = 1
	badTokens := map[string]string{
		"empty":               "",
		"not base64url":       "not base64!",
		"too short":           base64.RawURLEncoding.EncodeToString(make([]byte, 31)),
		"too long":            base64.RawURLEncoding.EncodeToString(make([]byte, 33)),
		"padded":              base64.URLEncoding.EncodeToString(nonzero),
		"raw padded manually": base64.RawURLEncoding.EncodeToString(nonzero) + "=",
		"invalid padding":     strings.Repeat("A", 42) + "B",
		"standard base64":     strings.Repeat("A", 42) + "+",
		"slash char":          strings.Repeat("A", 42) + "/",
	}
	for name, token := range badTokens {
		if dev, err := env.m.Authenticate(ctx, id, token); err == nil {
			t.Errorf("%s: Authenticate(%q) succeeded with %+v", name, token, dev)
		} else {
			requireErrorCode(t, err, "auth.failed")
		}
	}
}

func TestAuthenticateTokenStates(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown well-formed token", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		_ = env.issueToken(id, env.challenge(id), key)

		buf := make([]byte, 32)
		buf[0] = 0x7f
		unknown := base64.RawURLEncoding.EncodeToString(buf)
		dev, err := env.m.Authenticate(ctx, id, unknown)
		if err == nil {
			t.Fatalf("Authenticate with unknown token succeeded: %+v", dev)
		}
		requireErrorCode(t, err, "auth.expired")
	})

	t.Run("expired token at boundary", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		token := env.issueToken(id, env.challenge(id), key)
		env.clock.Advance(TokenTTL)

		dev, err := env.m.Authenticate(ctx, id, token)
		if err == nil {
			t.Fatalf("Authenticate with expired token succeeded: %+v", dev)
		}
		requireErrorCode(t, err, "auth.expired")
	})

	t.Run("valid until boundary", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		token := env.issueToken(id, env.challenge(id), key)
		env.clock.Advance(TokenTTL - time.Millisecond)
		if _, err := env.m.Authenticate(ctx, id, token); err != nil {
			t.Fatalf("Authenticate just before token expiry: %v", err)
		}
		env.clock.Advance(time.Millisecond)
		dev, err := env.m.Authenticate(ctx, id, token)
		if err == nil {
			t.Fatalf("Authenticate with expired token succeeded: %+v", dev)
		}
		requireErrorCode(t, err, "auth.expired")
	})

	t.Run("unknown device", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		token := env.issueToken(id, env.challenge(id), key)
		dev, err := env.m.Authenticate(ctx, "dev-unknown", token)
		if err == nil {
			t.Fatalf("Authenticate for unknown device succeeded: %+v", dev)
		}
		requireErrorCode(t, err, "auth.failed")
	})

	t.Run("token belongs to another device", func(t *testing.T) {
		env := newTestEnv(t)
		keyA := newTestKey(t)
		keyB := newTestKey(t)
		idA, _ := env.pair("tablet-a", keyA)
		idB, _ := env.pair("tablet-b", keyB)
		tokenA := env.issueToken(idA, env.challenge(idA), keyA)

		dev, err := env.m.Authenticate(ctx, idB, tokenA)
		if err == nil {
			t.Fatalf("Authenticate with another device's token succeeded: %+v", dev)
		}
		requireErrorCode(t, err, "auth.failed")
		// 跨设备尝试不消耗/破坏 A 的 token。
		if _, err := env.m.Authenticate(ctx, idA, tokenA); err != nil {
			t.Fatalf("Authenticate for owning device after cross-device attempt: %v", err)
		}
	})

	t.Run("revoked device", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		token := env.issueToken(id, env.challenge(id), key)
		requireNoError(t, env.m.Revoke(ctx, id))

		dev, err := env.m.Authenticate(ctx, id, token)
		if err == nil {
			t.Fatalf("Authenticate for revoked device succeeded: %+v", dev)
		}
		requireErrorCode(t, err, "auth.revoked")
		// 已撤销设备的判断优先于 token 格式判断。
		if _, err := env.m.Authenticate(ctx, id, "malformed"); err == nil {
			t.Fatal("Authenticate for revoked device with malformed token succeeded")
		} else {
			requireErrorCode(t, err, "auth.revoked")
		}
	})
}

func TestAuthenticateAfterRestart(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	token := env.issueToken(id, env.challenge(id), key)
	pendingNonce := env.challenge(id)

	// 模拟服务重启：新 Manager 读取同一个 Store，内存中的 token/挑战全部丢失。
	clock2 := newFakeClock()
	clock2.Advance(10 * time.Second)
	m2 := NewManager(env.store, clock2.Now)
	requireNoError(t, m2.Init(ctx))

	dev, err := m2.Authenticate(ctx, id, token)
	if err == nil {
		t.Fatalf("Authenticate with pre-restart token succeeded: %+v", dev)
	}
	requireErrorCode(t, err, "auth.expired")
	if token2, _, err := m2.IssueToken(ctx, id, pendingNonce, signNonce(t, key, pendingNonce)); err != nil {
		requireErrorCode(t, err, "auth.expired")
		if token2 != "" {
			t.Errorf("pre-restart challenge issued token %q", token2)
		}
	} else {
		t.Fatalf("IssueToken with pre-restart challenge succeeded: token=%q", token2)
	}

	// 不需要重新配对：用设备密钥重新挑战→签名→签发即可获得新 token。
	nonce, _, err := m2.Challenge(ctx, id)
	requireNoError(t, err)
	token2, _, err := m2.IssueToken(ctx, id, nonce, signNonce(t, key, nonce))
	requireNoError(t, err)
	if _, err := m2.Authenticate(ctx, id, token2); err != nil {
		t.Fatalf("Authenticate with refreshed token after restart: %v", err)
	}
	if got := len(env.store.savedDevices()); got != 1 {
		t.Errorf("restart changed device records: %d", got)
	}
}
