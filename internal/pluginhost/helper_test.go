package pluginhost

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"platform/pkg/pluginkit"
	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

// TestHelperPluginProcess 是 pluginhost 测试的子进程入口：测试用 helperSpec 以
// `os.Args[0] -test.run=^TestHelperPluginProcess$ -- --mode=...` 重新执行本测试
// 二进制，进程内用 pluginkit.Serve + fake Plugin（或等价的裸 rpc 服务）运行。
// 正常测试运行（没有 `--` 参数）时直接跳过。
func TestHelperPluginProcess(t *testing.T) {
	args := helperArgsAfterDash()
	if len(args) == 0 {
		t.Skip("pluginhost test helper process only")
	}
	opts, err := parseHelperOptions(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper: parse args:", err)
		os.Exit(2)
	}
	if opts.marker != "" {
		record, _ := json.Marshal(map[string]any{
			"pid":       os.Getpid(),
			"mode":      opts.mode,
			"pluginId":  opts.pluginID,
			"dataDir":   opts.dataDir,
			"startedAt": time.Now().UnixNano(),
		})
		appendMarker(opts.marker, string(record))
	}
	if opts.failIfExists != "" {
		if _, err := os.Stat(opts.failIfExists); err == nil {
			os.Exit(23)
		}
	}
	if opts.startDelay > 0 {
		time.Sleep(opts.startDelay)
	}

	switch opts.mode {
	case "exit":
		os.Exit(1)
	case "raw-v2":
		rawHelperV2(opts)
		os.Exit(1)
	case "raw-ignore-ping", "raw-notice":
		if err := rawHelper(opts); err != nil {
			fmt.Fprintln(os.Stderr, "raw helper:", err)
		}
		os.Exit(1)
	case "normal", "hang":
		if opts.mode == "hang" {
			// 模拟不响应 SIGTERM 的顽固插件，迫使宿主升级到 SIGKILL。
			signal.Ignore(syscall.SIGTERM)
		}
		caps := []string{opts.capability}
		if opts.capabilities != "" {
			rawCaps := strings.Split(opts.capabilities, ",")
			caps = caps[:0]
			for _, c := range rawCaps {
				if c = strings.TrimSpace(c); c != "" {
					caps = append(caps, c)
				}
			}
		}
		plugin := &helperPlugin{
			id:           opts.pluginID,
			version:      opts.version,
			capability:   opts.capability,
			capabilities: caps,
		}
		err := pluginkit.Serve(context.Background(), opts.socket, opts.dataDir, plugin)
		if opts.mode == "hang" {
			// 连接关闭后继续驻留并忽略 SIGTERM，直到被 SIGKILL 回收。
			// Use a timer-backed sleep instead of select{} so Go's deadlock
			// detector cannot exit the helper early under slow emulated TCG.
			for {
				time.Sleep(time.Hour)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "helper plugin:", err)
			os.Exit(1)
		}
		os.Exit(0)
	default:
		fmt.Fprintln(os.Stderr, "helper: unknown mode", opts.mode)
		os.Exit(2)
	}
}

type helperOptions struct {
	mode         string
	pluginID     string
	version      string
	capability   string
	capabilities string
	socket       string
	dataDir      string
	marker       string
	startDelay   time.Duration
	failIfExists string
}

func helperArgsAfterDash() []string {
	for i, a := range os.Args {
		if a == "--" {
			return os.Args[i+1:]
		}
	}
	return nil
}

