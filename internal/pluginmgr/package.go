package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits bounds repository documents and package extraction. Zero fields in a
// caller-provided Limits are filled from DefaultLimits.
type Limits struct {
	MaxIndexBytes        int64
	MaxPackageBytes      int64
	MaxUncompressedBytes int64
	MaxFiles             int
	MaxPathDepth         int
}

// DefaultLimits returns conservative P1 package/repository limits.
func DefaultLimits() Limits {
	return Limits{
		MaxIndexBytes:        4 << 20,
		MaxPackageBytes:      64 << 20,
		MaxUncompressedBytes: 256 << 20,
		MaxFiles:             4096,
		MaxPathDepth:         16,
	}
}

func normalizeLimits(in *Limits) Limits {
	d := DefaultLimits()
	if in == nil {
		return d
	}
	out := *in
	if out.MaxIndexBytes <= 0 {
		out.MaxIndexBytes = d.MaxIndexBytes
	}
	if out.MaxPackageBytes <= 0 {
		out.MaxPackageBytes = d.MaxPackageBytes
	}
	if out.MaxUncompressedBytes <= 0 {
		out.MaxUncompressedBytes = d.MaxUncompressedBytes
	}
	if out.MaxFiles <= 0 {
		out.MaxFiles = d.MaxFiles
	}
	if out.MaxPathDepth <= 0 {
		out.MaxPathDepth = d.MaxPathDepth
	}
	return out
}

// cleanArchivePath validates a tar entry name. Directory entries may end with
// a slash and a leading "./" is accepted; absolute paths, backslashes, empty
// components, "." (except the tar root itself) and ".." are rejected.
func cleanArchivePath(name string, isDir bool, maxDepth int) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.ContainsRune(name, '\\') {
		return "", errors.New("invalid archive path")
	}
	raw := name
	if strings.HasSuffix(raw, "/") {
		if !isDir {
			return "", errors.New("regular file has a directory path")
		}
		raw = strings.TrimRight(raw, "/")
	}
	for strings.HasPrefix(raw, "./") {
		raw = strings.TrimPrefix(raw, "./")
	}
	if raw == "." {
		if isDir {
			return ".", nil
		}
		return "", errors.New("invalid archive path")
	}
	if raw == "" || strings.HasPrefix(raw, "/") || path.IsAbs(raw) {
		return "", errors.New("absolute archive path")
	}
	parts := strings.Split(raw, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("unsafe archive path")
		}
	}
	if len(parts) > maxDepth {
		return "", errors.New("archive path is too deep")
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", errors.New("unsafe archive path")
	}
	return clean, nil
}

func allowedArchivePath(clean string, hdrType byte) bool {
	switch {
	case clean == "manifest.json":
		return hdrType == tar.TypeReg || hdrType == tar.TypeRegA
	case clean == "bin" || clean == "client":
		return hdrType == tar.TypeDir
	case strings.HasPrefix(clean, "bin/") || strings.HasPrefix(clean, "client/"):
		return hdrType == tar.TypeReg || hdrType == tar.TypeRegA || hdrType == tar.TypeDir
	default:
		return false
	}
}

func withinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

func safeLstatRegular(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return info, nil
}

func readExtractedManifest(stageDir string) (*Manifest, error) {
	manifestPath := filepath.Join(stageDir, "manifest.json")
	info, err := safeLstatRegular(manifestPath)
	if err != nil {
		return nil, pluginError(CodeInvalidManifest, "manifest.json is missing or not a regular file")
	}
	if info.Size() < 0 || info.Size() > MaxManifestBytes {
		return nil, pluginError(CodeInvalidManifest, "manifest.json is too large")
	}
	f, err := os.Open(manifestPath)
	if err != nil {
		return nil, pluginError(CodeInvalidManifest, "manifest.json cannot be read")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxManifestBytes+1))
	if err != nil || len(data) > MaxManifestBytes {
		return nil, pluginError(CodeInvalidManifest, "manifest.json cannot be read")
	}
	m, _, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// extractTarGz safely extracts a .tar.gz package into an empty staging dir.
