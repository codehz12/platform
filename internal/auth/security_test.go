package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- 撤销 ----

func TestRevokeLifecycle(t *testing.T) {
	env := newTestEnv(t)
	keyA := newTestKey(t)
	keyB := newTestKey(t)
	ctx := context.Background()

	idA, codeA := env.pair("tablet-a", keyA)
	idB, _ := env.pair("tablet-b", keyB)
	nonceA := env.challenge(idA)
	tokenA := env.issueToken(idA, nonceA, keyA)
	nonceB := env.challenge(idB)
	tokenB := env.issueToken(idB, nonceB, keyB)

	// 注册多个回调（nil 被忽略）；回调在锁外执行，因此可以安全回调管理器。
	var eventsMu sync.Mutex
	var events []string
	addEvent := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}
	env.m.OnRevoke(nil)
	env.m.OnRevoke(func(deviceID string) {
		addEvent("cb1:" + deviceID)
	})
	env.m.OnRevoke(func(deviceID string) {
		if _, err := env.m.ListDevices(true); err != nil {
			t.Errorf("callback ListDevices: %v", err)
		}
		addEvent("cb2:" + deviceID)
	})

	revokedAt := env.clock.Now().UnixMilli()
	requireNoError(t, env.m.Revoke(ctx, idA))

	eventsMu.Lock()
	gotEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	wantEvents := []string{"cb1:" + idA, "cb2:" + idA}
	if fmt.Sprint(gotEvents) != fmt.Sprint(wantEvents) {
		t.Errorf("callback events = %v, want %v", gotEvents, wantEvents)
	}

	// 记录保留并写入 revokedAtMs；其他设备不受影响。
	all, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(all) != 2 {
		t.Fatalf("ListDevices(true) = %d devices, want 2", len(all))
	}
	byID := make(map[string]Device, len(all))
	for _, d := range all {
		byID[d.DeviceID] = d
	}
	if byID[idA].RevokedAtMs != revokedAt {
		t.Errorf("revoked device RevokedAtMs = %d, want %d", byID[idA].RevokedAtMs, revokedAt)
	}
	if byID[idB].RevokedAtMs != 0 {
		t.Errorf("other device RevokedAtMs = %d, want 0", byID[idB].RevokedAtMs)
	}
	active, err := env.m.ListDevices(false)
	requireNoError(t, err)
	if len(active) != 1 || active[0].DeviceID != idB {
		t.Errorf("active devices after revoke = %+v, want only %q", active, idB)
	}

	// 撤销已持久化（保留记录、写入 revokedAtMs）。
	stored := env.store.savedDevices()
	if len(stored) != 2 {
		t.Fatalf("stored devices = %d, want 2", len(stored))
	}
	storedByID := make(map[string]Device, len(stored))
	for _, d := range stored {
		storedByID[d.DeviceID] = d
	}
	if storedByID[idA].RevokedAtMs != revokedAt {
		t.Errorf("persisted revokedAtMs = %d, want %d", storedByID[idA].RevokedAtMs, revokedAt)
	}
	if storedByID[idB].RevokedAtMs != 0 {
		t.Errorf("persisted other device RevokedAtMs = %d, want 0", storedByID[idB].RevokedAtMs)
	}

	// 被撤销设备的 token 与挑战被清空。
	env.m.mu.Lock()
	for _, rec := range env.m.tokens {
		if rec.deviceID == idA {
			t.Errorf("revoked device still has a token record")
		}
	}
	for _, ch := range env.m.challenges {
		if ch.deviceID == idA {
			t.Errorf("revoked device still has a challenge")
		}
	}
	env.m.mu.Unlock()

	if _, err := env.m.Authenticate(ctx, idA, tokenA); err == nil {
		t.Fatal("revoked device token still authenticates")
	} else {
		requireErrorCode(t, err, "auth.revoked")
	}
	if _, err := env.m.Authenticate(ctx, idB, tokenB); err != nil {
		t.Fatalf("other device token no longer authenticates: %v", err)
	}
	if _, _, err := env.m.Challenge(ctx, idA); err == nil {
		t.Fatal("Challenge for revoked device succeeded")
	} else {
		requireErrorCode(t, err, "auth.revoked")
	}
	if _, _, err := env.m.IssueToken(ctx, idA, nonceA, signNonce(t, keyA, nonceA)); err == nil {
		t.Fatal("IssueToken for revoked device succeeded")
	} else {
		requireErrorCode(t, err, "auth.revoked")
	}
	// 其他设备的挑战/签发/认证继续工作。
	nonceB2 := env.challenge(idB)
	tokenB2 := env.issueToken(idB, nonceB2, keyB)
	if _, err := env.m.Authenticate(ctx, idB, tokenB2); err != nil {
		t.Fatalf("other device re-auth after revoke: %v", err)
	}

	// 重复撤销：幂等，不重复写盘、不重复回调、不更新 revokedAtMs。
	savesBefore := env.store.saveCount()
	env.clock.Advance(time.Hour)
	requireNoError(t, env.m.Revoke(ctx, idA))
	if got := env.store.saveCount(); got != savesBefore {
		t.Errorf("idempotent Revoke performed %d extra saves", got-savesBefore)
	}
	eventsMu.Lock()
	gotEvents = append([]string(nil), events...)
	eventsMu.Unlock()
	if len(gotEvents) != len(wantEvents) {
		t.Errorf("idempotent Revoke re-fired callbacks: %v", gotEvents)
	}
	all, err = env.m.ListDevices(true)
	requireNoError(t, err)
	for _, d := range all {
		if d.DeviceID == idA && d.RevokedAtMs != revokedAt {
			t.Errorf("idempotent Revoke changed RevokedAtMs to %d, want %d", d.RevokedAtMs, revokedAt)
		}
	}

	// 未知设备：明确错误，不产生任何副作用。
	savesBefore = env.store.saveCount()
	unknownErr := env.m.Revoke(ctx, "dev-unknown")
	requireErrorCode(t, unknownErr, "auth.failed")
	if msg := unknownErr.Error(); strings.Contains(msg, "dev-unknown") {
		t.Errorf("unknown-device error leaked device id: %q", msg)
	}
	if got := env.store.saveCount(); got != savesBefore {
		t.Errorf("unknown-device Revoke performed %d saves", got-savesBefore)
	}
	eventsMu.Lock()
	if len(events) != len(wantEvents) {
		t.Errorf("unknown-device Revoke fired callbacks: %v", events)
	}
	eventsMu.Unlock()

	// 重新配对生成新的 deviceID；旧记录仍保留为已撤销。
	keyNew := newTestKey(t)
	codeNew, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	newID, err := env.m.Pair(ctx, codeNew, "re-paired", keyNew.publicJWK)
	requireNoError(t, err)
	if newID == idA || newID == idB {
		t.Errorf("re-pair produced reused/empty deviceID %q", newID)
	}
	all, err = env.m.ListDevices(true)
	requireNoError(t, err)
	if len(all) != 3 {
		t.Errorf("devices after re-pair = %d, want 3", len(all))
	}
	active, err = env.m.ListDevices(false)
	requireNoError(t, err)
	if len(active) != 2 {
		t.Errorf("active devices after re-pair = %d, want 2", len(active))
	}
	newNonce := env.challenge(newID)
	newToken := env.issueToken(newID, newNonce, keyNew)
	if _, err := env.m.Authenticate(ctx, newID, newToken); err != nil {
		t.Fatalf("new device auth after re-pair: %v", err)
	}
	if _, err := env.m.Authenticate(ctx, idA, tokenA); err == nil {
		t.Fatal("old revoked device token authenticates after re-pair")
	} else {
		requireErrorCode(t, err, "auth.revoked")
	}

	// 撤销后的 Store 快照仍不含明文秘密（配对码/nonce/token）。
	rawStore, err := json.Marshal(env.store.savedDevices())
	requireNoError(t, err)
	for name, secret := range map[string]string{
		"pairing code": codeA,
		"nonce A":      nonceA,
		"nonce B":      nonceB,
		"token A":      tokenA,
		"token B":      tokenB,
	} {
		if bytes.Contains(rawStore, []byte(secret)) {
			t.Errorf("persisted devices contain plaintext %s", name)
		}
	}
}

