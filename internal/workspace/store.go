package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// NewLegacyRegistry builds the initial P1 registry used for P0→P1 migration
// or first startup:
//
//   - a non-empty legacyRoot becomes ws-legacy first (label "Workspace" when
//     legacyLabel is empty/blank, full P0 scopes, enabled, Legacy=true);
//   - config seeds are added in order with scopes defaulting to ["fs.read"];
//   - the default workspace is ws-legacy when present, else the first seed, else "";
//   - initial builtin plugin grants are workspace.scopes ∩ plugin scope sets;
//   - revision starts at 1.
//
// It validates structure (IDs, roots, labels, scopes, duplicates, default)
// but does not require hostRoot directories to exist on disk; the caller
// performs the migration-time existence check before writing anything.
func NewLegacyRegistry(legacyRoot, legacyLabel string, seeds []Seed, nowMs int64) (*Registry, error) {
	if nowMs <= 0 {
		return nil, errors.New("workspace: nowMs must be positive")
	}
	workspaces := make([]Workspace, 0, len(seeds)+1)
	legacyPresent := legacyRoot != ""
	if legacyPresent {
		label := legacyLabel
		if strings.TrimSpace(label) == "" {
			label = "Workspace"
		}
		workspaces = append(workspaces, Workspace{
			ID:          LegacyWorkspaceID,
			Label:       label,
			HostRoot:    filepath.Clean(legacyRoot),
			Scopes:      append([]string(nil), canonicalScopes...),
			Enabled:     true,
			Legacy:      true,
			CreatedAtMs: nowMs,
			UpdatedAtMs: nowMs,
		})
	}
	for _, seed := range seeds {
		scopes := seed.Scopes
		if len(scopes) == 0 {
			scopes = []string{ScopeFSRead}
		} else {
			scopes = append([]string(nil), scopes...)
		}
		workspaces = append(workspaces, Workspace{
			ID:          seed.ID,
			Label:       seed.Label,
			HostRoot:    cleanSeedRoot(seed.Root),
			Scopes:      scopes,
			Enabled:     true,
			CreatedAtMs: nowMs,
			UpdatedAtMs: nowMs,
		})
	}

	reg := &Registry{
		SchemaVersion:      SchemaVersion,
		Revision:           1,
		DefaultWorkspaceID: "",
		Workspaces:         workspaces,
		PluginGrants:       map[string]map[string][]string{"fs": {}, "pty": {}},
	}
	if legacyPresent {
		reg.DefaultWorkspaceID = LegacyWorkspaceID
	} else if len(workspaces) > 0 {
		reg.DefaultWorkspaceID = workspaces[0].ID
	}
	for _, ws := range workspaces {
		if fsScopes := intersectCanonical(ws.Scopes, fsPluginScopes); len(fsScopes) > 0 {
			reg.PluginGrants["fs"][ws.ID] = fsScopes
		}
		if ptyScopes := intersectCanonical(ws.Scopes, ptyPluginScopes); len(ptyScopes) > 0 {
			reg.PluginGrants["pty"][ws.ID] = ptyScopes
		}
	}
	if err := reg.Validate(); err != nil {
		return nil, fmt.Errorf("workspace: invalid initial registry: %w", err)
	}
	return reg, nil
}

func cleanSeedRoot(root string) string {
	if root == "" || strings.ContainsRune(root, '\x00') {
		return root
	}
	return filepath.Clean(root)
}

// Load reads and validates <stateDir>/workspaces.json. A missing file returns
// an error satisfying errors.Is(err, ErrNotFound); corrupt JSON, invalid
// UTF-8, unknown schema and structural validation failures return other
// explicit errors while leaving the file untouched.
func Load(path string) (*Registry, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("workspace: load registry: path is empty")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, path)
		}
		return nil, fmt.Errorf("workspace: load registry: %w", ioCause(err))
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("workspace: load registry: file is not valid UTF-8")
	}
	var reg Registry
	if err := json.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("workspace: load registry: invalid JSON: %v", err)
	}
	if err := reg.Validate(); err != nil {
		return nil, fmt.Errorf("workspace: load registry: %w", err)
	}
	return &reg, nil
}

// Save validates reg and atomically replaces path with its indented JSON
// document (same-directory temp file 0600 + fsync + rename + directory fsync).
// The input registry is never mutated. On any failure the previous file is
// preserved. The parent directory is created with mode 0700 only when absent.
func Save(path string, reg *Registry) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("workspace: save registry: path is empty")
	}
	if err := reg.Validate(); err != nil {
		return fmt.Errorf("workspace: save registry: %w", err)
	}
	cleanPath := filepath.Clean(path)
	encoded := reg.Clone()
	if encoded.Workspaces == nil {
		encoded.Workspaces = []Workspace{}
	}
	if encoded.PluginGrants == nil {
		encoded.PluginGrants = map[string]map[string][]string{}
	}
	data, err := json.MarshalIndent(encoded, "", "  ")
	if err != nil {
		return fmt.Errorf("workspace: save registry: encode: %v", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(cleanPath)
	if err := ensureRegistryDir(dir); err != nil {
		return fmt.Errorf("workspace: save registry: %w", err)
	}
	if err := writeFileAtomic(dir, cleanPath, data); err != nil {
		return fmt.Errorf("workspace: save registry: %w", err)
	}
	return nil
}

func ensureRegistryDir(dir string) error {
	info, err := os.Lstat(dir)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("registry parent is a symlink")
		}
		if !info.IsDir() {
			return errors.New("registry parent is not a directory")
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create registry parent: %w", ioCause(err))
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("set registry parent permissions: %w", ioCause(err))
		}
		return nil
	default:
		return fmt.Errorf("inspect registry parent: %w", ioCause(err))
	}
}

func writeFileAtomic(dir, target string, data []byte) error {
	f, err := os.CreateTemp(dir, "."+filepath.Base(target)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", ioCause(err))
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("set temporary file permissions: %w", ioCause(err))
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temporary file: %w", ioCause(err))
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temporary file: %w", ioCause(err))
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", ioCause(err))
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("replace registry: %w", ioCause(err))
	}
	cleanup = false
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync registry directory: %w", err)
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return ioCause(err)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return ioCause(syncErr)
	}
	if closeErr != nil {
		return ioCause(closeErr)
	}
	return nil
}

// ioCause strips *os.PathError wrappers so error messages don't echo host
// state paths unnecessarily.
func ioCause(err error) error {
	if err == nil {
		return nil
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	var se *os.SyscallError
	if errors.As(err, &se) {
		return se.Err
	}
	return err
}
