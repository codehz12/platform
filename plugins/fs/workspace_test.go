package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"platform/pkg/pluginkit"
)

// fakeWorkspaceHost is a P1 Host implementation that also exposes Workspaces;
// it embeds fakeHost so existing stream/instance bookkeeping still works.
type fakeWorkspaceHost struct {
	*fakeHost
	workspaces   []pluginkit.WorkspaceInfo
	workspaceErr error
	wsRegErr     error
	wsRegisters  []string
}

func newFakeWorkspaceHost(sessionID string, workspaces []pluginkit.WorkspaceInfo) *fakeWorkspaceHost {
	return &fakeWorkspaceHost{
		fakeHost:   newFakeHost(sessionID, ""),
		workspaces: workspaces,
	}
}

func (h *fakeWorkspaceHost) Workspaces(ctx context.Context) ([]pluginkit.WorkspaceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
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

func (h *fakeWorkspaceHost) Workspace(ctx context.Context, workspaceID string) (pluginkit.WorkspaceInfo, error) {
	if err := ctx.Err(); err != nil {
		return pluginkit.WorkspaceInfo{}, err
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

func (h *fakeWorkspaceHost) InstanceRegisterInWorkspace(ctx context.Context, capability, instanceID, workspaceID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.wsRegErr != nil {
		return h.wsRegErr
	}
	h.wsRegisters = append(h.wsRegisters, capability+"|"+instanceID+"|"+workspaceID)
	return nil
}

func (h *fakeWorkspaceHost) wsRegisterCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.wsRegisters...)
}

func workspaceFiles(t *testing.T) (*fakeWorkspaceHost, *plugin, map[string]string) {
	t.Helper()
	base := t.TempDir()
	roots := map[string]string{
		"ws-a":       filepath.Join(base, "a"),
		"ws-b":       filepath.Join(base, "b"),
		"ws-ro":      filepath.Join(base, "ro"),
		"ws-missing": filepath.Join(base, "missing"),
		"ws-none":    filepath.Join(base, "none"),
	}
	for id, root := range roots {
		if id == "ws-missing" {
			continue
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", id, err)
		}
	}
	if err := os.WriteFile(filepath.Join(roots["ws-a"], "only-a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roots["ws-b"], "only-b.txt"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := newFakeWorkspaceHost("sess-1", []pluginkit.WorkspaceInfo{
		{WorkspaceID: "ws-a", Label: "Alpha", Root: roots["ws-a"], Scopes: []string{"fs.read", "fs.write"}},
		{WorkspaceID: "ws-b", Label: "Beta", Root: roots["ws-b"], Scopes: []string{"fs.read", "fs.write"}},
		{WorkspaceID: "ws-ro", Label: "ReadOnly", Root: roots["ws-ro"], Scopes: []string{"fs.read"}},
		{WorkspaceID: "ws-missing", Label: "Missing", Root: roots["ws-missing"], Scopes: []string{"fs.read"}},
		{WorkspaceID: "ws-none", Label: "NoFS", Root: roots["ws-none"], Scopes: []string{"pty.exec"}},
	})
	pl := New().(*plugin)
	if err := pl.Init(context.Background(), host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = pl.Shutdown(context.Background()) })
	return host, pl, roots
}

func fsReq(t *testing.T, pl *plugin, instanceID, workspaceID, op string, params map[string]any, payload []byte) (map[string]any, error) {
	t.Helper()
	res, err := pl.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "sess-1", Capability: "fs.v1", Op: op,
		InstanceID: instanceID, WorkspaceID: workspaceID, Params: params, Payload: payload,
	})
	return res.Result, err
}

func requireFSErr(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", code)
	}
	var fe *pluginkit.Error
	if !errors.As(err, &fe) || fe.Code != code {
		t.Fatalf("error = %#v, want code %s", err, code)
	}
}

