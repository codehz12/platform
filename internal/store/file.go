package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// readRegularFile 读取一个普通文件；不跟随符号链接，并区分“不存在”。
// 仅用于 state.json/devices.json 这类管理文件；返回文件不存在时是
// fs.ErrNotExist（未包装），由调用方映射到 session/auth 的 NotFound 哨兵。
func readRegularFile(path, label string) ([]byte, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a symlink", label)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", label)
		}
	case errors.Is(err, fs.ErrNotExist):
		return nil, fs.ErrNotExist
	default:
		return nil, fmt.Errorf("inspect %s: %w", label, ioCause(err))
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("read %s: %w", label, ioCause(err))
	}
	return data, nil
}

// writeFileAtomic 在 dir 内创建 0600 临时文件，写全并 fsync 后关闭，再
// rename 覆盖 target，最后 fsync 目录。任何一步失败都会清理临时文件并返回
// 错误；rename 成功前的失败不会破坏旧文件。
func writeFileAtomic(dir, target string, data []byte, label string) error {
	f, err := os.CreateTemp(dir, "."+filepath.Base(target)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary %s: %w", label, ioCause(err))
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("set temporary %s permissions: %w", label, ioCause(err))
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write temporary %s: %w", label, ioCause(err))
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync temporary %s: %w", label, ioCause(err))
	}
	if err := f.Close(); err != nil {
		f = nil
		return fmt.Errorf("close temporary %s: %w", label, ioCause(err))
	}
	f = nil

	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("replace %s: %w", label, ioCause(err))
	}
	// rename 已生效，临时文件不再是独立路径，无需清理。
	cleanup = false

	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync directory after replacing %s: %w", label, err)
	}
	return nil
}

// syncDir fsync 目录项，确保 rename 在崩溃后仍可恢复。
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return ioCause(err)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return ioCause(syncErr)
	}
	if closeErr != nil {
		return ioCause(closeErr)
	}
	return nil
}
