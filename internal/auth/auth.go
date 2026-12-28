// Package auth 实现设备配对、挑战/token 与撤销。
//
// 接口与类型按 design/plan/server-implementation.md §3.1 与
// docs/impl/README.md 第 1 轮冻结契约；字段与 JSON 标签按
// design/security/pairing.md。配对码、挑战、token 只存内存（配对码与 token
// 只以 SHA-256 哈希形式保存），设备记录由 internal/store 持久化到
// devices.json。
//
// 本包只依赖标准库与 pkg/protocol，不能 import internal/store。
package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"platform/pkg/protocol"
)

// ErrDevicesNotFound 表示 devices.json 尚不存在（仅用于区分首次启动与损坏）。
// 由 internal/store 的 LoadDevices 返回；已有 Session 时缺失设备文件应拒绝启动。
var ErrDevicesNotFound = errors.New("auth: devices file not found")

// 生命周期常量（design/security/pairing.md 与 transport.md 的 P0 冻结值）。
const (
	// MaxDeviceNameRunes 是设备显示名的最大字符数；空串合法（名称可选）。
	MaxDeviceNameRunes = 64

	// pairingCodeBytes 是配对码的随机熵（24 字节 = 192 位，超过设计要求的 128 位）。
	pairingCodeBytes = 24
	// challengeNonceBytes 是挑战 nonce 的原始字节数。
	challengeNonceBytes = 32
	// tokenBytes 是 bearer token 的随机熵（32 字节 = 256 位）。
	tokenBytes = 32
	// deviceIDBytes 是服务端分配 deviceId 的随机熵。
	deviceIDBytes = 16

	// authMessagePrefix 是挑战签名消息的域分隔前缀：
	// ASCII("platform-auth-v1") || 0x00 || nonceBytes。
	authMessagePrefix = "platform-auth-v1"

	// maxPublicKeyJWKBytes 限制提交/持久化的公钥 JWK 大小（防御超大输入）。
	maxPublicKeyJWKBytes = 4096

	// maxChallengesPerDevice 是同一设备同时保留的未过期挑战上限；超过时淘汰最旧的。
	// 允许并发挑战（多个标签页/并发刷新），但内存有界。
	maxChallengesPerDevice = 8

	// maxDeviceIDAttempts 是 deviceId 随机碰撞时的重试次数。
	maxDeviceIDAttempts = 8
)

// 默认 TTL（当 NewPairingCode 的 ttl<=0 时使用配对码默认值）。
const (
	// DefaultPairingCodeTTL 是配对码默认有效期（5 分钟）。
	DefaultPairingCodeTTL = 5 * time.Minute
	// ChallengeTTL 是挑战 nonce 的有效期（2 分钟）。
	ChallengeTTL = 2 * time.Minute
	// TokenTTL 是访问 token 的有效期（1 小时）。
	TokenTTL = time.Hour
)

// Role 是设备的管理面角色：operator（默认）或 admin。
// 角色只影响管理面能力（见 design/server/admin.md），不授予普通能力访问；
// token/挑战不携带 role，每次按服务端设备记录读取当前值。
type Role string

const (
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
)

// ValidRole 报告字符串是否为受支持的设备角色（operator/admin）。
// 空字符串不是合法 role；旧记录缺省 role 只由加载路径归一化为 operator。
func ValidRole(role string) bool {
	return role == string(RoleOperator) || role == string(RoleAdmin)
}

func parseRole(role string) (Role, error) {
	if !ValidRole(role) {
		return "", errors.New("unsupported device role")
	}
	return Role(role), nil
}

// Device 是已配对设备的持久记录（design/security/pairing.md）。
//
// PublicKey 是不含私钥参数 d 的 ECDSA P-256 JWK；撤销时保留记录并写入
// RevokedAtMs，不删除设备。P0 记录没有 role 字段，加载时按 operator 处理；
// Pair 创建的新设备始终持久化明确的 Role（operator/admin）。
type Device struct {
	DeviceID    string          `json:"deviceId"`
	Name        string          `json:"name,omitempty"`
	PublicKey   json.RawMessage `json:"publicKey"`
	CreatedAtMs int64           `json:"createdAtMs"`
	LastSeenMs  int64           `json:"lastSeenMs,omitempty"`
	RevokedAtMs int64           `json:"revokedAtMs,omitempty"`
	Role        Role            `json:"role,omitempty"`
}

// Store 是设备记录的持久化入口；由 internal/store 实现，auth 不反向依赖 store。
//
// 实现方需保证原子写；读取损坏/丢失时返回明确错误，不得静默清空设备。
type Store interface {
	LoadDevices() ([]Device, error)
	SaveDevices([]Device) error
}

