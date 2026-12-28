package fs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	pluginID         = "fs"
	pluginVersion    = "1.1.0"
	pluginCapability = "fs.v1"

	reservedPrefix    = ".platform-upload-"
	tempFileSuffix    = ".tmp"
	maxSymlinkHops    = 40
	maxPayload        = 65536
	downloadChunkSize = 32 * 1024
	uploadRetention   = 1 << 20 // 1 MiB
	listDefaultLimit  = 200
	listMaxLimit      = 1000
)

// normalizePath 校验并规范化工作区相对 POSIX 路径；根为 ""。
func normalizePath(raw string) (string, error) {
	if strings.IndexByte(raw, 0) >= 0 || !utf8.ValidString(raw) {
		return "", errInvalidPath()
	}
	if strings.HasPrefix(raw, "/") {
		return "", errInvalidPath()
	}
	clean := path.Clean(raw)
	if clean == "." || clean == "" {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errOutsideRoot()
	}
	for _, comp := range strings.Split(clean, "/") {
		if strings.HasPrefix(comp, reservedPrefix) {
			return "", errInvalidPath()
		}
	}
	return clean, nil
}

// rootName 把工作区相对路径转成传给 os.Root 的名称；根为 "."。
func rootName(p string) string {
	if p == "" {
		return "."
	}
	return p
}

// relParent 返回工作区相对路径的父目录（根为 ""）。
func relParent(p string) string {
	if p == "" {
		return ""
	}
	d := path.Dir(p)
	if d == "." || d == "/" {
		return ""
	}
	return d
}