func TestRevokePersistenceFailureIsAtomic(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	tokenA := env.issueToken(id, env.challenge(id), key)
	pendingNonce := env.challenge(id)

	var callbacks int32
	env.m.OnRevoke(func(string) { atomic.AddInt32(&callbacks, 1) })

	env.store.setSaveErr(errors.New("simulated write failure"))
	revokeErr := env.m.Revoke(ctx, id)
	requireErrorCode(t, revokeErr, "unavailable")
	if got := atomic.LoadInt32(&callbacks); got != 0 {
		t.Fatalf("failed Revoke fired %d callbacks, want 0", got)
	}

	// 内存与磁盘均保持“设备仍活跃”：token 与挑战都还能用。
	all, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(all) != 1 || all[0].RevokedAtMs != 0 {
		t.Fatalf("failed Revoke changed memory state: %+v", all)
	}
	stored := env.store.savedDevices()
	if len(stored) != 1 || stored[0].RevokedAtMs != 0 {
		t.Fatalf("failed Revoke changed Store state: %+v", stored)
	}
	if _, err := env.m.Authenticate(ctx, id, tokenA); err != nil {
		t.Fatalf("token invalidated by failed Revoke: %v", err)
	}
	token2, _, err := env.m.IssueToken(ctx, id, pendingNonce, signNonce(t, key, pendingNonce))
	requireNoError(t, err)
	if token2 == "" {
		t.Fatal("empty token after failed Revoke")
	}

	// 清除故障后重试成功，所有 token 立即失效。
	env.store.setSaveErr(nil)
	requireNoError(t, env.m.Revoke(ctx, id))
	if got := atomic.LoadInt32(&callbacks); got != 1 {
		t.Errorf("successful Revoke fired %d callbacks, want 1", got)
	}
	if got, want := env.store.saveAttemptCount(), 3; got != want {
		t.Errorf("save attempts = %d, want %d (Pair + one failed Revoke + one successful Revoke)", got, want)
	}
	for _, token := range []string{tokenA, token2} {
		if _, err := env.m.Authenticate(ctx, id, token); err == nil {
			t.Fatalf("token %q still authenticates after successful Revoke", token)
		} else {
			requireErrorCode(t, err, "auth.revoked")
		}
	}
	stored = env.store.savedDevices()
	if len(stored) != 1 || stored[0].RevokedAtMs == 0 {
		t.Fatalf("successful Revoke did not persist revokedAtMs: %+v", stored)
	}
}

