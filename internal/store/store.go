// Package store 实现状态目录的单实例锁、state.json/devices.json 的原子读写
// 与插件私有目录准备。
//
// 目录布局与不变量见 design/server/storage.md：
//
//	<stateDir>/state.json              Session 元数据（内核唯一写者）
//	<stateDir>/devices.json            已配对设备记录
//	<stateDir>/plugins/<pluginId>/     插件私有临时目录（启动前清空）
//	<runtimeDir>/                      插件 socket、管理 socket 与锁文件（不持久）
//
// 本包只单向依赖 internal/session 与 internal/auth，它们不反向依赖 store。
// 读取损坏/未知版本/无关键字段的状态时返回明确错误并保留现场；写入一律
// 同目录临时文件 + fsync + rename + fsync 目录；同一 stateDir 同时只允许一个
// 内核持有锁。
package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"platform/internal/auth"
	"platform/internal/session"
)

// ErrLocked 表示状态目录已经被另一个内核实例锁定（或同一 runtime 目录的
// 锁文件已被占用）。Lock 在锁冲突时返回该错误（可直接比较或用 errors.Is）。
var ErrLocked = errors.New("store: state directory already locked")

// Store 是状态/运行目录的访问器，由内核唯一持有。
//
// Lock 持有两个排他 flock：runtimeDir 下的 lock 文件（进程间约定）和
// stateDir 目录本身（保证即使两个内核配置了不同的 runtimeDir，同一
// stateDir 也只允许一个内核）。两者都在 Unlock/Close 时释放；lock 文件
// 不删除，避免与后来者产生 unlink/flock 竞态。
type Store struct {
	stateDir   string
	runtimeDir string

	mu           sync.Mutex
	lockFile     *os.File // <runtimeDir>/lock 的排他锁
	stateDirLock *os.File // stateDir 目录本身的排他锁
}

// New 构造状态存储访问器。它不创建目录、不获取锁、不读写文件。
func New(stateDir, runtimeDir string) *Store {
	return &Store{stateDir: stateDir, runtimeDir: runtimeDir}
}

// 编译期确认 Store 满足下层定义的持久化接口。
var (
	_ session.Store = (*Store)(nil)
	_ auth.Store    = (*Store)(nil)
)

// checkAbsoluteDir 校验并清理目录参数。stateDir/runtimeDir 必须是绝对路径，
// 不能是文件系统根目录（避免对根目录 chmod 0700 之类的误操作）。
func checkAbsoluteDir(raw, name string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("store: %s must be set", name)
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("store: %s contains a NUL byte", name)
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("store: %s must be an absolute path", name)
	}
	clean := filepath.Clean(raw)
	if clean == string(filepath.Separator) {
		return "", fmt.Errorf("store: %s must not be the filesystem root", name)
	}
	return clean, nil
}

func (s *Store) stateDirPath() (string, error) {
	if s == nil {
		return "", errors.New("store: nil store")
	}
	return checkAbsoluteDir(s.stateDir, "stateDir")
}

func (s *Store) runtimeDirPath() (string, error) {
	if s == nil {
		return "", errors.New("store: nil store")
	}
	return checkAbsoluteDir(s.runtimeDir, "runtimeDir")
}

// ensurePrivateDir 确保 path 是真实目录并收紧为 0700。
//
// 已存在的符号链接/非目录一律报错（不跟随链接），避免把状态目录指向
// 非预期位置；新建目录后显式 chmod，避免受进程 umask 影响。
func ensurePrivateDir(path, label string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", label)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", label)
		}
		if err := os.Chmod(path, 0o700); err != nil {
			return fmt.Errorf("set %s permissions: %w", label, ioCause(err))
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", label, ioCause(err))
		}
		if err := os.Chmod(path, 0o700); err != nil {
			return fmt.Errorf("set %s permissions: %w", label, ioCause(err))
		}
		return nil
	default:
		return fmt.Errorf("inspect %s: %w", label, ioCause(err))
	}
}

