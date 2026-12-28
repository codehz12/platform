// Package workspace contains the P1 Workspace Registry model, structural
// validation, scope/grant intersection, migration seeding, persistence and
// runtime state probing.
//
// Dependency rule: this package uses the standard library only. It does not
// import internal/store, internal/session, internal/config or plugins; the
// caller coordinates state-directory locking and P0 state migration.
//
// Host paths (Registry.Workspaces[i].HostRoot) are service/local-admin data.
// Load/Save/Validate never log them and client-facing projections are built by
// callers from the fields that are safe to expose.
package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// SchemaVersion is the workspaces.json schema version.
const SchemaVersion = 1

// Workspace scope vocabulary (design/server/workspaces.md §3).
const (
	ScopeFSRead   = "fs.read"
	ScopeFSWrite  = "fs.write"
	ScopeFSDelete = "fs.delete"
	ScopePTYExec  = "pty.exec"
)

// LegacyWorkspaceID is the fixed ID created for the P0 workspaceRoot.
const LegacyWorkspaceID = "ws-legacy"

// Runtime state values returned by ProbeState and client/admin projections.
const (
	StateAvailable    = "available"
	StateMissing      = "missing"
	StateInaccessible = "inaccessible"
)

// ErrNotFound is returned (wrapped) by Load when workspaces.json does not
// exist. Corrupt/invalid files return a different error and must not be
// treated as missing.
var ErrNotFound = errors.New("workspace: workspace registry not found")

// Mutation sentinels (P1e). Every error returned by CreateWorkspace,
// UpdateWorkspace, RemoveWorkspace, SetDefaultWorkspace and SetPluginGrants
// wraps exactly one of these so AdminService can map them to admin.* errors.
var (
	// ErrWorkspaceNotFound means the target workspaceId is not present.
	ErrWorkspaceNotFound = errors.New("workspace: workspace not found")
	// ErrConflict means the mutation would violate uniqueness/default
	// invariants (duplicate id/root, disabling/removing the default while
	// another enabled workspace exists, etc.).
	ErrConflict = errors.New("workspace: conflict")
	// ErrInvalid means a parameter or input registry is structurally invalid
	// (bad id/label/root/scope, unavailable root directory, no update fields,
	// non-positive timestamp, etc.).
	ErrInvalid = errors.New("workspace: invalid mutation input")
)

const maxLabelRunes = 128

var workspaceIDPattern = regexp.MustCompile(`^ws-[a-z0-9][a-z0-9-]{0,62}$`)

var canonicalScopes = []string{
	ScopeFSRead,
	ScopeFSWrite,
	ScopeFSDelete,
	ScopePTYExec,
}

var knownScopes = map[string]bool{
	ScopeFSRead:   true,
	ScopeFSWrite:  true,
	ScopeFSDelete: true,
	ScopePTYExec:  true,
}

// Workspace is one configured host root and its allowed scope set.
//
// ID, HostRoot and scopes are normally immutable/updated through local admin
// operations; Label can change without affecting authorization. HostRoot is
// never sent to clients or remote admin projections.
type Workspace struct {
	ID          string   `json:"workspaceId"`
	Label       string   `json:"label"`
	HostRoot    string   `json:"hostRoot"`
	Scopes      []string `json:"scopes"`
	Enabled     bool     `json:"enabled"`
	Legacy      bool     `json:"legacy,omitempty"`
	CreatedAtMs int64    `json:"createdAtMs"`
	UpdatedAtMs int64    `json:"updatedAtMs"`
}

// Registry is the persisted workspaces.json document.
type Registry struct {
	SchemaVersion      int                            `json:"schemaVersion"`
	Revision           uint64                         `json:"revision"`
	DefaultWorkspaceID string                         `json:"defaultWorkspaceId"`
	Workspaces         []Workspace                    `json:"workspaces"`
	PluginGrants       map[string]map[string][]string `json:"pluginGrants"`
}

// Seed is one declarative workspace seed from server config. Scopes empty or
// nil means the conservative default ["fs.read"]; legacy/seed workspaces are
// always enabled.
type Seed struct {
	ID     string
	Label  string
	Root   string
	Scopes []string
}