// ---- 限速 ----

func TestRateLimitPairingCode(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	const badCode = "wrong-pairing-code-for-rate-limit"

	for i := 0; i < pairCodeRateLimit; i++ {
		_, err := env.m.Pair(ctx, badCode, "tablet", key.publicJWK)
		requireErrorCode(t, err, "auth.failed")
	}
	// 窗口内超过阈值 → auth.rate_limited。
	if _, err := env.m.Pair(ctx, badCode, "tablet", key.publicJWK); err == nil {
		t.Fatal("Pair beyond rate limit succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	// 窗口边界前 1ns 仍被限速；到达窗口后自动恢复。
	env.clock.Advance(pairCodeRateWindow - time.Nanosecond)
	if _, err := env.m.Pair(ctx, badCode, "tablet", key.publicJWK); err == nil {
		t.Fatal("Pair just before rate window end succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	env.clock.Advance(time.Nanosecond)
	_, err := env.m.Pair(ctx, badCode, "tablet", key.publicJWK)
	requireErrorCode(t, err, "auth.failed")
}

func TestRateLimitChallenge(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	keyB := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)

	for i := 0; i < challengeRateLimit; i++ {
		if _, _, err := env.m.Challenge(ctx, id); err != nil {
			t.Fatalf("Challenge %d within limit: %v", i, err)
		}
	}
	if _, _, err := env.m.Challenge(ctx, id); err == nil {
		t.Fatal("Challenge beyond rate limit succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}

	// 限速按 deviceId 隔离：另一设备不受影响（全局额度尚未用尽）。
	idB, _ := env.pair("phone", keyB)
	if _, _, err := env.m.Challenge(ctx, idB); err != nil {
		t.Fatalf("Challenge for another device while first is limited: %v", err)
	}
	if _, _, err := env.m.Challenge(ctx, id); err == nil {
		t.Fatal("Challenge beyond rate limit succeeded after another device's success")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}

	env.clock.Advance(challengeRateWindow - time.Nanosecond)
	if _, _, err := env.m.Challenge(ctx, id); err == nil {
		t.Fatal("Challenge just before rate window end succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	env.clock.Advance(time.Nanosecond)
	if _, _, err := env.m.Challenge(ctx, id); err != nil {
		t.Fatalf("Challenge after window recovery: %v", err)
	}
}

func TestRateLimitIssueToken(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	sig := make([]byte, 64)

	for i := 0; i < issueTokenRateLimit; i++ {
		_, _, err := env.m.IssueToken(ctx, id, fmt.Sprintf("unknown-nonce-%d", i), sig)
		requireErrorCode(t, err, "auth.expired")
	}
	if _, _, err := env.m.IssueToken(ctx, id, "unknown-nonce-final", sig); err == nil {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	env.clock.Advance(issueTokenRateWindow - time.Nanosecond)
	if _, _, err := env.m.IssueToken(ctx, id, "unknown-nonce-final", sig); err == nil {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	env.clock.Advance(time.Nanosecond)
	_, _, err := env.m.IssueToken(ctx, id, "unknown-nonce-final", sig)
	requireErrorCode(t, err, "auth.expired")
}

func TestRateLimitGlobal(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	sig := make([]byte, 64)

	// 用 3 个未知 deviceId 各消耗 20 次单设备额度，合计打满全局额度。
	for i := 0; i < globalRateLimit; i++ {
		deviceID := fmt.Sprintf("dev-unknown-%d", i/issueTokenRateLimit)
		_, _, err := env.m.IssueToken(ctx, deviceID, "missing-nonce", sig)
		requireErrorCode(t, err, "auth.failed")
	}
	// 第 61 次：单设备额度尚够，但全局额度已满。
	if _, _, err := env.m.IssueToken(ctx, "dev-unknown-final", "missing-nonce", sig); err == nil {
		t.Fatal("IssueToken beyond global rate limit succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}

	// 全局额度同样约束 Pair：连合法配对码和公钥也会被限速，且不产生设备。
	key := newTestKey(t)
	code, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)
	// 推进全局窗口但保持配对码 TTL 仍有效（全局窗口 1 分钟 < 配对码 5 分钟）。
	env.clock.Advance(globalRateWindow - time.Nanosecond)
	if id, err := env.m.Pair(ctx, code, "tablet", key.publicJWK); err == nil {
		t.Fatalf("Pair beyond global rate limit succeeded: deviceID=%q", id)
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	env.clock.Advance(time.Nanosecond)
	id, err := env.m.Pair(ctx, code, "tablet", key.publicJWK)
	requireNoError(t, err)
	if id == "" {
		t.Fatal("Pair after global window recovery returned empty deviceID")
	}
	if got := len(env.store.savedDevices()); got != 1 {
		t.Errorf("stored devices after global recovery = %d, want 1", got)
	}
}

func TestRateLimitAuthenticate(t *testing.T) {
	env := newTestEnv(t)
	keyA := newTestKey(t)
	keyB := newTestKey(t)
	ctx := context.Background()
	idA, _ := env.pair("tablet-a", keyA)
	idB, _ := env.pair("tablet-b", keyB)
	tokenA := env.issueToken(idA, env.challenge(idA), keyA)
	tokenB := env.issueToken(idB, env.challenge(idB), keyB)

	// 成功认证同样计数：20 次后第 21 次即使凭据正确也被限速。
	for i := 0; i < authenticateRateLimit; i++ {
		if _, err := env.m.Authenticate(ctx, idA, tokenA); err != nil {
			t.Fatalf("Authenticate %d within limit: %v", i, err)
		}
	}
	dev, err := env.m.Authenticate(ctx, idA, tokenA)
	perr := requireErrorCode(t, err, "auth.rate_limited")
	if !perr.Retryable {
		t.Errorf("auth.rate_limited retryable = false, want true")
	}
	if dev.DeviceID != "" || dev.Name != "" || len(dev.PublicKey) != 0 {
		t.Errorf("rate-limited Authenticate returned device data: %+v", dev)
	}

	// 限速按 deviceId 隔离：另一设备不受影响，且不会解除 A 的限制。
	if _, err := env.m.Authenticate(ctx, idB, tokenB); err != nil {
		t.Fatalf("Authenticate for other device while first is limited: %v", err)
	}
	if _, err := env.m.Authenticate(ctx, idA, tokenA); err == nil {
		t.Fatal("Authenticate beyond rate limit succeeded after another device's success")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}

	// 窗口边界前 1ns 仍限速，窗口滚动后恢复（token TTL 1 小时仍有效）。
	env.clock.Advance(authenticateRateWindow - time.Nanosecond)
	if _, err := env.m.Authenticate(ctx, idA, tokenA); err == nil {
		t.Fatal("Authenticate just before rate window end succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}
	env.clock.Advance(time.Nanosecond)
	if _, err := env.m.Authenticate(ctx, idA, tokenA); err != nil {
		t.Fatalf("Authenticate after window recovery: %v", err)
	}
}

func TestRateLimitAuthenticateGlobal(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	ctx := context.Background()
	id, _ := env.pair("tablet", key)
	token := env.issueToken(id, env.challenge(id), key)

	// 先让 Pair/Challenge/IssueToken 的限速窗口滚动过去，仅 token（TTL 1 小时）保留有效。
	env.clock.Advance(globalRateWindow)

	// 20 次/设备 × 3 个未知 deviceId 打满全局 60 次；限速内的未知设备仍返回 auth.failed。
	for i := 0; i < globalRateLimit; i++ {
		deviceID := fmt.Sprintf("dev-unknown-auth-%d", i/authenticateRateLimit)
		_, err := env.m.Authenticate(ctx, deviceID, "not-a-token")
		requireErrorCode(t, err, "auth.failed")
	}
	// 第 61 次：目标设备自身额度尚未使用，但全局额度已满 → rate_limited。
	if _, err := env.m.Authenticate(ctx, id, token); err == nil {
		t.Fatal("Authenticate beyond global rate limit succeeded")
	} else {
		requireErrorCode(t, err, "auth.rate_limited")
	}

	// 全局窗口滚动后恢复；token 仍在 1 小时 TTL 内。
	env.clock.Advance(globalRateWindow)
	if _, err := env.m.Authenticate(ctx, id, token); err != nil {
		t.Fatalf("Authenticate after global window recovery: %v", err)
	}
}

func TestAuthenticateRateLimitMasksState(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown device", func(t *testing.T) {
		env := newTestEnv(t)
		for i := 0; i < authenticateRateLimit; i++ {
			_, err := env.m.Authenticate(ctx, "dev-unknown", "not-a-token")
			requireErrorCode(t, err, "auth.failed")
		}
		_, err := env.m.Authenticate(ctx, "dev-unknown", "not-a-token")
		requireErrorCode(t, err, "auth.rate_limited")
	})

	t.Run("malformed token on active device", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		for i := 0; i < authenticateRateLimit; i++ {
			_, err := env.m.Authenticate(ctx, id, "malformed")
			requireErrorCode(t, err, "auth.failed")
		}
		_, err := env.m.Authenticate(ctx, id, "malformed")
		requireErrorCode(t, err, "auth.rate_limited")
	})

	t.Run("revoked device", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		requireNoError(t, env.m.Revoke(ctx, id))
		for i := 0; i < authenticateRateLimit; i++ {
			_, err := env.m.Authenticate(ctx, id, "malformed")
			requireErrorCode(t, err, "auth.revoked")
		}
		// 超过限制后统一返回 rate_limited，不再透露撤销状态。
		_, err := env.m.Authenticate(ctx, id, "malformed")
		requireErrorCode(t, err, "auth.rate_limited")
	})

	t.Run("expired token", func(t *testing.T) {
		env := newTestEnv(t)
		key := newTestKey(t)
		id, _ := env.pair("tablet", key)
		token := env.issueToken(id, env.challenge(id), key)
		env.clock.Advance(TokenTTL)
		for i := 0; i < authenticateRateLimit; i++ {
			_, err := env.m.Authenticate(ctx, id, token)
			requireErrorCode(t, err, "auth.expired")
		}
		_, err := env.m.Authenticate(ctx, id, token)
		requireErrorCode(t, err, "auth.rate_limited")
	})
}

// ---- 并发 ----

func TestConcurrentPairSameCode(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	code, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)

	const n = 12
	type result struct {
		id  string
		err error
	}
	results := make(chan result, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id, err := env.m.Pair(context.Background(), code, fmt.Sprintf("dev-%d", i), key.publicJWK)
			results <- result{id: id, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	successes := 0
	for res := range results {
		if res.err == nil {
			successes++
			if res.id == "" {
				t.Error("successful Pair returned empty deviceID")
			}
			continue
		}
		code := protocolCode(res.err)
		if code != "auth.failed" && code != "auth.rate_limited" {
			t.Errorf("concurrent Pair loser error code = %q, want auth.failed or auth.rate_limited", code)
		}
	}
	if successes != 1 {
		t.Errorf("successful concurrent Pair calls = %d, want exactly 1", successes)
	}
	stored := env.store.savedDevices()
	if len(stored) != 1 {
		t.Errorf("stored devices after concurrent Pair = %d, want 1", len(stored))
	}
	if got := env.store.loadCount(); got != 1 {
		t.Errorf("concurrent Pair loaded devices %d times, want 1", got)
	}
}

func TestConcurrentNewPairingCodeAndPair(t *testing.T) {
	env := newTestEnv(t)
	key := newTestKey(t)
	code0, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)

	const codeGenerators = 20
	const pairAttempts = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make(chan string, codeGenerators)
	type result struct {
		id  string
		err error
	}
	pairResults := make(chan result, pairAttempts)

	for i := 0; i < codeGenerators; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			code, _, err := env.m.NewPairingCode(0)
			if err != nil {
				codes <- ""
				return
			}
			codes <- code
		}()
	}
	for i := 0; i < pairAttempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id, err := env.m.Pair(context.Background(), code0, fmt.Sprintf("dev-%d", i), key.publicJWK)
			pairResults <- result{id: id, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(codes)
	close(pairResults)

	seen := make(map[string]struct{})
	for code := range codes {
		if code == "" {
			t.Fatal("NewPairingCode failed under concurrency")
		}
		if _, dup := seen[code]; dup {
			t.Errorf("duplicate pairing code generated under concurrency: %q", code)
		}
		seen[code] = struct{}{}
	}
	successes := 0
	for res := range pairResults {
		if res.err == nil {
			successes++
			continue
		}
		code := protocolCode(res.err)
		if code != "auth.failed" && code != "auth.rate_limited" {
			t.Errorf("Pair using replaced code error code = %q, want auth.failed/auth.rate_limited", code)
		}
	}
	if successes > 1 {
		t.Errorf("Pair with replaced code succeeded %d times, want at most 1", successes)
	}
	if got := len(env.store.savedDevices()); got != successes {
		t.Errorf("stored devices = %d, want %d (only successful Pairs persist)", got, successes)
	}
	// 替换配对码不应被并发的 Pair 误清除。
	env.m.mu.Lock()
	active := env.m.pairing != nil
	env.m.mu.Unlock()
	if !active {
		t.Error("Pair cleared a newer pairing code that it did not validate")
	}
}

func TestConcurrentAuthenticateLifecycle(t *testing.T) {
	key := newTestKey(t)
	devices := []Device{
		testDevice("dev-0", "zero", key.publicJWK, 1000),
		testDevice("dev-1", "one", key.publicJWK, 2000),
		testDevice("dev-2", "two", key.publicJWK, 3000),
	}
	keys := []*testKey{newTestKey(t), newTestKey(t), newTestKey(t)}
	for i := range devices {
		devices[i].PublicKey = keys[i].publicJWK
	}
	env := newTestEnv(t, devices...)
	ctx := context.Background()
	requireNoError(t, env.m.Init(ctx))

	const loops = 5
	type result struct {
		deviceID string
		tokens   []string
		err      error
	}
	results := make(chan result, len(devices))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range devices {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res := result{deviceID: devices[i].DeviceID}
			for j := 0; j < loops; j++ {
				nonce, _, err := env.m.Challenge(ctx, devices[i].DeviceID)
				if err != nil {
					res.err = fmt.Errorf("challenge: %w", err)
					break
				}
				sig, err := signNonceRaw(keys[i], nonce, authMessagePrefix)
				if err != nil {
					res.err = fmt.Errorf("sign: %w", err)
					break
				}
				token, _, err := env.m.IssueToken(ctx, devices[i].DeviceID, nonce, sig)
				if err != nil {
					res.err = fmt.Errorf("issue: %w", err)
					break
				}
				if _, err := env.m.Authenticate(ctx, devices[i].DeviceID, token); err != nil {
					res.err = fmt.Errorf("authenticate: %w", err)
					break
				}
				res.tokens = append(res.tokens, token)
			}
			results <- res
		}(i)
	}
	// 与认证流程并发读取设备列表。
	listErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 50; i++ {
			if _, err := env.m.ListDevices(true); err != nil {
				listErr <- err
				return
			}
		}
		listErr <- nil
	}()
	close(start)
	wg.Wait()
	close(results)

	var allTokens []string
	perDevice := make(map[string]int)
	tokensByDevice := make(map[string][]string)
	for res := range results {
		if res.err != nil {
			t.Fatalf("concurrent flow for %s: %v", res.deviceID, res.err)
		}
		perDevice[res.deviceID] = len(res.tokens)
		allTokens = append(allTokens, res.tokens...)
		tokensByDevice[res.deviceID] = append(tokensByDevice[res.deviceID], res.tokens...)
	}
	if err := <-listErr; err != nil {
		t.Fatalf("concurrent ListDevices: %v", err)
	}
	if len(allTokens) != len(devices)*loops {
		t.Fatalf("issued tokens = %d, want %d", len(allTokens), len(devices)*loops)
	}
	for _, id := range []string{"dev-0", "dev-1", "dev-2"} {
		if perDevice[id] != loops {
			t.Errorf("device %s issued %d tokens, want %d", id, perDevice[id], loops)
		}
	}
	// 推进一个限速窗口，避免验证阶段与上方的全局计数叠加到阈值；token TTL 为 1 小时，仍有效。
	env.clock.Advance(authenticateRateWindow)
	for _, id := range []string{"dev-0", "dev-1", "dev-2"} {
		for _, token := range tokensByDevice[id] {
			if _, err := env.m.Authenticate(ctx, id, token); err != nil {
				t.Fatalf("token issued concurrently for %s no longer authenticates: %v", id, err)
			}
		}
	}
	list, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(list) != len(devices) {
		t.Errorf("devices after concurrent flow = %d, want %d", len(list), len(devices))
	}
	if got := env.store.saveCount(); got != 0 {
		t.Errorf("authentication flow wrote to Store %d times, want 0", got)
	}
}

func TestConcurrentRevokeAndAuthenticate(t *testing.T) {
	env := newTestEnv(t)
	keyA := newTestKey(t)
	keyB := newTestKey(t)
	ctx := context.Background()
	idA, _ := env.pair("tablet-a", keyA)
	idB, _ := env.pair("tablet-b", keyB)
	tokenA := env.issueToken(idA, env.challenge(idA), keyA)
	tokenB := env.issueToken(idB, env.challenge(idB), keyB)

	var callbacks int32
	env.m.OnRevoke(func(string) { atomic.AddInt32(&callbacks, 1) })

	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, 4)

	// 低于单设备 Authenticate 限速阈值，保证测试末尾仍能直接观察 revoked/success，
	// 不会被 rate_limited 掩盖；并发窗口仍覆盖 Revoke 与认证的交错。
	const authLoops = 10

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < authLoops; i++ {
			_, err := env.m.Authenticate(ctx, idA, tokenA)
			if err == nil {
				continue
			}
			if protocolCode(err) != "auth.revoked" {
				errCh <- fmt.Errorf("Authenticate(A) after/around revoke: %w", err)
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < authLoops; i++ {
			if _, err := env.m.Authenticate(ctx, idB, tokenB); err != nil {
				errCh <- fmt.Errorf("Authenticate(B): %w", err)
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := env.m.Revoke(ctx, idA); err != nil {
			errCh <- fmt.Errorf("Revoke(A): %w", err)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			if _, err := env.m.ListDevices(true); err != nil {
				errCh <- fmt.Errorf("ListDevices: %w", err)
				return
			}
		}
	}()
	// 与 Revoke 并发注册回调（并发安全；这些 no-op 回调不计入计数）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			env.m.OnRevoke(func(string) {})
		}
	}()
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if got := atomic.LoadInt32(&callbacks); got != 1 {
		t.Errorf("revoke callbacks = %d, want 1", got)
	}
	if _, err := env.m.Authenticate(ctx, idA, tokenA); err == nil {
		t.Fatal("revoked device token authenticates after concurrent revoke")
	} else {
		requireErrorCode(t, err, "auth.revoked")
	}
	if _, err := env.m.Authenticate(ctx, idB, tokenB); err != nil {
		t.Fatalf("other device token after concurrent revoke: %v", err)
	}
}

func TestConcurrentPairAndRevokeNoLostUpdate(t *testing.T) {
	keyA := newTestKey(t)
	env := newTestEnv(t, testDevice("dev-a", "a", keyA.publicJWK, 1000))
	ctx := context.Background()
	requireNoError(t, env.m.Init(ctx))
	env.store.setSaveDelay(5 * time.Millisecond)

	keyB := newTestKey(t)
	code, _, err := env.m.NewPairingCode(0)
	requireNoError(t, err)

	var callbacks int32
	env.m.OnRevoke(func(string) { atomic.AddInt32(&callbacks, 1) })

	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if _, err := env.m.Pair(ctx, code, "device-b", keyB.publicJWK); err != nil {
			errCh <- fmt.Errorf("Pair: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		if err := env.m.Revoke(ctx, "dev-a"); err != nil {
			errCh <- fmt.Errorf("Revoke: %w", err)
		}
	}()
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 两个变更都必须保留：Pair 不能覆盖 Revoke，Revoke 也不能丢掉新设备。
	stored := env.store.savedDevices()
	if len(stored) != 2 {
		t.Fatalf("stored devices = %d, want 2", len(stored))
	}
	var sawA, sawB bool
	for _, d := range stored {
		if d.DeviceID == "dev-a" {
			sawA = true
			if d.RevokedAtMs == 0 {
				t.Error("stored device-a lost revokedAtMs")
			}
			continue
		}
		// 新设备的 ID 由服务端随机生成，按名称识别。
		if d.Name == "device-b" && d.RevokedAtMs == 0 {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("lost update in concurrent Pair/Revoke: stored=%+v", stored)
	}
	list, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(list) != 2 {
		t.Errorf("ListDevices(true) = %d, want 2", len(list))
	}
	if got := atomic.LoadInt32(&callbacks); got != 1 {
		t.Errorf("revoke callbacks = %d, want 1", got)
	}
}