// checkExistingDir 检查读取路径上的目录是否为真实目录（不创建、不改权限）。
// 目录不存在时返回 fs.ErrNotExist，调用方据此区分“首次启动”与损坏。
func checkExistingDir(path, label string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", label)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", label)
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return fs.ErrNotExist
	default:
		return fmt.Errorf("inspect %s: %w", label, ioCause(err))
	}
}

// ioCause 去掉 *os.PathError 等包装中的绝对路径，只保留底层原因，避免管理
// 错误信息泄露不必要的宿主路径。
func ioCause(err error) error {
	if err == nil {
		return nil
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	var se *os.SyscallError
	if errors.As(err, &se) {
		return se.Err
	}
	return err
}

// Lock 获取同一状态目录的单实例排他锁；已被占用时返回 ErrLocked。
//
// 行为：
//   - 校验 stateDir/runtimeDir 为非根目录的绝对路径；
//   - 创建 stateDir、runtimeDir（若不存在）并收紧为 0700；符号链接或非目录报错；
//   - 对 stateDir 目录本身与 <runtimeDir>/lock（0600 普通文件）分别取
//     LOCK_EX|LOCK_NB 排他 flock；
//   - 同一 Store 重复调用 Lock 是幂等的（已持锁时直接返回 nil）；
//   - 获取失败时不保留任何部分锁或文件描述符，也不删除 lock 文件。
//
// Unlock/Close 释放锁。调用方应先 Lock 再读写状态文件。
func (s *Store) Lock() error {
	if s == nil {
		return errors.New("store: nil store")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.lockFile != nil || s.stateDirLock != nil {
		return nil
	}

	stateDir, err := s.stateDirPath()
	if err != nil {
		return err
	}
	runtimeDir, err := s.runtimeDirPath()
	if err != nil {
		return err
	}
	if err := ensurePrivateDir(stateDir, "state directory"); err != nil {
		return fmt.Errorf("store: lock state directory: %w", err)
	}
	if err := ensurePrivateDir(runtimeDir, "runtime directory"); err != nil {
		return fmt.Errorf("store: lock state directory: %w", err)
	}

	// 先锁 stateDir 本身：即使两个内核配置了不同的 runtimeDir，也不能同时
	// 使用同一 stateDir。随后再锁 runtimeDir 下的约定锁文件。
	dirLock, err := openDirLock(stateDir)
	if err != nil {
		return err
	}
	lockFile, err := openLockFile(filepath.Join(runtimeDir, "lock"))
	if err != nil {
		_ = releaseFileLock(dirLock)
		return err
	}

	s.stateDirLock = dirLock
	s.lockFile = lockFile
	return nil
}

// openDirLock 对 stateDir 目录取排他 flock。Linux 上目录 fd 支持 flock。
func openDirLock(stateDir string) (*os.File, error) {
	f, err := os.Open(stateDir)
	if err != nil {
		return nil, fmt.Errorf("store: open state directory for locking: %w", ioCause(err))
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("store: inspect state directory for locking: %w", ioCause(err))
	}
	if !info.IsDir() {
		_ = f.Close()
		return nil, errors.New("store: state directory is not a directory")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("store: lock state directory: %w", err)
	}
	return f, nil
}

// openLockFile 创建/打开 runtimeDir/lock 并取排他 flock。锁文件必须保持
// 存在（不 unlink），权限 0600。
func openLockFile(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("store: runtime lock file is a symlink")
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("store: runtime lock file is not a regular file")
		}
	case errors.Is(err, fs.ErrNotExist):
		// 首次启动，下面创建。
	default:
		return nil, fmt.Errorf("store: inspect runtime lock file: %w", ioCause(err))
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: open runtime lock file: %w", ioCause(err))
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("store: set runtime lock file permissions: %w", ioCause(err))
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("store: lock state directory: %w", err)
	}
	return f, nil
}

