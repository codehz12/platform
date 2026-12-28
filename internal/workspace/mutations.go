package workspace

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// WorkspaceUpdate describes a partial update. Nil fields are left unchanged.
// HostRoot is accepted only by the local admin plane; remote admin handlers
// must reject it before calling this package.
type WorkspaceUpdate struct {
	Label    *string
	Scopes   *[]string
	Enabled  *bool
	HostRoot *string
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func conflictf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, args...))
}

func notFoundf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrWorkspaceNotFound, fmt.Sprintf(format, args...))
}

func validateMutationRegistry(reg *Registry) error {
	if reg == nil {
		return invalidf("registry is nil")
	}
	if err := reg.Validate(); err != nil {
		return invalidf("registry is invalid: %v", err)
	}
	return nil
}

func normalizeMutationLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if label == "" {
		return "", invalidf("label must be non-empty")
	}
	if !utf8.ValidString(label) {
		return "", invalidf("label must be valid UTF-8")
	}
	if utf8.RuneCountInString(label) > maxLabelRunes {
		return "", invalidf("label is too long (max %d runes)", maxLabelRunes)
	}
	return label, nil
}

// normalizeMutationRoot normalizes an absolute host path (trailing slash,
// duplicate separators and "." segments are canonicalized) and verifies that
// it is currently an openable directory. The returned path is clean and is
// what gets persisted; no host path is included in error messages.
func normalizeMutationRoot(raw string) (string, error) {
	if raw == "" {
		return "", invalidf("workspace root must not be empty")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", invalidf("workspace root must not contain a NUL byte")
	}
	if !filepath.IsAbs(raw) {
		return "", invalidf("workspace root must be an absolute path")
	}
	clean := filepath.Clean(raw)
	if state := ProbeState(clean); state != StateAvailable {
		return "", invalidf("workspace root is not available (state=%s)", state)
	}
	return clean, nil
}

// normalizeMutationScopes validates known scopes and rejects duplicates, then
// returns them in canonical scope order. An empty/nil input returns a non-nil
// empty slice.
func normalizeMutationScopes(scopes []string) ([]string, error) {
	seen := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		if !knownScopes[scope] {
			return nil, invalidf("scopes contain unknown scope %q", scope)
		}
		if seen[scope] {
			return nil, invalidf("scopes contain duplicate scope %q", scope)
		}
		seen[scope] = true
	}
	out := make([]string, 0, len(scopes))
	for _, scope := range canonicalScopes {
		if seen[scope] {
			out = append(out, scope)
		}
	}
	return out, nil
}

func findWorkspaceIndex(reg *Registry, workspaceID string) int {
	if reg == nil {
		return -1
	}
	for i := range reg.Workspaces {
		if reg.Workspaces[i].ID == workspaceID {
			return i
		}
	}
	return -1
}

func hasEnabledWorkspace(reg *Registry) bool {
	if reg == nil {
		return false
	}
	for i := range reg.Workspaces {
		if reg.Workspaces[i].Enabled {
			return true
		}
	}
	return false
}

