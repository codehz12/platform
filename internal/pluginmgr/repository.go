package pluginmgr

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// RepoConfig is the local, trusted repository configuration. IndexURL and
// PublicKeys are local trust decisions only. PublicKeys accept Ed25519 public
// keys encoded as base64 (standard or URL-safe, padded or raw) or hex.
type RepoConfig struct {
	RepoID     string   `json:"repoId"`
	IndexURL   string   `json:"indexUrl"`
	PublicKeys []string `json:"publicKeys"`
}

// Fetcher fetches bounded bytes from a URL. Implementations must honor
// maxBytes (the Manager additionally checks the returned length).
type Fetcher interface {
	Fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error)
}

// FetchFunc adapts a function to Fetcher.
type FetchFunc func(ctx context.Context, url string, maxBytes int64) ([]byte, error)

func (f FetchFunc) Fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	return f(ctx, url, maxBytes)
}

// HTTPFetcher is the default HTTPS fetcher. It never sends userinfo, follows
// only a bounded number of HTTPS redirects, has timeouts, and reads at most
// maxBytes+1 bytes.
type HTTPFetcher struct {
	Client       *http.Client
	Timeout      time.Duration
	MaxRedirects int
}

// NewHTTPFetcher returns a default fetcher with a 30s timeout and 5 redirects.
func NewHTTPFetcher() *HTTPFetcher {
	return &HTTPFetcher{Timeout: 30 * time.Second, MaxRedirects: 5}
}

func validateHTTPSURL(raw string) (*url.URL, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return nil, errors.New("invalid URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return nil, errors.New("invalid URL")
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("URL must be HTTPS without userinfo or fragment")
	}
	return u, nil
}

// Fetch implements Fetcher.
func (f *HTTPFetcher) Fetch(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		return nil, errors.New("invalid size limit")
	}
	u, err := validateHTTPSURL(rawURL)
	if err != nil {
		return nil, err
	}
	timeout := 30 * time.Second
	maxRedirects := 5
	var base *http.Client
	if f != nil {
		if f.Timeout > 0 {
			timeout = f.Timeout
		}
		if f.MaxRedirects > 0 {
			maxRedirects = f.MaxRedirects
		}
		base = f.Client
	}
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Timeout = timeout
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return errors.New("too many redirects")
		}
		if _, err := validateHTTPSURL(req.URL.String()); err != nil {
			return err
		}
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid request")
	}
	req.Header.Set("Accept", "application/json, application/gzip, application/octet-stream, */*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("fetch failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, errors.New("response exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, errors.New("read failed")
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("response exceeds size limit")
	}
	return data, nil
}

type repoState struct {
	config   RepoConfig
	indexURL *url.URL
	sigURL   string
	keys     []ed25519.PublicKey
}

func newRepoState(cfg RepoConfig) (*repoState, error) {
	if !validateRepoID(cfg.RepoID) {
		return nil, errors.New("invalid repository id")
	}
	u, err := validateHTTPSURL(cfg.IndexURL)
	if err != nil {
		return nil, errors.New("invalid repository index URL")
	}
	if len(cfg.PublicKeys) == 0 {
		return nil, errors.New("repository requires at least one trusted public key")
	}
	keys := make([]ed25519.PublicKey, 0, len(cfg.PublicKeys))
	for _, raw := range cfg.PublicKeys {
		k, err := decodeEd25519PublicKey(raw)
		if err != nil {
			return nil, errors.New("invalid repository public key")
		}
		keys = append(keys, k)
	}
	sigURL := *u
	sigURL.Path += ".sig"
	return &repoState{config: cfg, indexURL: u, sigURL: sigURL.String(), keys: keys}, nil
}

func decodeEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty public key")
	}
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	return nil, errors.New("invalid public key encoding")
}

// AvailableVersion is one repository version summary. It contains no package
// bytes and no local paths.
type AvailableVersion struct {
	Version         string           `json:"version"`
	ServerAPI       string           `json:"serverApi"`
	Capabilities    []string         `json:"capabilities"`
	HostAPI         []string         `json:"hostApi"`
	Permissions     json.RawMessage  `json:"permissions"`
	SHA256          string           `json:"sha256"`
	Size            int64            `json:"size"`
	Compatible      bool             `json:"compatible"`
	ClientExtension *ClientExtension `json:"clientExtension,omitempty"`
}