func parseHelperOptions(args []string) (helperOptions, error) {
	var opts helperOptions
	fs := flag.NewFlagSet("pluginhost-helper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.mode, "mode", "", "")
	fs.StringVar(&opts.pluginID, "plugin-id", "", "")
	fs.StringVar(&opts.version, "version", "", "")
	fs.StringVar(&opts.capability, "capability", "", "")
	fs.StringVar(&opts.capabilities, "capabilities", "", "")
	fs.StringVar(&opts.socket, "socket", "", "")
	fs.StringVar(&opts.dataDir, "data-dir", "", "")
	fs.StringVar(&opts.marker, "marker", "", "")
	fs.DurationVar(&opts.startDelay, "start-delay", 0, "")
	fs.StringVar(&opts.failIfExists, "fail-if-exists", "", "")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() != 0 {
		return opts, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if opts.mode == "" {
		return opts, errors.New("--mode is required")
	}
	return opts, nil
}

func appendMarker(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, line)
	_ = f.Close()
}

// helperPlugin 是插件进程内的 fake Plugin，通过 pluginkit.Serve 与宿主交互。
type helperPlugin struct {
	id           string
	version      string
	capability   string
	capabilities []string

	mu        sync.Mutex
	host      pluginkit.Host
	lastApply *pluginkit.ApplyFrame
}

var _ pluginkit.Plugin = (*helperPlugin)(nil)

func (p *helperPlugin) PluginID() string { return p.id }
func (p *helperPlugin) Version() string  { return p.version }
func (p *helperPlugin) Capabilities() []string {
	if len(p.capabilities) > 0 {
		return append([]string(nil), p.capabilities...)
	}
	return []string{p.capability}
}

func (p *helperPlugin) Init(ctx context.Context, host pluginkit.Host) error {
	p.mu.Lock()
	p.host = host
	p.mu.Unlock()
	return nil
}

func (p *helperPlugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	p.mu.Lock()
	host := p.host
	p.mu.Unlock()

	switch req.Op {
	case "echo":
		return pluginkit.Result{Result: map[string]any{
			"sessionId":      req.SessionID,
			"capability":     req.Capability,
			"op":             req.Op,
			"instanceId":     req.InstanceID,
			"viewId":         req.ViewID,
			"target":         req.Target,
			"idempotencyKey": req.IdempotencyKey,
			"params":         req.Params,
		}}, nil
	case "echo-payload":
		out := make([]byte, len(req.Payload))
		copy(out, req.Payload)
		return pluginkit.Result{Result: map[string]any{"len": len(req.Payload)}, Payload: out}, nil
	case "empty":
		return pluginkit.Result{}, nil
	case "cap-error":
		return pluginkit.Result{}, &pluginkit.Error{
			Code:      "pty.invalid_size",
			Message:   "invalid terminal size",
			Retryable: true,
			Details:   map[string]any{"cols": 0, "rows": -1},
		}
	case "plain-error":
		return pluginkit.Result{}, errors.New("secret internal detail: /home/secret/path")
	case "crash":
		os.Exit(3)
		return pluginkit.Result{}, nil
	case "host":
		sid, root, err := host.SessionGet(ctx)
		if err != nil {
			return pluginkit.Result{}, err
		}
		if err := host.InstanceRegister(ctx, p.capability, "i-host"); err != nil {
			return pluginkit.Result{}, err
		}
		streamID, err := host.StreamOpen(ctx, pluginkit.StreamSpec{
			Capability:     p.capability,
			InstanceID:     "i-host",
			Direction:      protocol.DirectionServerToClient,
			Content:        "pty.output",
			RetentionBytes: 2048,
		})
		if err != nil {
			return pluginkit.Result{}, err
		}
		seq, err := host.StreamWrite(ctx, pluginkit.WriteRequest{
			StreamID: streamID,
			Mode:     protocol.ModeDelta,
			Content:  "pty.output",
			Digest:   "digest-1",
			Payload:  []byte{1, 2, 3},
		})
		if err != nil {
			return pluginkit.Result{}, err
		}
		if err := host.InstanceUnregister(ctx, "i-host"); err != nil {
			return pluginkit.Result{}, err
		}
		_ = root
		return pluginkit.Result{Result: map[string]any{
			"sessionId": sid,
			"streamId":  streamID,
			"seq":       seq,
		}}, nil
	case "host-block":
		// host.stream.write 的背压等待不得阻塞本地 RPC 读循环。
		seq, err := host.StreamWrite(ctx, pluginkit.WriteRequest{
			StreamID: "st-block",
			Mode:     protocol.ModeDelta,
			Payload:  []byte("blocked"),
		})
		if err != nil {
			return pluginkit.Result{}, err
		}
		return pluginkit.Result{Result: map[string]any{"seq": seq}}, nil
	case "host-error":
		streamID, _ := req.Params["streamId"].(string)
		_, err := host.StreamWrite(ctx, pluginkit.WriteRequest{
			StreamID: streamID,
			Mode:     protocol.ModeDelta,
			Payload:  []byte("x"),
		})
		if err == nil {
			return pluginkit.Result{Result: map[string]any{"code": ""}}, nil
		}
		var pe *pluginkit.Error
		if errors.As(err, &pe) && pe != nil {
			return pluginkit.Result{Result: map[string]any{"code": pe.Code, "retryable": pe.Retryable}}, nil
		}
		return pluginkit.Result{Result: map[string]any{"code": "not-pluginkit-error", "error": err.Error()}}, nil
	case "env-report":
		vals := map[string]any{}
		if keys, ok := req.Params["keys"].([]any); ok {
			for _, raw := range keys {
				key, _ := raw.(string)
				if key == "" {
					continue
				}
				v, present := os.LookupEnv(key)
				vals[key] = v
				vals[key+"_present"] = present
			}
		}
		return pluginkit.Result{Result: map[string]any{"env": vals}}, nil
	case "cwd":
		wd, err := os.Getwd()
		if err != nil {
			return pluginkit.Result{}, err
		}
		return pluginkit.Result{Result: map[string]any{"cwd": wd}}, nil
	case "host-session":
		sid, _, err := host.SessionGet(ctx)
		if err != nil {
			return pluginkit.Result{}, err
		}
		return pluginkit.Result{Result: map[string]any{"sessionId": sid}}, nil
	case "host-instance":
		if err := host.InstanceRegister(ctx, p.capability, "i-host"); err != nil {
			return pluginkit.Result{}, err
		}
		if err := host.InstanceUnregister(ctx, "i-host"); err != nil {
			return pluginkit.Result{}, err
		}
		return pluginkit.Result{Result: map[string]any{"ok": true}}, nil
	case "host-stream-open":
		streamID, err := host.StreamOpen(ctx, pluginkit.StreamSpec{
			Capability:     p.capability,
			InstanceID:     "i-host",
			Direction:      protocol.DirectionServerToClient,
			Content:        "pty.output",
			RetentionBytes: 1024,
		})
		if err != nil {
			return pluginkit.Result{}, err
		}
		return pluginkit.Result{Result: map[string]any{"streamId": streamID}}, nil
	case "last-apply":
		p.mu.Lock()
		frame := p.lastApply
		p.mu.Unlock()
		if frame == nil {
			return pluginkit.Result{Result: map[string]any{"present": false}}, nil
		}
		return pluginkit.Result{Result: map[string]any{
			"present":  true,
			"streamId": frame.StreamID,
			"seq":      frame.Seq,
			"mode":     frame.Mode,
			"content":  frame.Content,
			"digest":   frame.Digest,
			"payload":  string(frame.Payload),
		}}, nil
	default:
		return pluginkit.Result{}, &pluginkit.Error{Code: "test.unknown_op", Message: "unknown op " + req.Op, Retryable: false}
	}
}

func (p *helperPlugin) Apply(ctx context.Context, frame pluginkit.ApplyFrame) error {
	switch frame.StreamID {
	case "apply-hang":
		select {} // 模拟 apply 永不返回
	case "apply-error":
		return &pluginkit.Error{Code: "fs.invalid_argument", Message: "bad apply frame", Retryable: false}
	}
	copied := frame
	copied.Payload = append([]byte(nil), frame.Payload...)
	p.mu.Lock()
	p.lastApply = &copied
	p.mu.Unlock()
	return nil
}

func (p *helperPlugin) Shutdown(ctx context.Context) error { return nil }

// ---- 裸 rpc helper：绕过 pluginkit，用于测试宿主对不守规矩插件的处理 ----

func rawHelperV2(opts helperOptions) {
	conn, err := net.DialTimeout("unix", opts.socket, 2*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	header, err := json.Marshal(map[string]any{
		"v":            2,
		"kind":         "hello",
		"pluginId":     opts.pluginID,
		"version":      opts.version,
		"capabilities": []string{opts.capability},
	})
	if err != nil {
		return
	}
	frame := make([]byte, 4+len(header))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(header)))
	copy(frame[4:], header)
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(frame); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.Copy(io.Discard, conn)
}

