package pluginmgr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
)

const catalogSchemaVersion = 1
const maxCatalogBytes = 8 << 20

type catalogFile struct {
	SchemaVersion int                       `json:"schemaVersion"`
	Plugins       map[string]*catalogPlugin `json:"plugins"`
}

type catalogPlugin struct {
	Enabled         bool                       `json:"enabled"`
	ActiveVersion   string                     `json:"activeVersion"`
	PreviousVersion string                     `json:"previousVersion,omitempty"`
	Versions        map[string]*catalogVersion `json:"versions"`
}

type catalogVersion struct {
	Version         string           `json:"version"`
	SourceRepoID    string           `json:"sourceRepoId"`
	SHA256          string           `json:"sha256"`
	Size            int64            `json:"size"`
	InstalledAtMs   int64            `json:"installedAtMs"`
	ServerAPI       string           `json:"serverApi"`
	Capabilities    []string         `json:"capabilities"`
	HostAPI         []string         `json:"hostApi"`
	Permissions     Permissions      `json:"permissions"`
	Runtime         RuntimeManifest  `json:"runtime"`
	ClientExtension *ClientExtension `json:"clientExtension,omitempty"`
}

// InstalledVersion is one installed package version summary for admin/UI use.
type InstalledVersion struct {
	Version         string           `json:"version"`
	SourceRepoID    string           `json:"sourceRepoId,omitempty"`
	SHA256          string           `json:"sha256,omitempty"`
	Size            int64            `json:"size,omitempty"`
	InstalledAtMs   int64            `json:"installedAtMs,omitempty"`
	ServerAPI       string           `json:"serverApi,omitempty"`
	Capabilities    []string         `json:"capabilities,omitempty"`
	HostAPI         []string         `json:"hostApi,omitempty"`
	Permissions     json.RawMessage  `json:"permissions"`
	ClientExtension *ClientExtension `json:"clientExtension,omitempty"`
}

// ListedPlugin is one plugin entry returned by List. Builtins have Builtin=true
// and are read-only; external installed plugins include all retained versions.
type ListedPlugin struct {
	PluginID        string             `json:"pluginId"`
	Builtin         bool               `json:"builtin,omitempty"`
	Managed         bool               `json:"managed,omitempty"`
	Enabled         bool               `json:"enabled"`
	ActiveVersion   string             `json:"activeVersion,omitempty"`
	PreviousVersion string             `json:"previousVersion,omitempty"`
	Versions        []InstalledVersion `json:"versions"`
}

func emptyCatalog() *catalogFile {
	return &catalogFile{SchemaVersion: catalogSchemaVersion, Plugins: map[string]*catalogPlugin{}}
}

func loadCatalogFile(path string) (*catalogFile, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyCatalog(), nil
		}
		return nil, errors.New("catalog file is unavailable")
	}
	if int64(info.Size()) > maxCatalogBytes {
		return nil, errors.New("catalog file is too large")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("catalog path is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("catalog file cannot be read")
	}
	if len(data) == 0 || len(data) > maxCatalogBytes {
		return nil, errors.New("catalog file is empty or too large")
	}
	var cat catalogFile
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, errors.New("catalog file is not valid JSON")
	}
	if cat.SchemaVersion != catalogSchemaVersion {
		return nil, fmt.Errorf("unsupported catalog schemaVersion %d", cat.SchemaVersion)
	}
	if cat.Plugins == nil {
		return nil, errors.New("catalog plugins map is missing")
	}
	return &cat, nil
}

// saveCatalogFile writes catalog.json atomically with 0600 permissions.
func saveCatalogFile(path string, cat *catalogFile) error {
	if cat == nil {
		return errors.New("nil catalog")
	}
	cat.SchemaVersion = catalogSchemaVersion
	if cat.Plugins == nil {
		cat.Plugins = map[string]*catalogPlugin{}
	}
	data, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return errors.New("catalog encode failed")
	}
	data = append(data, '\n')
	return atomicWriteFile(path, data, 0o600, "catalog file")
}

