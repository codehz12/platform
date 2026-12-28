// Package session 定义默认 Session 的类型、持久化状态契约与 Manager。
//
// 字段与 JSON 标签见 design/server/storage.md、design/server/session.md（P1
// schemaVersion 2）。默认 Session 只在服务端启动时加载或创建一次，之后不可变，
// 内核只读共享。工作区注册表在独立 workspaces.json 中，不属于 Session。
//
// 本包只依赖标准库，不导入 internal/store 或其它 internal 包。state.json 的
// 实际读写（原子替换、JSON 解析、ErrStateNotFound 的识别）由 Store 实现负责；
// 跨文件一致性（state.json 存在而 devices.json 缺失等）由启动流程负责。
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// SchemaVersion 是 P1 state.json 的持久化格式版本。
const SchemaVersion = 2

// ErrStateNotFound 表示 state.json 尚不存在（仅用于区分首次启动与损坏）。
// 由 internal/store 的 LoadState 返回；上层不得据此静默重建已有状态。
var ErrStateNotFound = errors.New("session: state file not found")

// Session 是平台级工作会话（P1 仍只有默认 Session，不是登录会话/聊天对话）。
//
// SchemaVersion 是持久化格式版本；StateFile 顶层与 Session 内各带一份，
// 这是冻结契约；加载时必须保证两者都是 SchemaVersion 且一致。
// P1 的 Session 不再保存 workspaceRoot。
type Session struct {
	ID            string `json:"sessionId"`
	CreatedAtMs   int64  `json:"createdAtMs"`
	SchemaVersion int    `json:"schemaVersion"`
}

// StateFile 是 state.json 的顶层结构（design/server/storage.md）。
type StateFile struct {
	SchemaVersion int     `json:"schemaVersion"`
	Session       Session `json:"session"`
}

// Store 是 Session 的持久化入口；由 internal/store 实现。
//
// 读取失败/文件损坏/未知 schemaVersion 时必须返回明确错误，不得静默重建。
// 写入必须由实现方保证原子替换。
type Store interface {
	LoadState() (StateFile, error)
	SaveState(StateFile) error
}

// Manager 持有默认 Session 的只读快照。
//
// LoadOrCreate 在互斥锁内完成一次加载或创建，成功后缓存快照；之后的
// LoadOrCreate 直接返回缓存（不再读盘），Current 可在任意 goroutine 中
// 并发读取。Session 是值类型，返回的是副本，调用方无法修改缓存。
type Manager struct {
	mu      sync.RWMutex
	store   Store
	current Session
	loaded  bool
}

// NewManager 构造默认 Session 管理器。P1 的 Manager 不再持有工作区根；
// 工作区 registry 由独立服务管理。
func NewManager(store Store) *Manager {
	return &Manager{store: store}
}

// LoadOrCreate 加载 state.json 中的默认 Session；仅当 Store.LoadState 返回
// ErrStateNotFound（首次启动且没有 state.json）时创建并保存默认 Session。
//
// 已有 state 时必须通过校验：顶层/内层 schemaVersion 均为 SchemaVersion 且
// 一致、sessionId 非空（去空白后）、createdAtMs 为正。任何损坏/不一致/未知
// 版本都返回明确错误，且绝不调用 SaveState 覆盖现场。SaveState 失败时错误
// 原样传播且不缓存快照。
//
// ctx 在入口和取得锁后检查；一旦取消即返回 ctx.Err()。Store 接口没有 ctx，
// 因此已开始的磁盘读写不会被中断。
func (m *Manager) LoadOrCreate(ctx context.Context) (Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Session{}, err
	}
	if m == nil {
		return Session{}, errors.New("session: nil manager")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return Session{}, err
	}
	// 已成功加载/创建过：直接返回缓存快照，不重复读盘或写盘。
	if m.loaded {
		return m.current, nil
	}
	if m.store == nil {
		return Session{}, errors.New("session: store is nil")
	}

	state, err := m.store.LoadState()
	if err != nil {
		if !errors.Is(err, ErrStateNotFound) {
			return Session{}, fmt.Errorf("session: load state: %w", err)
		}
		return m.createLocked()
	}

	sess, err := validateLoadedState(state)
	if err != nil {
		return Session{}, err
	}
	// 校验通过后缓存只读快照并返回；已有 Session 不触发 SaveState。
	m.current = sess
	m.loaded = true
	return sess, nil
}

// Current 返回当前默认 Session 的只读快照；尚未成功加载时第二个返回值为 false。
func (m *Manager) Current() (Session, bool) {
	if m == nil {
		return Session{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.loaded {
		return Session{}, false
	}
	return m.current, true
}

// createLocked 在持有 m.mu 写锁时创建并保存默认 Session。
func (m *Manager) createLocked() (Session, error) {
	id, err := newSessionID()
	if err != nil {
		return Session{}, fmt.Errorf("session: generate sessionId: %w", err)
	}
	sess := Session{
		ID:            id,
		CreatedAtMs:   nowMs(),
		SchemaVersion: SchemaVersion,
	}
	state := StateFile{SchemaVersion: SchemaVersion, Session: sess}
	if err := m.store.SaveState(state); err != nil {
		// 不缓存：本次启动没有可用的持久 Session。
		return Session{}, fmt.Errorf("session: save new state: %w", err)
	}
	m.current = sess
	m.loaded = true
	return sess, nil
}

// validateLoadedState 校验从 state.json 加载的内容。校验失败时调用方必须
// 拒绝启动且不得写回 state.json。
func validateLoadedState(state StateFile) (Session, error) {
	if state.SchemaVersion != SchemaVersion {
		return Session{}, fmt.Errorf("session: unsupported state.json schemaVersion %d (want %d); refusing to load or overwrite", state.SchemaVersion, SchemaVersion)
	}
	sess := state.Session
	if sess.SchemaVersion != state.SchemaVersion {
		return Session{}, fmt.Errorf("session: state.json schemaVersion %d does not match session schemaVersion %d; refusing to load or overwrite", state.SchemaVersion, sess.SchemaVersion)
	}
	if strings.TrimSpace(sess.ID) == "" {
		return Session{}, errors.New("session: state.json sessionId is empty; refusing to load or overwrite")
	}
	if sess.CreatedAtMs <= 0 {
		return Session{}, fmt.Errorf("session: state.json createdAtMs must be positive, got %d", sess.CreatedAtMs)
	}
	return sess, nil
}

// newSessionID 生成不可猜测的 sessionId：s- 加 128 位 crypto/rand 十六进制。
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "s-" + hex.EncodeToString(b[:]), nil
}

// nowMs 返回当前 Unix 毫秒时间（测试只断言非零与时间范围）。
func nowMs() int64 {
	return time.Now().UnixMilli()
}
