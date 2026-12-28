package hostapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"platform/internal/instance"
	"platform/internal/pluginhost"
	"platform/internal/session"
	"platform/internal/stream"
	"platform/internal/workspace"
	"platform/pkg/protocol"
)

type fakeSessionStore struct{ sess session.Session }

func (s fakeSessionStore) LoadState() (session.StateFile, error) {
	return session.StateFile{SchemaVersion: session.SchemaVersion, Session: s.sess}, nil
}
func (fakeSessionStore) SaveState(session.StateFile) error { return nil }

func newHostAPIFixture(t *testing.T) (*Server, *instance.Manager, *stream.Manager) {
	t.Helper()
	sess := session.Session{ID: "s-1", CreatedAtMs: 1, SchemaVersion: session.SchemaVersion}
	sessions := session.NewManager(fakeSessionStore{sess: sess})
	if _, err := sessions.LoadOrCreate(context.Background()); err != nil {
		t.Fatalf("load session: %v", err)
	}
	instances := instance.NewManager()
	streams := stream.NewManager(stream.Options{
		WindowBytes: 256 << 10, RetentionBytes: 1 << 20, NoAttachRetention: time.Minute,
		MaxStreams: 8, MaxTotalBytes: 64 << 20,
	})
	return NewServer(sessions, streams, instances), instances, streams
}

func errorCode(t *testing.T, err error) string {
	t.Helper()
	var perr *protocol.Error
	if !errors.As(err, &perr) {
		t.Fatalf("error = %v (%T), want *protocol.Error", err, err)
	}
	return perr.Code
}

func TestHostAPISessionInstanceAndStreams(t *testing.T) {
	api, instances, _ := newHostAPIFixture(t)
	api.SetCapabilities(map[string]string{"pty": "pty.v1"})
	ctx := context.Background()

	sess, err := api.SessionGet("pty")
	if err != nil || sess.ID != "s-1" {
		t.Fatalf("SessionGet = %+v, %v", sess, err)
	}
	if _, err := api.SessionGet(""); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("SessionGet empty plugin error = %v", err)
	}

	if err := api.InstanceRegister("pty", "pty.v1", "i-1"); err != nil {
		t.Fatalf("InstanceRegister: %v", err)
	}
	if err := api.InstanceRegister("pty", "fs.v1", "i-bad"); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("InstanceRegister wrong capability error = %v", err)
	}
	if err := api.InstanceRegister("other", "pty.v1", "i-other"); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("InstanceRegister unknown plugin error = %v", err)
	}
	if err := api.InstanceRegister("pty", "pty.v1", "i-1"); err == nil || errorCode(t, err) != "instance.exists" {
		t.Fatalf("duplicate InstanceRegister error = %v", err)
	}
	meta, err := instances.Lookup("s-1", "pty.v1", "i-1")
	if err != nil || meta.PluginID != "pty" || meta.SessionID != "s-1" {
		t.Fatalf("Lookup = %+v, %v", meta, err)
	}

	streamID, err := api.StreamOpen("pty", stream.OpenSpec{
		Capability: "pty.v1", InstanceID: "i-1",
		Direction: protocol.DirectionServerToClient, Content: "pty.output",
	})
	if err != nil || streamID == "" {
		t.Fatalf("StreamOpen = %q, %v", streamID, err)
	}
	seq, err := api.StreamWrite(ctx, "pty", streamID, stream.OutFrame{Mode: protocol.ModeDelta, Content: "pty.output", Payload: []byte("hi")})
	if err != nil || seq != 1 {
		t.Fatalf("StreamWrite = %d, %v", seq, err)
	}
	if _, err := api.StreamOpen("pty", stream.OpenSpec{
		Capability: "pty.v1", InstanceID: "missing",
		Direction: protocol.DirectionServerToClient, Content: "pty.output",
	}); err == nil || errorCode(t, err) != "instance.not_found" {
		t.Fatalf("StreamOpen unknown instance error = %v", err)
	}
	if _, err := api.StreamOpen("other", stream.OpenSpec{
		Capability: "pty.v1", InstanceID: "i-1",
		Direction: protocol.DirectionServerToClient, Content: "pty.output",
	}); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("StreamOpen foreign plugin error = %v", err)
	}
	if _, err := api.StreamOpen("pty", stream.OpenSpec{
		Capability: "fs.v1", InstanceID: "i-1",
		Direction: protocol.DirectionServerToClient, Content: "pty.output",
	}); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("StreamOpen wrong capability error = %v", err)
	}

	if err := api.InstanceUnregister("pty", "i-1"); err != nil {
		t.Fatalf("InstanceUnregister: %v", err)
	}
	if _, err := instances.Lookup("s-1", "pty.v1", "i-1"); err == nil || errorCode(t, err) != "instance.not_found" {
		t.Fatalf("Lookup after unregister error = %v", err)
	}
	if _, err := api.StreamWrite(ctx, "pty", streamID, stream.OutFrame{Mode: protocol.ModeDelta, Payload: []byte("x")}); err == nil || errorCode(t, err) != "stream.closed" {
		t.Fatalf("StreamWrite after instance unregister error = %v", err)
	}
}

