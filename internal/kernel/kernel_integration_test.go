package kernel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/hostapi"
	"platform/internal/httpapi"
	"platform/internal/instance"
	"platform/internal/pluginhost"
	"platform/internal/session"
	"platform/internal/store"
	"platform/internal/stream"
	"platform/pkg/protocol"
)

const integrationOrigin = "https://kernel.test"

type fakePluginHost struct {
	host *hostapi.Server

	mu     sync.Mutex
	calls  []pluginhost.PluginRequest
	frames []stream.InFrame
}

func (f *fakePluginHost) Start(context.Context) error { return nil }
func (f *fakePluginHost) Stop(context.Context) error  { return nil }
func (f *fakePluginHost) Healthy(pluginID string) bool {
	return pluginID == "pty" || pluginID == "fs"
}
func (f *fakePluginHost) Capabilities() []string { return []string{"pty.v1", "fs.v1"} }
func (f *fakePluginHost) Status() []pluginhost.PluginStatus {
	return []pluginhost.PluginStatus{
		{PluginID: "pty", Healthy: true, Capabilities: []string{"pty.v1"}},
		{PluginID: "fs", Healthy: true, Capabilities: []string{"fs.v1"}},
	}
}

func (f *fakePluginHost) Call(ctx context.Context, pluginID string, req pluginhost.PluginRequest) (pluginhost.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	switch req.Op {
	case "attach":
		outID, err := f.host.StreamOpen(pluginID, stream.OpenSpec{
			SessionID: req.SessionID, Capability: req.Capability, InstanceID: req.InstanceID,
			Direction: protocol.DirectionServerToClient, Content: "pty.output",
		})
		if err != nil {
			return pluginhost.Result{}, err
		}
		if _, err := f.host.StreamWrite(ctx, pluginID, outID, stream.OutFrame{Mode: protocol.ModeReset, Content: "pty.output"}); err != nil {
			return pluginhost.Result{}, err
		}
		inID, err := f.host.StreamOpen(pluginID, stream.OpenSpec{
			SessionID: req.SessionID, Capability: req.Capability, InstanceID: req.InstanceID,
			Direction: protocol.DirectionClientToServer, Content: "pty.input",
		})
		if err != nil {
			return pluginhost.Result{}, err
		}
		return pluginhost.Result{Result: map[string]any{
			"cols": 80, "rows": 24,
			"streams": map[string]any{
				"output": map[string]any{"streamId": outID, "direction": "server->client", "content": "pty.output", "ack": "cumulative"},
				"input":  map[string]any{"streamId": inID, "direction": "client->server", "content": "pty.input", "ack": "cumulative"},
			},
		}}, nil
	case "list":
		return pluginhost.Result{Error: protocol.NewError("pty.invalid_size", "fake list error", false)}, nil
	default:
		return pluginhost.Result{Result: map[string]any{}}, nil
	}
}

func (f *fakePluginHost) Apply(_ context.Context, _ string, _ string, _ uint64, frame stream.InFrame) error {
	f.mu.Lock()
	f.frames = append(f.frames, frame)
	f.mu.Unlock()
	return nil
}

func (f *fakePluginHost) snapshot() ([]pluginhost.PluginRequest, []stream.InFrame) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pluginhost.PluginRequest(nil), f.calls...), append([]stream.InFrame(nil), f.frames...)
}

func integrationAuthSetup(t *testing.T) (*auth.Manager, session.Session, func()) {
	t.Helper()
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	workspace := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	st := store.New(stateDir, runtimeDir)
	if err := st.Lock(); err != nil {
		t.Fatalf("lock store: %v", err)
	}
	cleanup := func() {
		_ = st.Unlock()
		_ = st.Close()
	}
	t.Cleanup(cleanup)
	ctx := context.Background()
	sessions := session.NewManager(st)
	sess, err := sessions.LoadOrCreate(ctx)
	if err != nil {
		cleanup()
		t.Fatalf("load session: %v", err)
	}
	if err := st.SaveDevices([]auth.Device{}); err != nil {
		cleanup()
		t.Fatalf("save empty devices: %v", err)
	}
	authMgr := auth.NewManager(st, nil)
	if err := authMgr.Init(ctx); err != nil {
		cleanup()
		t.Fatalf("auth init: %v", err)
	}
	return authMgr, sess, cleanup
}

