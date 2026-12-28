package adminrpc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"platform/pkg/rpc"
)

// fakeBackend 记录管理方法是否被调用、参数是否原样到达。
type fakeBackend struct {
	pair      PairResult
	devices   []DeviceInfo
	status    Status
	pairErr   error
	listErr   error
	revokeErr error
	statusErr error

	pairCalls   int
	listCalls   int
	revokeCalls int
	statusCalls int
	includeRev  bool
	revokedID   string
}

func (f *fakeBackend) Pair(context.Context) (PairResult, error) {
	f.pairCalls++
	return f.pair, f.pairErr
}

func (f *fakeBackend) ListDevices(_ context.Context, includeRevoked bool) ([]DeviceInfo, error) {
	f.listCalls++
	f.includeRev = includeRevoked
	return f.devices, f.listErr
}

func (f *fakeBackend) RevokeDevice(_ context.Context, deviceID string) error {
	f.revokeCalls++
	f.revokedID = deviceID
	return f.revokeErr
}

func (f *fakeBackend) Status(context.Context) (Status, error) {
	f.statusCalls++
	return f.status, f.statusErr
}

func asRPCError(t *testing.T, err error) *rpc.Error {
	t.Helper()
	var re *rpc.Error
	if !errors.As(err, &re) {
		t.Fatalf("error = %v (%T), want *rpc.Error", err, err)
	}
	return re
}

func TestServerDispatchesMethodsToBackend(t *testing.T) {
	backend := &fakeBackend{
		pair:    PairResult{Code: "pc-1", URL: "https://platform.example/#pair=pc-1", ExpiresAtMs: 99},
		devices: []DeviceInfo{{DeviceID: "dev-1", Name: "laptop", Online: true, CreatedAtMs: 7}},
		status:  Status{Ready: true, SessionID: "s-1", Capabilities: []string{"pty.v1"}},
	}
	srv := NewServer("/run/platform/admin.sock", backend)
	ctx := context.Background()

	raw, _, err := srv.HandleRequest(ctx, methodPair, json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("paired handler error: %v", err)
	}
	var pair PairResult
	if err := json.Unmarshal(raw, &pair); err != nil {
		t.Fatalf("decode pair result: %v", err)
	}
	if pair.Code != "pc-1" || backend.pairCalls != 1 {
		t.Fatalf("pair = %+v, calls = %d", pair, backend.pairCalls)
	}

	raw, _, err = srv.HandleRequest(ctx, methodDevicesList, json.RawMessage(`{"includeRevoked":true}`), nil)
	if err != nil {
		t.Fatalf("devices.list error: %v", err)
	}
	var devices []DeviceInfo
	if err := json.Unmarshal(raw, &devices); err != nil {
		t.Fatalf("decode devices.list result: %v", err)
	}
	if backend.listCalls != 1 || !backend.includeRev || len(devices) != 1 || devices[0].DeviceID != "dev-1" || !devices[0].Online {
		t.Fatalf("devices.list did not reach backend correctly: calls=%d includeRevoked=%v devices=%+v",
			backend.listCalls, backend.includeRev, devices)
	}
	// online is always serialized, including false.
	offline, err := json.Marshal(DeviceInfo{DeviceID: "dev-2"})
	if err != nil {
		t.Fatalf("marshal offline device: %v", err)
	}
	if !strings.Contains(string(offline), `"online":false`) {
		t.Fatalf("offline device JSON = %s, want online:false", offline)
	}

	if _, _, err := srv.HandleRequest(ctx, methodDevicesRevoke, json.RawMessage(`{"deviceId":"dev-1"}`), nil); err != nil {
		t.Fatalf("devices.revoke error: %v", err)
	}
	if backend.revokeCalls != 1 || backend.revokedID != "dev-1" {
		t.Fatalf("devices.revoke did not reach backend: calls=%d id=%q", backend.revokeCalls, backend.revokedID)
	}

	raw, _, err = srv.HandleRequest(ctx, methodStatus, nil, nil)
	if err != nil {
		t.Fatalf("status error: %v", err)
	}
	var status Status
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatalf("decode status result: %v", err)
	}
	if backend.statusCalls != 1 || !status.Ready || status.SessionID != "s-1" {
		t.Fatalf("status did not reach backend: calls=%d status=%+v", backend.statusCalls, status)
	}
}

func TestServerRejectsBadRequestsBeforeBackend(t *testing.T) {
	backend := &fakeBackend{}
	srv := NewServer("/run/platform/admin.sock", backend)
	ctx := context.Background()

	if _, _, err := srv.HandleRequest(ctx, "no.such.method", nil, nil); err == nil {
		t.Fatal("unknown method: got nil error")
	} else if re := asRPCError(t, err); re.Code != "protocol.unsupported" {
		t.Fatalf("unknown method code = %q", re.Code)
	}

	if _, _, err := srv.HandleRequest(ctx, methodDevicesRevoke, json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("missing deviceId: got nil error")
	} else if re := asRPCError(t, err); re.Code != "auth.invalid_request" {
		t.Fatalf("missing deviceId code = %q", re.Code)
	}

	if _, _, err := srv.HandleRequest(ctx, methodStatus, nil, []byte("payload")); err == nil {
		t.Fatal("payload: got nil error")
	} else if re := asRPCError(t, err); re.Code != "protocol.bad_frame" {
		t.Fatalf("payload code = %q", re.Code)
	}

	if backend.pairCalls+backend.listCalls+backend.revokeCalls+backend.statusCalls != 0 {
		t.Fatal("backend was called for an invalid admin request")
	}
}