func TestHostAPIStreamWriteValidation(t *testing.T) {
	api, _, _ := newHostAPIFixture(t)
	ctx := context.Background()
	if _, err := api.StreamWrite(ctx, "", "st-1", stream.OutFrame{Mode: protocol.ModeDelta}); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("missing plugin error = %v", err)
	}
	if _, err := api.StreamWrite(ctx, "pty", "", stream.OutFrame{Mode: protocol.ModeDelta}); err == nil || errorCode(t, err) != "protocol.bad_frame" {
		t.Fatalf("missing streamId error = %v", err)
	}
	if _, err := api.StreamWrite(ctx, "pty", "st-1", stream.OutFrame{Mode: protocol.ModeDelta, Error: protocol.NewError("ion", "x", false)}); err == nil || errorCode(t, err) != "protocol.bad_frame" {
		t.Fatalf("error on non-end frame = %v", err)
	}
}

func TestHostAPIWorkspacesAndInstanceRegistration(t *testing.T) {
	api, instances, _ := newHostAPIFixture(t)
	api.SetCapabilities(map[string]string{"pty": "pty.v1", "fs": "fs.v1"})
	rootA := t.TempDir()
	rootB := t.TempDir()
	reg, err := workspace.NewLegacyRegistry(rootA, "Workspace", []workspace.Seed{
		{ID: "ws-b", Label: "B", Root: rootB, Scopes: []string{workspace.ScopeFSRead}},
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("registry seed: %v", err)
	}
	api.SetWorkspaces(reg)

	list, err := api.WorkspaceList("fs")
	if err != nil {
		t.Fatalf("WorkspaceList fs: %v", err)
	}
	if len(list) != 2 || list[0].WorkspaceID != workspace.LegacyWorkspaceID || list[1].WorkspaceID != "ws-b" {
		t.Fatalf("WorkspaceList fs = %+v", list)
	}
	if list[0].Root != rootA || len(list[1].Scopes) != 1 || list[1].Scopes[0] != workspace.ScopeFSRead {
		t.Fatalf("WorkspaceList details = %+v", list)
	}
	ptyList, err := api.WorkspaceList("pty")
	if err != nil || len(ptyList) != 1 || ptyList[0].WorkspaceID != workspace.LegacyWorkspaceID {
		t.Fatalf("WorkspaceList pty = %+v, %v", ptyList, err)
	}
	// A plugin without grants sees no workspaces but is not told about them.
	otherList, err := api.WorkspaceList("other")
	if err != nil || len(otherList) != 0 {
		t.Fatalf("WorkspaceList other = %+v, %v", otherList, err)
	}
	if _, err := api.WorkspaceGet("pty", "ws-b"); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("WorkspaceGet ungranted = %v", err)
	}
	w, err := api.WorkspaceGet("fs", "ws-b")
	if err != nil || w.Root != rootB || len(w.Scopes) != 1 || w.Scopes[0] != workspace.ScopeFSRead {
		t.Fatalf("WorkspaceGet fs ws-b = %+v, %v", w, err)
	}
	if err := api.InstanceRegisterInWorkspace("pty", "pty.v1", "i-pty", workspace.LegacyWorkspaceID); err != nil {
		t.Fatalf("InstanceRegisterInWorkspace: %v", err)
	}
	meta, err := instances.Lookup("s-1", "pty.v1", "i-pty")
	if err != nil || meta.WorkspaceID != workspace.LegacyWorkspaceID {
		t.Fatalf("registered meta = %+v, %v", meta, err)
	}
	if err := api.InstanceRegisterInWorkspace("pty", "pty.v1", "i-bad", "ws-b"); err == nil || errorCode(t, err) != "permission.denied" {
		t.Fatalf("ungranted workspace registration = %v", err)
	}
	if err := api.InstanceRegister("fs", "fs.v1", "i-legacy"); err == nil || errorCode(t, err) != "protocol.bad_frame" {
		t.Fatalf("legacy fs registration without workspaceId = %v", err)
	}
	// Workspaces setter clones: mutating the caller's registry cannot bypass checks.
	reg.Workspaces[1].Enabled = false
	if _, err := api.WorkspaceGet("fs", "ws-b"); err != nil {
		t.Fatalf("caller mutation changed Host API registry: %v", err)
	}
	_ = pluginhost.WorkspaceInfo{}
}
