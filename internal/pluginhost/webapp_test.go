package pluginhost

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"platform/pkg/rpc"
)

type webAppHostFake struct {
	*fakeHostAPI
	pluginID string
	reg      WebAppRegistration
	removed  string
	cleaned  string
}

func (h *webAppHostFake) WebAppRegister(pluginID string, reg WebAppRegistration) error {
	h.pluginID = pluginID
	h.reg = reg
	return nil
}
func (h *webAppHostFake) WebAppUnregister(pluginID, appID string) error {
	h.removed = pluginID + ":" + appID
	return nil
}
func (h *webAppHostFake) WebAppUnregisterPlugin(pluginID string) error {
	h.cleaned = pluginID
	return nil
}

func TestPluginHandlerWebAppHostAPI(t *testing.T) {
	host := &webAppHostFake{fakeHostAPI: newFakeHostAPI()}
	h := &pluginHandler{
		host:         host,
		pluginID:     "dsh",
		capabilities: capabilitySet([]string{"webapp.runtime.v1"}),
	}
	params := json.RawMessage(`{"appId":"dsh","name":"DSH","upstreamUrl":"http://127.0.0.1:4567"}`)
	if _, _, err := h.HandleRequest(context.Background(), methodHostWebAppRegister, params, nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	if host.pluginID != "dsh" || host.reg.AppID != "dsh" || host.reg.Name != "DSH" || host.reg.UpstreamURL != "http://127.0.0.1:4567" {
		t.Fatalf("registration = %+v", host)
	}
	if _, _, err := h.HandleRequest(context.Background(), methodHostWebAppUnregister, json.RawMessage(`{"appId":"dsh"}`), nil); err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if host.removed != "dsh:dsh" {
		t.Fatalf("removed = %q", host.removed)
	}
	if _, _, err := h.HandleRequest(context.Background(), methodHostWebAppRegister, json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("missing app id accepted")
	} else if re, ok := err.(*rpc.Error); !ok || re.Code != "webapp.invalid_request" {
		t.Fatalf("missing field error = %v", err)
	}

	// Capability ownership is enforced even if the host API method is allowed.
	h.capabilities = capabilitySet([]string{"pty.v1"})
	if _, _, err := h.HandleRequest(context.Background(), methodHostWebAppRegister, params, nil); err == nil {
		t.Fatal("register without webapp.runtime.v1 accepted")
	} else if re, ok := err.(*rpc.Error); !ok || re.Code != "permission.denied" {
		t.Fatalf("capability error = %v", err)
	}

	// A legacy HostAPI without WebAppHostAPI is unsupported, not a panic.
	h2 := &pluginHandler{host: newFakeHostAPI(), pluginID: "dsh", capabilities: capabilitySet([]string{"webapp.runtime.v1"})}
	if _, _, err := h2.HandleRequest(context.Background(), methodHostWebAppRegister, params, nil); err == nil {
		t.Fatal("legacy HostAPI accepted register")
	} else if re, ok := err.(*rpc.Error); !ok || re.Code != "protocol.unsupported" {
		t.Fatalf("legacy error = %v", err)
	}
}

func TestHostAPITokensWebApp(t *testing.T) {
	got, err := normalizeHostAPITokens([]string{"webapp", "host.webapp.register"})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	want := []string{methodHostWebAppRegister, methodHostWebAppUnregister}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("tokens = %v, want %v", got, want)
	}
}

func TestManagerCleansWebAppRegistrationOnStop(t *testing.T) {
	root := t.TempDir()
	host := &webAppHostFake{fakeHostAPI: newFakeHostAPI()}
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"), helperSpec("dsh", "webapp.runtime.v1", "normal"))
	m := newTestManager(t, cfg, host)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 3*time.Second, "plugin healthy", func() bool { return statusOf(t, m, "dsh").Healthy })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if host.cleaned != "dsh" {
		t.Fatalf("WebAppUnregisterPlugin cleanup = %q, want dsh", host.cleaned)
	}
}
