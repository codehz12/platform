// Command platform-browser is the managed built-in browser plugin. It runs one
// headless Chromium process per browser view and serves the browser.v1
// capability through pluginkit. Chromium itself is an external dependency
// supplied with --command.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"platform/internal/browser"
	"platform/pkg/pluginkit"
)

const (
	pluginID   = "browser"
	pluginVer  = "0.1.0"
	capability = "browser.v1"
)

type browserPlugin struct {
	manager *browser.Manager
}

func (p *browserPlugin) PluginID() string       { return pluginID }
func (p *browserPlugin) Version() string        { return pluginVer }
func (p *browserPlugin) Capabilities() []string { return []string{capability} }

func (p *browserPlugin) Init(context.Context, pluginkit.Host) error { return nil }

func (p *browserPlugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	if req.ViewID == "" {
		return pluginkit.Result{}, invalidRequest("view id is required")
	}
	if p == nil || p.manager == nil {
		return pluginkit.Result{}, &pluginkit.Error{Code: browser.CodeNotReady, Message: "browser is not ready"}
	}

	var snapshot *browser.Snapshot
	var err error
	switch req.Op {
	case "open":
		var rawURL string
		rawURL, err = optionalStringParam(req.Params, "url")
		if err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		snapshot, err = p.manager.Open(ctx, req.ViewID, rawURL)
	case "navigate":
		var rawURL string
		rawURL, err = requiredStringParam(req.Params, "url")
		if err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		snapshot, err = p.manager.Navigate(ctx, req.ViewID, rawURL)
	case "snapshot":
		snapshot, err = p.manager.Snapshot(ctx, req.ViewID)
	case "resize":
		var width, height float64
		width, err = requiredNumberParam(req.Params, "width")
		if err == nil {
			height, err = requiredNumberParam(req.Params, "height")
		}
		if err != nil {
			// requiredNumberParam already returns a browser.invalid_request
			// plugin error; preserve it instead of mapping it to internal.
			return pluginkit.Result{}, err
		}
		snapshot, err = p.manager.Resize(ctx, req.ViewID, width, height)
	case "click":
		var x, y float64
		x, err = requiredNumberParam(req.Params, "x")
		if err == nil {
			y, err = requiredNumberParam(req.Params, "y")
		}
		if err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		snapshot, err = p.manager.Click(ctx, req.ViewID, x, y)
	case "type":
		var text string
		text, err = requiredStringParam(req.Params, "text")
		if err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		snapshot, err = p.manager.Type(ctx, req.ViewID, text)
	case "key":
		var key string
		key, err = requiredStringParam(req.Params, "key")
		if err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		snapshot, err = p.manager.Key(ctx, req.ViewID, key)
	case "scroll":
		var dy float64
		dy, err = requiredNumberParam(req.Params, "dy")
		if err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		snapshot, err = p.manager.Scroll(ctx, req.ViewID, dy)
	case "back":
		snapshot, err = p.manager.Back(ctx, req.ViewID)
	case "forward":
		snapshot, err = p.manager.Forward(ctx, req.ViewID)
	case "reload":
		snapshot, err = p.manager.Reload(ctx, req.ViewID)
	case "close":
		if err := p.manager.Close(ctx, req.ViewID); err != nil {
			return pluginkit.Result{}, toPluginError(err)
		}
		return pluginkit.Result{Result: map[string]any{"closed": true}}, nil
	default:
		return pluginkit.Result{}, invalidRequest("unsupported browser operation")
	}
	if err != nil {
		return pluginkit.Result{}, toPluginError(err)
	}
	return pluginkit.Result{Result: snapshot.Result, Payload: snapshot.JPEG}, nil
}

func (p *browserPlugin) Apply(context.Context, pluginkit.ApplyFrame) error { return nil }

func (p *browserPlugin) Shutdown(ctx context.Context) error {
	if p != nil && p.manager != nil {
		return p.manager.Shutdown(ctx)
	}
	return nil
}

func invalidRequest(message string) error {
	return &pluginkit.Error{Code: browser.CodeInvalidRequest, Message: message}
}

func toPluginError(err error) error {
	if err == nil {
		return nil
	}
	var be *browser.Error
	if errors.As(err, &be) && be != nil {
		return &pluginkit.Error{Code: be.Code, Message: be.Message, Retryable: be.Retryable}
	}
	return &pluginkit.Error{Code: "internal", Message: "browser operation failed"}
}

func optionalStringParam(params map[string]any, key string) (string, error) {
	if params == nil {
		return "", nil
	}
	value, ok := params[key]
	if !ok || value == nil {
		return "", nil
	}
	s, ok := value.(string)
	if !ok {
		return "", invalidRequest(key + " must be a string")
	}
	return s, nil
}

func requiredStringParam(params map[string]any, key string) (string, error) {
	if params == nil {
		return "", invalidRequest(key + " is required")
	}
	value, ok := params[key]
	if !ok || value == nil {
		return "", invalidRequest(key + " is required")
	}
	s, ok := value.(string)
	if !ok {
		return "", invalidRequest(key + " must be a string")
	}
	return s, nil
}

func requiredNumberParam(params map[string]any, key string) (float64, error) {
	if params == nil {
		return 0, invalidRequest(key + " is required")
	}
	value, ok := params[key]
	if !ok || value == nil {
		return 0, invalidRequest(key + " is required")
	}
	var n float64
	switch v := value.(type) {
	case float64:
		n = v
	case float32:
		n = float64(v)
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	case json.Number:
		parsed, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return 0, invalidRequest(key + " must be a number")
		}
		n = parsed
	default:
		return 0, invalidRequest(key + " must be a number")
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, invalidRequest(key + " must be a finite number")
	}
	return n, nil
}

func main() {
	command := flag.String("command", "", "Chromium executable (required)")
	profileDir := flag.String("profile-dir", "", "browser profile root (required)")
	socketPath := flag.String("socket", "", "local RPC Unix socket path (provided by pluginhost)")
	dataDir := flag.String("data-dir", "", "plugin data directory (provided by pluginhost)")
	flag.Parse()

	if strings.TrimSpace(*socketPath) == "" || strings.TrimSpace(*dataDir) == "" {
		fmt.Fprintln(os.Stderr, "platform-browser: missing required --socket/--data-dir")
		os.Exit(2)
	}
	if strings.TrimSpace(*command) == "" || strings.TrimSpace(*profileDir) == "" {
		fmt.Fprintln(os.Stderr, "platform-browser: --command and --profile-dir are required")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "platform-browser: unexpected arguments")
		os.Exit(2)
	}

	manager, err := browser.NewManager(browser.Options{
		Command:    *command,
		ProfileDir: *profileDir,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "platform-browser: invalid configuration")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := pluginkit.Serve(ctx, *socketPath, *dataDir, &browserPlugin{manager: manager})
	// Ensure all Chromium process groups are gone even when the socket
	// connection ends without a plugin.shutdown request.
	_ = manager.Shutdown(context.Background())
	if serveErr != nil {
		fmt.Fprintln(os.Stderr, "platform-browser: serve failed")
		os.Exit(1)
	}
}
