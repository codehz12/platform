// Command platform-code-server is the managed built-in code-server runtime
// plugin. It launches an isolated loopback code-server process, waits for
// /healthz, registers its upstream through host.webapp.register, and cleans up
// the process tree on shutdown. code-server itself is an external dependency.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"platform/internal/codeserver"
	"platform/pkg/pluginkit"
)

const (
	pluginID   = "code-server"
	pluginVer  = "0.1.0"
	appID      = "code-server"
	appName    = "code-server"
	capability = "webapp.runtime.v1"
)

type codeServerPlugin struct {
	opts   codeserver.Options
	logger *slog.Logger

	mu         sync.Mutex
	host       pluginkit.WebAppHost
	adapter    *codeserver.Adapter
	registered bool
	stopping   atomic.Bool
}

func newPlugin(opts codeserver.Options, logger *slog.Logger) (*codeServerPlugin, error) {
	if _, err := codeserver.New(opts); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	return &codeServerPlugin{opts: opts, logger: logger}, nil
}

func (p *codeServerPlugin) PluginID() string       { return pluginID }
func (p *codeServerPlugin) Version() string        { return pluginVer }
func (p *codeServerPlugin) Capabilities() []string { return []string{capability} }

// Init returns before code-server startup so the pluginhost handshake timeout
// is not consumed by process launch/health. The app is registered only after
// code-server is healthy.
func (p *codeServerPlugin) Init(ctx context.Context, host pluginkit.Host) error {
	webHost, ok := host.(pluginkit.WebAppHost)
	if !ok {
		return errors.New("platform-code-server: host does not implement WebAppHost")
	}
	p.mu.Lock()
	p.host = webHost
	p.mu.Unlock()
	go p.run(ctx)
	return nil
}

func (p *codeServerPlugin) run(parent context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter, err := codeserver.New(p.opts)
	if err != nil {
		p.logger.Error("code-server configuration is invalid", "error", err)
		os.Exit(1)
	}
	if err := adapter.Start(ctx); err != nil {
		p.logger.Error("code-server failed to start; app will not be registered", "error", err)
		os.Exit(1)
	}
	p.mu.Lock()
	p.adapter = adapter
	host := p.host
	p.mu.Unlock()
	if host == nil {
		p.logger.Error("code-server host API is unavailable")
		_ = adapter.Stop(context.Background())
		os.Exit(1)
	}
	regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = host.WebAppRegister(regCtx, pluginkit.WebAppInfo{AppID: appID, Name: appName, UpstreamURL: adapter.URL().String()})
	regCancel()
	if err != nil {
		p.logger.Error("code-server app registration failed", "error", err)
		_ = adapter.Stop(context.Background())
		os.Exit(1)
	}
	p.mu.Lock()
	p.registered = true
	p.mu.Unlock()
	p.logger.Info("code-server app registered", "appId", appID, "capabilities", p.Capabilities())

	select {
	case <-adapter.Done():
		if p.stopping.Load() {
			return
		}
		p.logger.Error("code-server became unavailable; plugin exiting without automatic restart")
		p.unregisterAndCleanup()
		os.Exit(1)
	case <-parent.Done():
		// pluginhost shutdown invokes Shutdown; let it perform ordered cleanup.
	}
}

func (p *codeServerPlugin) unregisterAndCleanup() {
	p.mu.Lock()
	host := p.host
	adapter := p.adapter
	registered := p.registered
	p.registered = false
	p.mu.Unlock()
	if host != nil && registered {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = host.WebAppUnregister(ctx, appID)
		cancel()
	}
	if adapter != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = adapter.Stop(ctx)
		cancel()
	}
}

func (p *codeServerPlugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	return pluginkit.Result{}, &pluginkit.Error{Code: "protocol.unsupported", Message: "platform-code-server: no client capability", Retryable: false}
}

func (p *codeServerPlugin) Apply(ctx context.Context, frame pluginkit.ApplyFrame) error { return nil }

func (p *codeServerPlugin) Shutdown(ctx context.Context) error {
	p.stopping.Store(true)
	p.unregisterAndCleanup()
	return nil
}

func main() {
	mode := flag.String("mode", "launch", "launch")
	command := flag.String("command", "code-server", "code-server executable")
	workspace := flag.String("workspace", "", "existing workspace directory")
	userDataDir := flag.String("user-data-dir", "", "isolated code-server user data dir")
	extensionsDir := flag.String("extensions-dir", "", "isolated code-server extensions dir")
	socketPath := flag.String("socket", "", "local RPC Unix socket path (provided by pluginhost)")
	dataDir := flag.String("data-dir", "", "plugin data directory (provided by pluginhost)")
	flag.Parse()
	if *socketPath == "" || *dataDir == "" {
		fmt.Fprintln(os.Stderr, "platform-code-server: missing required --socket/--data-dir")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "platform-code-server: unexpected arguments: %v\n", flag.Args())
		os.Exit(2)
	}
	if !strings.EqualFold(strings.TrimSpace(*mode), "launch") {
		fmt.Fprintln(os.Stderr, "platform-code-server: only --mode=launch is supported")
		os.Exit(2)
	}
	if strings.TrimSpace(*workspace) == "" || strings.TrimSpace(*userDataDir) == "" || strings.TrimSpace(*extensionsDir) == "" {
		fmt.Fprintln(os.Stderr, "platform-code-server: --workspace, --user-data-dir and --extensions-dir are required")
		os.Exit(2)
	}
	configFile := filepath.Join(*dataDir, "code-server-config.yaml")
	opts := codeserver.Options{
		Command:       *command,
		Workspace:     *workspace,
		UserDataDir:   *userDataDir,
		ExtensionsDir: *extensionsDir,
		ConfigFile:    configFile,
		Logger:        slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	plugin, err := newPlugin(opts, opts.Logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "platform-code-server: %v\n", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := pluginkit.Serve(ctx, *socketPath, *dataDir, plugin); err != nil {
		fmt.Fprintf(os.Stderr, "platform-code-server: %v\n", err)
		os.Exit(1)
	}
}
