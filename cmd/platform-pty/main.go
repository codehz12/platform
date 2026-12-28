// Command platform-pty 是 pty.v1 服务端插件的进程入口。
//
// 由 internal/pluginhost 启动，额外附加参数：
//
//	--socket <runtimeDir>/plugins/pty.sock --data-dir <stateDir>/plugins/pty
//
// 解析参数后调用 pluginkit.Serve；缺少参数或 Serve 出错时写 stderr 并以非零码退出。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"platform/pkg/pluginkit"
	"platform/plugins/pty"
)

func main() {
	socketPath := flag.String("socket", "", "本地 RPC Unix socket 路径（由 pluginhost 传入）")
	dataDir := flag.String("data-dir", "", "插件数据目录（由 pluginhost 传入）")
	flag.Parse()

	if *socketPath == "" {
		fmt.Fprintln(os.Stderr, "platform-pty: missing required --socket")
		os.Exit(2)
	}
	if *dataDir == "" {
		fmt.Fprintln(os.Stderr, "platform-pty: missing required --data-dir")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "platform-pty: unexpected arguments: %v\n", flag.Args())
		os.Exit(2)
	}

	// 收到 SIGINT/SIGTERM 时取消上下文，由 pluginkit.Serve 负责收尾。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := pluginkit.Serve(ctx, *socketPath, *dataDir, pty.New()); err != nil {
		fmt.Fprintf(os.Stderr, "platform-pty: %v\n", err)
		os.Exit(1)
	}
}
