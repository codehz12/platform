// Command platform-dsh is the managed built-in DSH Web runtime plugin. It owns
// the DSH launch/attach adapter and a private loopback authentication proxy,
// then registers the app through the trusted host.webapp.register Host API.
// DSH cookies/secrets never leave this process.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"platform/internal/dsh"
	"platform/internal/dshproxy"
	"platform/pkg/pluginkit"
)

const (
	pluginID   = "dsh"
	pluginVer  = "0.2.0"
	appID      = "dsh"
	appName    = "DSH"
	capability = "webapp.runtime.v1"
)

type dshPlugin struct {
	opts   dsh.Options
	logger *slog.Logger

	mu         sync.Mutex
	host       pluginkit.WebAppHost
	adapter    *dsh.Adapter
	proxy      *dshproxy.Server
	registered bool
	stopping   atomic.Bool
	runDone    chan struct{}
}

func newPlugin(opts dsh.Options, logger *slog.Logger) (*dshPlugin, error) {
	if _, err := dsh.New(opts); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	return &dshPlugin{opts: opts, logger: logger, runDone: make(chan struct{})}, nil
}

func (p *dshPlugin) PluginID() string       { return pluginID }
func (p *dshPlugin) Version() string        { return pluginVer }
func (p *dshPlugin) Capabilities() []string { return []string{capability} }

// Init must not block on DSH startup: the pluginhost handshake timeout is
// intentionally short, while DSH launch/attach can take up to 60s. The app is
// only registered after the adapter and proxy are both healthy.
func (p *dshPlugin) Init(ctx context.Context, host pluginkit.Host) error {
	webHost, ok := host.(pluginkit.WebAppHost)
	if !ok {
		return errors.New("platform-dsh: host does not implement WebAppHost")
	}
	p.mu.Lock()
	p.host = webHost
	p.mu.Unlock()
	go p.run(ctx)
	return nil
}

// attachRetryInterval controls how quickly an attach-mode plugin notices that
// the desktop DSH Web has been started after platformd. It is a variable so
// tests can shorten it.
var attachRetryInterval = 5 * time.Second

// startAdapter starts the adapter. In attach mode an initially unavailable DSH
// Web is expected when platformd starts before the desktop DSH process; keep the
// plugin alive and retry instead of exiting and leaving the managed plugin
// permanently failed (managed plugins have RestartPolicy=never). Once attached,
// the adapter's own watch loop handles later outages and secret rotation.
func (p *dshPlugin) startAdapter(ctx context.Context) (*dsh.Adapter, error) {
	attempt := 0
	for {
		adapter, err := dsh.New(p.opts)
		if err != nil {
			return nil, err
		}
		if err := adapter.Start(ctx); err == nil {
			return adapter, nil
		} else {
			attempt++
			if p.opts.Attach == "" || ctx.Err() != nil || p.stopping.Load() {
				return nil, err
			}
			if attempt == 1 {
				p.logger.Warn("attached DSH Web is not reachable yet; waiting for it", "error", err)
			} else {
				p.logger.Debug("attached DSH Web is still not reachable; retrying", "attempt", attempt, "error", err)
			}
			timer := time.NewTimer(attachRetryInterval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		}
	}
}

func (p *dshPlugin) run(parent context.Context) {
	defer close(p.runDone)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	adapter, err := p.startAdapter(ctx)
	if err != nil {
		p.logger.Error("DSH failed to start; app will not be registered", "error", err)
		os.Exit(1)
	}
	proxy, err := dshproxy.New(adapter, p.logger)
	if err != nil {
		p.logger.Error("DSH proxy configuration failed", "error", err)
		_ = adapter.Stop(context.Background())
		os.Exit(1)
	}
	if err := proxy.Start(ctx); err != nil {
		p.logger.Error("DSH proxy failed to listen", "error", err)
		_ = adapter.Stop(context.Background())
		os.Exit(1)
	}
	p.mu.Lock()
	p.adapter = adapter
	p.proxy = proxy
	host := p.host
	p.mu.Unlock()
	if host == nil {
		p.logger.Error("DSH host API is unavailable")
		_ = proxy.Shutdown(context.Background())
		_ = adapter.Stop(context.Background())
		os.Exit(1)
	}
	regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = host.WebAppRegister(regCtx, pluginkit.WebAppInfo{AppID: appID, Name: appName, UpstreamURL: proxy.URL()})
	regCancel()
	if err != nil {
		p.logger.Error("DSH app registration failed", "error", err)
		_ = proxy.Shutdown(context.Background())
		_ = adapter.Stop(context.Background())
		os.Exit(1)
	}
	p.mu.Lock()
	p.registered = true
	p.mu.Unlock()
	p.logger.Info("DSH app registered", "appId", appID, "capabilities", p.Capabilities())

	select {
	case <-adapter.Done():
		if p.stopping.Load() {
			return
		}
		p.logger.Error("DSH became unavailable; plugin exiting without automatic restart")
		p.unregisterAndCleanup()
		os.Exit(1)
	case <-p.runDoneSignal(parent):
		// parent cancellation is handled through pluginkit shutdown; just
		// return here and let Shutdown perform cleanup.
	}
}

func (p *dshPlugin) runDoneSignal(parent context.Context) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		<-parent.Done()
		close(ch)
	}()
	return ch
}

