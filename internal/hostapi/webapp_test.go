package hostapi

import (
	"testing"

	"platform/internal/pluginhost"
	"platform/pkg/protocol"
)

type fakeWebAppRegistrar struct {
	pluginID string
	reg      pluginhost.WebAppRegistration
	removed  string
	cleaned  string
}

func (f *fakeWebAppRegistrar) RegisterApp(pluginID string, reg pluginhost.WebAppRegistration) error {
	f.pluginID = pluginID
	f.reg = reg
	return nil
}
func (f *fakeWebAppRegistrar) UnregisterApp(pluginID, appID string) error {
	f.removed = pluginID + ":" + appID
	return nil
}
func (f *fakeWebAppRegistrar) UnregisterPlugin(pluginID string) error {
	f.cleaned = pluginID
	return nil
}

func TestHostAPIWebAppRegisterRequiresCapabilityAndIdentity(t *testing.T) {
	s := NewServer(nil, nil, nil)
	reg := &fakeWebAppRegistrar{}
	s.SetWebAppRegistrar(reg)
	s.SetCapabilityResolver(func(pluginID, capability string) bool {
		return pluginID == "dsh" && capability == "webapp.runtime.v1"
	})
	info := pluginhost.WebAppRegistration{AppID: "dsh", Name: "DSH", UpstreamURL: "http://127.0.0.1:1234"}
	if err := s.WebAppRegister("dsh", info); err != nil {
		t.Fatalf("WebAppRegister: %v", err)
	}
	if reg.pluginID != "dsh" || reg.reg != info {
		t.Fatalf("registrar = %+v", reg)
	}
	if err := s.WebAppRegister("other", info); err == nil {
		t.Fatal("wrong plugin capability accepted")
	} else if pe, ok := err.(*protocol.Error); !ok || pe.Code != "permission.denied" {
		t.Fatalf("wrong plugin error = %v", err)
	}
	if err := s.WebAppRegister("", info); err == nil {
		t.Fatal("missing plugin identity accepted")
	}
	if err := s.WebAppUnregister("dsh", "dsh"); err != nil {
		t.Fatalf("WebAppUnregister: %v", err)
	}
	if reg.removed != "dsh:dsh" {
		t.Fatalf("removed = %q", reg.removed)
	}
	// Cleanup does not require the plugin capability and is idempotent.
	if err := s.WebAppUnregisterPlugin("dsh"); err != nil || reg.cleaned != "dsh" {
		t.Fatalf("cleanup = %q, %v", reg.cleaned, err)
	}
	if err := s.WebAppUnregisterPlugin("dsh"); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
}

func TestHostAPIWebAppWithoutRegistrar(t *testing.T) {
	s := NewServer(nil, nil, nil)
	s.SetCapabilityResolver(func(string, string) bool { return true })
	if err := s.WebAppRegister("dsh", pluginhost.WebAppRegistration{}); err == nil {
		t.Fatal("register without registrar accepted")
	}
	if err := s.WebAppUnregisterPlugin("dsh"); err != nil {
		t.Fatalf("cleanup without registrar: %v", err)
	}
}