func TestFSWorkspaceAwareInstancesAndScopes(t *testing.T) {
	host, pl, roots := workspaceFiles(t)
	if len(host.registerCalls()) != 0 {
		t.Fatalf("legacy InstanceRegister used: %v", host.registerCalls())
	}
	regs := host.wsRegisterCalls()
	if len(regs) != 3 {
		t.Fatalf("workspace registrations = %v, want 3", regs)
	}
	for _, reg := range regs {
		if !strings.Contains(reg, "fs.v1|fs-") {
			t.Fatalf("unexpected registration %q", reg)
		}
	}

	res, err := fsReq(t, pl, "", "", "instances", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "ws-missing") || strings.Contains(string(raw), "ws-none") {
		t.Fatalf("instances include unavailable/non-fs workspaces: %s", raw)
	}
	insts, ok := res["instances"].([]map[string]any)
	if !ok || len(insts) != 3 {
		t.Fatalf("instances = %#v", res["instances"])
	}
	if insts[0]["workspaceId"] != "ws-a" || insts[1]["workspaceId"] != "ws-b" || insts[2]["workspaceId"] != "ws-ro" {
		t.Fatalf("instance order = %v, %v, %v", insts[0]["workspaceId"], insts[1]["workspaceId"], insts[2]["workspaceId"])
	}
	if !reflect.DeepEqual(insts[0]["scopes"], []string{"fs.read", "fs.write"}) ||
		!reflect.DeepEqual(insts[2]["scopes"], []string{"fs.read"}) {
		t.Fatalf("scopes = %#v / %#v", insts[0]["scopes"], insts[2]["scopes"])
	}
	if insts[0]["label"] != "Alpha" || insts[1]["label"] != "Beta" || insts[2]["label"] != "ReadOnly" {
		t.Fatalf("labels = %v,%v,%v", insts[0]["label"], insts[1]["label"], insts[2]["label"])
	}
	for _, root := range roots {
		if strings.Contains(string(raw), root) {
			t.Fatalf("instances leak host path %q: %s", root, raw)
		}
	}
	assertNoRoot := func(inst map[string]any) string {
		return inst["instanceId"].(string)
	}
	idA, idB, idRO := assertNoRoot(insts[0]), assertNoRoot(insts[1]), assertNoRoot(insts[2])

	// Read/write isolation: A can write/read its file; B cannot see A's file.
	if _, err := fsReq(t, pl, idA, "", "write", map[string]any{"path": "from-a.txt", "overwrite": true}, []byte("from-a")); err != nil {
		t.Fatalf("write A: %v", err)
	}
	if got, err := fsReq(t, pl, idA, "", "read", map[string]any{"path": "from-a.txt", "limit": 100}, nil); err != nil {
		t.Fatalf("read A: %v", err)
	} else if _, ok := got["path"]; !ok {
		t.Fatalf("read A result = %#v", got)
	}
	_, err = fsReq(t, pl, idB, "", "read", map[string]any{"path": "from-a.txt", "limit": 100}, nil)
	requireFSErr(t, err, "fs.not_found")
	if _, err := fsReq(t, pl, idB, "", "read", map[string]any{"path": "only-b.txt", "limit": 100}, nil); err != nil {
		t.Fatalf("read B: %v", err)
	}

	// Scope checks: A lacks delete, read-only workspace lacks write.
	_, err = fsReq(t, pl, idA, "", "remove", map[string]any{"path": "only-a.txt"}, nil)
	requireFSErr(t, err, "fs.permission_denied")
	_, err = fsReq(t, pl, idRO, "", "write", map[string]any{"path": "x.txt", "overwrite": true}, []byte("x"))
	requireFSErr(t, err, "fs.permission_denied")
	if _, err := fsReq(t, pl, idRO, "", "list", map[string]any{"path": ""}, nil); err != nil {
		t.Fatalf("list read-only workspace: %v", err)
	}

	// A request with a mismatched top-level workspaceId is denied by the plugin.
	_, err = fsReq(t, pl, idA, "ws-b", "list", map[string]any{"path": ""}, nil)
	requireFSErr(t, err, "fs.permission_denied")

	// Unknown instance and unknown op behavior remain intact.
	_, err = fsReq(t, pl, "fs-unknown", "", "list", map[string]any{"path": ""}, nil)
	requireFSErr(t, err, "instance.not_found")
	_, err = fsReq(t, pl, idA, "", "no-such-op", nil, nil)
	requireFSErr(t, err, "protocol.unsupported")
}

