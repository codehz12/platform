// Command platform-hostterm is the optional hostterm.v1 adapter plugin process.
// It is started by internal/pluginhost only when hostterm is enabled in server
// configuration, with the additional arguments:
//
//	--sources tmux,screen --socket <runtimeDir>/plugins/hostterm.sock --data-dir <stateDir>/plugins/hostterm
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"platform/pkg/pluginkit"
	"platform/plugins/hostterm"
)

func main() {
	sourcesFlag := flag.String("sources", "tmux,screen", "comma-separated host session sources (tmux,screen)")
	socketPath := flag.String("socket", "", "local RPC Unix socket path (provided by pluginhost)")
	dataDir := flag.String("data-dir", "", "plugin data directory (provided by pluginhost)")
	flag.Parse()

	if *socketPath == "" {
		fmt.Fprintln(os.Stderr, "platform-hostterm: missing required --socket")
		os.Exit(2)
	}
	if *dataDir == "" {
		fmt.Fprintln(os.Stderr, "platform-hostterm: missing required --data-dir")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "platform-hostterm: unexpected arguments: %v\n", flag.Args())
		os.Exit(2)
	}
	var sources []string
	for _, part := range strings.Split(*sourcesFlag, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			sources = append(sources, trimmed)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := pluginkit.Serve(ctx, *socketPath, *dataDir, hostterm.New(sources)); err != nil {
		fmt.Fprintf(os.Stderr, "platform-hostterm: %v\n", err)
		os.Exit(1)
	}
}