// Validate checks structural Registry invariants only. It deliberately does
// NOT check that HostRoot directories currently exist: missing roots are a
// runtime state (StateMissing), not a malformed registry.
func (r *Registry) Validate() error {
	if r == nil {
		return errors.New("workspace: nil registry")
	}
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if r.SchemaVersion != SchemaVersion {
		add("schemaVersion must be %d, got %d", SchemaVersion, r.SchemaVersion)
	}

	seenIDs := make(map[string]bool, len(r.Workspaces))
	seenRoots := make(map[string]string, len(r.Workspaces))
	enabledIDs := make(map[string]bool, len(r.Workspaces))
	for i, ws := range r.Workspaces {
		prefix := fmt.Sprintf("workspaces[%d]", i)
		if !workspaceIDPattern.MatchString(ws.ID) {
			add("%s.workspaceId is invalid", prefix)
		} else if seenIDs[ws.ID] {
			add("%s.workspaceId duplicates an earlier workspace", prefix)
		}
		// Track malformed IDs too so duplicates are still detected.
		seenIDs[ws.ID] = true

		if strings.TrimSpace(ws.Label) == "" {
			add("%s.label must be non-empty", prefix)
		} else if !utf8.ValidString(ws.Label) {
			add("%s.label must be valid UTF-8", prefix)
		} else if utf8.RuneCountInString(ws.Label) > maxLabelRunes {
			add("%s.label is too long (max %d runes)", prefix, maxLabelRunes)
		}

		rootErr := validateHostRoot(ws.HostRoot)
		if rootErr != nil {
			add("%s.hostRoot %v", prefix, rootErr)
		} else {
			if other, ok := seenRoots[ws.HostRoot]; ok {
				add("%s.hostRoot duplicates workspace %q", prefix, other)
			} else {
				seenRoots[ws.HostRoot] = ws.ID
			}
		}

		if err := validateScopeList(ws.Scopes, prefix+".scopes"); err != nil {
			add("%v", err)
		}
		if ws.CreatedAtMs <= 0 {
			add("%s.createdAtMs must be positive", prefix)
		}
		if ws.UpdatedAtMs <= 0 {
			add("%s.updatedAtMs must be positive", prefix)
		}
		if ws.Enabled && workspaceIDPattern.MatchString(ws.ID) {
			enabledIDs[ws.ID] = true
		}
	}

	if len(enabledIDs) > 0 {
		if r.DefaultWorkspaceID == "" {
			add("defaultWorkspaceId must name an enabled workspace when any enabled workspace exists")
		} else if !enabledIDs[r.DefaultWorkspaceID] {
			add("defaultWorkspaceId must name an enabled workspace")
		}
	} else if r.DefaultWorkspaceID != "" {
		add("defaultWorkspaceId must be empty when no enabled workspace exists")
	}

	for pluginID, byWorkspace := range r.PluginGrants {
		if strings.TrimSpace(pluginID) == "" {
			add("pluginGrants contains an empty pluginId")
		}
		for workspaceID, scopes := range byWorkspace {
			if strings.TrimSpace(workspaceID) == "" {
				add("pluginGrants.%s contains an empty workspaceId", pluginID)
			}
			if err := validateScopeList(scopes, fmt.Sprintf("pluginGrants.%s.%s", pluginID, workspaceID)); err != nil {
				add("%v", err)
			}
		}
	}
	return errors.Join(errs...)
}

// Validate is the package-level form of (*Registry).Validate.
func Validate(r *Registry) error { return r.Validate() }

func validateHostRoot(root string) error {
	if root == "" {
		return errors.New("must not be empty")
	}
	if strings.ContainsRune(root, '\x00') {
		return errors.New("must not contain a NUL byte")
	}
	if !filepath.IsAbs(root) {
		return errors.New("must be an absolute path")
	}
	if filepath.Clean(root) != root {
		return errors.New("must be a clean path")
	}
	return nil
}

func validateScopeList(scopes []string, field string) error {
	var errs []error
	seen := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		if !knownScopes[scope] {
			errs = append(errs, fmt.Errorf("%s contains unknown scope %q", field, scope))
			continue
		}
		if seen[scope] {
			errs = append(errs, fmt.Errorf("%s contains duplicate scope %q", field, scope))
			continue
		}
		seen[scope] = true
	}
	return errors.Join(errs...)
}

