package kernel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"platform/pkg/protocol"
)

func onlyKernelConn(t *testing.T, k *Kernel) *kernelConn {
	t.Helper()
	k.connsMu.Lock()
	defer k.connsMu.Unlock()
	if len(k.conns) != 1 {
		t.Fatalf("kernel connections = %d, want 1", len(k.conns))
	}
	for c := range k.conns {
		return c
	}
	return nil
}

type connCounters struct {
	rxBytes        int64
	txBytes        int64
	rxFrames       int64
	txFrames       int64
	requests       int64
	streamInBytes  int64
	streamOutBytes int64
}

func snapshotConn(c *kernelConn) connCounters {
	return connCounters{
		rxBytes:        c.rxBytes.Load(),
		txBytes:        c.txBytes.Load(),
		rxFrames:       c.rxFrames.Load(),
		txFrames:       c.txFrames.Load(),
		requests:       c.requests.Load(),
		streamInBytes:  c.streamInBytes.Load(),
		streamOutBytes: c.streamOutBytes.Load(),
	}
}

// waitConnAfter waits until the server has finished accounting for one
// request/result exchange. The client can receive a result before the kernel
// has incremented its tx counters; under TCG/slow scheduling that race shows
// up as stale snapshots between sequential requests.
func waitConnAfter(t *testing.T, c *kernelConn, before connCounters, reqLen int) connCounters {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		after := snapshotConn(c)
		if after.requests == before.requests+1 &&
			after.rxFrames == before.rxFrames+1 &&
			after.rxBytes == before.rxBytes+int64(reqLen) &&
			after.txFrames == before.txFrames+1 &&
			after.txBytes > before.txBytes &&
			after.streamInBytes == before.streamInBytes &&
			after.streamOutBytes == before.streamOutBytes {
			return after
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection counters did not settle after request: before=%+v after=%+v", before, after)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// writePlatformRequest writes a platform.v1 request built with protocol.Encode
// and returns the encoded frame length (to compare against rxBytes).
func writePlatformRequest(t *testing.T, ctx context.Context, ws *websocket.Conn, limits protocol.Limits, sessionID, reqID, op string, params map[string]any) int {
	t.Helper()
	h := protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindRequest,
		SessionID: sessionID, RequestID: reqID,
		Capability: "platform.v1", Op: op, Params: params,
	}
	raw, err := protocol.Encode(h, nil, limits)
	if err != nil {
		t.Fatalf("encode platform request: %v", err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write platform request: %v", err)
	}
	return len(raw)
}

// writeRawPlatformRequest writes a platform request with an explicit raw
// params JSON value. protocol.Encode omits an empty map due to omitempty, so
// this helper covers the wire-level `"params":{}` case.
func writeRawPlatformRequest(t *testing.T, ctx context.Context, ws *websocket.Conn, sessionID, reqID, op, paramsJSON string) int {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"v":1,"kind":"request"`)
	b.WriteString(`,"sessionId":` + strconv.Quote(sessionID))
	b.WriteString(`,"requestId":` + strconv.Quote(reqID))
	b.WriteString(`,"capability":"platform.v1"`)
	b.WriteString(`,"op":` + strconv.Quote(op))
	if paramsJSON != "" {
		b.WriteString(`,"params":` + paramsJSON)
	}
	b.WriteString(`}`)
	header := []byte(b.String())
	raw := make([]byte, 4+len(header))
	binary.BigEndian.PutUint32(raw[:4], uint32(len(header)))
	copy(raw[4:], header)
	if err := ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write raw platform request: %v", err)
	}
	return len(raw)
}

func readPlatformResult(t *testing.T, ctx context.Context, ws *websocket.Conn, limits protocol.Limits, reqID string) (protocol.Header, []byte) {
	t.Helper()
	for {
		h, payload := readFrame(t, ctx, ws, limits)
		if h.Kind == protocol.KindPing {
			// Keep the test deterministic if a heartbeat tick arrives.
			continue
		}
		if h.Kind != protocol.KindResult || h.RequestID != reqID {
			t.Fatalf("unexpected frame while waiting for %s: %+v", reqID, h)
		}
		return h, payload
	}
}

func requireStatusCounter(t *testing.T, result map[string]any, key string, want int64) {
	t.Helper()
	got := e2eInt(t, result[key])
	if got != want {
		t.Fatalf("connection.status %s = %d, want %d", key, got, want)
	}
	if got < 0 {
		t.Fatalf("connection.status %s = %d, want non-negative", key, got)
	}
}

func TestPlatformConnectionStatusCountersAndNoSecrets(t *testing.T) {
	f := newAdminTestFixture(t, false)
	deviceID, token := pairAdminDevice(t, f.auth, "operator")
	ws, limits, _, ctx, _ := dialAdminWS(t, f, deviceID, token)
	defer ws.Close(websocket.StatusNormalClosure, "")

	c := onlyKernelConn(t, f.k)

	// Drive a couple of ordinary platform requests first so the counters are
	// non-trivial and the snapshot is known exactly.
	reqLen := writePlatformRequest(t, ctx, ws, limits, f.sess.ID, "cs-ext", "extensions.list", nil)
	res, payload := readPlatformResult(t, ctx, ws, limits, "cs-ext")
	if !res.IsOK() || len(payload) != 0 {
		t.Fatalf("extensions.list result = %+v payload=%d", res, len(payload))
	}
	_ = reqLen
	reqLen = writePlatformRequest(t, ctx, ws, limits, f.sess.ID, "cs-ws", "workspaces.list", nil)
	res, payload = readPlatformResult(t, ctx, ws, limits, "cs-ws")
	if !res.IsOK() || len(payload) != 0 {
		t.Fatalf("workspaces.list result = %+v payload=%d", res, len(payload))
	}
	_ = reqLen

	before := snapshotConn(c)
	startedMs := time.Now().UnixMilli()
	statusReqLen := writePlatformRequest(t, ctx, ws, limits, f.sess.ID, "cs-status", "connection.status", nil)
	res, payload = readPlatformResult(t, ctx, ws, limits, "cs-status")
	finishedMs := time.Now().UnixMilli()
	if !res.IsOK() {
		t.Fatalf("connection.status failed: %+v", res.Error)
	}
	if len(payload) != 0 {
		t.Fatalf("connection.status payload = %d bytes, want 0", len(payload))
	}
	if res.Result == nil {
		t.Fatal("connection.status result is nil")
	}
	result := res.Result

	// Exactly the documented field set; no secret/session/address/path keys.
	wantKeys := []string{
		"connectionId", "durationMs", "rxBytes", "txBytes", "rxFrames", "txFrames",
		"requests", "streamInBytes", "streamOutBytes", "serverTimeMs",
	}
	if len(result) != len(wantKeys) {
		t.Fatalf("connection.status fields = %v, want %v", result, wantKeys)
	}
	for _, key := range wantKeys {
		if _, ok := result[key]; !ok {
			t.Fatalf("connection.status missing %q: %v", key, result)
		}
	}
	for _, key := range []string{"deviceId", "token", "sessionId", "ip", "path", "payload", "hostRoot"} {
		if _, ok := result[key]; ok {
			t.Fatalf("connection.status leaked forbidden field %q", key)
		}
	}

	if got := e2eString(t, result["connectionId"]); got != c.id {
		t.Fatalf("connectionId = %q, want %q", got, c.id)
	}
	durationMs := e2eInt(t, result["durationMs"])
	if durationMs < 0 {
		t.Fatalf("durationMs = %d, want >= 0", durationMs)
	}
	if durationMs > finishedMs-startedMs+60_000 {
		t.Fatalf("durationMs = %d is not relative to the connection start", durationMs)
	}
	serverTimeMs := e2eInt(t, result["serverTimeMs"])
	if serverTimeMs < startedMs-1 || serverTimeMs > finishedMs+1 {
		t.Fatalf("serverTimeMs = %d, want in [%d,%d]", serverTimeMs, startedMs, finishedMs)
	}

	// The snapshot is taken before this request's own result is written.
	requireStatusCounter(t, result, "rxFrames", before.rxFrames+1)
	requireStatusCounter(t, result, "rxBytes", before.rxBytes+int64(statusReqLen))
	requireStatusCounter(t, result, "txFrames", before.txFrames)
	requireStatusCounter(t, result, "txBytes", before.txBytes)
	requireStatusCounter(t, result, "requests", before.requests+1)
	requireStatusCounter(t, result, "streamInBytes", before.streamInBytes)
	requireStatusCounter(t, result, "streamOutBytes", before.streamOutBytes)

	waitConnAfter(t, c, before, statusReqLen)

	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal connection.status: %v", err)
	}
	for _, secret := range []string{token, deviceID, f.sess.ID, f.rootA, f.rootB, f.stateDir} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("connection.status leaked secret %q: %s", secret, raw)
		}
	}
}

func TestPlatformConnectionStatusStrictParamsAndReadOnly(t *testing.T) {
	f := newAdminTestFixture(t, false)
	deviceID, token := pairAdminDevice(t, f.auth, "operator")
	ws, limits, _, ctx, _ := dialAdminWS(t, f, deviceID, token)
	defer ws.Close(websocket.StatusNormalClosure, "")

	c := onlyKernelConn(t, f.k)
	initialDevice := c.deviceIDValue()
	initialSession := c.sessionIDValue()

	// Any parameter is rejected with a protocol error and no result payload.
	for i, params := range []map[string]any{
		{"unexpected": true},
		{"connectionId": "conn-1"},
		{"streamId": "stream-1", "cursor": 0},
		{"": nil},
		{"nested": map[string]any{"x": 1}},
	} {
		before := snapshotConn(c)
		reqID := "cs-bad-" + strconv.Itoa(i)
		reqLen := writePlatformRequest(t, ctx, ws, limits, f.sess.ID, reqID, "connection.status", params)
		res, payload := readPlatformResult(t, ctx, ws, limits, reqID)
		if res.IsOK() || res.Error == nil || res.Error.Code != "protocol.bad_frame" {
			t.Fatalf("status params %v = %+v, want protocol.bad_frame", params, res)
		}
		if len(payload) != 0 {
			t.Fatalf("status error params %v payload = %d, want 0", params, len(payload))
		}
		waitConnAfter(t, c, before, reqLen)
	}

	// Explicit empty params object, no params at all, and params:null are all
	// accepted by the handler as "no parameters".
	validCases := []struct {
		reqID      string
		paramsJSON string
	}{
		{"cs-empty-object", `{}`},
		{"cs-null", `null`},
	}
	for _, tc := range validCases {
		before := snapshotConn(c)
		reqLen := writeRawPlatformRequest(t, ctx, ws, f.sess.ID, tc.reqID, "connection.status", tc.paramsJSON)
		res, payload := readPlatformResult(t, ctx, ws, limits, tc.reqID)
		if !res.IsOK() || len(payload) != 0 {
			t.Fatalf("status %s = %+v payload=%d, want ok", tc.reqID, res, len(payload))
		}
		requireStatusCounter(t, res.Result, "requests", before.requests+1)
		requireStatusCounter(t, res.Result, "rxFrames", before.rxFrames+1)
		requireStatusCounter(t, res.Result, "rxBytes", before.rxBytes+int64(reqLen))
		requireStatusCounter(t, res.Result, "txFrames", before.txFrames)
		requireStatusCounter(t, res.Result, "streamInBytes", before.streamInBytes)
		requireStatusCounter(t, res.Result, "streamOutBytes", before.streamOutBytes)
		waitConnAfter(t, c, before, reqLen)
	}
	// Valid params via protocol.Encode: nil and empty map (both omit params).
	for i, params := range []map[string]any{nil, {}} {
		before := snapshotConn(c)
		reqID := "cs-ok-" + strconv.Itoa(i)
		reqLen := writePlatformRequest(t, ctx, ws, limits, f.sess.ID, reqID, "connection.status", params)
		res, payload := readPlatformResult(t, ctx, ws, limits, reqID)
		if !res.IsOK() || len(payload) != 0 {
			t.Fatalf("status nil/empty params = %+v payload=%d", res, len(payload))
		}
		requireStatusCounter(t, res.Result, "requests", before.requests+1)
		requireStatusCounter(t, res.Result, "rxFrames", before.rxFrames+1)
		requireStatusCounter(t, res.Result, "rxBytes", before.rxBytes+int64(reqLen))
		requireStatusCounter(t, res.Result, "txFrames", before.txFrames)
		requireStatusCounter(t, res.Result, "streamInBytes", before.streamInBytes)
		requireStatusCounter(t, res.Result, "streamOutBytes", before.streamOutBytes)
		waitConnAfter(t, c, before, reqLen)
	}

	// Read-only: the connection remains the same and bound to the same
	// device/session; no extra connection or stream attachment appeared.
	if got := c.deviceIDValue(); got != initialDevice || got == "" {
		t.Fatalf("device binding changed = %q, want %q", got, initialDevice)
	}
	if got := c.sessionIDValue(); got != initialSession || got == "" {
		t.Fatalf("session binding changed = %q, want %q", got, initialSession)
	}
	if conn := onlyKernelConn(t, f.k); conn != c {
		t.Fatal("connection.status replaced the kernel connection")
	}
	if f.k.deps.Streams != nil {
		t.Fatal("test fixture unexpectedly gained a stream manager")
	}
}

func TestPlatformConnectionStatusTracksStreamCounters(t *testing.T) {
	f := newAdminTestFixture(t, false)
	deviceID, token := pairAdminDevice(t, f.auth, "operator")
	ws, limits, _, ctx, _ := dialAdminWS(t, f, deviceID, token)
	defer ws.Close(websocket.StatusNormalClosure, "")

	c := onlyKernelConn(t, f.k)

	// Inbound stream frame: readFrame counts the payload as streamInBytes.
	inbound := []byte("inbound-stream-payload")
	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindFrame,
		SessionID: f.sess.ID, StreamID: "stream-in", Seq: 1,
		Mode: protocol.ModeDelta, Content: "fs.chunk", Digest: "sha256:unused",
	}, inbound, limits)

	// Outbound stream frame through the same Send path the stream manager uses.
	outbound := []byte("outbound-stream-payload")
	outHeader := protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindFrame,
		SessionID: f.sess.ID, StreamID: "stream-out", Seq: 1,
		Mode: protocol.ModeDelta, Content: "fs.chunk",
	}
	outRaw, err := protocol.Encode(outHeader, outbound, limits)
	if err != nil {
		t.Fatalf("encode outbound frame: %v", err)
	}
	if err := c.Send(outRaw); err != nil {
		t.Fatalf("Send outbound stream frame: %v", err)
	}
	gotOut, gotPayload := readFrame(t, ctx, ws, limits)
	if gotOut.Kind != protocol.KindFrame || gotOut.StreamID != "stream-out" || string(gotPayload) != string(outbound) {
		t.Fatalf("outbound stream frame = %+v payload=%q", gotOut, gotPayload)
	}
	// The inbound frame has no response when no stream manager is configured;
	// wait until the connection loop has consumed it before snapshotting.
	deadline := time.Now().Add(5 * time.Second)
	for c.streamInBytes.Load() != int64(len(inbound)) {
		if time.Now().After(deadline) {
			t.Fatalf("inbound stream frame not counted: streamInBytes = %d, want %d", c.streamInBytes.Load(), len(inbound))
		}
		time.Sleep(time.Millisecond)
	}

	before := snapshotConn(c)
	if before.streamInBytes != int64(len(inbound)) {
		t.Fatalf("streamInBytes before status = %d, want %d", before.streamInBytes, len(inbound))
	}
	if before.streamOutBytes != int64(len(outRaw)) {
		t.Fatalf("streamOutBytes before status = %d, want %d", before.streamOutBytes, len(outRaw))
	}

	statusReqLen := writePlatformRequest(t, ctx, ws, limits, f.sess.ID, "cs-stream", "connection.status", nil)
	res, payload := readPlatformResult(t, ctx, ws, limits, "cs-stream")
	if !res.IsOK() || len(payload) != 0 {
		t.Fatalf("connection.status after stream frames = %+v payload=%d", res, len(payload))
	}
	requireStatusCounter(t, res.Result, "streamInBytes", before.streamInBytes)
	requireStatusCounter(t, res.Result, "streamOutBytes", before.streamOutBytes)
	requireStatusCounter(t, res.Result, "rxFrames", before.rxFrames+1)
	requireStatusCounter(t, res.Result, "rxBytes", before.rxBytes+int64(statusReqLen))
	requireStatusCounter(t, res.Result, "txFrames", before.txFrames)
	requireStatusCounter(t, res.Result, "txBytes", before.txBytes)
	requireStatusCounter(t, res.Result, "requests", before.requests+1)
}
