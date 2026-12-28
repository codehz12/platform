package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PackageSummary describes one deterministic plugin package produced by
// PackPluginDir. It is intentionally safe for CLI output: no host paths.
type PackageSummary struct {
	PluginID    string `json:"pluginId"`
	Version     string `json:"version"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
}

// IndexOptions controls BuildIndexFromPackages. GeneratedAt zero means the
// current time (or Now when supplied), truncated to whole seconds. ExpiresAt
// wins when non-zero; otherwise ExpiresDays defaults to 30. BaseURL is an
// optional HTTPS directory prefix for package URLs; empty means package URLs
// are relative filenames.
type IndexOptions struct {
	BaseURL     string
	GeneratedAt time.Time
	ExpiresAt   time.Time
	ExpiresDays int
	Now         func() time.Time
}

const defaultIndexExpiresDays = 30

const packTimestampUnix = int64(0)

// GenerateKeypair returns one fresh Ed25519 public key and private key.
func GenerateKeypair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, errors.New("cannot generate Ed25519 keypair")
	}
	return pub, priv, nil
}

// EncodePrivateKey encodes the 32-byte Ed25519 seed as standard base64. The
// resulting text is the format accepted by ParsePrivateKey and keygen's
// repo.key file (one trailing newline is tolerated by ParsePrivateKey).
func EncodePrivateKey(priv ed25519.PrivateKey) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("invalid Ed25519 private key")
	}
	return base64.StdEncoding.EncodeToString(priv.Seed()), nil
}

// EncodePublicKey encodes a 32-byte Ed25519 public key as standard base64.
func EncodePublicKey(pub ed25519.PublicKey) (string, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", errors.New("invalid Ed25519 public key")
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// ParsePublicKey parses a base64 (standard/raw/url) or hex Ed25519 public key,
// matching the repository config format.
func ParsePublicKey(raw string) (ed25519.PublicKey, error) {
	return decodeEd25519PublicKey(raw)
}

// ParsePrivateKey parses a private key file: standard base64 of the 32-byte
// Ed25519 seed (keygen format). Hex seeds and base64/hex 64-byte expanded
// private keys are also accepted for tooling interoperability.
func ParsePrivateKey(raw string) (ed25519.PrivateKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty Ed25519 private key")
	}
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(b), nil
		}
	}
	if len(s) == 128 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(append([]byte(nil), b...)), nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		b, err := enc.DecodeString(s)
		if err != nil {
			continue
		}
		switch len(b) {
		case ed25519.SeedSize:
			return ed25519.NewKeyFromSeed(b), nil
		case ed25519.PrivateKeySize:
			return ed25519.PrivateKey(append([]byte(nil), b...)), nil
		}
	}
	return nil, errors.New("invalid Ed25519 private key")
}

// SignIndex signs the exact raw index bytes with an Ed25519 private key. key
// may be a 32-byte seed, a 64-byte private key, or base64/hex key text (the
// repo.key file format, with surrounding whitespace ignored).
func SignIndex(raw, key []byte) ([]byte, error) {
	priv, err := parsePrivateKeyBytes(key)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(priv, raw), nil
}

func parsePrivateKeyBytes(key []byte) (ed25519.PrivateKey, error) {
	switch len(key) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(append([]byte(nil), key...)), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(append([]byte(nil), key...)), nil
	}
	return ParsePrivateKey(string(key))
}

// PackPluginDir validates sourceDir as a plugin package tree and writes a
// deterministic .tar.gz containing only manifest.json, bin/** and client/**.
// Unsafe entries (symlinks, devices, escaping paths), non-executable runtime
// commands, and content outside those paths are rejected. Header uid/gid,
// mtimes and archive ordering are normalized so identical trees produce
// identical bytes.
func PackPluginDir(sourceDir string, out io.Writer) (PackageSummary, error) {
	if out == nil {
		return PackageSummary{}, errors.New("pack output writer is required")
	}
	if strings.TrimSpace(sourceDir) == "" {
		return PackageSummary{}, errors.New("pack source directory is required")
	}
	sourceDir = filepath.Clean(sourceDir)
	rootInfo, err := os.Lstat(sourceDir)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return PackageSummary{}, pluginError(CodeInvalidPackage, "source directory is unavailable or not a directory")
	}
	limits := DefaultLimits()

	manifestRaw, manifestInfo, err := readPackFile(filepath.Join(sourceDir, "manifest.json"), MaxManifestBytes, true)
	if err != nil || manifestInfo == nil || !manifestInfo.Mode().IsRegular() {
		return PackageSummary{}, pluginError(CodeInvalidManifest, "manifest.json is missing or not a regular file")
	}
	manifest, _, err := ParseManifest(manifestRaw)
	if err != nil {
		return PackageSummary{}, err
	}

	entries := make([]packEntry, 0)
	totalFiles := 1 // manifest.json is always the first required entry
	totalBytes := int64(len(manifestRaw))
	seen := map[string]bool{"manifest.json": true}
	entries = append(entries, packEntry{name: "manifest.json", mode: 0o644, data: manifestRaw})
	var walk func(relDir string, dirAbs string) error
	walk = func(relDir, dirAbs string) error {
		children, readErr := os.ReadDir(dirAbs)
		if readErr != nil {
			return pluginError(CodeInvalidPackage, "source directory cannot be read")
		}
		for _, child := range children {
			name := child.Name()
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			clean, cErr := cleanArchivePath(rel, child.IsDir(), limits.MaxPathDepth)
			if cErr != nil || clean == "." {
				return pluginError(CodeInvalidPackage, "source contains an unsafe path")
			}
			full := filepath.Join(dirAbs, name)
			info, lErr := os.Lstat(full)
			if lErr != nil {
				return pluginError(CodeInvalidPackage, "source entry cannot be inspected")
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return pluginError(CodeInvalidPackage, "source contains a symlink")
			}
			if relDir == "" {
				// Only manifest.json and the bin/client directories are allowed
				// at the top level.
				switch name {
				case "manifest.json":
					if !info.Mode().IsRegular() {
						return pluginError(CodeInvalidManifest, "manifest.json is not a regular file")
					}
					continue
				case "bin", "client":
					if !info.IsDir() {
						return pluginError(CodeInvalidPackage, "package bin/client entries must be directories")
					}
				default:
					return pluginError(CodeInvalidPackage, "source contains a file outside manifest.json/bin/client")
				}
			} else {
				if info.IsDir() {
					// allowed
				} else if info.Mode().IsRegular() {
					// allowed
				} else {
					return pluginError(CodeInvalidPackage, "source contains a non-regular file")
				}
			}
			if seen[clean] {
				return pluginError(CodeInvalidPackage, "source contains duplicate entries")
			}
			seen[clean] = true
			totalFiles++
			if totalFiles > limits.MaxFiles {
				return pluginError(CodeInvalidPackage, "source has too many entries")
			}
			if info.IsDir() {
				entries = append(entries, packEntry{name: clean + "/", dir: true, mode: 0o755})
				if wErr := walk(clean, full); wErr != nil {
					return wErr
				}
				continue
			}
			if info.Size() < 0 || info.Size() > limits.MaxUncompressedBytes || totalBytes+info.Size() > limits.MaxUncompressedBytes {
				return pluginError(CodeInvalidPackage, "source content exceeds package limit")
			}
			totalBytes += info.Size()
			data, _, rErr := readPackFile(full, limits.MaxUncompressedBytes, false)
			if rErr != nil || int64(len(data)) != info.Size() {
				return pluginError(CodeInvalidPackage, "source file cannot be read")
			}
			mode := int64(0o644)
			if info.Mode().Perm()&0o111 != 0 {
				mode = 0o755
			}
			entries = append(entries, packEntry{name: clean, dir: false, mode: mode, data: data})
		}
		return nil
	}
	if err := walk("", sourceDir); err != nil {
		return PackageSummary{}, err
	}
	// Reuse the store's own manifest/reference validation: runtime.command must
	// be an executable regular file under bin/, workDir must be a directory and
	// clientExtension.entry must exist under client/.
	if err := validateExtractedPackage(sourceDir, manifest); err != nil {
		return PackageSummary{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, entry := range entries {
		hdr := &tar.Header{
			Name:     entry.name,
			Mode:     entry.mode,
			Uid:      0,
			Gid:      0,
			ModTime:  time.Unix(packTimestampUnix, 0).UTC(),
			Format:   tar.FormatPAX,
			Typeflag: tar.TypeReg,
		}
		if entry.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Size = 0
		} else {
			hdr.Size = int64(len(entry.data))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return PackageSummary{}, pluginError(CodeInvalidPackage, "package header cannot be written")
		}
		if !entry.dir {
			if _, err := tw.Write(entry.data); err != nil {
				return PackageSummary{}, pluginError(CodeInvalidPackage, "package content cannot be written")
			}
		}
	}
	if err := tw.Close(); err != nil {
		return PackageSummary{}, pluginError(CodeInvalidPackage, "package archive cannot be finalized")
	}
	if err := zw.Close(); err != nil {
		return PackageSummary{}, pluginError(CodeInvalidPackage, "package compression cannot be finalized")
	}
	data := buf.Bytes()
	if int64(len(data)) > limits.MaxPackageBytes {
		return PackageSummary{}, pluginError(CodeInvalidPackage, "compressed package exceeds limit")
	}
	if _, err := io.Copy(out, bytes.NewReader(data)); err != nil {
		return PackageSummary{}, err
	}
	sum := sha256.Sum256(data)
	return PackageSummary{
		PluginID:    manifest.ID,
		Version:     manifest.Version,
		Name:        manifest.Name,
		Description: manifest.Description,
		SHA256:      hex.EncodeToString(sum[:]),
		Size:        int64(len(data)),
	}, nil
}

type packEntry struct {
	name string
	dir  bool
	mode int64
	data []byte
}

func readPackFile(path string, maxBytes int64, allowEmpty bool) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, info, errors.New("not a regular file")
	}
	if info.Size() < 0 || (!allowEmpty && info.Size() == 0) || info.Size() > maxBytes {
		return nil, info, errors.New("file size is invalid")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, info, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, info, errors.New("file cannot be read")
	}
	return data, info, nil
}

// BuildIndexFromPackages scans *.tgz packages in packagesDir, validates each
// archive/manifest, and returns a deterministic schema-1 repository index.
// Package URLs are relative filenames unless IndexOptions.BaseURL is set. The
// returned bytes are unsigned; use SignIndex on exactly these bytes.
func BuildIndexFromPackages(packagesDir, repoID string, opts IndexOptions) ([]byte, error) {
	if !validateRepoID(repoID) {
		return nil, pluginError(CodeInvalidIndex, "invalid repository id")
	}
	if strings.TrimSpace(packagesDir) == "" {
		return nil, pluginError(CodeInvalidIndex, "packages directory is required")
	}
	dirInfo, err := os.Lstat(packagesDir)
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, pluginError(CodeInvalidIndex, "packages directory is unavailable or not a directory")
	}
	gen := opts.GeneratedAt
	if gen.IsZero() {
		if opts.Now != nil {
			gen = opts.Now()
		} else {
			gen = time.Now()
		}
	}
	gen = gen.UTC().Truncate(time.Second)
	exp := opts.ExpiresAt
	if exp.IsZero() {
		days := opts.ExpiresDays
		if days == 0 {
			days = defaultIndexExpiresDays
		}
		if days < 0 {
			return nil, pluginError(CodeInvalidIndex, "expires days must be positive")
		}
		exp = gen.Add(time.Duration(days) * 24 * time.Hour)
	}
	exp = exp.UTC().Truncate(time.Second)
	if exp.Before(gen) {
		return nil, pluginError(CodeInvalidIndex, "repository expiresAt precedes generatedAt")
	}
	var baseURL *url.URL
	if strings.TrimSpace(opts.BaseURL) != "" {
		u, uErr := validateHTTPSURL(strings.TrimSpace(opts.BaseURL))
		if uErr != nil || u.RawQuery != "" {
			return nil, pluginError(CodeInvalidIndex, "base URL must be HTTPS without userinfo, query or fragment")
		}
		baseURL = u
	}

	children, err := os.ReadDir(packagesDir)
	if err != nil {
		return nil, pluginError(CodeInvalidIndex, "packages directory cannot be read")
	}
	type builtVersion struct {
		manifest *Manifest
		version  indexVersion
	}
	groups := make(map[string]map[string]builtVersion)
	for _, child := range children {
		name := child.Name()
		if !strings.HasSuffix(name, ".tgz") {
			continue
		}
		pkgPath := filepath.Join(packagesDir, name)
		info, lErr := os.Lstat(pkgPath)
		if lErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, pluginError(CodeInvalidPackage, "package entry is not a regular file")
		}
		if info.Size() <= 0 || info.Size() > DefaultLimits().MaxPackageBytes {
			return nil, pluginError(CodeInvalidPackage, "package size is invalid")
		}
		data, _, rErr := readPackFile(pkgPath, DefaultLimits().MaxPackageBytes, false)
		if rErr != nil || int64(len(data)) != info.Size() {
			return nil, pluginError(CodeInvalidPackage, "package cannot be read")
		}
		manifest, mErr := inspectPackageBytes(data)
		if mErr != nil {
			return nil, mErr
		}
		versions := groups[manifest.ID]
		if versions == nil {
			versions = make(map[string]builtVersion)
			groups[manifest.ID] = versions
		}
		if _, dup := versions[manifest.Version]; dup {
			return nil, pluginError(CodeInvalidIndex, "duplicate plugin version in packages directory")
		}
		urlValue, uErr := indexPackageURL(baseURL, name)
		if uErr != nil {
			return nil, uErr
		}
		sum := sha256.Sum256(data)
		perms, pErr := canonicalPermissions(manifest.Permissions)
		if pErr != nil {
			return nil, pluginError(CodeInvalidIndex, "manifest permissions are invalid")
		}
		iv := indexVersion{
			Version:      manifest.Version,
			ServerAPI:    manifest.ServerAPI,
			Capabilities: append([]string{}, manifest.Capabilities...),
			HostAPI:      append([]string{}, manifest.HostAPI...),
			Permissions:  append(json.RawMessage(nil), perms...),
			Package: indexPackage{
				URL:    urlValue,
				SHA256: hex.EncodeToString(sum[:]),
				Size:   int64(len(data)),
			},
		}
		if manifest.ClientExtension != nil {
			ext := *manifest.ClientExtension
			ext.Permissions = cloneRawMap(manifest.ClientExtension.Permissions)
			ext.HostAPI = append([]string(nil), manifest.ClientExtension.HostAPI...)
			iv.ClientExtension = &ext
		}
		versions[manifest.Version] = builtVersion{manifest: manifest, version: iv}
	}

	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	doc := indexDoc{
		Schema:      1,
		RepoID:      repoID,
		GeneratedAt: gen.Format(time.RFC3339),
		ExpiresAt:   exp.Format(time.RFC3339),
		Plugins:     make([]indexPlugin, 0, len(ids)),
	}
	for _, id := range ids {
		versions := groups[id]
		vs := make([]builtVersion, 0, len(versions))
		for _, v := range versions {
			vs = append(vs, v)
		}
		sort.Slice(vs, func(i, j int) bool {
			a, _ := ParseSemver(vs[i].version.Version)
			b, _ := ParseSemver(vs[j].version.Version)
			if c := CompareSemver(a, b); c != 0 {
				return c > 0
			}
			return vs[i].version.Version > vs[j].version.Version
		})
		latest := vs[0].manifest
		ip := indexPlugin{
			ID:       id,
			Name:     latest.Name,
			Summary:  latest.Description,
			Versions: make([]indexVersion, 0, len(vs)),
		}
		for _, v := range vs {
			ip.Versions = append(ip.Versions, v.version)
		}
		doc.Plugins = append(doc.Plugins, ip)
	}
	// Compact marshaling keeps json.RawMessage permission objects canonical
	// (compact, sorted keys) inside the index; MarshalIndent would re-indent
	// and reflow those raw bytes.
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, pluginError(CodeInvalidIndex, "repository index cannot be encoded")
	}
	return append(raw, '\n'), nil
}

func indexPackageURL(baseURL *url.URL, filename string) (string, error) {
	if baseURL == nil {
		u := &url.URL{Path: filename}
		return u.String(), nil
	}
	u := *baseURL
	u.Path = strings.TrimRight(u.Path, "/") + "/" + filename
	u.RawPath = ""
	if _, err := validateHTTPSURL(u.String()); err != nil {
		return "", pluginError(CodeInvalidIndex, "package URL is invalid")
	}
	return u.String(), nil
}

func inspectPackageBytes(data []byte) (*Manifest, error) {
	base, err := os.MkdirTemp("", "platform-plugin-index-")
	if err != nil {
		return nil, pluginError(CodeInvalidPackage, "package validation staging is unavailable")
	}
	defer os.RemoveAll(base)
	if err := os.Chmod(base, 0o700); err != nil {
		return nil, pluginError(CodeInvalidPackage, "package validation staging is unavailable")
	}
	stage := filepath.Join(base, "stage")
	if err := os.Mkdir(stage, 0o700); err != nil {
		return nil, pluginError(CodeInvalidPackage, "package validation staging is unavailable")
	}
	if err := extractTarGz(context.Background(), stage, data, DefaultLimits()); err != nil {
		return nil, err
	}
	manifest, err := readPackageManifest(stage)
	if err != nil {
		return nil, err
	}
	return manifest, nil
}
