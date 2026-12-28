package pty

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// shellPath 按服务端环境决定 shell：$SHELL 非空则用它；否则 /bin/bash 存在则用；
// 最后回退到 /bin/sh。客户端参数不参与选择。
func shellPath() string {
	if shell := os.Getenv("SHELL"); shell != "" {
		return shell
	}
	if info, err := os.Stat("/bin/bash"); err == nil && !info.IsDir() {
		return "/bin/bash"
	}
	return "/bin/sh"
}

// shellEnv 继承服务端环境，但强制 TERM=xterm-256color（移除已有 TERM 条目）。
func shellEnv() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "TERM=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "TERM=xterm-256color")
}

// ptyExitInfo 是 pty.exit 载荷中的退出状态；二者互斥，无法取得时为 nil。
type ptyExitInfo struct {
	exitCode *int
	signal   *string
}

type ptyExitPayload struct {
	Reason   string  `json:"reason"`
	ExitCode *int    `json:"exitCode"`
	Signal   *string `json:"signal"`
}

// exitInfoFromWait 从 cmd.Wait 的错误解析退出码或终止信号。
func exitInfoFromWait(err error) ptyExitInfo {
	if err == nil {
		code := 0
		return ptyExitInfo{exitCode: &code}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			switch {
			case ws.Exited():
				code := ws.ExitStatus()
				return ptyExitInfo{exitCode: &code}
			case ws.Signaled():
				name := signalName(ws.Signal())
				return ptyExitInfo{signal: &name}
			}
		}
		if code := ee.ExitCode(); code >= 0 {
			return ptyExitInfo{exitCode: &code}
		}
	}
	return ptyExitInfo{}
}

// marshalExitPayload 生成 pty.exit 的 UTF-8 JSON payload。
func marshalExitPayload(reason string, info ptyExitInfo) []byte {
	b, err := json.Marshal(ptyExitPayload{
		Reason:   reason,
		ExitCode: info.exitCode,
		Signal:   info.signal,
	})
	if err != nil {
		// 这些字段不会导致编码失败；保留一个合法的兜底载荷。
		return []byte(`{"reason":"` + reason + `","exitCode":null,"signal":null}`)
	}
	return b
}

func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGILL:
		return "SIGILL"
	case syscall.SIGTRAP:
		return "SIGTRAP"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGBUS:
		return "SIGBUS"
	case syscall.SIGFPE:
		return "SIGFPE"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGUSR1:
		return "SIGUSR1"
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGUSR2:
		return "SIGUSR2"
	case syscall.SIGPIPE:
		return "SIGPIPE"
	case syscall.SIGALRM:
		return "SIGALRM"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGCHLD:
		return "SIGCHLD"
	case syscall.SIGCONT:
		return "SIGCONT"
	case syscall.SIGSTOP:
		return "SIGSTOP"
	case syscall.SIGTSTP:
		return "SIGTSTP"
	case syscall.SIGTTIN:
		return "SIGTTIN"
	case syscall.SIGTTOU:
		return "SIGTTOU"
	case syscall.SIGURG:
		return "SIGURG"
	case syscall.SIGXCPU:
		return "SIGXCPU"
	case syscall.SIGXFSZ:
		return "SIGXFSZ"
	case syscall.SIGVTALRM:
		return "SIGVTALRM"
	case syscall.SIGPROF:
		return "SIGPROF"
	case syscall.SIGWINCH:
		return "SIGWINCH"
	case syscall.SIGIO:
		return "SIGIO"
	case syscall.SIGSYS:
		return "SIGSYS"
	default:
		return fmt.Sprintf("SIG%d", int(sig))
	}
}

// signalSession 向 shell 的进程组以及同一 session 内的所有进程发送信号。
// shell 由 creack/pty 以 Setsid 启动，pid 即 session id 与进程组 id；扫描 /proc
// 覆盖交互式 shell 作业控制产生的其他进程组（前台/后台作业），避免留下孤儿。
func signalSession(sessionID int, sig syscall.Signal) {
	if sessionID <= 0 {
		return
	}
	_ = syscall.Kill(-sessionID, sig)
	for _, pid := range sessionPIDs(sessionID) {
		if pid > 0 {
			_ = syscall.Kill(pid, sig)
		}
	}
}

// sessionPIDs 读取 /proc 返回 session id 为 sid 的进程。非 Linux 或无 /proc
// 时返回 nil，调用方仍会执行进程组 kill。
func sessionPIDs(sid int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile("/proc/" + name + "/stat")
		if err != nil {
			continue
		}
		// /proc/<pid>/stat: pid (comm) state ppid pgrp session ...
		// comm 可包含空格与右括号，取最后一个 ')' 之后再切分。
		text := string(data)
		idx := strings.LastIndexByte(text, ')')
		if idx < 0 || idx+1 >= len(text) {
			continue
		}
		fields := strings.Fields(text[idx+1:])
		// fields[0]=state, [1]=ppid, [2]=pgrp, [3]=session
		if len(fields) < 4 {
			continue
		}
		session, err := strconv.Atoi(fields[3])
		if err != nil {
			continue
		}
		if session == sid {
			pids = append(pids, pid)
		}
	}
	return pids
}