// AvailablePlugin is one plugin summary returned by Available.
type AvailablePlugin struct {
	RepoID   string             `json:"repoId"`
	PluginID string             `json:"pluginId"`
	Name     string             `json:"name"`
	Summary  string             `json:"summary,omitempty"`
	Versions []AvailableVersion `json:"versions"`
}

type indexDoc struct {
	Schema      int           `json:"schema"`
	RepoID      string        `json:"repoId"`
	GeneratedAt string        `json:"generatedAt"`
	ExpiresAt   string        `json:"expiresAt"`
	Plugins     []indexPlugin `json:"plugins"`
}

type indexPlugin struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Summary  string         `json:"summary"`
	Versions []indexVersion `json:"versions"`
}

type indexVersion struct {
	Version         string           `json:"version"`
	ServerAPI       string           `json:"serverApi"`
	Capabilities    []string         `json:"capabilities"`
	HostAPI         []string         `json:"hostApi"`
	Permissions     json.RawMessage  `json:"permissions"`
	Package         indexPackage     `json:"package"`
	ClientExtension *ClientExtension `json:"clientExtension,omitempty"`

	resolvedPackageURL string
	canonicalPerms     []byte
}

type indexPackage struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type verifiedIndex struct {
	repo      *repoState
	doc       indexDoc
	generated time.Time
	expires   time.Time
	plugins   map[string]*indexPlugin
	byID      map[string]struct{}
}

// fetchIndexRaw downloads index bytes and the detached signature; errors use
// the stable plugin.* codes.
func (m *Manager) fetchIndexRaw(ctx context.Context, repo *repoState) ([]byte, []byte, error) {
	raw, err := m.fetch(ctx, repo.config.IndexURL, m.limits.MaxIndexBytes)
	if err != nil {
		if m.ctx.Err() != nil || ctx.Err() != nil {
			return nil, nil, pluginError(CodeOperationCanceled, "operation canceled")
		}
		return nil, nil, pluginError(CodeDownloadFailed, "index download failed")
	}
	sig, err := m.fetch(ctx, repo.sigURL, 4096)
	if err != nil {
		if m.ctx.Err() != nil || ctx.Err() != nil {
			return nil, nil, pluginError(CodeOperationCanceled, "operation canceled")
		}
		return nil, nil, pluginError(CodeSignatureInvalid, "repository signature is unavailable")
	}
	return raw, sig, nil
}

func (m *Manager) fetch(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := m.fetchFn.Fetch(ctx, rawURL, maxBytes)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("response exceeds size limit")
	}
	return data, nil
}

func (m *Manager) verifyIndexRaw(repo *repoState, raw, sig []byte) (*verifiedIndex, error) {
	if len(sig) != ed25519.SignatureSize {
		return nil, pluginError(CodeSignatureInvalid, "repository signature is invalid")
	}
	verified := false
	for _, key := range repo.keys {
		if ed25519.Verify(key, raw, sig) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, pluginError(CodeSignatureInvalid, "repository signature is invalid")
	}
	var doc indexDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, pluginError(CodeInvalidIndex, "repository index is not valid JSON")
	}
	vi, err := m.validateIndex(repo, &doc)
	if err != nil {
		return nil, err
	}
	return vi, nil
}