// Only manifest.json, bin/** and client/** are allowed; symlinks, hardlinks,
// devices, FIFOs, setuid/setgid/sticky bits and unsafe paths are rejected.
func extractTarGz(ctx context.Context, stageDir string, data []byte, limits Limits) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return pluginError(CodeInvalidPackage, "package is not a valid gzip stream")
	}
	defer gz.Close()
	// Bound the decompressed stream (file contents + tar headers/padding).
	streamLimit := limits.MaxUncompressedBytes + int64(limits.MaxFiles)*4096 + (1 << 20)
	limited := io.LimitReader(gz, streamLimit+1)
	tr := tar.NewReader(limited)
	seen := make(map[string]byte)
	entryCount := 0
	var totalBytes int64
	for {
		if err := ctx.Err(); err != nil {
			return pluginError(CodeOperationCanceled, "operation canceled")
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return pluginError(CodeInvalidPackage, "package tar stream is invalid")
		}
		entryCount++
		if entryCount > limits.MaxFiles {
			return pluginError(CodeInvalidPackage, "package has too many entries")
		}
		isDir := hdr.Typeflag == tar.TypeDir
		isReg := hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA
		if !isDir && !isReg {
			return pluginError(CodeInvalidPackage, "package contains unsupported entry type")
		}
		if hdr.Mode < 0 || hdr.Mode&0o7000 != 0 {
			return pluginError(CodeInvalidPackage, "package contains unsafe file mode bits")
		}
		clean, err := cleanArchivePath(hdr.Name, isDir, limits.MaxPathDepth)
		if err != nil {
			return pluginError(CodeInvalidPackage, "package contains an unsafe path")
		}
		if clean == "." {
			if !isDir {
				return pluginError(CodeInvalidPackage, "package root entry is invalid")
			}
			continue
		}
		if !allowedArchivePath(clean, hdr.Typeflag) {
			return pluginError(CodeInvalidPackage, "package contains a file outside manifest.json/bin/client")
		}
		if _, dup := seen[clean]; dup {
			return pluginError(CodeInvalidPackage, "package contains duplicate entries")
		}
		seen[clean] = hdr.Typeflag
		target := filepath.Join(stageDir, filepath.FromSlash(clean))
		if !withinDir(stageDir, target) {
			return pluginError(CodeInvalidPackage, "package path escapes staging directory")
		}
		if isDir {
			if hdr.Size != 0 {
				return pluginError(CodeInvalidPackage, "package directory has content size")
			}
			if err := os.MkdirAll(target, 0o700); err != nil {
				return pluginError(CodeInvalidPackage, "package directory cannot be created")
			}
			if err := os.Chmod(target, 0o700); err != nil {
				return pluginError(CodeInvalidPackage, "package directory mode cannot be set")
			}
			continue
		}
		if hdr.Size < 0 || totalBytes+hdr.Size > limits.MaxUncompressedBytes {
			return pluginError(CodeInvalidPackage, "package uncompressed content exceeds limit")
		}
		totalBytes += hdr.Size
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return pluginError(CodeInvalidPackage, "package directory cannot be created")
		}
		mode := os.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return pluginError(CodeInvalidPackage, "package file cannot be created")
		}
		written, copyErr := io.CopyN(f, tr, hdr.Size)
		if copyErr != nil || written != hdr.Size {
			_ = f.Close()
			return pluginError(CodeInvalidPackage, "package file content is truncated or invalid")
		}
		if err := f.Chmod(mode); err != nil {
			_ = f.Close()
			return pluginError(CodeInvalidPackage, "package file mode cannot be set")
		}
		if err := f.Close(); err != nil {
			return pluginError(CodeInvalidPackage, "package file cannot be closed")
		}
	}
	if _, ok := seen["manifest.json"]; !ok {
		return pluginError(CodeInvalidPackage, "package is missing manifest.json")
	}
	// After the tar EOF blocks, only bounded zero block padding (e.g. GNU tar
	// records) is allowed. Non-zero trailing data is rejected.
	var padBudget int64 = 1 << 20
	var probe [4096]byte
	for {
		n, err := limited.Read(probe[:])
		if n > 0 {
			for _, b := range probe[:n] {
				if b != 0 {
					return pluginError(CodeInvalidPackage, "package has trailing data after tar EOF")
				}
			}
			padBudget -= int64(n)
			if padBudget < 0 {
				return pluginError(CodeInvalidPackage, "package decompressed stream exceeds limit")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return pluginError(CodeInvalidPackage, "package decompressed stream is invalid")
		}
	}
	return nil
}

// validateExtractedPackage checks the manifest-referenced files after
// extraction: executable command inside bin/, optional workDir directory and
// client extension entry under client/.
func validateExtractedPackage(stageDir string, manifest *Manifest) error {
	if manifest == nil {
		return pluginError(CodeInvalidManifest, "manifest is missing")
	}
	cmdRel, err := normalizePackagePath(manifest.Runtime.Command, false)
	if err != nil || !strings.HasPrefix(cmdRel, "bin/") {
		return pluginError(CodeInvalidManifest, "runtime.command is invalid")
	}
	cmdPath := filepath.Join(stageDir, filepath.FromSlash(cmdRel))
	if !withinDir(stageDir, cmdPath) {
		return pluginError(CodeInvalidManifest, "runtime.command is outside the package")
	}
	info, err := safeLstatRegular(cmdPath)
	if err != nil {
		return pluginError(CodeInvalidManifest, "runtime.command is missing or not a regular file")
	}
	if info.Mode().Perm()&0o111 == 0 {
		return pluginError(CodeInvalidPackage, "runtime.command is not executable")
	}
	if manifest.Runtime.WorkDir != "" && manifest.Runtime.WorkDir != "." {
		wd := filepath.Join(stageDir, filepath.FromSlash(manifest.Runtime.WorkDir))
		if !withinDir(stageDir, wd) {
			return pluginError(CodeInvalidManifest, "runtime.workDir is outside the package")
		}
		wi, err := os.Lstat(wd)
		if err != nil || !wi.IsDir() || wi.Mode()&os.ModeSymlink != 0 {
			return pluginError(CodeInvalidManifest, "runtime.workDir is missing or not a directory")
		}
	}
	if manifest.ClientExtension != nil {
		entry := manifest.ClientExtension.Entry
		if !strings.HasPrefix(entry, "client/") {
			return pluginError(CodeInvalidManifest, "clientExtension.entry is invalid")
		}
		ep := filepath.Join(stageDir, filepath.FromSlash(entry))
		if !withinDir(stageDir, ep) {
			return pluginError(CodeInvalidManifest, "clientExtension.entry is outside the package")
		}
		if _, err := safeLstatRegular(ep); err != nil {
			return pluginError(CodeInvalidManifest, "clientExtension.entry is missing or not a regular file")
		}
	}
	return nil
}

// readPackageManifest reads and validates the manifest plus referenced files
// inside an extracted/stored package directory.
func readPackageManifest(pkgDir string) (*Manifest, error) {
	m, err := readExtractedManifest(pkgDir)
	if err != nil {
		return nil, err
	}
	if err := validateExtractedPackage(pkgDir, m); err != nil {
		return nil, err
	}
	return m, nil
}