// Auth 是配对与设备认证接口。
//
// P0 冻结语义概要（详见 design/security/pairing.md、transport.md）：
// 同一服务端只保留一个活动配对码，使用一次后失效；挑战为一次性并绑定设备；
// token 为高熵不透明 bearer 凭据，服务端只保存哈希与过期时间；撤销设备时
// 保留记录、写入 revokedAtMs、清空其挑战/token，并通过 OnRevoke 通知内核
// 关闭该设备的活跃连接。
type Auth interface {
	NewPairingCode(ttl time.Duration) (code string, expiresAtMs int64, err error)
	Pair(ctx context.Context, code, name string, publicKeyJWK []byte) (deviceID string, err error)
	Challenge(ctx context.Context, deviceID string) (nonce string, expiresAtMs int64, err error)
	IssueToken(ctx context.Context, deviceID, nonce string, signature []byte) (token string, expiresAtMs int64, err error)
	Authenticate(ctx context.Context, deviceID, token string) (Device, error)
	Revoke(ctx context.Context, deviceID string) error
	ListDevices(includeRevoked bool) ([]Device, error)
	OnRevoke(fn func(deviceID string))
}

// RoleAuth 是 P1 设备角色管理的可选扩展接口（由 *Manager 实现）。
// 旧 Auth 接口保持不变：NewPairingCode 仍生成 operator 配对码；Pair 请求体
// 不接收 role，配对码在服务端内存中携带目标角色。
//
// NewPairingCodeWithRole 只接受 "operator"/"admin"；非法角色返回
// auth.invalid_request，且不替换原有活动配对码。SetRole 只允许未撤销设备，
// 未知设备返回 auth.failed，已撤销设备返回 auth.revoked，非法角色返回
// auth.invalid_request；成功时原子持久化，RoleAuth 变更不触碰 token/挑战/
// 撤销字段，既有 token 在角色变更后继续有效，但后续管理请求按新角色检查。
type RoleAuth interface {
	NewPairingCodeWithRole(ttl time.Duration, role string) (code string, expiresAtMs int64, err error)
	SetRole(ctx context.Context, deviceID, role string) error
}

// RenameAuth 是设备显示名管理的可选扩展接口（由 *Manager 实现）。
//
// Rename 只修改 Device.Name 并原子持久化 devices.json：name 复用
// validateDeviceName 校验（允许空串清除显示名），不修改角色、token、挑战、
// LastSeenMs 或撤销字段；未知设备返回 auth.failed，非法名称返回
// auth.invalid_request，存储写入失败返回 unavailable 且内存保持不变。
// 已撤销设备同样允许改名以支持历史记录清理。
type RenameAuth interface {
	Rename(ctx context.Context, deviceID, name string) error
}

// pairingCodeState 是内存中的活动配对码；只保存 SHA-256(code)，不保存明文。
type pairingCodeState struct {
	hash      [32]byte
	expiresAt time.Time
	role      Role // 配对成功后写入新设备的角色（operator/admin）
}

// challengeState 是内存中的一次性挑战；nonce 为原始 32 字节，绑定设备。
type challengeState struct {
	nonce     [challengeNonceBytes]byte
	deviceID  string
	expiresAt time.Time
	seq       uint64 // 同一设备超过上限时用于淘汰最旧挑战
}

// tokenState 是内存中的 token 记录；key 为 SHA-256(token)，不保存明文 token。
type tokenState struct {
	deviceID  string
	expiresAt time.Time
}

// Manager 是 Auth 的默认实现。
//
// 锁顺序（禁止反向获取）：
//
//	rateLimiter.mu（每个 limiter 独立，调用方不在持有其它锁时获取）
//	→ storeMu（串行化 LoadDevices/SaveDevices 与设备列表变更）
//	→ mu（保护 devices/pairing/challenges/tokens/onRevoke）
//
// storeMu 内可以做持久化 I/O；mu 内不做 I/O，也绝不调用 OnRevoke 回调。
// 回调在 storeMu 与 mu 都释放之后执行。
type Manager struct {
	store Store
	now   func() time.Time

	// storeMu 串行化设备持久化：首次加载、Pair、Revoke 的“校验-保存-提交”。
	storeMu sync.Mutex
	// mu 保护下列全部内存状态。
	mu           sync.Mutex
	loaded       bool
	devices      map[string]Device
	pairing      *pairingCodeState
	challenges   map[string]*challengeState
	challengeSeq uint64
	tokens       map[[32]byte]*tokenState
	onRevoke     []func(string)

	pairLimiter      *rateLimiter
	challengeLimiter *rateLimiter
	issueLimiter     *rateLimiter
	authLimiter      *rateLimiter
	globalLimiter    *rateLimiter
}

// NewManager 构造认证管理器；now 为 nil 时使用 time.Now（便于测试注入假时钟）。
//
// NewManager 不做磁盘 I/O；启动时由 cmd 调用 Init 以尽早发现设备文件损坏/缺失。
func NewManager(store Store, now func() time.Time) *Manager {
	if now == nil {
		now = time.Now
	}
	return &Manager{
		store:            store,
		now:              now,
		devices:          make(map[string]Device),
		challenges:       make(map[string]*challengeState),
		tokens:           make(map[[32]byte]*tokenState),
		pairLimiter:      newRateLimiter(pairCodeRateLimit, pairCodeRateWindow),
		challengeLimiter: newRateLimiter(challengeRateLimit, challengeRateWindow),
		issueLimiter:     newRateLimiter(issueTokenRateLimit, issueTokenRateWindow),
		authLimiter:      newRateLimiter(authenticateRateLimit, authenticateRateWindow),
		globalLimiter:    newRateLimiter(globalRateLimit, globalRateWindow),
	}
}