func (m *Manager) validateIndex(repo *repoState, doc *indexDoc) (*verifiedIndex, error) {
	if doc.Schema != 1 || doc.RepoID != repo.config.RepoID {
		return nil, pluginError(CodeInvalidIndex, "repository index schema or repoId is invalid")
	}
	gen, err := time.Parse(time.RFC3339, doc.GeneratedAt)
	if err != nil {
		return nil, pluginError(CodeInvalidIndex, "repository generatedAt is invalid")
	}
	exp, err := time.Parse(time.RFC3339, doc.ExpiresAt)
	if err != nil {
		return nil, pluginError(CodeInvalidIndex, "repository expiresAt is invalid")
	}
	if gen.After(exp) {
		return nil, pluginError(CodeInvalidIndex, "repository index validity window is invalid")
	}
	now := m.now()
	if !now.Before(exp) {
		return nil, pluginError(CodeIndexExpired, "repository index is expired")
	}
	vi := &verifiedIndex{
		repo: repo, doc: *doc, generated: gen, expires: exp,
		plugins: make(map[string]*indexPlugin, len(doc.Plugins)),
		byID:    make(map[string]struct{}, len(doc.Plugins)),
	}
	for pi := range doc.Plugins {
		p := &doc.Plugins[pi]
		if err := validatePluginID(p.ID); err != nil {
			return nil, pluginError(CodeInvalidIndex, "repository contains an invalid plugin id")
		}
		if _, dup := vi.plugins[p.ID]; dup {
			return nil, pluginError(CodeInvalidIndex, "repository contains duplicate plugin ids")
		}
		if p.Name != "" {
			if err := validateDisplayName(p.Name); err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository plugin name is invalid")
			}
		}
		if strings.ContainsRune(p.Summary, 0) || !isValidText(p.Summary) {
			return nil, pluginError(CodeInvalidIndex, "repository plugin summary is invalid")
		}
		if len(p.Versions) == 0 {
			return nil, pluginError(CodeInvalidIndex, "repository plugin has no versions")
		}
		seenVersions := make(map[string]bool, len(p.Versions))
		for viIdx := range p.Versions {
			v := &p.Versions[viIdx]
			if _, err := ParseSemver(v.Version); err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository version is invalid")
			}
			if seenVersions[v.Version] {
				return nil, pluginError(CodeInvalidIndex, "repository contains duplicate versions")
			}
			seenVersions[v.Version] = true
			if err := ValidateVersionRange(v.ServerAPI); err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository version serverApi is invalid")
			}
			if err := validateCapabilityList(v.Capabilities); err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository version capabilities are invalid")
			}
			if err := validateHostAPIList(v.HostAPI); err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository version hostApi is invalid")
			}
			perms, err := parseIndexPermissions(v.Permissions)
			if err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository version permissions are invalid")
			}
			canon, err := canonicalPermissions(perms)
			if err != nil {
				return nil, pluginError(CodeInvalidIndex, "repository version permissions are invalid")
			}
			v.canonicalPerms = canon
			if err := validateIndexPackage(v, repo); err != nil {
				return nil, err
			}
			if v.ClientExtension != nil {
				ext, err := parseClientExtensionFromIndex(v.ClientExtension)
				if err != nil {
					return nil, pluginError(CodeInvalidIndex, "repository version clientExtension is invalid")
				}
				v.ClientExtension = ext
			}
		}
		vi.plugins[p.ID] = p
		vi.byID[p.ID] = struct{}{}
	}
	return vi, nil
}

func isValidText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == 0 || r == '\r' {
			return false
		}
	}
	return true
}

func parseIndexPermissions(raw json.RawMessage) (Permissions, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return Permissions{}, nil
	}
	return parsePermissions(raw, true)
}