func joinRoot(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

type stackComp struct {
	name string
	dir  bool
}

func joinStack(stack []stackComp, extra string) string {
	n := len(stack)
	if extra != "" {
		n++
	}
	if n == 0 {
		return ""
	}
	parts := make([]string, 0, n)
	for _, c := range stack {
		parts = append(parts, c.name)
	}
	if extra != "" {
		parts = append(parts, extra)
	}
	return strings.Join(parts, "/")
}

// resolveTarget 在根内逐段解析符号链接，返回不含符号链接的物理相对路径。
// 最终分量为悬空但根内的符号链接时，返回其（尚不存在的）目标路径，供新建使用。
// 任何越界（绝对目标、越过根）返回 fs.outside_root；链接成环返回 fs.io。
func (p *plugin) resolveTarget(root *os.Root, norm string) (string, error) {
	if norm == "" {
		return "", nil
	}
	pending := strings.Split(norm, "/")
	stack := make([]stackComp, 0, len(pending))
	hops := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		switch comp {
		case "":
			continue
		case ".":
			if len(stack) > 0 && !stack[len(stack)-1].dir {
				return "", errNotDir()
			}
			continue
		case "..":
			if len(stack) == 0 {
				return "", errOutsideRoot()
			}
			if !stack[len(stack)-1].dir {
				return "", errNotDir()
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if strings.HasPrefix(comp, reservedPrefix) {
			return "", errInvalidPath()
		}
		candidate := joinStack(stack, comp)
		fi, err := root.Lstat(rootName(candidate))
		if err != nil {
			if errors.Is(err, syscall.ENOENT) {
				if len(pending) == 0 {
					stack = append(stack, stackComp{name: comp})
					return joinStack(stack, ""), nil
				}
				return "", errNotFound()
			}
			return "", mapOSError(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", errIOFor("too many symbolic links")
			}
			target, rerr := p.readlinkAt(root, candidate)
			if rerr != nil {
				return "", mapOSError(rerr)
			}
			if target == "" {
				return "", errNotFound()
			}
			if strings.HasPrefix(target, "/") {
				return "", errOutsideRoot()
			}
			parts := strings.Split(target, "/")
			np := make([]string, 0, len(parts)+len(pending))
			np = append(np, parts...)
			np = append(np, pending...)
			pending = np
			continue
		}
		stack = append(stack, stackComp{name: comp, dir: fi.IsDir()})
	}
	return joinStack(stack, ""), nil
}

// resolveAndCheckTarget 跟随根内符号链接并检查目标类型/覆盖规则（write 与 upload 共用）。
func (p *plugin) resolveAndCheckTarget(root *os.Root, norm string, overwrite bool) (string, error) {
	resolved, err := p.resolveTarget(root, norm)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		return "", errIsDir()
	}
	fi, lerr := root.Lstat(rootName(resolved))
	if lerr == nil {
		if fi.IsDir() {
			return "", errIsDir()
		}
		if !fi.Mode().IsRegular() {
			return "", errNotSupported()
		}
		if !overwrite {
			return "", errExists()
		}
		return resolved, nil
	}
	if errors.Is(lerr, syscall.ENOENT) {
		parent := relParent(resolved)
		pfi, perr := root.Stat(rootName(parent))
		if perr != nil {
			return "", mapOSError(perr)
		}
		if !pfi.IsDir() {
			return "", errNotDir()
		}
		return resolved, nil
	}
	return "", mapOSError(lerr)
}

// openDirFile 返回锚定在 relDir（工作区相对、已解析或含根内符号链接）的目录文件句柄。
func (p *plugin) openDirFile(root *os.Root, relDir string) (*os.File, error) {
	droot, err := root.OpenRoot(rootName(relDir))
	if err != nil {
		return nil, err
	}
	f, ferr := droot.Open(".")
	_ = droot.Close()
	if ferr != nil {
		return nil, ferr
	}
	return f, nil
}

// renameAt 用父目录句柄锚定执行 renameat：不跟随最终分量符号链接，父目录符号链接在根内解析。
// 返回原始 OS 错误，由调用方按上下文映射。
func (p *plugin) renameAt(root *os.Root, from, to string) error {
	fromBase := path.Base(from)
	toBase := path.Base(to)
	if fromBase == "." || fromBase == ".." || toBase == "." || toBase == ".." {
		return errInvalidPath()
	}
	fromParent, err := p.openDirFile(root, relParent(from))
	if err != nil {
		return err
	}
	defer fromParent.Close()
	toParent, err := p.openDirFile(root, relParent(to))
	if err != nil {
		return err
	}
	defer toParent.Close()
	return syscall.Renameat(int(fromParent.Fd()), fromBase, int(toParent.Fd()), toBase)
}

// readlinkAt 读取 single-component 最终符号链接的目标；通过父目录句柄 + /proc/self/fd 锚定，
// 不依赖进程 cwd，也不会跟随最终分量。返回原始错误。
func (p *plugin) readlinkAt(root *os.Root, candidate string) (string, error) {
	base := path.Base(candidate)
	if base == "." || base == ".." || base == "/" || base == "" {
		return "", errInvalidPath()
	}
	d, err := p.openDirFile(root, relParent(candidate))
	if err != nil {
		return "", err
	}
	defer d.Close()
	return os.Readlink(fmt.Sprintf("/proc/self/fd/%d/%s", d.Fd(), base))
}

// chmodAndStat 在已打开的文件句柄上 chmod 并取元数据（Go 1.24 的 os.Root 没有 Chmod）。
func (p *plugin) chmodAndStat(root *os.Root, rel string, perm os.FileMode) (os.FileInfo, error) {
	f, err := root.OpenFile(rootName(rel), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, mapOSError(err)
	}
	if cerr := f.Chmod(perm); cerr != nil {
		_ = f.Close()
		return nil, mapOSError(cerr)
	}
	fi, serr := f.Stat()
	cerr := f.Close()
	if serr != nil {
		return nil, mapOSError(serr)
	}
	if cerr != nil {
		return nil, mapOSError(cerr)
	}
	return fi, nil
}

// removeAllAt 递归删除目录项：只删符号链接本身，不跟随到根外，使用根锚定的句柄递归。
func (p *plugin) removeAllAt(root *os.Root, norm string) error {
	fi, err := root.Lstat(rootName(norm))
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return root.Remove(rootName(norm))
	}
	if err := p.removeDirContents(root, norm); err != nil {
		return err
	}
	return root.Remove(rootName(norm))
}

