package pluginmgr

import (
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// clientExtensionAPIVersion is the P1 client extension API version used to
// evaluate clientExtension.clientApi ranges. An empty clientApi is compatible.
const clientExtensionAPIVersion = "1.0.0"

// maxExtensionResourceBytes bounds a single static client extension resource.
const maxExtensionResourceBytes = 4 << 20

// ExtensionInfo is the read-only client extension descriptor exposed by
// platform.v1/extensions.list. It never contains host paths or secrets.
type ExtensionInfo struct {
	ExtensionID     string   `json:"extensionId"`
	PluginID        string   `json:"pluginId"`
	Name            string   `json:"name,omitempty"`
	Version         string   `json:"version"`
	Mode            string   `json:"mode"`
	Entry           string   `json:"entry"`
	ResourceVersion string   `json:"resourceVersion"`
	ResourcePath    string   `json:"resourcePath"`
	ClientAPI       string   `json:"clientApi,omitempty"`
	ClientHostAPI   []string `json:"clientHostApi,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
}

// extensionClientCompatible reports whether the extension's declared mode and
// clientApi are supported by the P1 client extension host. P1 only supports
// declarative and web; an empty clientApi is compatible, while an invalid range
// excludes the extension.
func extensionClientCompatible(ext *ClientExtension) bool {
	if ext == nil || (ext.Mode != "declarative" && ext.Mode != "web") {
		return false
	}
	if ext.ClientAPI == "" {
		return true
	}
	ok, err := RangeContains(ext.ClientAPI, clientExtensionAPIVersion)
	return err == nil && ok
}

// extensionResourcePath builds the immutable route for one client extension
// entry. Each ID/version/entry segment is escaped individually.
func extensionResourcePath(extensionID, version, resourceVersion, entry string) string {
	segments := make([]string, 0, 4+strings.Count(entry, "/")+1)
	segments = append(segments, "extensions", url.PathEscape(extensionID), url.PathEscape(version), resourceVersion)
	for _, seg := range strings.Split(entry, "/") {
		segments = append(segments, url.PathEscape(seg))
	}
	return "/" + strings.Join(segments, "/")
}

// Extensions returns the currently enabled active external plugins that expose
// a P1-compatible client extension. Builtins are never included. The result is
// deterministic (sorted by extensionId) and reads the active package manifest
// for the display name; a missing/unreadable manifest falls back to pluginID.
func (m *Manager) Extensions() []ExtensionInfo {
	if m == nil {
		return []ExtensionInfo{}
	}
	type candidate struct {
		info   ExtensionInfo
		pkgDir string
	}
	candidates := make([]candidate, 0)
	m.mu.Lock()
	if !m.initialized || m.catalog == nil {
		m.mu.Unlock()
		return []ExtensionInfo{}
	}
	ids := make([]string, 0, len(m.catalog.Plugins))
	for id := range m.catalog.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := m.catalog.Plugins[id]
		if p == nil || !p.Enabled || p.ActiveVersion == "" {
			continue
		}
		v := p.Versions[p.ActiveVersion]
		if v == nil || v.ClientExtension == nil || !extensionClientCompatible(v.ClientExtension) {
			continue
		}
		ext := v.ClientExtension
		info := ExtensionInfo{
			ExtensionID:     id,
			PluginID:        id,
			Version:         v.Version,
			Mode:            ext.Mode,
			Entry:           ext.Entry,
			ResourceVersion: v.SHA256,
			ResourcePath:    extensionResourcePath(id, v.Version, v.SHA256, ext.Entry),
			ClientAPI:       ext.ClientAPI,
			ClientHostAPI:   append([]string(nil), ext.HostAPI...),
			Capabilities:    append([]string(nil), v.Capabilities...),
		}
		candidates = append(candidates, candidate{info: info, pkgDir: m.versionDir(id, v.Version)})
	}
	m.mu.Unlock()

	out := make([]ExtensionInfo, 0, len(candidates))
	for _, c := range candidates {
		name := c.info.PluginID
		if manifest, err := readPackageManifest(c.pkgDir); err == nil && manifest != nil && manifest.Name != "" {
			name = manifest.Name
		}
		c.info.Name = name
		out = append(out, c.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExtensionID < out[j].ExtensionID })
	return out
}

// validateExtensionRelPath accepts only clean, relative, forward-slash paths
// under client/. It rejects absolute paths, backslashes, NUL, and traversal.
func validateExtensionRelPath(relPath string) bool {
	if relPath == "" || strings.ContainsRune(relPath, '\x00') || strings.ContainsRune(relPath, '\\') {
		return false
	}
	if strings.HasPrefix(relPath, "/") || !strings.HasPrefix(relPath, "client/") {
		return false
	}
	if path.Clean(relPath) != relPath {
		return false
	}
	segments := strings.Split(relPath, "/")
	if len(segments) < 2 {
		return false
	}
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func extensionResourceError() error {
	// Keep a single generic error for all lookup/validation failures so callers
	// cannot probe workspace/package paths or distinguish missing resources.
	return pluginError(CodeNotFound, "extension resource not found")
}

func extensionResourceMIME(relPath string) string {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".html":
		return "text/html"
	case ".json":
		return "application/json"
	case ".css":
		return "text/css"
	case ".js":
		return "text/javascript"
	case ".txt":
		return "text/plain"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	default:
		return "application/octet-stream"
	}
}

// ReadExtensionResource reads one static resource from the active package of
// an enabled external extension. The resource must be a regular file under
// client/; symlinks, directories, traversal and other package files are
// rejected. All failures return a generic plugin.not_found error without host
// paths.
func (m *Manager) ReadExtensionResource(extensionID, version, resourceVersion, relPath string) ([]byte, string, error) {
	if m == nil {
		return nil, "", extensionResourceError()
	}
	if !validateExtensionRelPath(relPath) {
		return nil, "", extensionResourceError()
	}
	m.mu.Lock()
	if !m.initialized || m.catalog == nil {
		m.mu.Unlock()
		return nil, "", extensionResourceError()
	}
	p := m.catalog.Plugins[extensionID]
	if p == nil || !p.Enabled || p.ActiveVersion == "" || version != p.ActiveVersion {
		m.mu.Unlock()
		return nil, "", extensionResourceError()
	}
	v := p.Versions[p.ActiveVersion]
	if v == nil || resourceVersion != v.SHA256 || v.ClientExtension == nil || !extensionClientCompatible(v.ClientExtension) {
		m.mu.Unlock()
		return nil, "", extensionResourceError()
	}
	pkgDir := m.versionDir(extensionID, p.ActiveVersion)
	m.mu.Unlock()

	// Walk every component with Lstat; reject symlinks at any level and require
	// intermediate directories and a final regular file.
	rootInfo, err := os.Lstat(pkgDir)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return nil, "", extensionResourceError()
	}
	cur := pkgDir
	segments := strings.Split(relPath, "/")
	for i, seg := range segments {
		cur = filepath.Join(cur, seg)
		if !withinDir(pkgDir, cur) {
			return nil, "", extensionResourceError()
		}
		info, lerr := os.Lstat(cur)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, "", extensionResourceError()
		}
		if i < len(segments)-1 {
			if !info.IsDir() {
				return nil, "", extensionResourceError()
			}
			continue
		}
		if !info.Mode().IsRegular() || info.Size() > maxExtensionResourceBytes {
			return nil, "", extensionResourceError()
		}
	}
	f, err := os.Open(cur)
	if err != nil {
		return nil, "", extensionResourceError()
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxExtensionResourceBytes {
		return nil, "", extensionResourceError()
	}
	data, err := io.ReadAll(io.LimitReader(f, maxExtensionResourceBytes+1))
	if err != nil || len(data) > maxExtensionResourceBytes {
		return nil, "", extensionResourceError()
	}
	return data, extensionResourceMIME(relPath), nil
}
