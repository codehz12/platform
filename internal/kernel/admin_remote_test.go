package kernel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"platform/internal/httpapi"
	"platform/pkg/protocol"
)

const adminRemoteOrigin = "https://admin.test"

func dialAdminWS(t *testing.T, f *adminTestFixture, deviceID, token string) (*websocket.Conn, protocol.Limits, protocol.Header, context.Context, context.CancelFunc) {
	t.Helper()
	api := httpapi.New(httpapi.Options{PWAOrigin: adminRemoteOrigin, Auth: f.auth, Core: f.k})
	httpSrv := httptest.NewServer(api.Handler())
	t.Cleanup(httpSrv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
	hdr := http.Header{}
	hdr.Set("Origin", adminRemoteOrigin)
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		cancel()
		t.Fatalf("dial websocket: %v", err)
	}
	limits := f.cfg.ProtocolLimits()
	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindHello,
		Auth:         map[string]any{"deviceId": deviceID, "token": token},
		Client:       map[string]any{"name": "admin-test", "version": "1"},
		Capabilities: []string{"pty.v1", "fs.v1"},
	}, nil, limits)
	welcome, _ := readFrame(t, ctx, ws, limits)
	return ws, limits, welcome, ctx, cancel
}

func adminRequest(t *testing.T, ctx context.Context, ws *websocket.Conn, limits protocol.Limits, sessionID, reqID, op string, params map[string]any) protocol.Header {
	t.Helper()
	writeFrame(t, ctx, ws, protocol.Header{
		V: protocol.ProtocolVersion, Kind: protocol.KindRequest,
		SessionID: sessionID, RequestID: reqID, Capability: "platform.admin.v1", Op: op, Params: params,
	}, nil, limits)
	res, _ := readFrame(t, ctx, ws, limits)
	if res.Kind != protocol.KindResult || res.RequestID != reqID {
		t.Fatalf("admin result = %+v", res)
	}
	return res
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestRemoteAdminWelcomeAndPolicy(t *testing.T) {
	f := newAdminTestFixture(t, true)
	adminID, adminToken := pairAdminDevice(t, f.auth, "admin")
	operatorID, operatorToken := pairAdminDevice(t, f.auth, "operator")

	ws, limits, welcome, ctx, _ := dialAdminWS(t, f, adminID, adminToken)
	if welcome.Role != "admin" || !containsString(welcome.Capabilities, "platform.admin.v1") {
		t.Fatalf("admin welcome = role %q caps %v", welcome.Role, welcome.Capabilities)
	}
	res := adminRequest(t, ctx, ws, limits, f.sess.ID, "r-status", "status.get", nil)
	if !res.IsOK() || res.Result == nil {
		t.Fatalf("remote status result = %+v", res)
	}
	raw, _ := json.Marshal(res.Result)
	if bytesContains(raw, f.rootA) || bytesContains(raw, f.rootB) {
		t.Fatalf("remote status leaked host root: %s", raw)
	}
	if res.Result["sessionId"] != f.sess.ID {
		t.Fatalf("remote status session = %v", res.Result["sessionId"])
	}
	// Remote local-only op and unknown op errors through the protocol envelope.
	loc := adminRequest(t, ctx, ws, limits, f.sess.ID, "r-local", "workspaces.create", map[string]any{
		"workspaceId": "ws-new", "label": "N", "root": f.rootA,
	})
	if loc.IsOK() || loc.Error == nil || loc.Error.Code != "admin.local_only" {
		t.Fatalf("remote local-only result = %+v", loc)
	}
	unknown := adminRequest(t, ctx, ws, limits, f.sess.ID, "r-unknown", "no.such.op", nil)
	if unknown.IsOK() || unknown.Error == nil || unknown.Error.Code != "protocol.unsupported" {
		t.Fatalf("remote unknown op result = %+v", unknown)
	}
	// Role downgrade takes effect immediately on the existing connection.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.role", adminParams(t, map[string]any{"deviceId": adminID, "role": "operator"})); err != nil {
		t.Fatalf("downgrade admin: %v", err)
	}
	denied := adminRequest(t, ctx, ws, limits, f.sess.ID, "r-denied", "status.get", nil)
	if denied.IsOK() || denied.Error == nil || denied.Error.Code != "permission.denied" {
		t.Fatalf("downgraded admin result = %+v", denied)
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")

	ow, olimits, owelcome, octx, _ := dialAdminWS(t, f, operatorID, operatorToken)
	defer ow.Close(websocket.StatusNormalClosure, "")
	if owelcome.Role != "operator" || containsString(owelcome.Capabilities, "platform.admin.v1") {
		t.Fatalf("operator welcome = role %q caps %v", owelcome.Role, owelcome.Capabilities)
	}
	ores := adminRequest(t, octx, ow, olimits, f.sess.ID, "r-op", "status.get", nil)
	if ores.IsOK() || ores.Error == nil || ores.Error.Code != "permission.denied" {
		t.Fatalf("operator admin result = %+v", ores)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.k.Shutdown(shutdownCtx)
}

func TestRemoteAdminDisabled(t *testing.T) {
	f := newAdminTestFixture(t, false)
	adminID, adminToken := pairAdminDevice(t, f.auth, "admin")
	ws, limits, welcome, ctx, _ := dialAdminWS(t, f, adminID, adminToken)
	defer ws.Close(websocket.StatusNormalClosure, "")
	if containsString(welcome.Capabilities, "platform.admin.v1") {
		t.Fatalf("remote-disabled welcome exposes admin capability: %v", welcome.Capabilities)
	}
	res := adminRequest(t, ctx, ws, limits, f.sess.ID, "r-disabled", "status.get", nil)
	if res.IsOK() || res.Error == nil || res.Error.Code != "admin.remote_disabled" {
		t.Fatalf("remote-disabled result = %+v", res)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.k.Shutdown(shutdownCtx)
}
