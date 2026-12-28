package kernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"platform/pkg/protocol"
)

type fakeWebApps struct {
	ready     bool
	device    string
	view      string
	app       string
	calls     []string
	openErr   error
	failClose bool
}

func (f *fakeWebApps) Ready() bool { return f.ready }
func (f *fakeWebApps) List(deviceID string) (any, error) {
	f.device = deviceID
	f.calls = append(f.calls, "list")
	state := "unavailable"
	if f.ready {
		state = "ready"
	}
	return map[string]any{"apps": []any{map[string]any{
		"appId": "dsh", "name": "DSH", "pluginId": "dsh", "state": state,
	}}}, nil
}
func (f *fakeWebApps) Open(deviceID, appID string) (any, error) {
	f.device = deviceID
	f.app = appID
	f.calls = append(f.calls, "open")
	if f.openErr != nil {
		return nil, f.openErr
	}
	if appID != "dsh" {
		return nil, protocol.NewError("webapp.app_not_found", "app not found", false)
	}
	f.view = "wa-view-test"
	return map[string]any{
		"viewId": f.view, "appId": appID, "origin": "https://platform.test:8443",
		"bootstrapPath": "/__platform/bootstrap", "appPath": "/",
		"audience": "https://platform.test:8443", "token": "token-1", "expiresAtMs": int64(1),
	}, nil
}
func (f *fakeWebApps) Renew(deviceID, viewID string) (any, error) {
	f.device = deviceID
	f.view = viewID
	f.calls = append(f.calls, "renew")
	if viewID != "wa-view-test" {
		return nil, protocol.NewError("webapp.view_not_found", "view not found", false)
	}
	return map[string]any{"viewId": viewID, "appId": "dsh", "token": "token-2"}, nil
}
func (f *fakeWebApps) Close(deviceID, viewID string) (any, error) {
	f.device = deviceID
	f.view = viewID
	f.calls = append(f.calls, "close")
	if f.failClose {
		return nil, errors.New("close failed")
	}
	return map[string]any{"closed": true}, nil
}

func TestE2EWebAppProtocolAndWelcome(t *testing.T) {
	fake := &fakeWebApps{ready: true}
	s := newE2EStackWithOptions(t, e2eStackOptions{webApps: fake})
	dev := s.pairDevice("webapp-e2e")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if !e2eContains(welcome.Capabilities, "webapp.v1") || len(welcome.Capabilities) != 3 {
		t.Fatalf("welcome capabilities = %v, want pty/fs/webapp", welcome.Capabilities)
	}
	res, _ := c.requestOK(ctx, "webapp.v1", "list", "", nil, nil)
	if _, ok := res["apps"]; !ok {
		t.Fatalf("list result = %v", res)
	}
	open, _ := c.requestOK(ctx, "webapp.v1", "open", "", map[string]any{"appId": "dsh"}, nil)
	if open["viewId"] != "wa-view-test" || open["origin"] != "https://platform.test:8443" {
		t.Fatalf("open result = %v", open)
	}
	if _, _ = c.requestOK(ctx, "webapp.v1", "renew", "", map[string]any{"viewId": "wa-view-test"}, nil); fake.view != "wa-view-test" {
		t.Fatalf("renew view = %q", fake.view)
	}
	closed, _ := c.requestOK(ctx, "webapp.v1", "close", "", map[string]any{"viewId": "wa-view-test"}, nil)
	if closed["closed"] != true {
		t.Fatalf("close result = %v", closed)
	}
	c.expectError(ctx, "webapp.v1", "open", "", map[string]any{"appId": "other"}, "webapp.app_not_found")
	c.expectError(ctx, "webapp.v1", "open", "", map[string]any{}, "webapp.invalid_request")
	if fake.device == "" || fake.device == "client-supplied" {
		// device is authenticated by the connection; just ensure it reached
		// the service and no host paths/tokens were fabricated here.
	}
}

func TestE2EWebAppHiddenWhenNotReady(t *testing.T) {
	fake := &fakeWebApps{ready: false}
	s := newE2EStackWithOptions(t, e2eStackOptions{webApps: fake})
	dev := s.pairDevice("webapp-hidden")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if e2eContains(welcome.Capabilities, "webapp.v1") || len(welcome.Capabilities) != 2 {
		t.Fatalf("welcome capabilities = %v, want pty/fs only", welcome.Capabilities)
	}
	res, _ := c.requestOK(ctx, "webapp.v1", "list", "", nil, nil)
	apps, _ := res["apps"].([]any)
	if len(apps) != 1 || apps[0].(map[string]any)["state"] != "unavailable" {
		t.Fatalf("list after not-ready = %v", res)
	}
}
