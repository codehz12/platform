package pty

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"platform/pkg/pluginkit"
)

// normalizeCwd 把 cwd 输入规范化为相对工作区根的 POSIX 路径（根为 ""）。
// 越出根的 .. 返回 false。
func normalizeCwd(raw string) (string, bool) {
	cleaned := path.Clean(raw)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	// path.Clean 对已通过“非绝对路径”校验的输入不会产生前导 /，这里再防御一次。
	if strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

// resolveWorkspaceRoot 校验并解析 kernel 提供的 workspaceRoot。返回值是解析
// 符号链接后的绝对目录，供 cwd 边界比较与 shell 的初始工作目录使用。
func resolveWorkspaceRoot(root string) (string, *pluginkit.Error) {
	if root == "" || strings.IndexByte(root, 0) >= 0 {
		return "", errInternal("pty: workspace root is empty or invalid")
	}
	if !filepath.IsAbs(root) {
		return "", errInternal("pty: workspace root must be an absolute path")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", errInternal("pty: workspace root is not accessible")
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", errInternal("pty: workspace root is not accessible")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errInternal("pty: workspace root is not a directory")
	}
	return filepath.Clean(resolved), nil
}

// resolveCwd 校验 create 的 cwd 参数并返回：
//   - rel：规范化后的相对路径（结果中返回给客户端）；
//   - abs：解析符号链接后的绝对目录（用作 shell 的 cmd.Dir）。
//
// 输入必须存在、是目录，且解析所有符号链接后仍在 root 内。不创建任何目录。
func resolveCwd(root, raw string) (string, string, *pluginkit.Error) {
	rel, ok := normalizeCwd(raw)
	if !ok {
		return "", "", errInvalidCwd()
	}
	candidate := root
	if rel != "" {
		candidate = filepath.Join(root, filepath.FromSlash(rel))
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", errInvalidCwd()
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", "", errInvalidCwd()
	}
	// 根本身也可能在 Init 后被替换；以 root 为锚点再确认一次仍在根内。
	relToRoot, err := filepath.Rel(root, resolved)
	if err != nil || relToRoot == ".." ||
		strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) ||
		filepath.IsAbs(relToRoot) {
		return "", "", errInvalidCwd()
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", "", errInvalidCwd()
	}
	return rel, resolved, nil
}