// 编译期确认 Manager 满足 Auth 与可选 RoleAuth 契约。
var _ Auth = (*Manager)(nil)
var _ RoleAuth = (*Manager)(nil)
var _ RenameAuth = (*Manager)(nil)

// Init 从 Store 加载并完整校验设备记录，供服务启动时调用。
//
// 设备文件缺失（ErrDevicesNotFound）或内容损坏（重复/空 deviceId、公钥 JWK 非法、
// 名称超长、时间为负等）都会返回错误且不修改 Store、不进入“已加载”状态，调用方
// 应拒绝启动并保留现场。Init 可重复调用（已加载后为空操作）。
//
// 未调用 Init 时，其余方法在首次需要设备列表时做同样的加载与校验；加载失败同样
// 返回错误，绝不静默清空或重置设备。
func (m *Manager) Init(ctx context.Context) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := m.ensureLoaded(); err != nil {
		return fmt.Errorf("auth: init devices: %w", err)
	}
	return nil
}

// ensureLoaded 在首次调用时从 Store 加载并校验设备；失败不标记 loaded，允许后续重试。
func (m *Manager) ensureLoaded() error {
	m.mu.Lock()
	loaded := m.loaded
	m.mu.Unlock()
	if loaded {
		return nil
	}

	m.storeMu.Lock()
	defer m.storeMu.Unlock()

	m.mu.Lock()
	if m.loaded {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	if m.store == nil {
		return errors.New("auth: device store is not configured")
	}
	devices, err := m.store.LoadDevices()
	if err != nil {
		return fmt.Errorf("auth: load devices: %w", err)
	}
	if err := validateDevices(devices); err != nil {
		return fmt.Errorf("auth: invalid devices: %w", err)
	}
	next := make(map[string]Device, len(devices))
	for _, d := range devices {
		if d.Role == "" {
			// P0 记录缺失 role：明确归一化为 operator，不自动提升。
			d.Role = RoleOperator
		}
		next[d.DeviceID] = cloneDevice(d)
	}

	m.mu.Lock()
	m.devices = next
	m.loaded = true
	m.mu.Unlock()
	return nil
}

// NewPairingCode 生成一次性配对码并返回过期时间。同一服务端只保留一个活动码，
// 生成新码使旧码失效；码本身只以 SHA-256 哈希形式保存在内存中。
//
// 随机熵为 24 字节（192 位），base64url 无填充。ttl<=0 时使用 DefaultPairingCodeTTL。
// 配对码生成不受限速约束（这是本机管理员操作）。
func (m *Manager) NewPairingCode(ttl time.Duration) (code string, expiresAtMs int64, err error) {
	return m.NewPairingCodeWithRole(ttl, string(RoleOperator))
}

// NewPairingCodeWithRole 生成本机管理员指定目标设备角色的配对码（默认
// operator；admin 只能由本机显式选择）。role 不发送给客户端/不记录日志。
// 非法 role 在生成随机数与替换活动配对码之前拒绝。
func (m *Manager) NewPairingCodeWithRole(ttl time.Duration, role string) (code string, expiresAtMs int64, err error) {
	parsedRole, rerr := parseRole(role)
	if rerr != nil {
		return "", 0, invalidRequestError("invalid device role")
	}
	if ttl <= 0 {
		ttl = DefaultPairingCodeTTL
	}
	buf := make([]byte, pairingCodeBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", 0, internalRandomError()
	}
	code = base64.RawURLEncoding.EncodeToString(buf)
	now := m.now()
	expiresAt := now.Add(ttl)
	m.mu.Lock()
	m.pairing = &pairingCodeState{
		hash:      sha256.Sum256([]byte(code)),
		expiresAt: expiresAt,
		role:      parsedRole,
	}
	m.mu.Unlock()
	return code, expiresAt.UnixMilli(), nil
}

// Pair 用配对码注册设备公钥，成功返回服务端分配的 deviceID，
// 并使配对码立即失效、持久化设备记录。
//
// 校验顺序：name/publicKeyJWK 格式（auth.invalid_request，不计入限速）→
// 限速（auth.rate_limited）→ 活动配对码是否存在/匹配/未过期（统一 auth.failed，
// 不区分不存在、已过期、已使用）→ SaveDevices（失败返回 unavailable，内存与
// 配对码保持不变）→ 提交内存并作废该配对码。
//
// 并发 Pair 由 storeMu 串行化：同一配对码只有一个调用能成功；即使保存期间
// 管理员生成了新配对码，也只会作废本次校验通过的那个哈希，不会误作废新码。
func (m *Manager) Pair(ctx context.Context, code, name string, publicKeyJWK []byte) (deviceID string, err error) {
	if err := contextError(ctx); err != nil {
		return "", err
	}
	if err := validateDeviceName(name); err != nil {
		return "", invalidRequestError("invalid device name: " + err.Error())
	}
	_, canonicalJWK, err := parsePublicKeyJWK(publicKeyJWK)
	if err != nil {
		return "", invalidRequestError("publicKey must be an EC P-256 JWK without private parameters")
	}

	now := m.now()
	codeHash := sha256.Sum256([]byte(code))
	if !m.pairLimiter.allow(hex.EncodeToString(codeHash[:]), now) ||
		!m.globalLimiter.allow(globalRateKey, now) {
		return "", rateLimitedError()
	}

	if err := m.ensureLoaded(); err != nil {
		return "", operationLoadError(err)
	}

	// 从校验到保存、提交全程持有 storeMu，保证并发 Pair 只有一个成功，
	// 也保证 SaveDevices 的写出顺序与内存提交顺序一致。
	m.storeMu.Lock()
	defer m.storeMu.Unlock()

	m.mu.Lock()
	pc := m.pairing
	if pc == nil || pc.hash != codeHash || !now.Before(pc.expiresAt) {
		if pc != nil && pc.hash == codeHash && !now.Before(pc.expiresAt) {
			// 过期且恰好是本次提交的码：顺手清理，避免悬空。
			m.pairing = nil
		}
		m.mu.Unlock()
		return "", failedError("pairing code is invalid or expired")
	}

	var newID string
	for attempt := 0; attempt < maxDeviceIDAttempts; attempt++ {
		id, rerr := newDeviceID()
		if rerr != nil {
			m.mu.Unlock()
			return "", internalRandomError()
		}
		if _, exists := m.devices[id]; !exists {
			newID = id
			break
		}
	}
	if newID == "" {
		m.mu.Unlock()
		return "", protocol.NewError("internal", "auth: could not allocate a unique device id", false)
	}

	role := pc.role
	if role == "" {
		// Defensive for pairing states created by older in-memory code paths.
		role = RoleOperator
	}
	dev := Device{
		DeviceID:    newID,
		Name:        name,
		PublicKey:   canonicalJWK,
		CreatedAtMs: now.UnixMilli(),
		Role:        role,
	}
	// 快照包含现有设备与新设备；先持久化，成功后才写入内存。
	snapshot := m.snapshotDevicesLocked()
	snapshot = append(snapshot, cloneDevice(dev))
	m.mu.Unlock()

	if err := m.store.SaveDevices(snapshot); err != nil {
		// 未修改内存、未作废配对码：重试 Pair 仍可用同一个码。
		return "", operationStoreError(err)
	}

	m.mu.Lock()
	m.devices[newID] = dev
	if m.pairing != nil && m.pairing.hash == codeHash {
		m.pairing = nil
	}
	m.mu.Unlock()
	return newID, nil
}

// Challenge 为已配对且未撤销的设备签发一次性挑战 nonce（32 字节，base64url 无填充）。
//
// 同一设备允许多个并发未过期挑战（最多 maxChallengesPerDevice 个，超过时淘汰
// 最旧的）；每个 nonce 独立、一次性、绑定设备、ChallengeTTL 有效。
// 未知设备返回 auth.failed，已撤销设备返回 auth.revoked；限速（auth.rate_limited）
// 按 deviceId 与全局计数。
func (m *Manager) Challenge(ctx context.Context, deviceID string) (nonce string, expiresAtMs int64, err error) {
	if err := contextError(ctx); err != nil {
		return "", 0, err
	}
	now := m.now()
	if !m.challengeLimiter.allow(deviceID, now) ||
		!m.globalLimiter.allow(globalRateKey, now) {
		return "", 0, rateLimitedError()
	}
	if err := m.ensureLoaded(); err != nil {
		return "", 0, operationLoadError(err)
	}

	raw := make([]byte, challengeNonceBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", 0, internalRandomError()
	}
	nonce = base64.RawURLEncoding.EncodeToString(raw)
	expiresAt := now.Add(ChallengeTTL)

	m.mu.Lock()
	defer m.mu.Unlock()

	dev, ok := m.devices[deviceID]
	if !ok {
		return "", 0, failedError("unknown device")
	}
	if dev.RevokedAtMs != 0 {
		return "", 0, revokedError()
	}

	m.pruneChallengesLocked(now)
	if _, exists := m.challenges[nonce]; exists {
		// 2^256 空间下的碰撞实际不可能；保守地拒绝而不是覆盖已有挑战。
		return "", 0, protocol.NewError("internal", "auth: could not allocate a unique challenge", false)
	}
	m.evictOldestChallengeIfFullLocked(deviceID)
	var nb [challengeNonceBytes]byte
	copy(nb[:], raw)
	m.challengeSeq++
	m.challenges[nonce] = &challengeState{
		nonce:     nb,
		deviceID:  deviceID,
		expiresAt: expiresAt,
		seq:       m.challengeSeq,
	}
	return nonce, expiresAt.UnixMilli(), nil
}

// IssueToken 校验设备密钥签名与挑战，签发短期不透明 token（只保存哈希）。
//
// 错误映射（design/security/pairing.md）：
//   - 设备未知 / 签名（含格式、DER、错误密钥、错误域前缀）无效 → auth.failed；
//   - 设备已撤销 → auth.revoked；
//   - 挑战未知、已使用、已过期，或该 nonce 绑定的是其他设备 → auth.expired；
//   - 触发限速 → auth.rate_limited。
//
// 签名格式固定为 IEEE P1363（r||s，各 32 字节，共 64 字节），不接受 ASN.1 DER。
// 签名消息为 ASCII("platform-auth-v1") || 0x00 || nonceBytes，算法 ECDSA P-256/SHA-256。
// 验证通过后 nonce 立即失效（一次性）；验证失败不消耗 nonce（在有效期内可重试，
// 但受 deviceId/全局限速约束）。token 为 32 字节随机值的 base64url 无填充，
// 内存只保存 SHA-256(token)、所属设备与过期时间。
func (m *Manager) IssueToken(ctx context.Context, deviceID, nonce string, signature []byte) (token string, expiresAtMs int64, err error) {
	if err := contextError(ctx); err != nil {
		return "", 0, err
	}
	now := m.now()
	if !m.issueLimiter.allow(deviceID, now) ||
		!m.globalLimiter.allow(globalRateKey, now) {
		return "", 0, rateLimitedError()
	}
	if err := m.ensureLoaded(); err != nil {
		return "", 0, operationLoadError(err)
	}

	// 第一次持锁：只做状态检查并取出验证所需的公钥/nonce 原始字节；验证在锁外。
	m.mu.Lock()
	dev, ok := m.devices[deviceID]
	if !ok {
		m.mu.Unlock()
		return "", 0, failedError("unknown device")
	}
	if dev.RevokedAtMs != 0 {
		m.mu.Unlock()
		return "", 0, revokedError()
	}
	ch, ok := m.challenges[nonce]
	if !ok {
		m.mu.Unlock()
		return "", 0, expiredError()
	}
	if ch.deviceID != deviceID || !now.Before(ch.expiresAt) {
		// 绑定到其他设备的 nonce 对当前设备等同“未知挑战”；过期项顺手清理。
		if !now.Before(ch.expiresAt) {
			delete(m.challenges, nonce)
		}
		m.mu.Unlock()
		return "", 0, expiredError()
	}
	pub, _, perr := parsePublicKeyJWK(dev.PublicKey)
	if perr != nil {
		m.mu.Unlock()
		return "", 0, protocol.NewError("internal", "auth: stored device key is invalid", false)
	}
	nonceBytes := ch.nonce
	m.mu.Unlock()

	if !verifySignature(pub, nonceBytes, signature) {
		// 不消耗 nonce、不区分失败细节（DER/长度/前缀/密钥错误统一 auth.failed）。
		return "", 0, failedError("signature verification failed")
	}

	newToken, tokenHash, terr := generateToken()
	if terr != nil {
		return "", 0, internalRandomError()
	}

	// 第二次持锁：复核设备/挑战状态并原子消费 nonce、提交 token。
	now = m.now()
	expiresAt := now.Add(TokenTTL)
	m.mu.Lock()
	defer m.mu.Unlock()

	dev, ok = m.devices[deviceID]
	if !ok {
		return "", 0, failedError("unknown device")
	}
	if dev.RevokedAtMs != 0 {
		return "", 0, revokedError()
	}
	ch, ok = m.challenges[nonce]
	if !ok {
		return "", 0, expiredError()
	}
	if ch.deviceID != deviceID || !now.Before(ch.expiresAt) {
		if !now.Before(ch.expiresAt) {
			delete(m.challenges, nonce)
		}
		return "", 0, expiredError()
	}
	delete(m.challenges, nonce)
	m.pruneTokensLocked(now)
	m.tokens[tokenHash] = &tokenState{deviceID: deviceID, expiresAt: expiresAt}
	return newToken, expiresAt.UnixMilli(), nil
}

// Authenticate 校验 deviceID/token，返回对应的设备记录。
//
// 错误映射：设备未知 → auth.failed；设备已撤销 → auth.revoked（先于 token 判断）；
// token 格式非法或 token 属于其他设备 → auth.failed；token 未知（含服务端重启后
// 内存清空）或已过期 → auth.expired（与 WSS close code 4408 对齐）。
// 成功后仅更新内存中的 LastSeenMs（不落盘）；返回值是设备记录的副本。
//
// 限速：在加载设备、解析 token 等检查之前，按传入的 deviceID 与全局固定窗口
// 计数（authenticateRateLimit/authenticateRateWindow）。所有尝试（成功或失败）
// 都计数，成功认证不重置计数（自然窗口滚动后恢复），与 Pair/Challenge/IssueToken
// 语义一致；超限统一返回 auth.rate_limited（retryable），不再区分设备/token
// 状态，避免通过错误码探测。WSS 握手失败时内核据此发送 4429。
func (m *Manager) Authenticate(ctx context.Context, deviceID, token string) (Device, error) {
	if err := contextError(ctx); err != nil {
		return Device{}, err
	}
	now := m.now()
	if !m.authLimiter.allow(deviceID, now) ||
		!m.globalLimiter.allow(globalRateKey, now) {
		return Device{}, rateLimitedError()
	}
	if err := m.ensureLoaded(); err != nil {
		return Device{}, operationLoadError(err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	dev, ok := m.devices[deviceID]
	if !ok {
		return Device{}, failedError("unknown device")
	}
	if dev.RevokedAtMs != 0 {
		return Device{}, revokedError()
	}
	hash, err := parseToken(token)
	if err != nil {
		return Device{}, failedError("invalid token")
	}
	rec, ok := m.tokens[hash]
	if !ok {
		return Device{}, expiredError()
	}
	if !now.Before(rec.expiresAt) {
		delete(m.tokens, hash)
		return Device{}, expiredError()
	}
	if rec.deviceID != deviceID {
		return Device{}, failedError("invalid token")
	}
	dev.LastSeenMs = now.UnixMilli()
	m.devices[deviceID] = dev
	return cloneDevice(dev), nil
}

// Revoke 撤销设备：保留记录并写入 revokedAtMs，清空其挑战/token，并触发
// OnRevoke 回调以关闭该设备的活跃连接。设备不可重新激活。
//
// 未知设备返回 auth.failed（CLI 可读；不删除任何记录）。重复撤销幂等：返回 nil、
// 不重复写盘、不重复触发回调、不改变原 revokedAtMs。
//
// SaveDevices 失败时内存状态（设备仍活跃、token/挑战保留）与磁盘保持一致，
// 不触发回调，返回 unavailable；调用方可重试。回调在释放全部内部锁之后、
// 按注册顺序执行，且不删除其他设备。
func (m *Manager) Revoke(ctx context.Context, deviceID string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := m.ensureLoaded(); err != nil {
		return operationLoadError(err)
	}
	now := m.now()
	revokedAtMs := now.UnixMilli()

	m.storeMu.Lock()
	m.mu.Lock()
	dev, ok := m.devices[deviceID]
	if !ok {
		m.mu.Unlock()
		m.storeMu.Unlock()
		return failedError("unknown device")
	}
	if dev.RevokedAtMs != 0 {
		m.mu.Unlock()
		m.storeMu.Unlock()
		return nil
	}

	// 先持久化包含 revokedAtMs 的完整快照；失败则什么都不改。
	snapshot := m.snapshotDevicesLocked()
	for i := range snapshot {
		if snapshot[i].DeviceID == deviceID {
			snapshot[i].RevokedAtMs = revokedAtMs
		}
	}
	m.mu.Unlock()

	if err := m.store.SaveDevices(snapshot); err != nil {
		m.storeMu.Unlock()
		return operationStoreError(err)
	}

	m.mu.Lock()
	cur, ok := m.devices[deviceID]
	if !ok {
		// 设备记录不会在持有 storeMu 期间被删除；保守处理，保持磁盘与内存一致。
		m.mu.Unlock()
		m.storeMu.Unlock()
		return failedError("unknown device")
	}
	cur.RevokedAtMs = revokedAtMs
	m.devices[deviceID] = cur
	for hash, rec := range m.tokens {
		if rec.deviceID == deviceID {
			delete(m.tokens, hash)
		}
	}
	for nonce, ch := range m.challenges {
		if ch.deviceID == deviceID {
			delete(m.challenges, nonce)
		}
	}
	callbacks := make([]func(string), len(m.onRevoke))
	copy(callbacks, m.onRevoke)
	m.mu.Unlock()
	m.storeMu.Unlock()

	// 已解锁：回调可以安全地回调本管理器（如查询设备列表）。
	for _, fn := range callbacks {
		fn(deviceID)
	}
	return nil
}

// SetRole 将未撤销设备的管理面角色持久化改为 operator/admin。
//
// 角色只影响管理面能力；不修改 token、挑战、LastSeenMs 或撤销字段。未知设备
// 返回 auth.failed；已撤销设备返回 auth.revoked（不允许改已撤销记录）；非法
// 角色返回 auth.invalid_request 且不触碰既有配对码/设备/Store。已为目标角色时
// 幂等返回 nil 且不写盘。持久化失败（unavailable）不改变内存角色。
func (m *Manager) SetRole(ctx context.Context, deviceID, role string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	parsedRole, rerr := parseRole(role)
	if rerr != nil {
		return invalidRequestError("invalid device role")
	}
	if err := m.ensureLoaded(); err != nil {
		return operationLoadError(err)
	}

	m.storeMu.Lock()
	defer m.storeMu.Unlock()

	m.mu.Lock()
	dev, ok := m.devices[deviceID]
	if !ok {
		m.mu.Unlock()
		return failedError("unknown device")
	}
	if dev.RevokedAtMs != 0 {
		m.mu.Unlock()
		return revokedError()
	}
	if dev.Role == parsedRole {
		m.mu.Unlock()
		return nil
	}
	snapshot := m.snapshotDevicesLocked()
	for i := range snapshot {
		if snapshot[i].DeviceID == deviceID {
			snapshot[i].Role = parsedRole
		}
	}
	m.mu.Unlock()

	if err := m.store.SaveDevices(snapshot); err != nil {
		return operationStoreError(err)
	}

	m.mu.Lock()
	cur, ok := m.devices[deviceID]
	if !ok {
		// 持有 storeMu 期间设备不会被删除；保守不一致失败。
		m.mu.Unlock()
		return failedError("unknown device")
	}
	cur.Role = parsedRole
	m.devices[deviceID] = cur
	m.mu.Unlock()
	return nil
}

// Rename 修改设备的可选显示名并原子持久化 devices.json。
//
// 名称校验复用 validateDeviceName：空串合法（清除显示名）、必须是合法 UTF-8
// 且不超过 MaxDeviceNameRunes 个字符。只修改 Name，不触碰角色、token、挑战、
// LastSeenMs 或撤销字段；既有 token 在改名后继续有效。未知设备返回 auth.failed，
// 非法名称返回 auth.invalid_request；已撤销设备也允许改名。名称未变化时幂等
// 返回 nil 且不写盘；SaveDevices 失败返回 unavailable，内存与磁盘保持旧名称。
func (m *Manager) Rename(ctx context.Context, deviceID, name string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validateDeviceName(name); err != nil {
		return invalidRequestError("invalid device name: " + err.Error())
	}
	if err := m.ensureLoaded(); err != nil {
		return operationLoadError(err)
	}

	m.storeMu.Lock()
	defer m.storeMu.Unlock()

	m.mu.Lock()
	dev, ok := m.devices[deviceID]
	if !ok {
		m.mu.Unlock()
		return failedError("unknown device")
	}
	if dev.Name == name {
		m.mu.Unlock()
		return nil
	}
	// 先持久化包含新名称的完整快照；失败则内存与磁盘都不变。
	snapshot := m.snapshotDevicesLocked()
	for i := range snapshot {
		if snapshot[i].DeviceID == deviceID {
			snapshot[i].Name = name
		}
	}
	m.mu.Unlock()

	if err := m.store.SaveDevices(snapshot); err != nil {
		return operationStoreError(err)
	}

	m.mu.Lock()
	cur, ok := m.devices[deviceID]
	if !ok {
		// 持有 storeMu 期间设备不会被删除；保守不一致失败。
		m.mu.Unlock()
		return failedError("unknown device")
	}
	cur.Name = name
	m.devices[deviceID] = cur
	m.mu.Unlock()
	return nil
}

// ListDevices 列出设备记录；默认只返回活跃设备，includeRevoked 为 true 时
// 包含已撤销记录。结果按 CreatedAtMs 升序、deviceId 升序稳定排序；返回的是
// 副本（调用方修改不会影响内部状态），且设备类型本身不包含 token/nonce/配对码。
//
// 设备加载/校验失败时返回 unavailable 错误，不会静默清空设备。
func (m *Manager) ListDevices(includeRevoked bool) ([]Device, error) {
	if err := m.ensureLoaded(); err != nil {
		return nil, operationLoadError(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Device, 0, len(m.devices))
	for _, d := range m.devices {
		if !includeRevoked && d.RevokedAtMs != 0 {
			continue
		}
		out = append(out, cloneDevice(d))
	}
	sortDevices(out)
	return out, nil
}

// OnRevoke 注册设备撤销回调（由内核在登录成功后设置，用于关闭该设备连接）。
// 可注册多个回调，按注册顺序在 Revoke 提交成功后、锁外调用；nil 被忽略。
// 与 Revoke 并发安全；在 Revoke 提交之后注册的回调不会收到本次撤销通知。
func (m *Manager) OnRevoke(fn func(deviceID string)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.onRevoke = append(m.onRevoke, fn)
	m.mu.Unlock()
}

// ---- 内部辅助 ----

func (m *Manager) snapshotDevicesLocked() []Device {
	out := make([]Device, 0, len(m.devices))
	for _, d := range m.devices {
		out = append(out, cloneDevice(d))
	}
	sortDevices(out)
	return out
}

func (m *Manager) pruneChallengesLocked(now time.Time) {
	for nonce, ch := range m.challenges {
		if !now.Before(ch.expiresAt) {
			delete(m.challenges, nonce)
		}
	}
}

// evictOldestChallengeIfFullLocked 仅在该设备已保留 maxChallengesPerDevice 个
// 未过期挑战时淘汰最早创建的一个，为即将加入的挑战腾出位置；未满时保留全部
// 并发挑战（因此每个设备最多同时有 maxChallengesPerDevice 个有效挑战）。
func (m *Manager) evictOldestChallengeIfFullLocked(deviceID string) {
	count := 0
	var oldestNonce string
	var oldestSeq uint64
	for nonce, ch := range m.challenges {
		if ch.deviceID != deviceID {
			continue
		}
		count++
		if oldestNonce == "" || ch.seq < oldestSeq {
			oldestNonce = nonce
			oldestSeq = ch.seq
		}
	}
	if count >= maxChallengesPerDevice && oldestNonce != "" {
		delete(m.challenges, oldestNonce)
	}
}

func (m *Manager) pruneTokensLocked(now time.Time) {
	for hash, rec := range m.tokens {
		if !now.Before(rec.expiresAt) {
			delete(m.tokens, hash)
		}
	}
}

func cloneDevice(d Device) Device {
	if d.PublicKey != nil {
		d.PublicKey = append(json.RawMessage(nil), d.PublicKey...)
	}
	return d
}

func sortDevices(devices []Device) {
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].CreatedAtMs != devices[j].CreatedAtMs {
			return devices[i].CreatedAtMs < devices[j].CreatedAtMs
		}
		return devices[i].DeviceID < devices[j].DeviceID
	})
}

// validateDeviceName 校验可选设备名：空串合法；必须是合法 UTF-8 且不超过
// MaxDeviceNameRunes 个字符（rune）。
func validateDeviceName(name string) error {
	if !utf8.ValidString(name) {
		return errors.New("name is not valid UTF-8")
	}
	if utf8.RuneCountInString(name) > MaxDeviceNameRunes {
		return fmt.Errorf("name exceeds %d characters", MaxDeviceNameRunes)
	}
	return nil
}

// validateDevices 校验从 Store 加载的设备列表完整性（不修改入参）。
func validateDevices(devices []Device) error {
	seen := make(map[string]struct{}, len(devices))
	for i := range devices {
		d := &devices[i]
		if d.DeviceID == "" {
			return fmt.Errorf("device at index %d has an empty deviceId", i)
		}
		if _, dup := seen[d.DeviceID]; dup {
			return fmt.Errorf("duplicate deviceId %q", d.DeviceID)
		}
		seen[d.DeviceID] = struct{}{}
		// 空 role 仅用于兼容旧 P0 记录，由 ensureLoaded 归一化为 operator；
		// 任何非空未知值都拒绝加载，绝不猜测/降级。
		if d.Role != "" && !ValidRole(string(d.Role)) {
			return fmt.Errorf("device %q has an unsupported role %q", d.DeviceID, string(d.Role))
		}
		if err := validateDeviceName(d.Name); err != nil {
			return fmt.Errorf("device %q: %w", d.DeviceID, err)
		}
		if _, _, err := parsePublicKeyJWK(d.PublicKey); err != nil {
			return fmt.Errorf("device %q has an invalid public key", d.DeviceID)
		}
		if d.CreatedAtMs < 0 {
			return fmt.Errorf("device %q has a negative createdAtMs", d.DeviceID)
		}
		if d.LastSeenMs < 0 {
			return fmt.Errorf("device %q has a negative lastSeenMs", d.DeviceID)
		}
		if d.RevokedAtMs < 0 {
			return fmt.Errorf("device %q has a negative revokedAtMs", d.DeviceID)
		}
	}
	return nil
}

func newDeviceID() (string, error) {
	buf := make([]byte, deviceIDBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "dev-" + base64.RawURLEncoding.EncodeToString(buf), nil
}

func generateToken() (token string, hash [32]byte, err error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", [32]byte{}, err
	}
	token = base64.RawURLEncoding.EncodeToString(buf)
	hash = sha256.Sum256([]byte(token))
	return token, hash, nil
}

// parseToken 校验 token 形态并返回 SHA-256(token)。token 必须是 32 字节随机值的
// 无填充 base64url 编码；格式不符返回错误（调用方映射为 auth.failed）。
func parseToken(token string) ([32]byte, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return [32]byte{}, errors.New("token is not unpadded base64url")
	}
	if len(raw) != tokenBytes {
		return [32]byte{}, errors.New("token has an unexpected length")
	}
	if base64.RawURLEncoding.EncodeToString(raw) != token {
		return [32]byte{}, errors.New("token is not canonical base64url")
	}
	return sha256.Sum256([]byte(token)), nil
}

