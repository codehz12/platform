package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"platform/internal/session"
)

// validateState 校验 state.json（P1 schemaVersion 2）的完整持久化形态。
// 顶层与 session 内的 schemaVersion 都必须是 session.SchemaVersion；关键字段
// （sessionId、createdAtMs）必须合法；Session 不再含 workspaceRoot。
func validateState(state session.StateFile) error {
	if state.SchemaVersion != session.SchemaVersion {
		return fmt.Errorf("unsupported state schemaVersion %d (supported: %d)", state.SchemaVersion, session.SchemaVersion)
	}
	if state.Session.SchemaVersion != session.SchemaVersion {
		return fmt.Errorf("session schemaVersion %d does not match state schemaVersion %d (supported: %d)",
			state.Session.SchemaVersion, state.SchemaVersion, session.SchemaVersion)
	}
	return validateSessionFields(state.Session)
}

// validateSession 校验 Session 自身（包含其 schemaVersion）。
func validateSession(sess session.Session) error {
	if sess.SchemaVersion != session.SchemaVersion {
		return fmt.Errorf("unsupported session schemaVersion %d (supported: %d)", sess.SchemaVersion, session.SchemaVersion)
	}
	return validateSessionFields(sess)
}

// validateSessionFields 只校验业务关键字段，schemaVersion 由调用方校验。
func validateSessionFields(sess session.Session) error {
	if strings.TrimSpace(sess.ID) == "" {
		return errors.New("sessionId is required")
	}
	if sess.CreatedAtMs <= 0 {
		return errors.New("createdAtMs must be positive")
	}
	return nil
}

// LoadState 读取并解析 P1 <stateDir>/state.json（schemaVersion 2）。
//
// 文件不存在（或整个状态目录尚不存在）时返回包装了 session.ErrStateNotFound
// 的错误；读取失败、非 UTF-8、非法 JSON、未知/不一致 schemaVersion、缺失或
// 非法关键字段返回其它明确错误（不会返回 ErrStateNotFound）。本方法不创建、
// 不删除、不覆盖任何文件，损坏时保留现场由启动流程报告。
func (s *Store) LoadState() (session.StateFile, error) {
	stateDir, err := s.stateDirPath()
	if err != nil {
		return session.StateFile{}, err
	}
	if err := checkExistingDir(stateDir, "state directory"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return session.StateFile{}, fmt.Errorf("store: load state: %w", session.ErrStateNotFound)
		}
		return session.StateFile{}, fmt.Errorf("store: load state: %w", err)
	}

	raw, err := readRegularFile(filepath.Join(stateDir, "state.json"), "state file")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return session.StateFile{}, fmt.Errorf("store: load state: %w", session.ErrStateNotFound)
		}
		return session.StateFile{}, fmt.Errorf("store: load state: %w", err)
	}
	if !utf8.Valid(raw) {
		return session.StateFile{}, errors.New("store: load state: state file is not valid UTF-8")
	}

	var state session.StateFile
	if err := json.Unmarshal(raw, &state); err != nil {
		return session.StateFile{}, fmt.Errorf("store: load state: invalid JSON: %v", err)
	}
	if err := validateState(state); err != nil {
		return session.StateFile{}, fmt.Errorf("store: load state: %w", err)
	}
	return state, nil
}

// SaveState 校验并以原子方式写入 P1 <stateDir>/state.json（临时文件 0600 +
// fsync + rename + fsync 目录）。顶层与 session 的 schemaVersion 都必须等于
// session.SchemaVersion（2）；不合法时返回错误且不触碰旧文件。目录不存在时
// 创建为 0700；已存在时收紧为 0700。成功路径保留调用方传入的合法字段值。
func (s *Store) SaveState(state session.StateFile) error {
	stateDir, err := s.stateDirPath()
	if err != nil {
		return err
	}
	if err := validateState(state); err != nil {
		return fmt.Errorf("store: save state: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("store: save state: encode: %v", err)
	}
	data = append(data, '\n')

	if err := ensurePrivateDir(stateDir, "state directory"); err != nil {
		return fmt.Errorf("store: save state: %w", err)
	}
	if err := writeFileAtomic(stateDir, filepath.Join(stateDir, "state.json"), data, "state file"); err != nil {
		return fmt.Errorf("store: save state: %w", err)
	}
	return nil
}

// LoadSession 读取当前默认 Session（state.json 中的 session 字段）。
func (s *Store) LoadSession() (session.Session, error) {
	state, err := s.LoadState()
	if err != nil {
		return session.Session{}, err
	}
	return state.Session, nil
}

// SaveSession 保存默认 Session：校验 session schemaVersion 合法后，以
// 顶层 schemaVersion = session.SchemaVersion 构造 StateFile 并原子写入。
// P1 只接受 2；0/未知版本返回错误且不写文件。不用于从 P0 state 迁移
// （迁移由启动流程校验/备份后直接 SaveState）。
func (s *Store) SaveSession(sess session.Session) error {
	if sess.SchemaVersion != session.SchemaVersion {
		return fmt.Errorf("store: save session: unsupported session schemaVersion %d (supported: %d)",
			sess.SchemaVersion, session.SchemaVersion)
	}
	return s.SaveState(session.StateFile{
		SchemaVersion: sess.SchemaVersion,
		Session:       sess,
	})
}