func rawHelper(opts helperOptions) error {
	conn, err := net.DialTimeout("unix", opts.socket, 2*time.Second)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	limits := rpc.DefaultLimits()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	hello := rpc.Message{
		V:            rpc.Version,
		Kind:         rpc.KindHello,
		PluginID:     opts.pluginID,
		Version:      opts.version,
		Capabilities: []string{opts.capability},
	}
	if err := rpc.WriteMessage(conn, hello, nil, limits); err != nil {
		return fmt.Errorf("write hello: %w", err)
	}
	msg, _, err := rpc.ReadMessage(conn, limits)
	if err != nil {
		return fmt.Errorf("read welcome: %w", err)
	}
	if msg.Kind != rpc.KindWelcome {
		return fmt.Errorf("expected welcome, got %q", msg.Kind)
	}
	_ = conn.SetDeadline(time.Time{})

	h := &rawHelperHandler{ignorePing: opts.mode == "raw-ignore-ping"}
	rc := rpc.NewConn(conn, h, limits)
	// 新宿主等待 Init 完成后的 plugin.ready notice 才认为插件可路由。
	if err := rc.Notify(context.Background(), "plugin.ready", struct{}{}); err != nil {
		return fmt.Errorf("notify ready: %w", err)
	}
	// 长期运行；宿主重启/停止时会终止进程。
	err = rc.Start(context.Background())
	if err != nil {
		return err
	}
	return nil
}