func integrationPairDevice(t *testing.T, authMgr *auth.Manager) (deviceID, token string) {
	t.Helper()
	ctx := context.Background()
	code, _, err := authMgr.NewPairingCode(5 * time.Minute)
	if err != nil {
		t.Fatalf("NewPairingCode: %v", err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk := map[string]string{
		"kty": "EC", "crv": "P-256",
		"x": base64.RawURLEncoding.EncodeToString(priv.PublicKey.X.FillBytes(make([]byte, 32))),
		"y": base64.RawURLEncoding.EncodeToString(priv.PublicKey.Y.FillBytes(make([]byte, 32))),
	}
	jwkBytes, err := json.Marshal(jwk)
	if err != nil {
		t.Fatal(err)
	}
	deviceID, err = authMgr.Pair(ctx, code, "kernel-test", jwkBytes)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	nonce, _, err := authMgr.Challenge(ctx, deviceID)
	if err != nil {
		t.Fatalf("Challenge: %v", err)
	}
	nonceBytes, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil {
		t.Fatalf("decode nonce: %v", err)
	}
	msg := append([]byte("platform-auth-v1"), 0)
	msg = append(msg, nonceBytes...)
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	token, _, err = authMgr.IssueToken(ctx, deviceID, nonce, sig)
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	return deviceID, token
}

func writeFrame(t *testing.T, ctx context.Context, ws *websocket.Conn, h protocol.Header, payload []byte, limits protocol.Limits) {
	t.Helper()
	raw, err := protocol.Encode(h, payload, limits)
	if err != nil {
		t.Fatalf("encode frame: %v", err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func readFrame(t *testing.T, ctx context.Context, ws *websocket.Conn, limits protocol.Limits) (protocol.Header, []byte) {
	t.Helper()
	typ, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if typ != websocket.MessageBinary {
		t.Fatalf("message type = %v, want binary", typ)
	}
	h, payload, err := protocol.Decode(raw, limits)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return h, payload
}

func TestKernelWSSAttachOrderingAndInputAck(t *testing.T) {
	authMgr, sess, cleanup := integrationAuthSetup(t)
	defer cleanup()
	deviceID, token := integrationPairDevice(t, authMgr)

	cfg := config.Default()
	cfg.PWAOrigin = integrationOrigin
	cfg.Limits.HeartbeatIntervalMs = 60000
	cfg.Limits.HeartbeatTimeoutMs = 10000
	limits := cfg.ProtocolLimits()

	instances := instance.NewManager()
	streams := stream.NewManager(stream.Options{
		WindowBytes: cfg.Limits.StreamWindow, RetentionBytes: cfg.Limits.RetainBytes,
		NoAttachRetention: cfg.Limits.NoAttachRetention, MaxStreams: cfg.Limits.MaxStreams,
		MaxTotalBytes: int64(cfg.Limits.MaxStreamBytes), ProtocolLimits: limits,
	})
	// Use a session manager that returns the already-loaded Session to HostAPI.
	sessionMgr := session.NewManager(integrationSessionStore{sess: sess})
	if _, err := sessionMgr.LoadOrCreate(context.Background()); err != nil {
		t.Fatalf("session manager load: %v", err)
	}
	hostAPI := hostapi.NewServer(sessionMgr, streams, instances)
	hostAPI.SetCapabilities(map[string]string{"pty": "pty.v1", "fs": "fs.v1"})
	fakeHost := &fakePluginHost{host: hostAPI}
	streams.SetApplier(fakeHost)

	if err := instances.Register("pty", instance.InstanceMeta{
		InstanceID: "i-1", SessionID: sess.ID, Capability: "pty.v1", PluginID: "pty",
	}); err != nil {
		t.Fatalf("register instance: %v", err)
	}
	k := New(Deps{Cfg: cfg, Session: sessionMgr, Auth: authMgr, Instances: instances, Streams: streams, Plugins: fakeHost})
	api := httpapi.New(httpapi.Options{PWAOrigin: integrationOrigin, Auth: authMgr, Core: k})
	httpSrv := httptest.NewServer(api.Handler())
	defer httpSrv.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := k.Shutdown(ctx); err != nil {
			t.Errorf("kernel shutdown: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
	hdr := http.Header{}
	hdr.Set("Origin", integrationOrigin)
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindHello,
		Auth:         map[string]any{"deviceId": deviceID, "token": token},
		Client:       map[string]any{"name": "kernel-test", "version": "1"},
		Capabilities: []string{"pty.v1", "fs.v1"},
	}, nil, limits)

	welcome, _ := readFrame(t, ctx, ws, limits)
	if welcome.Kind != protocol.KindWelcome || welcome.SessionID != sess.ID {
		t.Fatalf("welcome = %+v", welcome)
	}
	if welcome.Limits == nil || welcome.Limits.MaxHeader != limits.MaxHeader || welcome.Limits.MaxPayload != limits.MaxPayload {
		t.Fatalf("welcome limits = %+v, want %+v", welcome.Limits, limits)
	}

	// Plugin error path: remote Result.Error must be preserved as the request error.
	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindRequest, SessionID: sess.ID,
		RequestID: "r-err", Capability: "pty.v1", Op: "list",
	}, nil, limits)
	errResult, _ := readFrame(t, ctx, ws, limits)
	if errResult.Kind != protocol.KindResult || errResult.IsOK() || errResult.Error == nil || errResult.Error.Code != "pty.invalid_size" {
		t.Fatalf("plugin error result = %+v", errResult)
	}

	// Attach creates a stream pair in the plugin, writes reset before returning
	// the result, and the kernel auto-attaches after the result was sent.
	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindRequest, SessionID: sess.ID,
		RequestID: "r-1", Capability: "pty.v1", Op: "attach", InstanceID: "i-1", ViewID: "v-1",
		Params: map[string]any{"cols": 80, "rows": 24},
	}, nil, limits)
	result, _ := readFrame(t, ctx, ws, limits)
	if result.Kind != protocol.KindResult || result.RequestID != "r-1" || !result.IsOK() {
		t.Fatalf("attach result = %+v", result)
	}
	streamsResult, ok := result.Result["streams"].(map[string]any)
	if !ok {
		t.Fatalf("result.streams = %#v", result.Result["streams"])
	}
	outDesc, _ := streamsResult["output"].(map[string]any)
	inDesc, _ := streamsResult["input"].(map[string]any)
	outID, _ := outDesc["streamId"].(string)
	inID, _ := inDesc["streamId"].(string)
	if outID == "" || inID == "" {
		t.Fatalf("stream descriptors = %#v", streamsResult)
	}

	// result must arrive before the stream's first frame (reset, empty payload).
	first, payload := readFrame(t, ctx, ws, limits)
	if first.Kind != protocol.KindFrame || first.StreamID != outID || first.Seq != 1 ||
		first.Mode != protocol.ModeReset || first.Content != "pty.output" || len(payload) != 0 {
		t.Fatalf("first stream frame = %+v payload=%d", first, len(payload))
	}

	// Client -> server input frame is applied by the pluginhost and only then acked.
	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindFrame, SessionID: sess.ID,
		StreamID: inID, Seq: 1, Mode: protocol.ModeDelta, Content: "pty.input",
	}, []byte("abc"), limits)
	ack, _ := readFrame(t, ctx, ws, limits)
	if ack.Kind != protocol.KindAck || ack.StreamID != inID || ack.Seq != 1 {
		t.Fatalf("input ack = %+v", ack)
	}
	calls, frames := fakeHost.snapshot()
	if len(frames) != 1 || frames[0].StreamID != inID || frames[0].Seq != 1 || string(frames[0].Payload) != "abc" {
		t.Fatalf("applied frames = %+v", frames)
	}
	if len(calls) != 2 {
		t.Fatalf("plugin calls = %d, want 2 (list + attach); %+v", len(calls), calls)
	}
}

// integrationSessionStore 是测试用的最小 Session.Store，只返回已加载的 Session。
type integrationSessionStore struct{ sess session.Session }

func (s integrationSessionStore) LoadState() (session.StateFile, error) {
	return session.StateFile{SchemaVersion: session.SchemaVersion, Session: s.sess}, nil
}

func (s integrationSessionStore) SaveState(session.StateFile) error { return nil }
