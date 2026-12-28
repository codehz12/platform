package codeserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// Wave 16 desktop-profile sync constants. The whitelist is intentionally
// narrow: secrets, storage databases, history, caches, and profiles are never
// copied from the desktop User directory.
var profileSyncFiles = []string{
	"settings.json",
	"keybindings.json",
	"tasks.json",
	"launch.json",
}

const (
	profileSnippetsDir   = "snippets"
	maxSyncErrorDetails  = 8
	syncTempFilePattern  = ".platform-sync-*"
	extensionPartialPref = ".partial-"
)

// SyncOptions configures one one-way desktop-to-code-server sync pass.
// Sources and targets are local absolute paths; the code-server targets are
// the isolated user-data/extensions directories owned by the managed plugin.
type SyncOptions struct {
	SyncProfile      bool
	ProfileSource    string
	SyncExtensions   bool
	ExtensionsSource string
	UserDataDir      string
	ExtensionsDir    string
	Logger           *slog.Logger
}

// SyncResult reports bounded aggregate counts for a sync pass. It never
// contains file contents or source paths.
type SyncResult struct {
	ProfileFilesCopied int
	SnippetFilesCopied int
	ExtensionsCopied   int
	ExtensionsSkipped  int
	ExtensionsFailed   int
}

// SyncProfile performs the one-way desktop VS Code -> code-server sync. It
// copies only the whitelisted User files and snippets, and optionally missing
// extensions. Both switches default false and a false/false call is a strict
// no-op. Copy failures are returned (with per-extension failures joined) so the
// caller can warn and continue; successful work is retained.
func SyncProfile(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	var res SyncResult
	if !opts.SyncProfile && !opts.SyncExtensions {
		return res, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	if opts.SyncProfile {
		if err := syncUserProfile(ctx, opts, &res); err != nil {
			errs = append(errs, fmt.Errorf("profile sync: %w", err))
		}
	}
	if opts.SyncExtensions {
		if err := syncExtensions(ctx, opts, &res); err != nil {
			errs = append(errs, fmt.Errorf("extensions sync: %w", err))
		}
	}
	err := errors.Join(errs...)
	if err == nil {
		// On failure the caller logs a warning with these same counts plus the
		// error, so avoid emitting a misleading "complete" info line here.
		logSyncResult(opts.Logger, res)
	}
	return res, err
}

func logSyncResult(logger *slog.Logger, res SyncResult) {
	if logger == nil {
		return
	}
	logger.Info("code-server profile sync complete",
		"profileFilesCopied", res.ProfileFilesCopied,
		"snippetFilesCopied", res.SnippetFilesCopied,
		"extensionsCopied", res.ExtensionsCopied,
		"extensionsSkipped", res.ExtensionsSkipped,
		"extensionsFailed", res.ExtensionsFailed)
}

// syncUserProfile copies the safe subset of a desktop User directory into
// <UserDataDir>/User. Only individual whitelisted files and snippets are
// handled; the rest of the target directory is left untouched and no source
// file that is missing causes a target deletion.
func syncUserProfile(ctx context.Context, opts SyncOptions, res *SyncResult) error {
	if err := validateSyncSource("profile source", opts.ProfileSource); err != nil {
		return err
	}
	if err := validateSyncTarget("user data dir", opts.UserDataDir); err != nil {
		return err
	}
	if syncPathsOverlap(opts.ProfileSource, opts.UserDataDir) {
		return errors.New("profile source must not overlap the code-server user data dir")
	}
	targetUser := filepath.Join(opts.UserDataDir, "User")
	if err := ensureSyncDir(targetUser); err != nil {
		return fmt.Errorf("prepare target User dir: %w", err)
	}
	for _, name := range profileSyncFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		src := filepath.Join(opts.ProfileSource, name)
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s: %w", name, err)
		}
		// Never follow symlinks or copy directories/device files: a desktop
		// settings.json symlink must not become a way to read other files.
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if err := copyFileAtomic(ctx, src, filepath.Join(targetUser, name)); err != nil {
			return fmt.Errorf("copy %s: %w", name, err)
		}
		res.ProfileFilesCopied++
	}

	srcSnippets := filepath.Join(opts.ProfileSource, profileSnippetsDir)
	info, err := os.Lstat(srcSnippets)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", profileSnippetsDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	if err := syncUserProfileTree(ctx, srcSnippets, filepath.Join(targetUser, profileSnippetsDir), res); err != nil {
		return fmt.Errorf("copy %s: %w", profileSnippetsDir, err)
	}
	return nil
}

