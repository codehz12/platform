// Command echo is a minimal example external plugin for the P1 plugin manager.
// It provides a single capability (echo.v1) and one harmless operation; it is
// not part of the platform release. Build it, package it under bin/plugin with a
// manifest v1, and install it from a locally trusted signed repository.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"platform/pkg/pluginkit"
)

// Build-time overridable defaults; the E2E suite builds a second web-extension
// demo from this same minimal plugin code with -ldflags -X.
var (
	pluginID   = "dev.example.echo"
	pluginVer  = "1.0.0"
	capability = "echo.v1"
)

type echoPlugin struct{}

func (echoPlugin) PluginID() string                           { return pluginID }
func (echoPlugin) Version() string                            { return pluginVer }
func (echoPlugin) Capabilities() []string                     { return []string{capability} }
func (echoPlugin) Init(context.Context, pluginkit.Host) error { return nil }

func (echoPlugin) HandleRequest(_ context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	if req.Op != "ping" {
		return pluginkit.Result{}, &pluginkit.Error{Code: "echo.unsupported", Message: "unsupported echo operation", Retryable: false}
	}
	return pluginkit.Result{Result: map[string]any{"echo": req.Params["message"], "value": req.Params["value"]}}, nil
}
func (echoPlugin) Apply(context.Context, pluginkit.ApplyFrame) error { return nil }
func (echoPlugin) Shutdown(context.Context) error                    { return nil }

func main() {
	socket := flag.String("socket", "", "plugin local RPC socket")
	dataDir := flag.String("data-dir", "", "plugin data directory")
	flag.Parse()
	if *socket == "" || *dataDir == "" {
		fmt.Fprintln(os.Stderr, "echo example plugin: --socket and --data-dir are required")
		os.Exit(2)
	}
	if err := pluginkit.Serve(context.Background(), *socket, *dataDir, echoPlugin{}); err != nil {
		fmt.Fprintln(os.Stderr, "echo example plugin:", err)
		os.Exit(1)
	}
}