// releaseFileLock 解锁并关闭 fd；即使解锁失败也会尝试关闭。
func releaseFileLock(f *os.File) error {
	if f == nil {
		return nil
	}
	var errs []error
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		errs = append(errs, err)
	}
	if err := f.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Unlock 释放单实例排他锁。未持锁时返回 nil（幂等）；失败时仍尽力释放
// 其余描述符并把锁状态清空。不删除 lock 文件。
func (s *Store) Unlock() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releaseLocked()
}

func (s *Store) releaseLocked() error {
	var errs []error
	if s.lockFile != nil {
		if err := releaseFileLock(s.lockFile); err != nil {
			errs = append(errs, fmt.Errorf("store: release runtime lock: %w", err))
		}
		s.lockFile = nil
	}
	if s.stateDirLock != nil {
		if err := releaseFileLock(s.stateDirLock); err != nil {
			errs = append(errs, fmt.Errorf("store: release state directory lock: %w", err))
		}
		s.stateDirLock = nil
	}
	return errors.Join(errs...)
}

// Close 释放存储访问器持有的资源（锁与文件描述符）。幂等；即使仍持锁也会
// 先释放再关闭。cmd 的关闭顺序是先 Unlock 再 Close，两者都幂等。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releaseLocked()
}

// validatePluginID 校验插件 ID 是安全的单段路径名：非空、不是 "."/".."、
// 不含路径分隔符与 NUL。只接受单段名，避免逃离 <stateDir>/plugins。
func validatePluginID(pluginID string) error {
	switch {
	case pluginID == "":
		return errors.New("store: pluginId is required")
	case pluginID == "." || pluginID == "..":
		return fmt.Errorf("store: invalid pluginId %q", pluginID)
	case strings.ContainsRune(pluginID, '\x00'):
		return errors.New("store: invalid pluginId: contains a NUL byte")
	case strings.ContainsAny(pluginID, `/\`):
		return fmt.Errorf("store: invalid pluginId %q: must be a single path segment", pluginID)
	case strings.TrimSpace(pluginID) == "":
		return errors.New("store: pluginId is required")
	}
	return nil
}

// PreparePluginDir 创建并在插件启动前清空 <stateDir>/plugins/<pluginId>/，
// 返回该目录的宿主绝对路径（清理后重新创建的 0700 目录）。
//
// pluginID 必须是单段安全名称；plugins 目录或目标位置是符号链接时拒绝，
// 不跟随链接。只会清空目标插件目录，不影响其它插件目录。
func (s *Store) PreparePluginDir(pluginID string) (string, error) {
	stateDir, err := s.stateDirPath()
	if err != nil {
		return "", err
	}
	if err := validatePluginID(pluginID); err != nil {
		return "", err
	}
	if err := ensurePrivateDir(stateDir, "state directory"); err != nil {
		return "", fmt.Errorf("store: prepare plugin directory: %w", err)
	}
	pluginsDir := filepath.Join(stateDir, "plugins")
	if err := ensurePrivateDir(pluginsDir, "plugins directory"); err != nil {
		return "", fmt.Errorf("store: prepare plugin directory: %w", err)
	}
	target := filepath.Join(pluginsDir, pluginID)
	if filepath.Dir(target) != pluginsDir {
		return "", fmt.Errorf("store: prepare plugin directory: pluginId %q escapes the plugins directory", pluginID)
	}

	info, err := os.Lstat(target)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("store: prepare plugin directory: plugin directory is a symlink")
		}
		if err := os.RemoveAll(target); err != nil {
			return "", fmt.Errorf("store: prepare plugin directory: clear old content: %w", ioCause(err))
		}
	case errors.Is(err, fs.ErrNotExist):
		// 尚无旧目录，直接创建。
	default:
		return "", fmt.Errorf("store: prepare plugin directory: inspect plugin directory: %w", ioCause(err))
	}

	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", fmt.Errorf("store: prepare plugin directory: create plugin directory: %w", ioCause(err))
	}
	if err := os.Chmod(target, 0o700); err != nil {
		return "", fmt.Errorf("store: prepare plugin directory: set plugin directory permissions: %w", ioCause(err))
	}
	return target, nil
}
