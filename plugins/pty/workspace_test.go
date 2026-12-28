package pty

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"platform/pkg/pluginkit"
)

type ptestWorkspaceHost struct {
	*ptestHost
	workspaces   []pluginkit.WorkspaceInfo
	workspaceErr error
	wsRegErr     error
	wsRegisters  []string
}

func newPtestWorkspaceHost(workspaces []pluginkit.WorkspaceInfo) *ptestWorkspaceHost {
	// Fake hosts mirror the P1 Host API contract: at most one default; if the
	// test did not mark one explicitly, mark the first granted workspace.
	hasDefault := false
	for _, w := range workspaces {
		if w.Default {
			hasDefault = true
			break
		}
	}
	if !hasDefault && len(workspaces) > 0 {
		workspaces = append([]pluginkit.WorkspaceInfo(nil), workspaces...)
		workspaces[0].Default = true
	}
	return &ptestWorkspaceHost{
		ptestHost:  newPtestHost(""),
		workspaces: workspaces,
	}
}

func (h *ptestWorkspaceHost) Workspaces(ctx context.Context) ([]pluginkit.WorkspaceInfo, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.workspaceErr != nil {
		return nil, h.workspaceErr
	}
	out := make([]pluginkit.WorkspaceInfo, len(h.workspaces))
	for i, w := range h.workspaces {
		out[i] = w
		out[i].Scopes = append([]string(nil), w.Scopes...)
	}
	return out, nil
}

func (h *ptestWorkspaceHost) Workspace(ctx context.Context, workspaceID string) (pluginkit.WorkspaceInfo, error) {
	if ctx != nil && ctx.Err() != nil {
		return pluginkit.WorkspaceInfo{}, ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range h.workspaces {
		if w.WorkspaceID == workspaceID {
			w.Scopes = append([]string(nil), w.Scopes...)
			return w, nil
		}
	}
	return pluginkit.WorkspaceInfo{}, &pluginkit.Error{Code: "permission.denied", Message: "not granted", Retryable: false}
}

func (h *ptestWorkspaceHost) InstanceRegisterInWorkspace(ctx context.Context, capability, instanceID, workspaceID string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.wsRegErr != nil {
		return h.wsRegErr
	}
	h.wsRegisters = append(h.wsRegisters, capability+"|"+instanceID+"|"+workspaceID)
	return nil
}

func (h *ptestWorkspaceHost) wsRegisterCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.wsRegisters...)
}

func newWorkspacePTYPlugin(t *testing.T, host *ptestWorkspaceHost) *plugin {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	p := New().(*plugin)
	if err := p.Init(context.Background(), host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return p
}

func ptyWorkspaceReq(t *testing.T, p *plugin, op, instanceID, workspaceID string, params map[string]any) (map[string]any, error) {
	t.Helper()
	res, err := p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: op,
		InstanceID: instanceID, WorkspaceID: workspaceID, Params: params,
	})
	return res.Result, err
}

