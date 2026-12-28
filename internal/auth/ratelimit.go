package auth

import (
	"sync"
	"time"
)

// 固定窗口限速常量（不信任来源 IP；键只用配对码哈希、deviceId 或全局 "global"）。
//
// 这些值刻意保守，可按运行环境调整；它们不是设计冻结值。
//   - 配对码：同一码哈希 5 分钟内最多 10 次尝试（哈希未知的猜测各自独立计数，
//     由全局限速兜底）；
//   - 单设备挑战 / 单设备 token 签发 / 单设备认证（Authenticate）：各 1 分钟 20 次；
//   - 全局：1 分钟 60 次（Pair/Challenge/IssueToken/Authenticate 合计）。
//
// 所有尝试（成功或失败）都计数：这既限制暴力猜测，也限制对有效凭据的刷请求。
// 到达阈值后窗口内一律返回 auth.rate_limited；窗口滚动后自动恢复。
const (
	pairCodeRateLimit  = 10
	pairCodeRateWindow = 5 * time.Minute

	challengeRateLimit  = 20
	challengeRateWindow = time.Minute

	issueTokenRateLimit  = 20
	issueTokenRateWindow = time.Minute

	// authenticateRateLimit/Window 用于 Authenticate（包括 WSS 握手认证）：
	// 每 deviceId 1 分钟 20 次，防止握手/重连风暴与 token 猜测；超限由内核映射为 4429。
	authenticateRateLimit  = 20
	authenticateRateWindow = time.Minute

	globalRateLimit  = 60
	globalRateWindow = time.Minute

	// maxRateEntries 限制单个 limiter 的键数量，防止用随机配对码/设备 ID 撑爆内存。
	maxRateEntries = 4096

	// globalRateKey 是全局 limiter 唯一使用的键。
	globalRateKey = "global"
)

// rateWindow 是一个键的固定窗口计数。
type rateWindow struct {
	start time.Time
	count int
}

// rateLimiter 是带键的固定窗口计数器；并发安全。
type rateLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	maxEntries int
	entries    map[string]*rateWindow
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		limit:      limit,
		window:     window,
		maxEntries: maxRateEntries,
		entries:    make(map[string]*rateWindow),
	}
}

// allow 原子地检查并计入一次尝试：窗口内计数小于 limit 时允许并 +1，否则拒绝。
// 被拒绝的尝试不延长窗口。
func (r *rateLimiter) allow(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	w, ok := r.entries[key]
	if !ok {
		if len(r.entries) >= r.maxEntries {
			r.evictLocked(now)
			if len(r.entries) >= r.maxEntries {
				// 全部未过期：随便淘汰一个已有键，保证内存有界。
				for k := range r.entries {
					delete(r.entries, k)
					break
				}
			}
		}
		w = &rateWindow{start: now}
		r.entries[key] = w
	} else if now.Sub(w.start) >= r.window {
		w.start = now
		w.count = 0
	}
	if w.count >= r.limit {
		return false
	}
	w.count++
	return true
}

// evictLocked 删除所有已经过窗口的键。
func (r *rateLimiter) evictLocked(now time.Time) {
	for k, w := range r.entries {
		if now.Sub(w.start) >= r.window {
			delete(r.entries, k)
		}
	}
}