// removeDirContents 删除 parent 根内 name 目录的全部子项（不删除该目录本身）。
func (p *plugin) removeDirContents(parent *os.Root, name string) error {
	child, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	f, err := child.Open(".")
	if err != nil {
		_ = child.Close()
		return err
	}
	names, rerr := f.Readdirnames(-1)
	cerr := f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		_ = child.Close()
		return rerr
	}
	if cerr != nil {
		_ = child.Close()
		return cerr
	}
	for _, n := range names {
		fi, lerr := child.Lstat(n)
		if lerr != nil {
			if errors.Is(lerr, syscall.ENOENT) {
				continue
			}
			_ = child.Close()
			return lerr
		}
		if fi.IsDir() {
			if rerr := p.removeDirContents(child, n); rerr != nil {
				_ = child.Close()
				return rerr
			}
			if rerr := child.Remove(n); rerr != nil && !errors.Is(rerr, syscall.ENOENT) {
				_ = child.Close()
				return rerr
			}
		} else {
			if rerr := child.Remove(n); rerr != nil && !errors.Is(rerr, syscall.ENOENT) {
				_ = child.Close()
				return rerr
			}
		}
	}
	return child.Close()
}

// openRegularForRead 跟随根内符号链接，只打开普通文件做 I/O；绝不打开特殊文件。
func (p *plugin) openRegularForRead(root *os.Root, norm string) (*os.File, os.FileInfo, error) {
	fi, err := root.Stat(rootName(norm))
	if err != nil {
		return nil, nil, mapOSError(err)
	}
	if fi.IsDir() {
		return nil, nil, errIsDir()
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, errNotSupported()
	}
	f, err := root.OpenFile(rootName(norm), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, mapOSError(err)
	}
	ffi, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		return nil, nil, mapOSError(serr)
	}
	if ffi.IsDir() {
		_ = f.Close()
		return nil, nil, errIsDir()
	}
	if !ffi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errNotSupported()
	}
	return f, ffi, nil
}

// dirIsEmpty 判断目录是否为空（不跟随最终符号链接）。
func (p *plugin) dirIsEmpty(root *os.Root, norm string) (bool, error) {
	f, err := root.OpenFile(rootName(norm), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, mapOSError(err)
	}
	names, rerr := f.Readdirnames(1)
	cerr := f.Close()
	if cerr != nil && rerr == nil {
		rerr = cerr
	}
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return false, mapOSError(rerr)
	}
	return len(names) == 0, nil
}

func randomID(prefix string, nbytes int) (string, error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}

// createTempFile 在 parent（已解析的物理目录）下创建保留前缀的临时文件。
// private=true 时创建后收紧为 0600，并返回按默认 umask 得到的权限供提交时恢复。
func (p *plugin) createTempFile(root *os.Root, parent string, private bool) (rel string, f *os.File, defaultPerm os.FileMode, err error) {
	for attempt := 0; attempt < 8; attempt++ {
		token, rerr := randomID("", 12)
		if rerr != nil {
			return "", nil, 0, errIO()
		}
		rel = joinRoot(parent, reservedPrefix+token+tempFileSuffix)
		f, err = root.OpenFile(rootName(rel), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EEXIST) {
			f = nil
			continue
		}
		return "", nil, 0, mapOSError(err)
	}
	if f == nil {
		return "", nil, 0, errIO()
	}
	fi, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		_ = root.Remove(rootName(rel))
		return "", nil, 0, mapOSError(serr)
	}
	perm := fi.Mode().Perm()
	if private {
		if cerr := f.Chmod(0600); cerr != nil {
			_ = f.Close()
			_ = root.Remove(rootName(rel))
			return "", nil, 0, mapOSError(cerr)
		}
	}
	return rel, f, perm, nil
}

func writeAll(f *os.File, data []byte) error {
	for len(data) > 0 {
		n, err := f.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func writeAllAt(f *os.File, data []byte, off int64) error {
	written := 0
	for written < len(data) {
		n, err := f.WriteAt(data[written:], off+int64(written))
		if n > 0 {
			written += n
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// hashRootFile 流式计算根内文件的 SHA-256（小写 hex），不把整文件读入内存。
func (p *plugin) hashRootFile(root *os.Root, rel string) (string, error) {
	f, err := root.OpenFile(rootName(rel), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", mapOSError(err)
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, downloadChunkSize)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", mapOSError(err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
