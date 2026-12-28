package pluginsettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"platform/internal/config"
)

// Store owns one plugin-settings overlay file and an immutable snapshot of the
// base config it was opened against. Update/Reset only replace or remove the
// overlay; the base snapshot is never mutated and config.toml is never edited.
type Store struct {
	mu      sync.Mutex
	path    string
	base    *config.Config
	overlay *Settings // nil when no overlay is active; otherwise full effective values
}

// Open loads path (if present) and applies its allowlisted fields to cfg. The
// base snapshot is cloned before any overlay is applied. A missing file is
// not created and is not an error; a corrupt, unknown-key or invalid overlay
// fails without modifying cfg. cfg may be nil, in which case Open fails.
func Open(path string, cfg *config.Config) (*Store, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", ErrInvalid)
	}
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: overlay path is required", ErrInvalid)
	}
	base := cloneConfig(cfg)
	s := &Store{path: path, base: base}

	data, present, err := readOverlayFile(path)
	if err != nil {
		return nil, err
	}
	if !present {
		return s, nil
	}
	overlay, err := parseOverlay(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	candidate := cloneConfig(base)
	applyOverlay(candidate, overlay)
	config.ApplyOptionalPlugins(candidate)
	if err := validateCandidate(candidate); err != nil {
		return nil, err
	}
	effective := settingsFromConfig(candidate)
	applySettings(cfg, effective)
	config.ApplyOptionalPlugins(cfg)
	s.overlay = &effective
	return s, nil
}

