package fs

import "syscall"

// syscallMkfifo 在测试中创建 FIFO（用于特殊文件语义）。
func syscallMkfifo(path string, mode uint32) error {
	return syscall.Mkfifo(path, mode)
}