// atomicWriteFile writes via temp-file + fsync + rename in the destination
// directory. Existing target files are replaced atomically; failures clean up
// the temporary file and preserve any old file.
func atomicWriteFile(path string, data []byte, mode os.FileMode, label string) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if dir == "" || base == "" || base == "." || base == ".." {
		return fmt.Errorf("%s: invalid path", label)
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s: directory is unavailable", label)
	}
	f, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("%s: cannot create temporary file", label)
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("%s: cannot set permissions", label)
	}
	written := 0
	for written < len(data) {
		n, werr := f.Write(data[written:])
		written += n
		if werr != nil {
			_ = f.Close()
			return fmt.Errorf("%s: write failed", label)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("%s: sync failed", label)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%s: close failed", label)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("%s: rename failed", label)
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func cloneVersion(v *catalogVersion) *catalogVersion {
	if v == nil {
		return nil
	}
	out := &catalogVersion{
		Version: v.Version, SourceRepoID: v.SourceRepoID, SHA256: v.SHA256,
		Size: v.Size, InstalledAtMs: v.InstalledAtMs, ServerAPI: v.ServerAPI,
		Capabilities: append([]string(nil), v.Capabilities...),
		HostAPI:      append([]string(nil), v.HostAPI...),
		Permissions:  clonePermissions(v.Permissions),
		Runtime: RuntimeManifest{
			Type: v.Runtime.Type, Command: v.Runtime.Command,
			Args:    append([]string(nil), v.Runtime.Args...),
			WorkDir: v.Runtime.WorkDir, Env: cloneStringMap(v.Runtime.Env),
		},
	}
	if v.ClientExtension != nil {
		ext := *v.ClientExtension
		ext.Permissions = cloneRawMap(v.ClientExtension.Permissions)
		ext.HostAPI = append([]string(nil), v.ClientExtension.HostAPI...)
		out.ClientExtension = &ext
	}
	return out
}

func clonePermissions(p Permissions) Permissions {
	if p == nil {
		return Permissions{}
	}
	out := make(Permissions, len(p))
	for k, v := range p {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

func clonePlugin(p *catalogPlugin) *catalogPlugin {
	if p == nil {
		return nil
	}
	out := &catalogPlugin{Enabled: p.Enabled, ActiveVersion: p.ActiveVersion, PreviousVersion: p.PreviousVersion, Versions: map[string]*catalogVersion{}}
	for ver, v := range p.Versions {
		out.Versions[ver] = cloneVersion(v)
	}
	return out
}

func cloneCatalog(cat *catalogFile) *catalogFile {
	if cat == nil {
		return emptyCatalog()
	}
	out := &catalogFile{SchemaVersion: cat.SchemaVersion, Plugins: make(map[string]*catalogPlugin, len(cat.Plugins))}
	if out.SchemaVersion == 0 {
		out.SchemaVersion = catalogSchemaVersion
	}
	for id, p := range cat.Plugins {
		out.Plugins[id] = clonePlugin(p)
	}
	return out
}

// validateCatalog checks structural invariants, catalog metadata, and
// enabled-provider uniqueness against builtins. It does not touch disk.
func validateCatalog(cat *catalogFile, builtins map[string]BuiltinInfo) error {
	if cat == nil || cat.SchemaVersion != catalogSchemaVersion || cat.Plugins == nil {
		return errors.New("catalog schema is invalid")
	}
	enabledProviders := map[string]string{} // capability -> provider ID
	for _, b := range builtins {
		for _, c := range b.Capabilities {
			if c == "webapp.runtime.v1" {
				// Internal multi-provider Web-app capability (DSH + code-server
				// etc.); it is never advertised/routed as a client capability.
				continue
			}
			if prev, dup := enabledProviders[c]; dup {
				return fmt.Errorf("builtin capability conflict between %s and %s", prev, b.ID)
			}
			enabledProviders[c] = b.ID
		}
	}
	ids := make([]string, 0, len(cat.Plugins))
	for id := range cat.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := cat.Plugins[id]
		if err := validatePluginID(id); err != nil {
			return errors.New("catalog contains an invalid plugin id")
		}
		if _, builtin := builtins[id]; builtin {
			return errors.New("external plugin id conflicts with a builtin")
		}
		if p == nil {
			return errors.New("catalog plugin entry is nil")
		}
		if len(p.Versions) == 0 {
			return errors.New("catalog plugin has no versions")
		}
		if p.ActiveVersion == "" {
			return errors.New("catalog plugin active version is empty")
		}
		if _, ok := p.Versions[p.ActiveVersion]; !ok {
			return errors.New("catalog plugin active version is not installed")
		}
		if p.PreviousVersion != "" {
			if _, ok := p.Versions[p.PreviousVersion]; !ok {
				return errors.New("catalog plugin previous version is not installed")
			}
			if p.PreviousVersion == p.ActiveVersion {
				return errors.New("catalog plugin previous version equals active version")
			}
		}
		vers := make([]string, 0, len(p.Versions))
		for ver := range p.Versions {
			vers = append(vers, ver)
		}
		sort.Strings(vers)
		for _, ver := range vers {
			v := p.Versions[ver]
			if v == nil || v.Version != ver {
				return errors.New("catalog version key mismatch")
			}
			if err := validateCatalogVersion(v); err != nil {
				return err
			}
		}
		active := p.Versions[p.ActiveVersion]
		if p.Enabled {
			if len(active.Capabilities) == 0 {
				return errors.New("enabled plugin has no capabilities")
			}
			compat, err := ServerAPICompatible(active.ServerAPI)
			if err != nil || !compat {
				return errors.New("enabled plugin is incompatible with this server API")
			}
			for _, c := range active.Capabilities {
				if prev, dup := enabledProviders[c]; dup && prev != id {
					return errors.New("enabled plugin capabilities conflict")
				}
				enabledProviders[c] = id
			}
		}
	}
	return nil
}

func validateCatalogVersion(v *catalogVersion) error {
	if _, err := ParseSemver(v.Version); err != nil {
		return errors.New("catalog version is not valid semver")
	}
	if !validateRepoID(v.SourceRepoID) {
		return errors.New("catalog version source repository is invalid")
	}
	if len(v.SHA256) != 64 || v.Size <= 0 || v.InstalledAtMs <= 0 {
		return errors.New("catalog version integrity fields are invalid")
	}
	for i := 0; i < len(v.SHA256); i++ {
		c := v.SHA256[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return errors.New("catalog version sha256 is invalid")
		}
	}
	if err := ValidateVersionRange(v.ServerAPI); err != nil {
		return errors.New("catalog version serverApi is invalid")
	}
	if err := validateCapabilityList(v.Capabilities); err != nil {
		return errors.New("catalog version capabilities are invalid")
	}
	if err := validateHostAPIList(v.HostAPI); err != nil {
		return errors.New("catalog version hostApi is invalid")
	}
	if v.Permissions == nil {
		v.Permissions = Permissions{}
	}
	for k, raw := range v.Permissions {
		if !allowedPermissionKeys[k] || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || !json.Valid(raw) {
			return errors.New("catalog version permissions are invalid")
		}
	}
	rawRuntime, err := json.Marshal(v.Runtime)
	if err != nil {
		return errors.New("catalog version runtime is invalid")
	}
	var normRuntime RuntimeManifest
	if err := parseRuntime(rawRuntime, &normRuntime); err != nil {
		return errors.New("catalog version runtime is invalid")
	}
	if !reflect.DeepEqual(normRuntime, v.Runtime) {
		return errors.New("catalog version runtime is not normalized")
	}
	if v.ClientExtension != nil {
		raw, err := json.Marshal(v.ClientExtension)
		if err != nil {
			return errors.New("catalog version clientExtension is invalid")
		}
		if _, err := parseClientExtension(raw); err != nil {
			return errors.New("catalog version clientExtension is invalid")
		}
	}
	return nil
}

// versionsEqual compares a package manifest with a repository/index or catalog
// version declaration. Array fields are compared as sets; permissions and
// clientExtension are compared canonicalized.
func manifestMatchesVersion(manifest *Manifest, repoID, version, serverAPI string, capabilities, hostAPI []string, permissions json.RawMessage, ext *ClientExtension) error {
	if manifest == nil {
		return pluginError(CodeInvalidManifest, "manifest is missing")
	}
	if manifest.ID != repoID {
		return pluginError(CodeInvalidManifest, "manifest id does not match repository index")
	}
	if manifest.Version != version {
		return pluginError(CodeInvalidManifest, "manifest version does not match repository index")
	}
	if manifest.ServerAPI != serverAPI {
		return pluginError(CodeInvalidManifest, "manifest serverApi does not match repository index")
	}
	if !equalStringSet(manifest.Capabilities, capabilities) {
		return pluginError(CodeInvalidManifest, "manifest capabilities do not match repository index")
	}
	if !equalStringSet(manifest.HostAPI, hostAPI) {
		return pluginError(CodeInvalidManifest, "manifest hostApi does not match repository index")
	}
	indexPerms, err := parseIndexPermissions(permissions)
	if err != nil {
		return pluginError(CodeInvalidManifest, "repository permissions are invalid")
	}
	manifestPerms, err := canonicalPermissions(manifest.Permissions)
	if err != nil {
		return pluginError(CodeInvalidManifest, "manifest permissions are invalid")
	}
	indexPermCanon, err := canonicalPermissions(indexPerms)
	if err != nil || !bytes.Equal(manifestPerms, indexPermCanon) {
		return pluginError(CodeInvalidManifest, "manifest permissions do not match repository index")
	}
	indexExt, err := parseClientExtensionFromIndex(ext)
	if err != nil {
		return pluginError(CodeInvalidManifest, "repository clientExtension is invalid")
	}
	manifestExtCanon, err := canonicalExtension(manifest.ClientExtension)
	if err != nil {
		return pluginError(CodeInvalidManifest, "manifest clientExtension is invalid")
	}
	indexExtCanon, err := canonicalExtension(indexExt)
	if err != nil || !bytes.Equal(manifestExtCanon, indexExtCanon) {
		return pluginError(CodeInvalidManifest, "manifest clientExtension does not match repository index")
	}
	return nil
}

// catalogVersionFromManifest creates the stored metadata for a newly installed
// package. The id/version fields are verified by caller.
func catalogVersionFromManifest(m *Manifest, repoID, sha string, size, nowMs int64) *catalogVersion {
	perms := clonePermissions(m.Permissions)
	var ext *ClientExtension
	if m.ClientExtension != nil {
		e := *m.ClientExtension
		e.Permissions = cloneRawMap(m.ClientExtension.Permissions)
		e.HostAPI = append([]string(nil), m.ClientExtension.HostAPI...)
		ext = &e
	}
	runtimeCopy := RuntimeManifest{
		Type: m.Runtime.Type, Command: m.Runtime.Command,
		Args:    append([]string(nil), m.Runtime.Args...),
		WorkDir: m.Runtime.WorkDir,
		Env:     cloneStringMap(m.Runtime.Env),
	}
	return &catalogVersion{
		Version: m.Version, SourceRepoID: repoID, SHA256: sha, Size: size,
		InstalledAtMs: nowMs, ServerAPI: m.ServerAPI,
		Capabilities: append([]string(nil), m.Capabilities...),
		HostAPI:      append([]string(nil), m.HostAPI...),
		Permissions:  perms, Runtime: runtimeCopy, ClientExtension: ext,
	}
}

// toListed converts installed catalog plugins to the public list shape.
func catalogListedPlugins(cat *catalogFile) []ListedPlugin {
	out := make([]ListedPlugin, 0, len(cat.Plugins))
	ids := make([]string, 0, len(cat.Plugins))
	for id := range cat.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := cat.Plugins[id]
		lp := ListedPlugin{PluginID: id, Enabled: p.Enabled, ActiveVersion: p.ActiveVersion, PreviousVersion: p.PreviousVersion, Versions: make([]InstalledVersion, 0, len(p.Versions))}
		vers := make([]string, 0, len(p.Versions))
		for v := range p.Versions {
			vers = append(vers, v)
		}
		sort.Strings(vers)
		for _, ver := range vers {
			v := p.Versions[ver]
			rawPerms, _ := canonicalPermissions(v.Permissions)
			if len(rawPerms) == 0 {
				rawPerms = []byte("{}")
			}
			iv := InstalledVersion{
				Version: v.Version, SourceRepoID: v.SourceRepoID, SHA256: v.SHA256,
				Size: v.Size, InstalledAtMs: v.InstalledAtMs, ServerAPI: v.ServerAPI,
				Capabilities: append([]string(nil), v.Capabilities...),
				HostAPI:      append([]string(nil), v.HostAPI...),
				Permissions:  append(json.RawMessage(nil), rawPerms...),
			}
			if v.ClientExtension != nil {
				ext := *v.ClientExtension
				ext.Permissions = cloneRawMap(v.ClientExtension.Permissions)
				ext.HostAPI = append([]string(nil), v.ClientExtension.HostAPI...)
				iv.ClientExtension = &ext
			}
			lp.Versions = append(lp.Versions, iv)
		}
		out = append(out, lp)
	}
	return out
}

// packageDir/versionDir helpers.

func (m *Manager) pluginPackageRoot(pluginID string) string {
	return filepath.Join(m.packagesDir, pluginID)
}

func (m *Manager) versionDir(pluginID, version string) string {
	return filepath.Join(m.packagesDir, pluginID, version)
}

// manifestCompatibleEnabled reports whether version is compatible when it must
// be enabled/active.
func manifestCompatible(serverAPI string) (bool, error) {
	return ServerAPICompatible(serverAPI)
}

// ensurePrivateDir creates/verifies a real 0700 directory (never following a
// symlink).
func ensurePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("path is not a real directory")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return errors.New("directory permissions cannot be set")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return errors.New("directory is unavailable")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("directory cannot be created")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return errors.New("directory permissions cannot be set")
	}
	return nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func runtimeEqual(a, b RuntimeManifest) bool {
	aj, err1 := json.Marshal(a)
	bj, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(aj, bj)
}