// syncUserProfileTree recursively copies snippets while preserving existing
// target files and rejecting symlinks/special files in the source tree.
func syncUserProfileTree(ctx context.Context, srcDir, dstDir string, res *SyncResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	if err := ensureSyncDir(dstDir); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", entry.Name(), err)
		}
		srcPath := filepath.Join(srcDir, entry.Name())
		dstPath := filepath.Join(dstDir, entry.Name())
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			continue
		case info.IsDir():
			if err := syncUserProfileTree(ctx, srcPath, dstPath, res); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFileAtomic(ctx, srcPath, dstPath); err != nil {
				return fmt.Errorf("%s: %w", entry.Name(), err)
			}
			res.SnippetFilesCopied++
		}
	}
	return nil
}

// copyFileAtomic streams src into a private temp file in dst's directory,
// fsyncs it, and renames it over dst. It never loads the full file into memory
// and leaves no temp file behind on failure.
func copyFileAtomic(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("source is not a regular file")
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), syncTempFilePattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	buf := make([]byte, 32<<10)
	if _, err := io.CopyBuffer(tmp, &syncContextReader{ctx: ctx, r: in}, buf); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closeErr := tmp.Close()
	tmp = nil
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	committed = true
	return fsyncDir(filepath.Dir(dst))
}

type syncContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *syncContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// syncExtensions copies first-level source extension directories that are not
// already present in the isolated target. Hidden entries (including
// .obsolete), files, and symlinks are skipped. Existing target extension
// directories are never overwritten or removed.
func syncExtensions(ctx context.Context, opts SyncOptions, res *SyncResult) error {
	if err := validateSyncSource("extensions source", opts.ExtensionsSource); err != nil {
		return err
	}
	if err := validateSyncTarget("extensions dir", opts.ExtensionsDir); err != nil {
		return err
	}
	if syncPathsOverlap(opts.ExtensionsSource, opts.ExtensionsDir) {
		return errors.New("extensions source must not overlap the code-server extensions dir")
	}
	// The root is always private; copied extensions below it keep their own
	// source permissions and can never widen this root.
	if err := ensureSyncDir(opts.ExtensionsDir); err != nil {
		return fmt.Errorf("prepare target extensions dir: %w", err)
	}
	entries, err := os.ReadDir(opts.ExtensionsSource)
	if err != nil {
		return err
	}
	errs := &syncErrorList{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		// Hide all dot entries, including VS Code's .obsolete marker.
		if strings.HasPrefix(name, ".") {
			res.ExtensionsSkipped++
			continue
		}
		info, err := entry.Info()
		if err != nil {
			res.ExtensionsFailed++
			errs.add(fmt.Errorf("inspect extension %q: %w", name, err))
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			res.ExtensionsSkipped++
			continue
		}
		dst := filepath.Join(opts.ExtensionsDir, name)
		if _, err := os.Lstat(dst); err == nil {
			res.ExtensionsSkipped++
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			res.ExtensionsFailed++
			errs.add(fmt.Errorf("inspect target extension %q: %w", name, err))
			continue
		}
		copied, err := copyExtension(ctx, filepath.Join(opts.ExtensionsSource, name), dst, opts.ExtensionsDir)
		if err != nil {
			res.ExtensionsFailed++
			errs.add(fmt.Errorf("copy extension %q: %w", name, err))
			continue
		}
		if copied {
			res.ExtensionsCopied++
		} else {
			res.ExtensionsSkipped++
		}
	}
	return errs.err()
}