// Get returns the current effective settings (base plus overlay).
func (s *Store) Get() Settings {
	if s == nil {
		return Settings{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveLocked()
}

// Update validates settings against the base config, then atomically replaces
// the overlay. The full allowlisted object is required at the API boundary;
// on success the new effective settings are returned.
func (s *Store) Update(settings Settings) (Settings, error) {
	if s == nil {
		return Settings{}, fmt.Errorf("%w: store is nil", ErrUnavailable)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	candidate := cloneConfig(s.base)
	applySettings(candidate, settings)
	config.ApplyOptionalPlugins(candidate)
	if err := validateCandidate(candidate); err != nil {
		return Settings{}, err
	}
	if err := writeOverlayFile(s.path, settings); err != nil {
		return Settings{}, err
	}
	stored := cloneSettings(settings)
	s.overlay = &stored
	return s.effectiveLocked(), nil
}

// Reset removes the overlay so the base config.toml values are effective
// again. Removing a missing overlay is a successful no-op.
func (s *Store) Reset() (Settings, error) {
	if s == nil {
		return Settings{}, fmt.Errorf("%w: store is nil", ErrUnavailable)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Settings{}, fmt.Errorf("%w: remove overlay: %v", ErrUnavailable, ioCause(err))
	}
	s.overlay = nil
	return s.effectiveLocked(), nil
}

func (s *Store) effectiveLocked() Settings {
	if s.overlay != nil {
		return cloneSettings(*s.overlay)
	}
	return settingsFromConfig(s.base)
}

// validateCandidate performs the allowlisted field checks that can be stated
// without echoing values, then reuses config.Config.Validate for all existing
// global/path/source invariants. Config validation errors are deliberately not
// repeated: they can contain configured paths, and this package must not
// surface values in errors, logs or audit.
func validateCandidate(candidate *config.Config) error {
	if candidate == nil {
		return fmt.Errorf("%w: nil config", ErrInvalid)
	}
	if err := validateAllowedFields(candidate); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	if err := candidate.Validate(); err != nil {
		return fmt.Errorf("%w: merged configuration is invalid", ErrInvalid)
	}
	return nil
}

func validateAllowedFields(cfg *config.Config) error {
	sources := cfg.HosttermSources
	if len(sources) == 0 {
		return errors.New("hostterm.sources must contain at least one of tmux, screen")
	}
	for _, source := range sources {
		if source != "tmux" && source != "screen" {
			return errors.New("hostterm.sources may only contain tmux and screen")
		}
	}
	if cfg.CodeServerWorkspace != "" {
		if err := checkDirectoryPath(cfg.CodeServerWorkspace); err != nil {
			return fmt.Errorf("codeServer.workspace %s", err)
		}
	}
	if cfg.CodeServerSyncProfile && cfg.CodeServerProfileSource == "" {
		return errors.New("codeServer.profileSource is required when codeServer.syncProfile is true")
	}
	if cfg.CodeServerProfileSource != "" {
		if err := checkDirectoryPath(cfg.CodeServerProfileSource); err != nil {
			return fmt.Errorf("codeServer.profileSource %s", err)
		}
	}
	if cfg.CodeServerSyncExtensions && cfg.CodeServerExtensionsSource == "" {
		return errors.New("codeServer.extensionsSource is required when codeServer.syncExtensions is true")
	}
	if cfg.CodeServerExtensionsSource != "" {
		if err := checkDirectoryPath(cfg.CodeServerExtensionsSource); err != nil {
			return fmt.Errorf("codeServer.extensionsSource %s", err)
		}
	}
	return nil
}

func checkDirectoryPath(path string) error {
	switch {
	case strings.ContainsRune(path, 0):
		return errors.New("must not contain a NUL byte")
	case !filepath.IsAbs(path):
		return errors.New("must be an absolute path")
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return errors.New("must be an existing absolute directory")
	}
	return nil
}

// overlaySettings mirrors the on-disk overlay. Every field is optional: a
// hand-written partial overlay only overrides the fields it names. API
// updates always write the full allowlisted object.
type overlaySettings struct {
	Hostterm   *overlayHostterm   `json:"hostterm"`
	CodeServer *overlayCodeServer `json:"codeServer"`
}

type overlayHostterm struct {
	Enabled *bool     `json:"enabled"`
	Sources *[]string `json:"sources"`
}

type overlayCodeServer struct {
	Workspace        *string `json:"workspace"`
	SyncProfile      *bool   `json:"syncProfile"`
	ProfileSource    *string `json:"profileSource"`
	SyncExtensions   *bool   `json:"syncExtensions"`
	ExtensionsSource *string `json:"extensionsSource"`
}

func parseOverlay(data []byte) (*overlaySettings, error) {
	top, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	for key := range top {
		if key != "hostterm" && key != "codeServer" {
			return nil, errors.New("overlay contains an unknown field")
		}
	}
	out := &overlaySettings{}
	if raw, ok := top["hostterm"]; ok {
		fields, err := decodeObject(raw)
		if err != nil {
			return nil, errors.New("hostterm must be an object")
		}
		for key := range fields {
			if key != "enabled" && key != "sources" {
				return nil, errors.New("hostterm contains an unknown field")
			}
		}
		item := &overlayHostterm{}
		if raw, ok := fields["enabled"]; ok {
			v, err := decodeBool(raw)
			if err != nil {
				return nil, errors.New("hostterm.enabled must be a boolean")
			}
			item.Enabled = &v
		}
		if raw, ok := fields["sources"]; ok {
			v, err := decodeStringSlice(raw)
			if err != nil {
				return nil, errors.New("hostterm.sources must be an array of strings")
			}
			item.Sources = &v
		}
		out.Hostterm = item
	}
	if raw, ok := top["codeServer"]; ok {
		fields, err := decodeObject(raw)
		if err != nil {
			return nil, errors.New("codeServer must be an object")
		}
		for key := range fields {
			switch key {
			case "workspace", "syncProfile", "profileSource", "syncExtensions", "extensionsSource":
			default:
				return nil, errors.New("codeServer contains an unknown field")
			}
		}
		item := &overlayCodeServer{}
		if raw, ok := fields["workspace"]; ok {
			v, err := decodeString(raw)
			if err != nil {
				return nil, errors.New("codeServer.workspace must be a string")
			}
			item.Workspace = &v
		}
		if raw, ok := fields["syncProfile"]; ok {
			v, err := decodeBool(raw)
			if err != nil {
				return nil, errors.New("codeServer.syncProfile must be a boolean")
			}
			item.SyncProfile = &v
		}
		if raw, ok := fields["profileSource"]; ok {
			v, err := decodeString(raw)
			if err != nil {
				return nil, errors.New("codeServer.profileSource must be a string")
			}
			item.ProfileSource = &v
		}
		if raw, ok := fields["syncExtensions"]; ok {
			v, err := decodeBool(raw)
			if err != nil {
				return nil, errors.New("codeServer.syncExtensions must be a boolean")
			}
			item.SyncExtensions = &v
		}
		if raw, ok := fields["extensionsSource"]; ok {
			v, err := decodeString(raw)
			if err != nil {
				return nil, errors.New("codeServer.extensionsSource must be a string")
			}
			item.ExtensionsSource = &v
		}
		out.CodeServer = item
	}
	return out, nil
}

func applyOverlay(cfg *config.Config, overlay *overlaySettings) {
	if cfg == nil || overlay == nil {
		return
	}
	if h := overlay.Hostterm; h != nil {
		if h.Enabled != nil {
			cfg.HosttermEnabled = *h.Enabled
		}
		if h.Sources != nil {
			cfg.HosttermSources = append([]string(nil), (*h.Sources)...)
		}
	}
	if c := overlay.CodeServer; c != nil {
		if c.Workspace != nil {
			cfg.CodeServerWorkspace = *c.Workspace
		}
		if c.SyncProfile != nil {
			cfg.CodeServerSyncProfile = *c.SyncProfile
		}
		if c.ProfileSource != nil {
			cfg.CodeServerProfileSource = *c.ProfileSource
		}
		if c.SyncExtensions != nil {
			cfg.CodeServerSyncExtensions = *c.SyncExtensions
		}
		if c.ExtensionsSource != nil {
			cfg.CodeServerExtensionsSource = *c.ExtensionsSource
		}
	}
}

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("must be an object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("must be an object")
	}
	return m, nil
}

func decodeBool(raw json.RawMessage) (bool, error) {
	if isJSONNull(raw) {
		return false, errors.New("must be a boolean")
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, errors.New("must be a boolean")
	}
	return v, nil
}

func decodeString(raw json.RawMessage) (string, error) {
	if isJSONNull(raw) {
		return "", errors.New("must be a string")
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", errors.New("must be a string")
	}
	return v, nil
}

func decodeStringSlice(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("must be an array")
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.New("must be an array of strings")
	}
	if v == nil {
		v = []string{}
	}
	return v, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func readOverlayFile(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, false, fmt.Errorf("%w: overlay is a symlink", ErrUnavailable)
		}
		if !info.Mode().IsRegular() {
			return nil, false, fmt.Errorf("%w: overlay is not a regular file", ErrUnavailable)
		}
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w: cannot inspect overlay: %v", ErrUnavailable, ioCause(err))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: cannot read overlay: %v", ErrUnavailable, ioCause(err))
	}
	return data, true, nil
}

