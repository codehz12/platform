package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"platform/internal/session"
)

// StateV1 is the P0 state.json shape needed only by the one-time P1 migration.
// It deliberately exists beside (not inside) internal/session: P1's runtime
// Session type always means schemaVersion 2.
type StateV1 struct {
	SchemaVersion int `json:"schemaVersion"`
	Session       struct {
		ID            string `json:"sessionId"`
		WorkspaceRoot string `json:"workspaceRoot"`
		CreatedAtMs   int64  `json:"createdAtMs"`
		SchemaVersion int    `json:"schemaVersion"`
	} `json:"session"`
}

// readStateBytes reads raw state.json bytes with regular-file safety rules.
// Missing state directory/file is wrapped with session.ErrStateNotFound so
// callers can distinguish first start from corruption. No writes occur.
func (s *Store) readStateBytes(operation, label string) ([]byte, error) {
	stateDir, err := s.stateDirPath()
	if err != nil {
		return nil, err
	}
	if err := checkExistingDir(stateDir, "state directory"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("store: %s: %w", operation, session.ErrStateNotFound)
		}
		return nil, fmt.Errorf("store: %s: %w", operation, err)
	}
	raw, err := readRegularFile(filepath.Join(stateDir, "state.json"), label)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("store: %s: %w", operation, session.ErrStateNotFound)
		}
		return nil, fmt.Errorf("store: %s: %w", operation, err)
	}
	return raw, nil
}

// readStateRaw is readStateBytes plus UTF-8 validation for parsed helpers.
func (s *Store) readStateRaw(operation, label string) ([]byte, error) {
	raw, err := s.readStateBytes(operation, label)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("store: %s: state file is not valid UTF-8", operation)
	}
	return raw, nil
}

// StateVersion returns the top-level schemaVersion of state.json without
// validating the rest of the document or writing anything. A missing state
// directory/file returns an error wrapping session.ErrStateNotFound; read,
// UTF-8 and JSON errors are returned explicitly.
func (s *Store) StateVersion() (int, error) {
	raw, err := s.readStateRaw("state version", "state file")
	if err != nil {
		return 0, err
	}
	var header struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return 0, fmt.Errorf("store: state version: invalid JSON: %v", err)
	}
	return header.SchemaVersion, nil
}

// LoadStateV1 parses and validates a P0 state.json (schemaVersion 1) for
// migration. It requires both schema versions to be 1, a non-empty sessionId,
// positive createdAtMs, and an existing directory workspaceRoot that is clean,
// absolute and contains no NUL. No files are created, modified or removed;
// missing state file/dir wraps session.ErrStateNotFound, while corrupt state
// or an invalid/missing workspaceRoot is a clear non-NotFound error.
func (s *Store) LoadStateV1() (StateV1, error) {
	raw, err := s.readStateRaw("load state v1", "state file")
	if err != nil {
		return StateV1{}, err
	}
	var v1 StateV1
	if err := json.Unmarshal(raw, &v1); err != nil {
		return StateV1{}, fmt.Errorf("store: load state v1: invalid JSON: %v", err)
	}
	if v1.SchemaVersion != 1 {
		return StateV1{}, fmt.Errorf("store: load state v1: unsupported state schemaVersion %d (want 1)", v1.SchemaVersion)
	}
	if v1.Session.SchemaVersion != 1 {
		return StateV1{}, fmt.Errorf("store: load state v1: session schemaVersion %d does not match state schemaVersion 1", v1.Session.SchemaVersion)
	}
	if strings.TrimSpace(v1.Session.ID) == "" {
		return StateV1{}, errors.New("store: load state v1: sessionId is required")
	}
	if v1.Session.CreatedAtMs <= 0 {
		return StateV1{}, fmt.Errorf("store: load state v1: createdAtMs must be positive, got %d", v1.Session.CreatedAtMs)
	}
	root := v1.Session.WorkspaceRoot
	if strings.ContainsRune(root, '\x00') {
		return StateV1{}, errors.New("store: load state v1: workspaceRoot must not contain a NUL byte")
	}
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return StateV1{}, fmt.Errorf("store: load state v1: workspaceRoot must be an absolute path, got %q", root)
	}
	if filepath.Clean(root) != root {
		return StateV1{}, fmt.Errorf("store: load state v1: workspaceRoot must be a clean path, got %q", root)
	}
	info, err := os.Stat(root)
	if err != nil {
		return StateV1{}, fmt.Errorf("store: load state v1: workspaceRoot cannot be accessed: %w", ioCause(err))
	}
	if !info.IsDir() {
		return StateV1{}, fmt.Errorf("store: load state v1: workspaceRoot is not a directory: %s", root)
	}
	return v1, nil
}

// BackupStateV1 copies the exact raw bytes of state.json to a new 0600,
// exclusively created file named
// <stateDir>/state.json.v1.bak.<UTC yyyymmddThhmmssZ> (with .1, .2 ... on
// timestamp collision). Callers validating a P0 state must have used
// LoadStateV1 first; this helper is intentionally a byte-exact backup only.
// The original state.json is never opened for writing, existing backups are
// never replaced, and an incomplete backup is removed on failure. It returns
// the backup path on success.
func (s *Store) BackupStateV1(now time.Time) (string, error) {
	raw, err := s.readStateBytes("backup state v1", "state file")
	if err != nil {
		return "", err
	}
	stateDir, err := s.stateDirPath()
	if err != nil {
		return "", err
	}
	stamp := now.UTC().Format("20060102T150405Z")
	base := filepath.Join(stateDir, "state.json.v1.bak."+stamp)
	for i := 0; i < 1000; i++ {
		target := base
		if i > 0 {
			target = fmt.Sprintf("%s.%d", base, i)
		}
		written, err := writeNewBackupExclusive(target, raw)
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return "", fmt.Errorf("store: backup state v1: %w", err)
		}
		if err := syncDir(stateDir); err != nil {
			_ = os.Remove(written)
			return "", fmt.Errorf("store: backup state v1: %w", err)
		}
		return written, nil
	}
	return "", errors.New("store: backup state v1: no unique backup path available")
}

// writeNewBackupExclusive creates target with O_EXCL, writes all bytes, fsyncs
// and chmods 0600. It never overwrites an existing path; a failure after
// creation removes only the newly created partial file. Returns the created
// path (same as target) or fs.ErrExist if any filesystem entry already exists.
func writeNewBackupExclusive(target string, data []byte) (string, error) {
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return target, fs.ErrExist
		}
		return target, fmt.Errorf("create backup file: %w", ioCause(err))
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(target)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return target, fmt.Errorf("set backup permissions: %w", ioCause(err))
	}
	for len(data) > 0 {
		n, werr := f.Write(data)
		if werr != nil {
			_ = f.Close()
			return target, fmt.Errorf("write backup: %w", ioCause(werr))
		}
		data = data[n:]
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return target, fmt.Errorf("sync backup: %w", ioCause(err))
	}
	if err := f.Close(); err != nil {
		return target, fmt.Errorf("close backup: %w", ioCause(err))
	}
	cleanup = false
	return target, nil
}