// copyExtension copies one extension into a .partial-* temp directory under
// the already-private target root, then renames it into place. On any failure
// the temp tree is removed and any already-present target extension remains
// untouched.
func copyExtension(ctx context.Context, srcDir, dstDir, targetRoot string) (bool, error) {
	tmpDir, err := os.MkdirTemp(targetRoot, extensionPartialPref+filepath.Base(dstDir)+"-")
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := copyDirPreserve(ctx, srcDir, tmpDir); err != nil {
		return false, err
	}
	// Recheck after the copy: an extension installed by code-server while we
	// were copying must win, not be replaced by the desktop copy.
	if _, err := os.Lstat(dstDir); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.Rename(tmpDir, dstDir); err != nil {
		return false, err
	}
	committed = true
	if err := fsyncDir(targetRoot); err != nil {
		return false, err
	}
	return true, nil
}

// copyDirPreserve recursively copies srcDir into the existing, empty dstDir
// (or a fresh temp root) while preserving permission/executable bits. Symlinks
// and non-regular files are skipped rather than followed.
func copyDirPreserve(ctx context.Context, srcDir, dstDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.IsDir() {
		return errors.New("source is not a directory")
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", entry.Name(), err)
		}
		srcPath := filepath.Join(srcDir, entry.Name())
		dstPath := filepath.Join(dstDir, entry.Name())
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			continue
		case info.IsDir():
			if err := os.Mkdir(dstPath, 0o700); err != nil {
				return err
			}
			if err := copyDirPreserve(ctx, srcPath, dstPath); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFilePreserve(ctx, srcPath, dstPath, info.Mode().Perm()); err != nil {
				return fmt.Errorf("%s: %w", entry.Name(), err)
			}
		}
	}
	// Apply the source directory mode only after its children are written so
	// a read-only source directory does not block the copy.
	return os.Chmod(dstDir, srcInfo.Mode().Perm())
}

// copyFilePreserve streams a regular file while preserving its permission
// bits (including the executable bits extensions rely on).
func copyFilePreserve(ctx context.Context, src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("source is not a regular file")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = out.Close()
		}
	}()
	buf := make([]byte, 32<<10)
	if _, err := io.CopyBuffer(out, &syncContextReader{ctx: ctx, r: in}, buf); err != nil {
		return err
	}
	// Chmod explicitly: the process umask may have masked the create mode.
	if err := out.Chmod(perm); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	return nil
}

func validateSyncSource(kind, path string) error {
	if path == "" {
		return fmt.Errorf("%s is required", kind)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%s must not contain a NUL byte", kind)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be an absolute path", kind)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%s must be an existing absolute directory", kind)
	}
	return nil
}

func validateSyncTarget(kind, path string) error {
	if path == "" {
		return fmt.Errorf("%s is required", kind)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%s must not contain a NUL byte", kind)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be an absolute path", kind)
	}
	return nil
}

// ensureSyncDir creates/reuses a private 0700 directory and refuses to follow
// a symlink at the final path component.
func ensureSyncDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("path exists but is not a directory")
		}
		return os.Chmod(path, 0o700)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err = os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("path is not a directory")
	}
	return os.Chmod(path, 0o700)
}

func fsyncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func syncPathsOverlap(a, b string) bool {
	if syncRawPathsOverlap(a, b) {
		return true
	}
	// Also compare resolved locations so a symlinked source cannot alias its
	// target (config validation uses the same rule).
	return syncRawPathsOverlap(syncResolvedPath(a), syncResolvedPath(b))
}

func syncRawPathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

func syncResolvedPath(path string) string {
	if path == "" {
		return ""
	}
	clean := filepath.Clean(path)
	suffix := ""
	cur := clean
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if suffix == "" {
				return resolved
			}
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		suffix = filepath.Join(filepath.Base(cur), suffix)
		cur = parent
	}
}

// syncErrorList keeps the returned/logged error bounded when many extension
// copies fail in one large source directory.
type syncErrorList struct {
	errs  []error
	total int
}

func (l *syncErrorList) add(err error) {
	l.total++
	if len(l.errs) < maxSyncErrorDetails {
		l.errs = append(l.errs, err)
	}
}

func (l *syncErrorList) err() error {
	if l.total == 0 {
		return nil
	}
	err := errors.Join(l.errs...)
	if l.total > len(l.errs) {
		return fmt.Errorf("%w (and %d more errors)", err, l.total-len(l.errs))
	}
	return err
}