func writeOverlayFile(path string, settings Settings) error {
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: encode overlay: %v", ErrInvalid, err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	f, err := os.CreateTemp(dir, ".plugin-settings-*.tmp")
	if err != nil {
		return fmt.Errorf("%w: create temporary overlay: %v", ErrUnavailable, ioCause(err))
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
		return fmt.Errorf("%w: set overlay permissions: %v", ErrUnavailable, ioCause(err))
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("%w: write overlay: %v", ErrUnavailable, ioCause(err))
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("%w: sync overlay: %v", ErrUnavailable, ioCause(err))
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%w: close overlay: %v", ErrUnavailable, ioCause(err))
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("%w: replace overlay: %v", ErrUnavailable, ioCause(err))
	}
	cleanup = false
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("%w: sync overlay directory: %v", ErrUnavailable, ioCause(err))
	}
	return nil
}

func ensurePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("overlay directory is a symlink")
		}
		if !info.IsDir() {
			return errors.New("overlay directory is not a directory")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("set overlay directory permissions: %v", ioCause(err))
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create overlay directory: %v", ioCause(err))
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("set overlay directory permissions: %v", ioCause(err))
		}
		return nil
	default:
		return fmt.Errorf("inspect overlay directory: %v", ioCause(err))
	}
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

// ioCause removes *os.PathError wrappers (and therefore host paths) while
// preserving the underlying cause for diagnostics.
func ioCause(err error) error {
	if err == nil {
		return nil
	}
	var pe *os.PathError
	if errors.As(err, &pe) && pe != nil {
		return pe.Err
	}
	return err
}

func cloneConfig(c *config.Config) *config.Config {
	if c == nil {
		return nil
	}
	out := *c
	out.Workspaces = make([]config.WorkspaceSeed, len(c.Workspaces))
	for i, ws := range c.Workspaces {
		out.Workspaces[i] = ws
		out.Workspaces[i].Scopes = append([]string(nil), ws.Scopes...)
	}
	out.PluginRepos = make([]config.PluginRepo, len(c.PluginRepos))
	for i, repo := range c.PluginRepos {
		out.PluginRepos[i] = repo
		out.PluginRepos[i].PublicKeys = append([]string(nil), repo.PublicKeys...)
	}
	out.HosttermSources = append([]string(nil), c.HosttermSources...)
	out.Plugins = make(map[string]config.PluginSpec, len(c.Plugins))
	for id, spec := range c.Plugins {
		spec.Args = append([]string(nil), spec.Args...)
		spec.Capabilities = append([]string(nil), spec.Capabilities...)
		spec.HostAPI = append([]string(nil), spec.HostAPI...)
		out.Plugins[id] = spec
	}
	return &out
}
