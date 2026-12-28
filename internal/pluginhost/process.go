package pluginhost

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// validatePluginID 要求插件 ID 是单段安全名称（用于 socket/数据目录路径）。
func validatePluginID(pluginID string) error {
	switch {
	case pluginID == "":
		return errors.New("pluginhost: pluginId is required")
	case pluginID == "." || pluginID == "..":
		return fmt.Errorf("pluginhost: invalid pluginId %q", pluginID)
	case strings.ContainsRune(pluginID, '\x00'):
		return errors.New("pluginhost: invalid pluginId: contains a NUL byte")
	case strings.ContainsAny(pluginID, `/\`):
		return fmt.Errorf("pluginhost: invalid pluginId %q: must be a single path segment", pluginID)
	case strings.TrimSpace(pluginID) == "":
		return errors.New("pluginhost: pluginId is required")
	}
	return nil
}

// ensurePrivateDir 创建/校验一个 0700 目录；拒绝符号链接和非目录。
func ensurePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("pluginhost: %s is a symlink", dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("pluginhost: %s is not a directory", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("pluginhost: chmod %s: %w", dir, err)
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("pluginhost: create %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("pluginhost: chmod %s: %w", dir, err)
		}
		return nil
	default:
		return fmt.Errorf("pluginhost: inspect %s: %w", dir, err)
	}
}

// prepareSocketPath 为插件准备 <runtimeDir>/plugins/<pluginId>.sock：
// 目录 0700；只清理陈旧 socket 文件（不删除普通文件/目录/符号链接）。
func (m *Manager) prepareSocketPath(pluginID string) (string, error) {
	if err := validatePluginID(pluginID); err != nil {
		return "", err
	}
	if m.cfg == nil || strings.TrimSpace(m.cfg.RuntimeDir) == "" {
		return "", errors.New("pluginhost: runtime dir is not configured")
	}
	runtimeDir, err := filepath.Abs(m.cfg.RuntimeDir)
	if err != nil {
		return "", fmt.Errorf("pluginhost: resolve runtime dir: %w", err)
	}
	pluginsDir := filepath.Join(runtimeDir, "plugins")
	if err := ensurePrivateDir(pluginsDir); err != nil {
		return "", fmt.Errorf("pluginhost: prepare plugin runtime directory: %w", err)
	}
	socketPath := filepath.Join(pluginsDir, pluginID+".sock")
	info, err := os.Lstat(socketPath)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 {
			return "", fmt.Errorf("pluginhost: socket path %s exists and is not a socket; refusing to remove", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return "", fmt.Errorf("pluginhost: remove stale socket %s: %w", socketPath, err)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return "", fmt.Errorf("pluginhost: inspect socket path %s: %w", socketPath, err)
	}
	return socketPath, nil
}

// removeSocketFile 只删除属于本宿主的 socket 文件；其它类型保持不动。
func removeSocketFile(path string) {
	if path == "" {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	if info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
}

// prepareDataDir 通过注入的 preparer（cmd 传入 store.PreparePluginDir）准备
// 插件数据目录；未注入时使用安全默认实现（清空 <stateDir>/plugins/<pluginId>）。
func (m *Manager) prepareDataDir(pluginID string) (string, error) {
	m.mu.Lock()
	prep := m.dataDirPrep
	m.mu.Unlock()

	var (
		dir string
		err error
	)
	if prep != nil {
		dir, err = prep(pluginID)
	} else {
		dir, err = m.defaultPrepareDataDir(pluginID)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("pluginhost: data dir preparer returned an empty path")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("pluginhost: resolve data dir: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("pluginhost: data dir %s is not accessible: %w", abs, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("pluginhost: data dir %s is not a directory", abs)
	}
	return abs, nil
}

// defaultPrepareDataDir 是未注入 preparer 时的安全默认实现：校验 ID、拒绝
// 符号链接、清空目标目录内容并重建 0700 目录。
func (m *Manager) defaultPrepareDataDir(pluginID string) (string, error) {
	if err := validatePluginID(pluginID); err != nil {
		return "", err
	}
	if m.cfg == nil || strings.TrimSpace(m.cfg.StateDir) == "" {
		return "", errors.New("pluginhost: state dir is not configured")
	}
	stateDir, err := filepath.Abs(m.cfg.StateDir)
	if err != nil {
		return "", fmt.Errorf("pluginhost: resolve state dir: %w", err)
	}
	if err := ensurePrivateDir(stateDir); err != nil {
		return "", err
	}
	pluginsDir := filepath.Join(stateDir, "plugins")
	if err := ensurePrivateDir(pluginsDir); err != nil {
		return "", err
	}
	target := filepath.Join(pluginsDir, pluginID)
	info, err := os.Lstat(target)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("pluginhost: plugin data dir %s is a symlink", target)
		}
		if err := os.RemoveAll(target); err != nil {
			return "", fmt.Errorf("pluginhost: clear plugin data dir %s: %w", target, err)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return "", fmt.Errorf("pluginhost: inspect plugin data dir %s: %w", target, err)
	}
	if err := ensurePrivateDir(target); err != nil {
		return "", err
	}
	return target, nil
}

// resolveCommand 解析插件可执行文件：含路径分隔符时直接使用；否则先查与当前
// 可执行文件同目录（发布集 bin/），再走 exec.LookPath。不经过 shell。
func resolveCommand(command string) (string, error) {
	if command == "" {
		return "", errors.New("empty command")
	}
	if strings.ContainsRune(command, os.PathSeparator) {
		return command, nil
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), command)
		if isExecutableFile(candidate) {
			return candidate, nil
		}
	}
	resolved, err := exec.LookPath(command)
	if err != nil {
		return "", fmt.Errorf("resolve plugin command %q: %w", command, err)
	}
	return resolved, nil
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// killProcessGroup 向插件所在进程组发送信号（Setpgid 使 PGID == PID）。
// 进程组不存在/已回收时退回直接信号并忽略错误。
func killProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}
	if err := syscall.Kill(-pid, sig); err == nil {
		return
	}
	_ = cmd.Process.Signal(sig)
}

// pluginLogWriter 把插件 stdout/stderr 按行写入结构化日志（不记录 payload/
// 凭据；单行超长时截断）。线程安全，供 exec 的 stdout/stderr 并发写入。
type pluginLogWriter struct {
	logger   *slog.Logger
	pluginID string
	stream   string

	mu  sync.Mutex
	buf []byte
}

func newPluginLogWriter(logger *slog.Logger, pluginID, stream string) *pluginLogWriter {
	return &pluginLogWriter{logger: logger, pluginID: pluginID, stream: stream}
}

func (w *pluginLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx < 0 {
			break
		}
		line := string(bytes.TrimRight(w.buf[:idx], "\r"))
		w.emitLocked(line)
		w.buf = w.buf[idx+1:]
	}
	// 长时间没有换行的输出也不让缓冲无界增长。
	if len(w.buf) > maxPluginLogLine {
		w.emitLocked(string(w.buf[:maxPluginLogLine]) + "...[truncated]")
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

func (w *pluginLogWriter) emitLocked(line string) {
	if line == "" || w.logger == nil {
		return
	}
	if len(line) > maxPluginLogLine {
		line = line[:maxPluginLogLine] + "...[truncated]"
	}
	w.logger.Info("plugin output", "pluginId", w.pluginID, "stream", w.stream, "line", line)
}