type rawHelperHandler struct {
	ignorePing bool

	mu      sync.Mutex
	notices []string
}

func (h *rawHelperHandler) HandleRequest(ctx context.Context, method string, params json.RawMessage, payload []byte) (json.RawMessage, []byte, error) {
	switch method {
	case "plugin.ping":
		if h.ignorePing {
			// 不回复 ping；宿主应在 PluginPing 超时后判定不健康并重启。
			select {}
		}
		return json.RawMessage(`{}`), nil, nil
	case "plugin.request":
		var p struct {
			Op string `json:"op"`
		}
		_ = json.Unmarshal(params, &p)
		if p.Op == "notices" {
			h.mu.Lock()
			list := append([]string(nil), h.notices...)
			h.mu.Unlock()
			raw, err := json.Marshal(map[string]any{"notices": list})
			if err != nil {
				return nil, nil, err
			}
			return raw, nil, nil
		}
		return json.RawMessage(`{"ok":true}`), nil, nil
	case "plugin.shutdown", "plugin.stream.apply":
		return json.RawMessage(`{}`), nil, nil
	default:
		return nil, nil, &rpc.Error{Code: "protocol.unsupported", Message: "raw helper: unsupported method " + method}
	}
}

func (h *rawHelperHandler) HandleNotice(ctx context.Context, method string, params json.RawMessage) error {
	if method != "plugin.stream.closed" {
		return nil
	}
	var p struct {
		StreamID string `json:"streamId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil
	}
	if p.StreamID == "" {
		return nil
	}
	h.mu.Lock()
	h.notices = append(h.notices, p.StreamID)
	h.mu.Unlock()
	return nil
}
