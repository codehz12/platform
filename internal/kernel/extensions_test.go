package kernel

import (
	"encoding/json"
	"testing"

	"github.com/coder/websocket"

	"platform/internal/pluginmgr"
	"platform/pkg/protocol"
)

func TestPlatformExtensionsListEmptyAndManagerWithoutCatalog(t *testing.T) {
	f := newAdminTestFixture(t, true)
	deviceID, token := pairAdminDevice(t, f.auth, "operator")
	ws, limits, _, ctx, _ := dialAdminWS(t, f, deviceID, token)
	defer ws.Close(websocket.StatusNormalClosure, "")

	request := func(reqID string) {
		t.Helper()
		writeFrame(t, ctx, ws, protocol.Header{
			V: protocol.ProtocolVersion, Kind: protocol.KindRequest,
			SessionID: f.sess.ID, RequestID: reqID,
			Capability: "platform.v1", Op: "extensions.list",
		}, nil, limits)
		res, _ := readFrame(t, ctx, ws, limits)
		if res.Kind != protocol.KindResult || res.RequestID != reqID || !res.IsOK() {
			t.Fatalf("extensions.list result = %+v", res)
		}
		list, ok := res.Result["extensions"].([]any)
		if !ok || len(list) != 0 {
			t.Fatalf("extensions.list extensions = %#v", res.Result["extensions"])
		}
		raw, _ := json.Marshal(res.Result)
		if string(raw) != `{"extensions":[]}` {
			t.Fatalf("extensions.list raw result = %s, want empty no-host-path projection", raw)
		}
	}

	// No plugin manager configured: still a successful empty list.
	request("ext-none")
	// Initialized manager with no installed catalog: same empty list.
	pm, err := pluginmgr.New(pluginmgr.Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("pluginmgr.New: %v", err)
	}
	if err := pm.Init(ctx); err != nil {
		t.Fatalf("pluginmgr.Init: %v", err)
	}
	f.k.SetPluginManager(pm)
	request("ext-empty-manager")
	f.k.SetPluginManager(nil)
	_ = pm.Close(t.Context())
}