// verifySignature 校验 P1363（r||s，各 32 字节）格式的 ECDSA P-256/SHA-256 签名。
// 消息 = ASCII("platform-auth-v1") || 0x00 || nonceBytes。任何格式/范围错误都返回 false。
func verifySignature(pub *ecdsa.PublicKey, nonce [challengeNonceBytes]byte, signature []byte) bool {
	if pub == nil || pub.Curve == nil || len(signature) != 64 {
		return false
	}
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:])
	order := pub.Curve.Params().N
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(order) >= 0 || s.Cmp(order) >= 0 {
		return false
	}
	msg := make([]byte, 0, len(authMessagePrefix)+1+challengeNonceBytes)
	msg = append(msg, authMessagePrefix...)
	msg = append(msg, 0x00)
	msg = append(msg, nonce[:]...)
	digest := sha256.Sum256(msg)
	return ecdsa.Verify(pub, digest[:], r, s)
}

// ---- 错误映射 ----

func contextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return protocol.NewError("unavailable", "auth: request canceled", true)
	}
	return nil
}

func invalidRequestError(msg string) error {
	return protocol.NewError("auth.invalid_request", msg, false)
}

// failedError 用于配对码/设备/签名无效；message 不区分具体原因，避免泄露状态。
func failedError(msg string) error {
	return protocol.NewError("auth.failed", msg, false)
}

func expiredError() error {
	return protocol.NewError("auth.expired", "challenge or token is expired or unknown", false)
}

func revokedError() error {
	return protocol.NewError("auth.revoked", "device is revoked", false)
}

func rateLimitedError() error {
	return protocol.NewError("auth.rate_limited", "too many authentication attempts", true)
}

func internalRandomError() error {
	return protocol.NewError("internal", "auth: secure random source failed", true)
}

// operationLoadError 把加载/校验失败映射为 unavailable，同时保留原始错误以支持
// errors.Is/errors.As 检查（HTTP 适配层只取 *protocol.Error 的通用 message）。
func operationLoadError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", protocol.NewError("unavailable", "auth: device store is unavailable", true), err)
}

// operationStoreError 同上，用于 SaveDevices 失败；原始错误可能含底层细节，
// 但不会包含配对码/nonce/token（这些值从不传给 Store）。
func operationStoreError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", protocol.NewError("unavailable", "auth: device store is unavailable", true), err)
}