// Clone returns an independent deep copy of the registry (nil stays nil).
func (r *Registry) Clone() *Registry {
	if r == nil {
		return nil
	}
	out := &Registry{
		SchemaVersion:      r.SchemaVersion,
		Revision:           r.Revision,
		DefaultWorkspaceID: r.DefaultWorkspaceID,
	}
	if r.Workspaces != nil {
		out.Workspaces = make([]Workspace, len(r.Workspaces))
		for i, ws := range r.Workspaces {
			cp := ws
			if ws.Scopes != nil {
				cp.Scopes = append([]string(nil), ws.Scopes...)
			}
			out.Workspaces[i] = cp
		}
	}
	if r.PluginGrants != nil {
		out.PluginGrants = make(map[string]map[string][]string, len(r.PluginGrants))
		for pluginID, byWorkspace := range r.PluginGrants {
			if byWorkspace == nil {
				out.PluginGrants[pluginID] = nil
				continue
			}
			copyGrants := make(map[string][]string, len(byWorkspace))
			for workspaceID, scopes := range byWorkspace {
				if scopes == nil {
					copyGrants[workspaceID] = nil
				} else {
					copyGrants[workspaceID] = append([]string(nil), scopes...)
				}
			}
			out.PluginGrants[pluginID] = copyGrants
		}
	}
	return out
}

// WorkspaceByID returns a deep copy of the workspace and whether it exists.
func (r *Registry) WorkspaceByID(id string) (Workspace, bool) {
	if r == nil {
		return Workspace{}, false
	}
	for _, ws := range r.Workspaces {
		if ws.ID == id {
			if ws.Scopes != nil {
				ws.Scopes = append([]string(nil), ws.Scopes...)
			}
			return ws, true
		}
	}
	return Workspace{}, false
}

// EffectiveScopes returns workspace.scopes ∩ pluginGrants[pluginID][workspaceID]
// in canonical scope order. It returns a non-nil empty slice when the
// workspace, plugin or grant does not exist. Callers must separately check
// whether the workspace is enabled for a given request.
func (r *Registry) EffectiveScopes(pluginID, workspaceID string) []string {
	out := make([]string, 0, len(canonicalScopes))
	if r == nil {
		return out
	}
	var wsScopes []string
	for _, ws := range r.Workspaces {
		if ws.ID == workspaceID {
			wsScopes = ws.Scopes
			break
		}
	}
	if wsScopes == nil {
		return out
	}
	grant := r.PluginGrants[pluginID][workspaceID]
	if len(grant) == 0 {
		return out
	}
	wsSet := make(map[string]bool, len(wsScopes))
	for _, scope := range wsScopes {
		wsSet[scope] = true
	}
	grantSet := make(map[string]bool, len(grant))
	for _, scope := range grant {
		grantSet[scope] = true
	}
	for _, scope := range canonicalScopes {
		if wsSet[scope] && grantSet[scope] {
			out = append(out, scope)
		}
	}
	return out
}

// ProbeState checks a host root without modifying anything and returns
// StateAvailable, StateMissing or StateInaccessible.
func ProbeState(hostRoot string) string {
	if hostRoot == "" || strings.ContainsRune(hostRoot, '\x00') || !filepath.IsAbs(hostRoot) {
		return StateInaccessible
	}
	info, err := os.Stat(hostRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return StateMissing
		}
		return StateInaccessible
	}
	if !info.IsDir() {
		return StateInaccessible
	}
	root, err := os.OpenRoot(hostRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return StateMissing
		}
		return StateInaccessible
	}
	_ = root.Close()
	return StateAvailable
}

func intersectCanonical(scopes []string, allowed map[string]bool) []string {
	have := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		have[scope] = true
	}
	out := make([]string, 0, len(canonicalScopes))
	for _, scope := range canonicalScopes {
		if have[scope] && allowed[scope] {
			out = append(out, scope)
		}
	}
	return out
}

var fsPluginScopes = map[string]bool{
	ScopeFSRead:   true,
	ScopeFSWrite:  true,
	ScopeFSDelete: true,
}

var ptyPluginScopes = map[string]bool{
	ScopePTYExec: true,
}
