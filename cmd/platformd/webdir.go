package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// defaultWebDir 从 platformd 可执行文件的位置推导发布集的 PWA 静态目录。
//
// 部署布局（design/plan/deployment.md §2/§5）为 <release>/bin/platformd 与
// <release>/web，因此优先检查可执行文件所在目录的 ../web；同时接受同目录
// web/ 的候选，方便测试或扁平布局。可执行文件若经符号链接启动，先解析真实
// 路径（避免把 ~/.local/bin 等链接目录旁的 web 误当成发布集），再回退到传入
// 路径。只有存在且可读的目录才返回；找不到时返回 ("", false)，由调用方保持
// web.dir 为空并记录诊断，不猜测其他路径，也不改变监听/安全约束。
func defaultWebDir(executablePath string) (string, bool) {
	if strings.TrimSpace(executablePath) == "" {
		return "", false
	}
	exeAbs, err := filepath.Abs(executablePath)
	if err != nil {
		return "", false
	}

	// 真实路径优先；EvalSymlinks 失败（例如测试里的占位路径）时仍尝试原路径。
	dirs := make([]string, 0, 2)
	if resolved, rerr := filepath.EvalSymlinks(exeAbs); rerr == nil {
		resolvedAbs, aerr := filepath.Abs(resolved)
		if aerr == nil {
			dirs = append(dirs, filepath.Dir(resolvedAbs))
		}
	}
	if len(dirs) == 0 || dirs[0] != filepath.Dir(exeAbs) {
		dirs = append(dirs, filepath.Dir(exeAbs))
	}

	seen := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		for _, candidate := range []string{
			filepath.Join(dir, "..", "web"), // <release>/bin/platformd -> <release>/web
			filepath.Join(dir, "web"),       // <dir>/platformd + <dir>/web
		} {
			candidate = filepath.Clean(candidate)
			if isReadableDir(candidate) {
				return candidate, true
			}
		}
	}
	return "", false
}

// isReadableDir 检查 path 是存在、可打开的目录。静态文件服务还需要目录读取
// 权限；仅存在但不可读（权限错误）不视为可用，避免启动后所有请求才失败。
func isReadableDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	// 空目录会返回 io.EOF，仍算可读；其他错误（如权限）不可读。
	return err == nil || errors.Is(err, io.EOF)
}