func enabledWorkspaceCountExcept(reg *Registry, exclude int) int {
	count := 0
	if reg == nil {
		return 0
	}
	for i := range reg.Workspaces {
		if i != exclude && reg.Workspaces[i].Enabled {
			count++
		}
	}
	return count
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func ensureGrantMap(reg *Registry, pluginID string) {
	if reg.PluginGrants == nil {
		reg.PluginGrants = make(map[string]map[string][]string)
	}
	if reg.PluginGrants[pluginID] == nil {
		reg.PluginGrants[pluginID] = make(map[string][]string)
	}
}

// CreateWorkspace adds an enabled workspace and initializes its fs/pty plugin
// grants from the workspace scopes (the same intersection rule as
// NewLegacyRegistry). The registry input is never mutated; the returned
// registry is a deep clone with revision+1.
//
// If the input registry has no enabled workspace, the new workspace becomes
// the default. A root path is normalized with filepath.Clean, must currently
// be openable as an os.Root, and must not duplicate another workspace's root.
func CreateWorkspace(reg *Registry, seed Seed, nowMs int64) (*Registry, error) {
	if nowMs <= 0 {
		return nil, invalidf("nowMs must be positive")
	}
	if err := validateMutationRegistry(reg); err != nil {
		return nil, err
	}
	if !workspaceIDPattern.MatchString(seed.ID) {
		return nil, invalidf("workspaceId is invalid")
	}
	if findWorkspaceIndex(reg, seed.ID) >= 0 {
		return nil, conflictf("workspaceId %q already exists", seed.ID)
	}
	label, err := normalizeMutationLabel(seed.Label)
	if err != nil {
		return nil, err
	}
	root, err := normalizeMutationRoot(seed.Root)
	if err != nil {
		return nil, err
	}
	for i := range reg.Workspaces {
		if reg.Workspaces[i].HostRoot == root {
			return nil, conflictf("workspace root duplicates workspace %q", reg.Workspaces[i].ID)
		}
	}

	var scopes []string
	if len(seed.Scopes) == 0 {
		scopes = []string{ScopeFSRead}
	} else {
		scopes, err = normalizeMutationScopes(seed.Scopes)
		if err != nil {
			return nil, err
		}
	}

	out := reg.Clone()
	ws := Workspace{
		ID:          seed.ID,
		Label:       label,
		HostRoot:    root,
		Scopes:      append([]string(nil), scopes...),
		Enabled:     true,
		Legacy:      false,
		CreatedAtMs: nowMs,
		UpdatedAtMs: nowMs,
	}
	out.Workspaces = append(out.Workspaces, ws)
	if !hasEnabledWorkspace(reg) {
		out.DefaultWorkspaceID = ws.ID
	}

	ensureGrantMap(out, "fs")
	ensureGrantMap(out, "pty")
	if fsScopes := intersectCanonical(scopes, fsPluginScopes); len(fsScopes) > 0 {
		out.PluginGrants["fs"][ws.ID] = fsScopes
	}
	if ptyScopes := intersectCanonical(scopes, ptyPluginScopes); len(ptyScopes) > 0 {
		out.PluginGrants["pty"][ws.ID] = ptyScopes
	}

	out.Revision = reg.Revision + 1
	if err := out.Validate(); err != nil {
		return nil, invalidf("resulting registry is invalid: %v", err)
	}
	return out, nil
}

// UpdateWorkspace applies a partial update to an existing workspace. Unknown
// workspaceId returns ErrWorkspaceNotFound; a call with no update fields
// returns ErrInvalid. Grants are deliberately left unchanged (effective scope
// is always workspace.scopes ∩ grant).
//
// Disabling the default workspace while another enabled workspace exists is
// rejected with ErrConflict (an admin must move the default first). Disabling
// the only enabled default is allowed and clears defaultWorkspaceId; enabling
// a workspace when no enabled workspace existed makes it the default.
// UpdatedAtMs changes only when a stored field actually changed, while every
// successful update call commits revision+1.
func UpdateWorkspace(reg *Registry, workspaceID string, update WorkspaceUpdate, nowMs int64) (*Registry, error) {
	if nowMs <= 0 {
		return nil, invalidf("nowMs must be positive")
	}
	if err := validateMutationRegistry(reg); err != nil {
		return nil, err
	}
	idx := findWorkspaceIndex(reg, workspaceID)
	if idx < 0 {
		return nil, notFoundf("workspace %q does not exist", workspaceID)
	}
	if update.Label == nil && update.Scopes == nil && update.Enabled == nil && update.HostRoot == nil {
		return nil, invalidf("at least one update field is required")
	}

	out := reg.Clone()
	target := &out.Workspaces[idx]
	changed := false

	if update.Label != nil {
		label, err := normalizeMutationLabel(*update.Label)
		if err != nil {
			return nil, err
		}
		if label != target.Label {
			target.Label = label
			changed = true
		}
	}
	if update.Scopes != nil {
		scopes, err := normalizeMutationScopes(*update.Scopes)
		if err != nil {
			return nil, err
		}
		if !stringSlicesEqual(scopes, target.Scopes) {
			target.Scopes = scopes
			changed = true
		}
	}
	if update.HostRoot != nil {
		root, err := normalizeMutationRoot(*update.HostRoot)
		if err != nil {
			return nil, err
		}
		for i := range out.Workspaces {
			if i != idx && out.Workspaces[i].HostRoot == root {
				return nil, conflictf("workspace root duplicates workspace %q", out.Workspaces[i].ID)
			}
		}
		if root != target.HostRoot {
			target.HostRoot = root
			changed = true
		}
	}

	oldEnabled := target.Enabled
	if update.Enabled != nil && *update.Enabled != oldEnabled {
		target.Enabled = *update.Enabled
		changed = true
	}
	if target.Enabled != oldEnabled {
		if !target.Enabled {
			if out.DefaultWorkspaceID == target.ID {
				if enabledWorkspaceCountExcept(out, idx) > 0 {
					return nil, conflictf("cannot disable the default workspace while another enabled workspace exists")
				}
				out.DefaultWorkspaceID = ""
			}
		} else if out.DefaultWorkspaceID == "" {
			// Enabling is the only way back from an all-disabled registry;
			// the invariant requires default to name an enabled workspace.
			out.DefaultWorkspaceID = target.ID
		}
	}

	if changed {
		target.UpdatedAtMs = nowMs
	}
	// Every successful mutation call commits a registry revision; the
	// updatedAt timestamp above still reflects only actual content changes.
	out.Revision = reg.Revision + 1
	if err := out.Validate(); err != nil {
		return nil, invalidf("resulting registry is invalid: %v", err)
	}
	return out, nil
}

// RemoveWorkspace removes a workspace and all pluginGrants entries that name
// it. Removing the default is rejected with ErrConflict while another enabled
// workspace exists; removing the only enabled default clears defaultWorkspaceId.
// The registry input is never mutated.
func RemoveWorkspace(reg *Registry, workspaceID string, nowMs int64) (*Registry, error) {
	if nowMs <= 0 {
		return nil, invalidf("nowMs must be positive")
	}
	if err := validateMutationRegistry(reg); err != nil {
		return nil, err
	}
	idx := findWorkspaceIndex(reg, workspaceID)
	if idx < 0 {
		return nil, notFoundf("workspace %q does not exist", workspaceID)
	}
	if reg.Workspaces[idx].ID == reg.DefaultWorkspaceID {
		if enabledWorkspaceCountExcept(reg, idx) > 0 {
			return nil, conflictf("cannot remove the default workspace while another enabled workspace exists")
		}
	}

	out := reg.Clone()
	if out.Workspaces[idx].ID == out.DefaultWorkspaceID {
		out.DefaultWorkspaceID = ""
	}
	copy(out.Workspaces[idx:], out.Workspaces[idx+1:])
	out.Workspaces = out.Workspaces[:len(out.Workspaces)-1]
	for _, byWorkspace := range out.PluginGrants {
		delete(byWorkspace, workspaceID)
	}
	out.Revision = reg.Revision + 1
	if err := out.Validate(); err != nil {
		return nil, invalidf("resulting registry is invalid: %v", err)
	}
	return out, nil
}

// SetDefaultWorkspace sets defaultWorkspaceId to an existing enabled workspace.
// Unknown workspace returns ErrWorkspaceNotFound; a disabled workspace returns
// ErrInvalid. Every successful call commits revision+1; timestamps are not
// changed. The registry input is never mutated.
func SetDefaultWorkspace(reg *Registry, workspaceID string, nowMs int64) (*Registry, error) {
	if nowMs <= 0 {
		return nil, invalidf("nowMs must be positive")
	}
	if err := validateMutationRegistry(reg); err != nil {
		return nil, err
	}
	idx := findWorkspaceIndex(reg, workspaceID)
	if idx < 0 {
		return nil, notFoundf("workspace %q does not exist", workspaceID)
	}
	if !reg.Workspaces[idx].Enabled {
		return nil, invalidf("default workspace must be enabled")
	}
	out := reg.Clone()
	out.DefaultWorkspaceID = workspaceID
	out.Revision = reg.Revision + 1
	if err := out.Validate(); err != nil {
		return nil, invalidf("resulting registry is invalid: %v", err)
	}
	return out, nil
}

// SetPluginGrants replaces pluginID's grant for workspaceID. pluginID must be
// non-empty (plugin registration is checked by AdminService, not here), the
// workspace must exist, and scopes must be known, duplicate-free, in the
// canonical order after normalization, and a subset of workspace.scopes. An
// empty grant is allowed. Unknown/duplicate/out-of-subset scopes return
// ErrInvalid. Every successful call commits revision+1; the registry input is
// never mutated.
func SetPluginGrants(reg *Registry, pluginID, workspaceID string, scopes []string, nowMs int64) (*Registry, error) {
	if nowMs <= 0 {
		return nil, invalidf("nowMs must be positive")
	}
	if err := validateMutationRegistry(reg); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pluginID) == "" {
		return nil, invalidf("pluginId must be non-empty")
	}
	idx := findWorkspaceIndex(reg, workspaceID)
	if idx < 0 {
		return nil, notFoundf("workspace %q does not exist", workspaceID)
	}
	normalized, err := normalizeMutationScopes(scopes)
	if err != nil {
		return nil, err
	}
	wsScopes := make(map[string]bool, len(reg.Workspaces[idx].Scopes))
	for _, scope := range reg.Workspaces[idx].Scopes {
		wsScopes[scope] = true
	}
	for _, scope := range normalized {
		if !wsScopes[scope] {
			return nil, invalidf("scope %q is not allowed by workspace %q", scope, workspaceID)
		}
	}

	out := reg.Clone()
	ensureGrantMap(out, pluginID)
	out.PluginGrants[pluginID][workspaceID] = normalized
	out.Revision = reg.Revision + 1
	if err := out.Validate(); err != nil {
		return nil, invalidf("resulting registry is invalid: %v", err)
	}
	return out, nil
}