func parseClientExtensionFromIndex(ext *ClientExtension) (*ClientExtension, error) {
	if ext == nil {
		return nil, nil
	}
	// Reuse the manifest parser's validation rules by marshaling the raw
	// extension shape back to JSON and parsing it with the same strict mode
	// rules. This keeps P1 mode/entry validation identical for index and
	// package manifest.
	raw, err := json.Marshal(ext)
	if err != nil {
		return nil, err
	}
	out, err := parseClientExtension(raw)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func validateIndexPackage(v *indexVersion, repo *repoState) error {
	if v.Package.URL == "" || v.Package.Size <= 0 || len(v.Package.SHA256) != 64 {
		return pluginError(CodeInvalidIndex, "repository package metadata is invalid")
	}
	for i := 0; i < len(v.Package.SHA256); i++ {
		c := v.Package.SHA256[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return pluginError(CodeInvalidIndex, "repository package sha256 is invalid")
		}
	}
	ref, err := url.Parse(v.Package.URL)
	if err != nil {
		return pluginError(CodeInvalidIndex, "repository package URL is invalid")
	}
	resolved := repo.indexURL.ResolveReference(ref)
	u, err := validateHTTPSURL(resolved.String())
	if err != nil {
		return pluginError(CodeInvalidIndex, "repository package URL must be HTTPS without userinfo")
	}
	v.resolvedPackageURL = u.String()
	return nil
}

// fetchVerifiedIndex runs the complete index fetch/verify/validate flow with
// optional phase callbacks.
func (m *Manager) fetchVerifiedIndex(ctx context.Context, repo *repoState, setPhase func(string)) (*verifiedIndex, error) {
	if setPhase != nil {
		setPhase(PhaseDownload)
	}
	raw, sig, err := m.fetchIndexRaw(ctx, repo)
	if err != nil {
		return nil, err
	}
	if setPhase != nil {
		setPhase(PhaseVerify)
	}
	return m.verifyIndexRaw(repo, raw, sig)
}

func (m *Manager) findRepo(repoID string) (*repoState, error) {
	if repoID == "" {
		return nil, pluginError(CodeInvalidRequest, "repoId is required")
	}
	repo, ok := m.repos[repoID]
	if !ok {
		return nil, pluginError(CodeNotFound, "repository not found")
	}
	return repo, nil
}

// Available returns verified repository index summaries. With repoID empty it
// aggregates all configured repositories in configuration order. It never
// downloads packages; an expired/invalid index returns a clear plugin error.
func (m *Manager) Available(ctx context.Context, repoID string) ([]AvailablePlugin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, pluginError(CodeOperationCanceled, "operation canceled")
	}
	if !m.isInitialized() {
		return nil, pluginError(CodeInvalidRequest, "plugin manager is not initialized")
	}
	var repos []*repoState
	if repoID != "" {
		r, err := m.findRepo(repoID)
		if err != nil {
			return nil, err
		}
		repos = []*repoState{r}
	} else {
		repos = append(repos, m.repoOrder...)
	}
	out := make([]AvailablePlugin, 0)
	for _, repo := range repos {
		vi, err := m.fetchVerifiedIndex(ctx, repo, nil)
		if err != nil {
			return nil, err
		}
		for _, p := range vi.doc.Plugins {
			ap := AvailablePlugin{RepoID: repo.config.RepoID, PluginID: p.ID, Name: p.Name, Summary: p.Summary}
			for _, v := range p.Versions {
				compat, err := ServerAPICompatible(v.ServerAPI)
				if err != nil {
					compat = false
				}
				av := AvailableVersion{
					Version: v.Version, ServerAPI: v.ServerAPI,
					Capabilities: append([]string{}, v.Capabilities...),
					HostAPI:      append([]string{}, v.HostAPI...),
					Permissions:  append(json.RawMessage(nil), v.canonicalPerms...),
					SHA256:       v.Package.SHA256, Size: v.Package.Size, Compatible: compat,
				}
				if v.ClientExtension != nil {
					ext := *v.ClientExtension
					ext.Permissions = cloneRawMap(v.ClientExtension.Permissions)
					ext.HostAPI = append([]string(nil), v.ClientExtension.HostAPI...)
					av.ClientExtension = &ext
				}
				ap.Versions = append(ap.Versions, av)
			}
			out = append(out, ap)
		}
	}
	return out, nil
}

func cloneRawMap(in map[string]json.RawMessage) map[string]json.RawMessage {
	if in == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

// sortVersionsDesc returns versions sorted highest semver first, tie-broken by
// raw version string descending for deterministic selection.
func sortVersionsDesc(versions []indexVersion) []indexVersion {
	out := append([]indexVersion(nil), versions...)
	sort.SliceStable(out, func(i, j int) bool {
		a, _ := ParseSemver(out[i].Version)
		b, _ := ParseSemver(out[j].Version)
		if c := CompareSemver(a, b); c != 0 {
			return c > 0
		}
		return out[i].Version > out[j].Version
	})
	return out
}

// findVersion returns the index entry for an exact version.
func (vi *verifiedIndex) findPlugin(id string) (*indexPlugin, bool) {
	p, ok := vi.plugins[id]
	return p, ok
}

func (p *indexPlugin) findVersion(version string) (*indexVersion, bool) {
	for i := range p.Versions {
		if p.Versions[i].Version == version {
			return &p.Versions[i], true
		}
	}
	return nil, false
}

func (m *Manager) fetchPackage(ctx context.Context, repo *repoState, v *indexVersion) ([]byte, error) {
	if v.Package.Size > m.limits.MaxPackageBytes {
		return nil, pluginError(CodeDownloadFailed, "package exceeds configured size limit")
	}
	data, err := m.fetch(ctx, v.resolvedPackageURL, m.limits.MaxPackageBytes)
	if err != nil {
		if m.ctx.Err() != nil {
			return nil, pluginError(CodeOperationCanceled, "operation canceled")
		}
		return nil, pluginError(CodeDownloadFailed, "package download failed")
	}
	if int64(len(data)) != v.Package.Size {
		return nil, pluginError(CodeHashMismatch, "package size does not match repository index")
	}
	sum := sha256Hex(data)
	if sum != v.Package.SHA256 {
		return nil, pluginError(CodeHashMismatch, "package hash does not match repository index")
	}
	return data, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