func TestFSUploadStateIsPerInstance(t *testing.T) {
	_, pl, roots := workspaceFiles(t)
	res, err := fsReq(t, pl, "", "", "instances", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	insts := res["instances"].([]map[string]any)
	idA := insts[0]["instanceId"].(string)
	idB := insts[1]["instanceId"].(string)

	up, err := fsReq(t, pl, idA, "", "upload", map[string]any{"path": "uploaded.txt", "size": 3, "overwrite": true}, nil)
	if err != nil {
		t.Fatalf("upload A: %v", err)
	}
	uploadID := up["uploadId"].(string)
	streams := up["streams"].(map[string]any)
	data := streams["data"].(map[string]any)
	streamID := data["streamId"].(string)
	if err := pl.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: streamID, Mode: pluginkit.Mode("delta"), Content: "fs.chunk", Payload: []byte("abc"),
	}); err != nil {
		t.Fatalf("Apply upload: %v", err)
	}
	// The upload was created in workspace A; B must not be able to commit it.
	_, err = fsReq(t, pl, idB, "", "uploadCommit", map[string]any{"uploadId": uploadID}, nil)
	requireFSErr(t, err, "fs.upload_not_found")
	if _, err := fsReq(t, pl, idA, "", "uploadCommit", map[string]any{"uploadId": uploadID}, nil); err != nil {
		t.Fatalf("commit A: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(roots["ws-a"], "uploaded.txt")); err != nil || string(b) != "abc" {
		t.Fatalf("workspace A file = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(roots["ws-b"], "uploaded.txt")); err == nil {
		t.Fatal("upload escaped into workspace B")
	}
}

func TestFSWorkspaceListFailureAndRegistrationFailure(t *testing.T) {
	host := newFakeWorkspaceHost("sess-1", nil)
	host.workspaceErr = errors.New("registry unavailable")
	pl := New().(*plugin)
	if err := pl.Init(context.Background(), host); err == nil {
		t.Fatal("Init should fail when Workspaces returns error")
	}

	base := t.TempDir()
	root := filepath.Join(base, "x")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	host2 := newFakeWorkspaceHost("sess-1", []pluginkit.WorkspaceInfo{
		{WorkspaceID: "ws-x", Label: "X", Root: root, Scopes: []string{"fs.read"}},
	})
	host2.wsRegErr = errors.New("register denied")
	pl2 := New().(*plugin)
	if err := pl2.Init(context.Background(), host2); err == nil {
		t.Fatal("Init should fail when instance registration fails")
	}
}

func TestFSZeroGrantedWorkspacesStillHealthy(t *testing.T) {
	host := newFakeWorkspaceHost("sess-1", nil)
	pl := New().(*plugin)
	if err := pl.Init(context.Background(), host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = pl.Shutdown(context.Background()) }()
	if pl.PluginID() != "fs" || pl.Version() != pluginVersion {
		t.Fatalf("identity changed")
	}
	res, err := fsReq(t, pl, "", "", "instances", nil, nil)
	if err != nil {
		t.Fatalf("instances: %v", err)
	}
	insts := res["instances"].([]map[string]any)
	if len(insts) != 0 {
		t.Fatalf("instances = %#v", insts)
	}
	_, err = fsReq(t, pl, "fs-none", "", "list", map[string]any{"path": ""}, nil)
	requireFSErr(t, err, "instance.not_found")
}