func (p *dshPlugin) unregisterAndCleanup() {
	p.mu.Lock()
	host := p.host
	proxy := p.proxy
	adapter := p.adapter
	registered := p.registered
	p.registered = false
	p.mu.Unlock()
	if host != nil && registered {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = host.WebAppUnregister(ctx, appID)
		cancel()
	}
	if proxy != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = proxy.Shutdown(ctx)
		cancel()
	}
	if adapter != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = adapter.Stop(ctx)
		cancel()
	}
}

func (p *dshPlugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	return pluginkit.Result{}, &pluginkit.Error{Code: "protocol.unsupported", Message: "platform-dsh: no client capability", Retryable: false}
}

func (p *dshPlugin) Apply(ctx context.Context, frame pluginkit.ApplyFrame) error { return nil }

func (p *dshPlugin) Shutdown(ctx context.Context) error {
	p.stopping.Store(true)
	p.unregisterAndCleanup()
	return nil
}

func main() {
	mode := flag.String("mode", "launch", "launch or attach")
	command := flag.String("command", "dsh", "DSH executable (launch mode)")
	home := flag.String("home", "", "isolated DSH_HOME (launch mode)")
	attach := flag.String("attach", "", "existing DSH Web loopback origin (attach mode)")
	secretFile := flag.String("secret-file", "", "existing DSH_HOME .credentials.yaml (attach mode)")
	socketPath := flag.String("socket", "", "local RPC Unix socket path (provided by pluginhost)")
	dataDir := flag.String("data-dir", "", "plugin data directory (provided by pluginhost)")
	flag.Parse()
	if *socketPath == "" || *dataDir == "" {
		fmt.Fprintln(os.Stderr, "platform-dsh: missing required --socket/--data-dir")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "platform-dsh: unexpected arguments: %v\n", flag.Args())
		os.Exit(2)
	}
	opts := dsh.Options{Command: *command, Home: *home, Attach: *attach, SecretFile: *secretFile}
	switch strings.ToLower(strings.TrimSpace(*mode)) {
	case "launch":
		if strings.TrimSpace(*command) == "" || strings.TrimSpace(*home) == "" {
			fmt.Fprintln(os.Stderr, "platform-dsh: launch mode requires --command and --home")
			os.Exit(2)
		}
	case "attach":
		if strings.TrimSpace(*attach) == "" || strings.TrimSpace(*secretFile) == "" {
			fmt.Fprintln(os.Stderr, "platform-dsh: attach mode requires --attach and --secret-file")
			os.Exit(2)
		}
	case "":
		fmt.Fprintln(os.Stderr, "platform-dsh: --mode is required")
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "platform-dsh: unsupported mode")
		os.Exit(2)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	plugin, err := newPlugin(opts, logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "platform-dsh: %v\n", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := pluginkit.Serve(ctx, *socketPath, *dataDir, plugin); err != nil {
		fmt.Fprintf(os.Stderr, "platform-dsh: %v\n", err)
		os.Exit(1)
	}
}
