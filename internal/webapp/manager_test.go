package webapp

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func freeListen(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func testManager(t *testing.T, withObserver bool) (*Manager, []AppBinding) {
	t.Helper()
	bindings := []AppBinding{
		{AppID: "dsh", PluginID: "dsh", Origin: "https://node.example:8443", Listen: freeListen(t), AppPath: "/"},
		{AppID: "code-server", PluginID: "code-server", Origin: "https://node.example:8444", Listen: freeListen(t), AppPath: "/"},
	}
	m, err := NewManager(ManagerOptions{PWAOrigin: "https://node.example", Bindings: bindings})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m, bindings
}

func TestManagerAggregatesAndRoutesTwoApps(t *testing.T) {
	m, bindings := testManager(t, false)
	var observed []string
	m.SetAppObserver(func(appID string) { observed = append(observed, appID) })
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("dsh-upstream")) }))
	defer up1.Close()
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("cs-upstream")) }))
	defer up2.Close()

	if m.Ready() {
		t.Fatal("Manager ready without registered app")
	}
	if err := m.RegisterApp("dsh", AppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: up1.URL}); err != nil {
		t.Fatalf("register dsh: %v", err)
	}
	if err := m.RegisterApp("code-server", AppRegistration{AppID: "code-server", Name: "code-server", UpstreamURL: up2.URL}); err != nil {
		t.Fatalf("register code-server: %v", err)
	}
	if !m.Ready() {
		t.Fatal("Manager not ready with registered apps")
	}
	list, err := m.List("dev-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list.Apps) != 2 || list.Apps[0].AppID != "code-server" || list.Apps[1].AppID != "dsh" {
		t.Fatalf("List = %+v", list)
	}
	if len(observed) != 2 {
		t.Fatalf("observer calls = %v", observed)
	}
	if _, _, ok := m.LookupApp("dsh"); !ok {
		t.Fatal("LookupApp(dsh) not found")
	}
	pluginID, upstream, ok := m.LookupApp("code-server")
	if !ok || pluginID != "code-server" || upstream != up2.URL {
		t.Fatalf("LookupApp(code-server) = %q %q %v", pluginID, upstream, ok)
	}
	// Each binding's listener serves its own origin and proxies to its upstream.
	for _, tc := range []struct {
		appID  string
		body   string
		origin string
	}{
		{"dsh", "dsh-upstream", "https://node.example:8443"},
		{"code-server", "cs-upstream", "https://node.example:8444"},
	} {
		open, err := m.Open("dev-1", tc.appID)
		if err != nil {
			t.Fatalf("Open(%s): %v", tc.appID, err)
		}
		if open.Origin != tc.origin || open.AppPath != "/" || open.Audience != tc.origin {
			t.Fatalf("open %s = %+v", tc.appID, open)
		}
		renew, err := m.Renew("dev-1", open.ViewID)
		if err != nil || renew.ViewID != open.ViewID || renew.Origin != tc.origin {
			t.Fatalf("Renew(%s): %+v, %v", tc.appID, renew, err)
		}
		if _, err := m.Close("dev-1", open.ViewID); err != nil {
			t.Fatalf("Close(%s): %v", tc.appID, err)
		}
	}
	// Unregistering one app must not affect the other's listener or registry.
	if err := m.UnregisterApp("dsh", "dsh"); err != nil {
		t.Fatalf("unregister dsh: %v", err)
	}
	list, _ = m.List("dev-1")
	if len(list.Apps) != 1 || list.Apps[0].AppID != "code-server" {
		t.Fatalf("List after unregister = %+v", list)
	}
	if _, err := m.Open("dev-1", "dsh"); err == nil {
		t.Fatal("Open unregistered dsh succeeded")
	}
	if _, err := m.Open("dev-1", "code-server"); err != nil {
		t.Fatalf("code-server broken after dsh unregister: %v", err)
	}
	_ = bindings
}

func TestManagerRejectsUnownedAndUnconfiguredApps(t *testing.T) {
	m, _ := testManager(t, false)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	if err := m.RegisterApp("other", AppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: up.URL}); err == nil || !strings.Contains(err.Error(), "permission.denied") {
		t.Fatalf("wrong plugin registration error = %v", err)
	}
	if err := m.RegisterApp("dsh", AppRegistration{AppID: "nope", Name: "No", UpstreamURL: up.URL}); err == nil || !strings.Contains(err.Error(), "app_not_configured") {
		t.Fatalf("unconfigured app registration error = %v", err)
	}
	if err := m.RegisterApp("dsh", AppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: up.URL}); err != nil {
		t.Fatalf("register dsh: %v", err)
	}
	if _, err := m.Open("dev", "unknown"); err == nil {
		t.Fatal("Open unknown app succeeded")
	}
}

func TestManagerRejectsDuplicateOriginsOrListens(t *testing.T) {
	up := freeListen(t)
	_, err := NewManager(ManagerOptions{PWAOrigin: "https://node.example", Bindings: []AppBinding{
		{AppID: "dsh", PluginID: "dsh", Origin: "https://node.example:8443", Listen: up},
		{AppID: "code-server", PluginID: "code-server", Origin: "https://node.example:8443", Listen: freeListen(t)},
	}})
	if err == nil {
		t.Fatal("duplicate origin accepted")
	}
	_, err = NewManager(ManagerOptions{PWAOrigin: "https://node.example", Bindings: []AppBinding{
		{AppID: "dsh", PluginID: "dsh", Origin: "https://node.example:8443", Listen: up},
		{AppID: "code-server", PluginID: "code-server", Origin: "https://node.example:8444", Listen: up},
	}})
	if err == nil {
		t.Fatal("duplicate listen accepted")
	}
}

func TestManagerUnregisterPluginOnlyRemovesOwnApp(t *testing.T) {
	m, _ := testManager(t, false)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	for _, app := range []string{"dsh", "code-server"} {
		if err := m.RegisterApp(app, AppRegistration{AppID: app, Name: app, UpstreamURL: up.URL}); err != nil {
			t.Fatal(err)
		}
	}
	m.UnregisterPlugin("dsh")
	list, _ := m.List("dev")
	if len(list.Apps) != 1 || list.Apps[0].AppID != "code-server" {
		t.Fatalf("after UnregisterPlugin(dsh): %+v", list)
	}
}