func TestPTYWorkspaceAwareCreateSelectAndList(t *testing.T) {
	base := t.TempDir()
	rootA := filepath.Join(base, "a")
	rootB := filepath.Join(base, "b")
	rootNoExec := filepath.Join(base, "noexec")
	rootMissing := filepath.Join(base, "missing")
	for _, dir := range []string{rootA, filepath.Join(rootA, "sub"), rootB, rootNoExec} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resolvedA, err := filepath.EvalSymlinks(rootA)
	if err != nil {
		t.Fatal(err)
	}
	resolvedB, err := filepath.EvalSymlinks(rootB)
	if err != nil {
		t.Fatal(err)
	}
	host := newPtestWorkspaceHost([]pluginkit.WorkspaceInfo{
		{WorkspaceID: "ws-a", Label: "Alpha", Root: rootA, Scopes: []string{"pty.exec"}},
		{WorkspaceID: "ws-b", Label: "Beta", Root: rootB, Scopes: []string{"pty.exec"}},
		{WorkspaceID: "ws-noexec", Label: "NoExec", Root: rootNoExec, Scopes: []string{"fs.read"}},
		{WorkspaceID: "ws-missing", Label: "Missing", Root: rootMissing, Scopes: []string{"pty.exec"}},
		{WorkspaceID: "ws-both", Label: "Both", Root: rootB, Scopes: []string{"fs.read", "pty.exec", "fs.write"}},
	})
	p := newWorkspacePTYPlugin(t, host)

	// Explicit workspace selection resolves cwd relative to that workspace root.
	createdA, err := ptyWorkspaceReq(t, p, "create", "", "ws-a", map[string]any{"cwd": "sub", "cols": 80, "rows": 24})
	if err != nil {
		t.Fatalf("create ws-a: %v", err)
	}
	idA := createdA["instanceId"].(string)
	if createdA["workspaceId"] != "ws-a" || createdA["cwd"] != "sub" {
		t.Fatalf("create ws-a result = %#v", createdA)
	}
	instA := p.instances[idA]
	if instA == nil || instA.workspaceID != "ws-a" || filepath.Clean(instA.cmd.Dir) != filepath.Join(resolvedA, "sub") {
		t.Fatalf("instA = %#v", instA)
	}

	// Omitted workspaceId uses the first granted (default-first) workspace.
	createdDefault, err := ptyWorkspaceReq(t, p, "create", "", "", nil)
	if err != nil {
		t.Fatalf("create default: %v", err)
	}
	if createdDefault["workspaceId"] != "ws-a" {
		t.Fatalf("default workspace = %v, want ws-a", createdDefault["workspaceId"])
	}

	// Another workspace uses its own root and root-relative cwd.
	createdB, err := ptyWorkspaceReq(t, p, "create", "", "ws-b", nil)
	if err != nil {
		t.Fatalf("create ws-b: %v", err)
	}
	idB := createdB["instanceId"].(string)
	instB := p.instances[idB]
	if instB == nil || instB.workspaceID != "ws-b" || filepath.Clean(instB.cmd.Dir) != resolvedB {
		t.Fatalf("instB = %#v", instB)
	}

	// Registration used the workspace-aware API with matching workspace ids.
	regs := host.wsRegisterCalls()
	if len(regs) != 3 {
		t.Fatalf("workspace registrations = %v, want 3", regs)
	}
	for _, want := range []string{"pty.v1|" + idA + "|ws-a", "pty.v1|" + idB + "|ws-b"} {
		found := false
		for _, reg := range regs {
			if reg == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing registration %q in %v", want, regs)
		}
	}
	if len(host.snapshotRegisters()) != 0 {
		t.Fatalf("legacy register used: %v", host.snapshotRegisters())
	}

	// List carries workspaceId for every running instance.
	list, err := ptyWorkspaceReq(t, p, "list", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	instances := list["instances"].([]map[string]any)
	if len(instances) != 3 {
		t.Fatalf("list = %#v", instances)
	}
	byID := make(map[string]map[string]any, len(instances))
	for _, item := range instances {
		byID[item["instanceId"].(string)] = item
	}
	if byID[idA]["workspaceId"] != "ws-a" || byID[idA]["cwd"] != "sub" || byID[idB]["workspaceId"] != "ws-b" {
		t.Fatalf("list entries = %#v", instances)
	}

	// Unknown, ungranted, missing-root, and non-pty.exec workspaces are denied.
	for _, ws := range []string{"ws-unknown", "ws-noexec", "ws-missing"} {
		_, err := ptyWorkspaceReq(t, p, "create", "", ws, nil)
		requirePTYErrorCode(t, err, "permission.denied")
	}
	if got := len(host.wsRegisterCalls()); got != 3 {
		t.Fatalf("denied create registered an instance: %d", got)
	}

	// A workspace that loses its grant is rejected for existing instances too.
	p.mu.Lock()
	delete(p.workspaces, "ws-b")
	p.mu.Unlock()
	_, err = ptyWorkspaceReq(t, p, "attach", idB, "", nil)
	requirePTYErrorCode(t, err, "permission.denied")
	_, err = ptyWorkspaceReq(t, p, "attach", idA, "ws-b", nil)
	requirePTYErrorCode(t, err, "permission.denied")
}

func requirePTYErrorCode(t *testing.T, err error, code string) *pluginkit.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", code)
	}
	var pe *pluginkit.Error
	if !errors.As(err, &pe) || pe.Code != code {
		t.Fatalf("error = %#v, want code %s", err, code)
	}
	return pe
}

func TestPTYWorkspaceAwareZeroAndHostErrors(t *testing.T) {
	// No granted workspace: healthy plugin, create is denied, list is empty.
	host := newPtestWorkspaceHost(nil)
	p := newWorkspacePTYPlugin(t, host)
	_, err := ptyWorkspaceReq(t, p, "create", "", "", nil)
	requirePTYErrorCode(t, err, "permission.denied")
	list, err := ptyWorkspaceReq(t, p, "list", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := list["instances"].([]map[string]any); len(got) != 0 {
		t.Fatalf("instances = %#v", got)
	}

	// Workspace enumeration failure fails Init.
	bad := newPtestWorkspaceHost(nil)
	bad.workspaceErr = errors.New("registry unavailable")
	if err := New().(*plugin).Init(context.Background(), bad); err == nil {
		t.Fatal("Init should fail when Workspaces returns an error")
	}
}

func TestPTYWorkspaceRegistrationFailureDoesNotLeaveInstance(t *testing.T) {
	root := t.TempDir()
	host := newPtestWorkspaceHost([]pluginkit.WorkspaceInfo{
		{WorkspaceID: "ws-a", Label: "A", Root: root, Scopes: []string{"pty.exec"}},
	})
	host.wsRegErr = errors.New("register failed")
	p := newWorkspacePTYPlugin(t, host)
	_, err := ptyWorkspaceReq(t, p, "create", "", "ws-a", nil)
	if err == nil {
		t.Fatal("create should fail when registration fails")
	}
	// Registration errors are normalized by hostError; the returned error is
	// the host error's code or the fallback internal code, never a raw path.
	if !strings.Contains(strings.ToLower(err.Error()), "register") &&
		!errors.As(err, new(*pluginkit.Error)) {
		t.Fatalf("unexpected create error: %v", err)
	}
	p.mu.Lock()
	count := len(p.instances)
	p.mu.Unlock()
	if count != 0 {
		t.Fatalf("instance map not empty after failed registration: %d", count)
	}
}
