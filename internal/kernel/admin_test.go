package kernel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"platform/internal/adminrpc"
	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/instance"
	"platform/internal/pluginmgr"
	"platform/internal/session"
	"platform/internal/store"
	"platform/internal/workspace"
	"platform/pkg/protocol"
)

type adminTestFixture struct {
	k         *Kernel
	auth      *auth.Manager
	cfg       *config.Config
	instances *instance.Manager
	sess      session.Session
	stateDir  string
	rootA     string
	rootB     string
	reg       *workspace.Registry
}

func newAdminTestFixture(t *testing.T, adminRemote bool) *adminTestFixture {
	t.Helper()
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runtimeDir := filepath.Join(base, "runtime")
	rootA := filepath.Join(base, "workspace")
	rootB := filepath.Join(base, "extra")
	for _, dir := range []string{rootA, rootB} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st := store.New(stateDir, runtimeDir)
	if err := st.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = st.Unlock()
		_ = st.Close()
	})
	ctx := context.Background()
	sessions := session.NewManager(st)
	sess, err := sessions.LoadOrCreate(ctx)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if err := st.SaveDevices([]auth.Device{}); err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(st, nil)
	if err := authMgr.Init(ctx); err != nil {
		t.Fatal(err)
	}
	reg, err := workspace.NewLegacyRegistry(rootA, "Workspace", []workspace.Seed{{
		ID: "ws-b", Label: "Beta", Root: rootB, Scopes: []string{"fs.read", "pty.exec"},
	}}, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	if err := workspace.Save(filepath.Join(stateDir, "workspaces.json"), reg); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.RuntimeDir = runtimeDir
	cfg.PWAOrigin = "https://admin.test"
	cfg.AdminRemote = adminRemote
	instances := instance.NewManager()
	k := New(Deps{
		Cfg: cfg, Session: sessions, Auth: authMgr, Instances: instances, Workspaces: reg,
	})
	return &adminTestFixture{k: k, auth: authMgr, cfg: cfg, instances: instances, sess: sess, stateDir: stateDir, rootA: rootA, rootB: rootB, reg: reg}
}

func adminCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe == nil {
		t.Fatalf("error = %v (%T), want *protocol.Error", err, err)
	}
	return pe.Code
}

func adminParams(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func localAdminActor() adminrpc.Actor {
	return adminrpc.Actor{Remote: false, Source: "local"}
}

func remoteAdminActor(role string) adminrpc.Actor {
	return adminrpc.Actor{Remote: true, Role: role, DeviceID: "device-admin", Source: "remote"}
}

func pairAdminDevice(t *testing.T, authMgr *auth.Manager, role string) (deviceID, token string) {
	t.Helper()
	ctx := context.Background()
	roleAuth := authMgr
	code, _, err := roleAuth.NewPairingCodeWithRole(5*time.Minute, role)
	if err != nil {
		t.Fatalf("NewPairingCodeWithRole: %v", err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk := map[string]string{
		"kty": "EC", "crv": "P-256",
		"x": base64.RawURLEncoding.EncodeToString(priv.PublicKey.X.FillBytes(make([]byte, 32))),
		"y": base64.RawURLEncoding.EncodeToString(priv.PublicKey.Y.FillBytes(make([]byte, 32))),
	}
	jwkBytes, err := json.Marshal(jwk)
	if err != nil {
		t.Fatal(err)
	}
	deviceID, err = authMgr.Pair(ctx, code, "admin-test", jwkBytes)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	nonce, _, err := authMgr.Challenge(ctx, deviceID)
	if err != nil {
		t.Fatalf("Challenge: %v", err)
	}
	nonceBytes, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil {
		t.Fatal(err)
	}
	msg := append([]byte("platform-auth-v1"), 0)
	msg = append(msg, nonceBytes...)
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	token, _, err = authMgr.IssueToken(ctx, deviceID, nonce, sig)
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	return deviceID, token
}

func TestAdminCallWorkspaceMutationsProjectionAndForce(t *testing.T) {
	f := newAdminTestFixture(t, true)
	reloads := 0
	f.k.SetWorkspaceChangeHook(func(reg *workspace.Registry, reload bool) WorkspaceChangeResult {
		if reload {
			reloads++
			for _, meta := range f.instances.List() {
				_ = f.instances.Unregister(meta.PluginID, meta.InstanceID)
			}
			return WorkspaceChangeResult{Reloaded: []string{"fs", "pty"}}
		}
		return WorkspaceChangeResult{}
	})
	ctx := context.Background()

	// Local status includes hostRoot/legacy; remote projection must not.
	res, err := f.k.AdminCall(ctx, localAdminActor(), "status.get", nil)
	if err != nil {
		t.Fatalf("status.get local: %v", err)
	}
	if res["ready"] != true || res["sessionId"] != f.sess.ID || res["revision"] != uint64(1) {
		t.Fatalf("status = %+v", res)
	}
	workspacesLocal := res["workspaces"].([]map[string]any)
	if len(workspacesLocal) != 2 || workspacesLocal[0]["hostRoot"] != f.rootA {
		t.Fatalf("local status workspaces = %+v", workspacesLocal)
	}
	remRes, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "status.get", nil)
	if err != nil {
		t.Fatalf("status.get remote: %v", err)
	}
	for _, raw := range remRes["workspaces"].([]map[string]any) {
		if _, ok := raw["hostRoot"]; ok {
			t.Fatalf("remote status leaked hostRoot: %+v", raw)
		}
		if _, ok := raw["legacy"]; ok {
			t.Fatalf("remote status leaked legacy: %+v", raw)
		}
	}
	if err := json.Unmarshal(adminParams(t, remRes), &map[string]any{}); err != nil {
		t.Fatalf("status result not JSON-marshalable: %v", err)
	}

	// Label-only update requires no reload and does not disturb active instances.
	if err := f.instances.Register("pty", instance.InstanceMeta{
		InstanceID: "i-active", SessionID: f.sess.ID, Capability: "pty.v1", PluginID: "pty", WorkspaceID: "ws-b",
	}); err != nil {
		t.Fatal(err)
	}
	label := "Beta renamed"
	res, err = f.k.AdminCall(ctx, localAdminActor(), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": label,
	}))
	if err != nil {
		t.Fatalf("label update: %v", err)
	}
	if res["revision"] != uint64(2) || res["stoppedInstances"] != 0 || reloads != 0 {
		t.Fatalf("label update result = %+v reloads=%d", res, reloads)
	}
	reg, err := workspace.Load(filepath.Join(f.stateDir, "workspaces.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ws, _ := reg.WorkspaceByID("ws-b"); ws.Label != label || reg.Revision != 2 {
		t.Fatalf("persisted registry = %+v", ws)
	}
	if regK := f.k.workspaceRegistry(); regK == nil || regK.Revision != 2 {
		t.Fatalf("kernel registry snapshot not updated")
	}

	// Scope changes with active fs/pty instances require explicit force and must
	// not persist/extend revision when refused. Remote root changes are local-only.
	before, _ := workspace.Load(filepath.Join(f.stateDir, "workspaces.json"))
	_, err = f.k.AdminCall(ctx, remoteAdminActor("admin"), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "scopes": []string{"fs.read"},
	}))
	if adminCode(t, err) != "admin.conflict" {
		t.Fatalf("scope update without force code = %v", err)
	}
	after, _ := workspace.Load(filepath.Join(f.stateDir, "workspaces.json"))
	if after.Revision != before.Revision {
		t.Fatalf("conflicting update persisted revision")
	}
	_, err = f.k.AdminCall(ctx, remoteAdminActor("admin"), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "root": f.rootA,
	}))
	if adminCode(t, err) != "admin.local_only" {
		t.Fatalf("remote root update code = %v", err)
	}
	res, err = f.k.AdminCall(ctx, remoteAdminActor("admin"), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "scopes": []string{"fs.read"}, "force": true,
	}))
	if err != nil {
		t.Fatalf("force scope update: %v", err)
	}
	if res["stoppedInstances"] != 1 || reloads != 1 || len(res["reloadedPlugins"].([]string)) != 2 {
		t.Fatalf("force update result = %+v reloads=%d", res, reloads)
	}
	if len(f.instances.List()) != 0 {
		t.Fatalf("force update did not release active instance: %+v", f.instances.List())
	}

	// Remote local-only operations; unknown op; operator / remote-disabled policy.
	for _, op := range []string{"workspaces.create", "workspaces.remove", "workspaces.setDefault", "pair", "devices.role", "devices.revoke"} {
		_, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), op, json.RawMessage(`{}`))
		if adminCode(t, err) != "admin.local_only" {
			t.Fatalf("remote %s code = %v, want admin.local_only", op, err)
		}
	}
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("operator"), "status.get", nil); adminCode(t, err) != "permission.denied" {
		t.Fatalf("operator remote status = %v", err)
	}
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "no.such.op", nil); adminCode(t, err) != "protocol.unsupported" {
		t.Fatalf("unknown op = %v", err)
	}
	f.k.deps.Cfg.AdminRemote = false
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "status.get", nil); adminCode(t, err) != "admin.remote_disabled" {
		t.Fatalf("remote disabled = %v", err)
	}
	// Local operations remain available when remote admin is disabled.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "workspaces.list", nil); err != nil {
		t.Fatalf("local with remote disabled: %v", err)
	}
	f.k.deps.Cfg.AdminRemote = true

	// Create local workspace (no active instances now), then grants and removal.
	rootC := filepath.Join(t.TempDir(), "c")
	if err := os.MkdirAll(rootC, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err = f.k.AdminCall(ctx, localAdminActor(), "workspaces.create", adminParams(t, map[string]any{
		"workspaceId": "ws-c", "label": "C", "root": rootC, "scopes": []string{"fs.read"},
	}))
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	if res["revision"] != uint64(4) {
		t.Fatalf("create revision = %v", res["revision"])
	}
	res, err = f.k.AdminCall(ctx, remoteAdminActor("admin"), "pluginGrants.set", adminParams(t, map[string]any{
		"pluginId": "fs", "workspaceId": "ws-c", "scopes": []string{"fs.read"},
	}))
	if err != nil {
		t.Fatalf("grant set: %v", err)
	}
	if res["revision"] != uint64(5) {
		t.Fatalf("grant revision = %v", res["revision"])
	}
	_, err = f.k.AdminCall(ctx, remoteAdminActor("admin"), "pluginGrants.set", adminParams(t, map[string]any{
		"pluginId": "fs", "workspaceId": "ws-c", "scopes": []string{"fs.write"},
	}))
	if adminCode(t, err) != "admin.invalid_request" {
		t.Fatalf("out-of-subset grant = %v", err)
	}
	_, err = f.k.AdminCall(ctx, localAdminActor(), "pluginGrants.set", adminParams(t, map[string]any{
		"pluginId": "no-plugin", "workspaceId": "ws-c", "scopes": []string{"fs.read"},
	}))
	if adminCode(t, err) != "admin.not_found" {
		t.Fatalf("unknown plugin grant = %v", err)
	}
	grants, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "pluginGrants.list", adminParams(t, map[string]any{
		"pluginId": "fs", "workspaceId": "ws-c",
	}))
	if err != nil {
		t.Fatalf("grants list: %v", err)
	}
	gs := grants["grants"].([]map[string]any)
	if len(gs) != 1 || gs[0]["pluginId"] != "fs" || gs[0]["workspaceId"] != "ws-c" {
		t.Fatalf("grants = %+v", gs)
	}
	// Set default (reload), then remove the non-default workspace; removing the
	// default while another enabled workspace exists is a conflict.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "workspaces.setDefault", adminParams(t, map[string]any{"workspaceId": "ws-b"})); err != nil {
		t.Fatalf("set default: %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "workspaces.remove", adminParams(t, map[string]any{"workspaceId": "ws-b"})); adminCode(t, err) != "admin.conflict" {
		t.Fatalf("remove default = %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "workspaces.remove", adminParams(t, map[string]any{"workspaceId": "ws-c"})); err != nil {
		t.Fatalf("remove non-default: %v", err)
	}
	reg, _ = workspace.Load(filepath.Join(f.stateDir, "workspaces.json"))
	if _, ok := reg.WorkspaceByID("ws-c"); ok {
		t.Fatal("removed workspace still in registry")
	}
	if reg.DefaultWorkspaceID != "ws-b" {
		t.Fatalf("default = %q", reg.DefaultWorkspaceID)
	}
}

func TestAdminCallDevicesRolesAndStatusInstances(t *testing.T) {
	f := newAdminTestFixture(t, true)
	ctx := context.Background()

	// Pair an operator and an admin device through the local AdminService/roles.
	operatorID, _ := pairAdminDevice(t, f.auth, "operator")
	adminID, _ := pairAdminDevice(t, f.auth, "admin")
	devices, err := f.k.AdminCall(ctx, localAdminActor(), "devices.list", adminParams(t, map[string]any{"includeRevoked": true}))
	if err != nil {
		t.Fatalf("devices.list: %v", err)
	}
	list := devices["devices"].([]map[string]any)
	roles := map[string]any{}
	for _, d := range list {
		roles[d["deviceId"].(string)] = d["role"]
		if _, ok := d["publicKey"]; ok {
			t.Fatalf("devices.list leaked public key: %+v", d)
		}
	}
	if roles[operatorID] != "operator" || roles[adminID] != "admin" {
		t.Fatalf("roles = %v", roles)
	}
	// Local role change and immediate token authentication reflect the change.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.role", adminParams(t, map[string]any{"deviceId": operatorID, "role": "admin"})); err != nil {
		t.Fatalf("devices.role: %v", err)
	}
	devices, _ = f.k.AdminCall(ctx, localAdminActor(), "devices.list", nil)
	for _, d := range devices["devices"].([]map[string]any) {
		if d["deviceId"] == operatorID && d["role"] != "admin" {
			t.Fatalf("role update not visible: %+v", d)
		}
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.role", adminParams(t, map[string]any{"deviceId": operatorID, "role": "root"})); adminCode(t, err) != "admin.invalid_request" {
		t.Fatalf("invalid role = %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.role", adminParams(t, map[string]any{"deviceId": "no-such", "role": "admin"})); adminCode(t, err) != "admin.not_found" {
		t.Fatalf("unknown device role = %v", err)
	}
	// Pair code generation with role via local AdminCall.
	pairRes, err := f.k.AdminCall(ctx, localAdminActor(), "pair", adminParams(t, map[string]any{"role": "admin"}))
	if err != nil || pairRes["role"] != "admin" || pairRes["code"] == "" || pairRes["url"] == "" {
		t.Fatalf("admin pair = %+v, %v", pairRes, err)
	}

	// Instance listing/status counts and filter; no cwd/payload fields exist in meta.
	if err := f.instances.Register("pty", instance.InstanceMeta{
		InstanceID: "i-1", SessionID: f.sess.ID, Capability: "pty.v1", PluginID: "pty",
		WorkspaceID: "ws-b", RegisteredAtMs: 1234,
	}); err != nil {
		t.Fatal(err)
	}
	il, err := f.k.AdminCall(ctx, localAdminActor(), "instances.list", adminParams(t, map[string]any{"workspaceId": "ws-b"}))
	if err != nil {
		t.Fatalf("instances.list: %v", err)
	}
	instances := il["instances"].([]map[string]any)
	if len(instances) != 1 || instances[0]["instanceId"] != "i-1" || instances[0]["workspaceId"] != "ws-b" || instances[0]["registeredAtMs"] != int64(1234) {
		t.Fatalf("instances = %+v", instances)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "instances.list", adminParams(t, map[string]any{"workspaceId": "other"})); err != nil {
		t.Fatalf("instances filter empty: %v", err)
	}
	st, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "status.get", nil)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	inst := st["instances"].(map[string]any)
	if inst["total"] != 1 {
		t.Fatalf("status instances = %+v", inst)
	}
	dev := st["devices"].(map[string]any)
	if dev["admin"] != 2 || dev["total"] != 2 {
		t.Fatalf("status devices = %+v", dev)
	}
	// Remote devices.list is allowed; revoke is local-only and local revoke works.
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "devices.list", nil); err != nil {
		t.Fatalf("remote devices.list: %v", err)
	}
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "devices.revoke", adminParams(t, map[string]any{"deviceId": operatorID})); adminCode(t, err) != "admin.local_only" {
		t.Fatalf("remote revoke = %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.revoke", adminParams(t, map[string]any{"deviceId": operatorID})); err != nil {
		t.Fatalf("local revoke: %v", err)
	}
	// Revoked device cannot be assigned a role.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.role", adminParams(t, map[string]any{"deviceId": operatorID, "role": "operator"})); adminCode(t, err) != "admin.invalid_request" {
		t.Fatalf("revoked role change = %v", err)
	}
	// Plugin manager is not part of P1e yet: explicit unavailable, empty jobs.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "plugins.install", adminParams(t, map[string]any{})); adminCode(t, err) != "unavailable" {
		t.Fatalf("plugins.install = %v", err)
	}
	jobs, err := f.k.AdminCall(ctx, localAdminActor(), "jobs.list", nil)
	if err != nil {
		t.Fatalf("jobs.list: %v", err)
	}
	if reflect.ValueOf(jobs["jobs"]).Len() != 0 {
		t.Fatalf("jobs = %+v", jobs)
	}
}

func TestAdminCallDevicesOnlineRenamePolicy(t *testing.T) {
	f := newAdminTestFixture(t, true)
	ctx := context.Background()
	operatorID, _ := pairAdminDevice(t, f.auth, "operator")
	adminID, _ := pairAdminDevice(t, f.auth, "admin")
	targetID, _ := pairAdminDevice(t, f.auth, "operator")

	// One authenticated active connection and one unauthenticated connection.
	conn := &kernelConn{id: "online-operator"}
	conn.setDeviceID(operatorID)
	if !f.k.addConn(conn) {
		t.Fatal("kernel closed before adding test connection")
	}
	defer f.k.removeConn(conn)
	guest := &kernelConn{id: "online-unauthenticated"}
	if !f.k.addConn(guest) {
		t.Fatal("kernel closed before adding guest connection")
	}
	defer f.k.removeConn(guest)

	deviceRows := func() map[string]map[string]any {
		t.Helper()
		res, err := f.k.AdminCall(ctx, localAdminActor(), "devices.list", adminParams(t, map[string]any{"includeRevoked": true}))
		if err != nil {
			t.Fatalf("devices.list: %v", err)
		}
		rows := make(map[string]map[string]any)
		for _, d := range res["devices"].([]map[string]any) {
			rows[d["deviceId"].(string)] = d
		}
		return rows
	}
	requireOnline := func(rows map[string]map[string]any, deviceID string, want bool) {
		t.Helper()
		row, ok := rows[deviceID]
		if !ok {
			t.Fatalf("device %q missing from devices.list: %v", deviceID, rows)
		}
		got, ok := row["online"].(bool)
		if !ok || got != want {
			t.Fatalf("device %q online = %v, want %v (row %v)", deviceID, row["online"], want, row)
		}
	}

	rows := deviceRows()
	requireOnline(rows, operatorID, true)
	requireOnline(rows, adminID, false)
	requireOnline(rows, targetID, false)

	// The local adminrpc projection carries the same online field.
	infos, err := f.k.ListDevices(ctx, true)
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	seenOnline := make(map[string]bool)
	for _, info := range infos {
		seenOnline[info.DeviceID] = info.Online
	}
	if !seenOnline[operatorID] || seenOnline[adminID] || seenOnline[targetID] {
		t.Fatalf("ListDevices online = %v", seenOnline)
	}

	// Local rename succeeds and changes only the display name.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.rename", adminParams(t, map[string]any{
		"deviceId": operatorID, "name": "Desk",
	})); err != nil {
		t.Fatalf("local devices.rename: %v", err)
	}
	rows = deviceRows()
	if rows[operatorID]["name"] != "Desk" || rows[operatorID]["role"] != "operator" || rows[operatorID]["online"] != true {
		t.Fatalf("renamed device row = %v", rows[operatorID])
	}

	// Managed remote admin may rename; operator may not.
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "devices.rename", adminParams(t, map[string]any{
		"deviceId": targetID, "name": "Tablet",
	})); err != nil {
		t.Fatalf("remote admin devices.rename: %v", err)
	}
	rows = deviceRows()
	if rows[targetID]["name"] != "Tablet" || rows[targetID]["role"] != "operator" {
		t.Fatalf("remote-renamed device row = %v", rows[targetID])
	}
	if _, err := f.k.AdminCall(ctx, remoteAdminActor("operator"), "devices.rename", adminParams(t, map[string]any{
		"deviceId": targetID, "name": "Denied",
	})); adminCode(t, err) != "permission.denied" {
		t.Fatalf("remote operator rename = %v", err)
	}

	// Structural validation and auth-level failures are mapped as specified.
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   string
	}{
		{"missing deviceId", map[string]any{"name": "x"}, "admin.invalid_request"},
		{"non-string name", map[string]any{"deviceId": operatorID, "name": 7}, "admin.invalid_request"},
		{"null name", map[string]any{"deviceId": operatorID, "name": nil}, "admin.invalid_request"},
		{"unknown field", map[string]any{"deviceId": operatorID, "name": "x", "extra": true}, "admin.invalid_request"},
		{"unknown device", map[string]any{"deviceId": "no-such", "name": "x"}, "auth.failed"},
		{"name too long", map[string]any{"deviceId": operatorID, "name": strings.Repeat("x", auth.MaxDeviceNameRunes+1)}, "auth.invalid_request"},
	} {
		_, err := f.k.AdminCall(ctx, localAdminActor(), "devices.rename", adminParams(t, tc.params))
		if code := adminCode(t, err); code != tc.code {
			t.Fatalf("%s code = %q, want %q", tc.name, code, tc.code)
		}
	}

	// Revoked devices remain renameable for historical cleanup.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.revoke", adminParams(t, map[string]any{"deviceId": targetID})); err != nil {
		t.Fatalf("devices.revoke: %v", err)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.rename", adminParams(t, map[string]any{
		"deviceId": targetID, "name": "retired",
	})); err != nil {
		t.Fatalf("rename revoked device: %v", err)
	}
	rows = deviceRows()
	if rows[targetID]["name"] != "retired" || rows[targetID]["revokedAtMs"] == int64(0) {
		t.Fatalf("revoked renamed row = %v", rows[targetID])
	}

	// Closing the connection flips online back to false.
	f.k.removeConn(conn)
	requireOnline(deviceRows(), operatorID, false)
}

func TestAdminCallRemoteConfigAndWarningsDoNotLeakHostRoot(t *testing.T) {
	f := newAdminTestFixture(t, true)
	ctx := context.Background()
	f.k.SetWorkspaceChangeHook(func(reg *workspace.Registry, reload bool) WorkspaceChangeResult {
		if reload {
			return WorkspaceChangeResult{Warnings: []string{"plugin fs reload failed; restart may be required"}}
		}
		return WorkspaceChangeResult{}
	})
	res, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "enabled": false,
	}))
	if err != nil {
		// ws-b has no active instances, so disabling is allowed.
		t.Fatalf("disable: %v", err)
	}
	if warns, _ := res["warnings"].([]string); len(warns) != 1 {
		t.Fatalf("warnings = %+v", res["warnings"])
	}
	// JSON projection of admin results must never contain hostRoot for remote.
	raw, _ := json.Marshal(res)
	if string(raw) == "" || bytesContains(raw, f.rootA) || bytesContains(raw, f.rootB) {
		t.Fatalf("remote admin result leaked host root: %s", raw)
	}
}

func bytesContains(data []byte, needle string) bool {
	for i := 0; i+len(needle) <= len(data); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			if data[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestAdminCallPluginManagerOperations(t *testing.T) {
	f := newAdminTestFixture(t, true)
	builtins := make([]pluginmgr.BuiltinInfo, 0, len(f.cfg.Plugins))
	for _, spec := range f.cfg.Plugins {
		builtins = append(builtins, pluginmgr.BuiltinInfo{ID: spec.ID, Version: spec.Version, Capabilities: []string{spec.Capability}})
	}
	pm, err := pluginmgr.New(pluginmgr.Options{
		StateDir: f.stateDir,
		Builtins: builtins,
	})
	if err != nil {
		t.Fatalf("pluginmgr.New: %v", err)
	}
	if err := pm.Init(context.Background()); err != nil {
		t.Fatalf("pluginmgr.Init: %v", err)
	}
	f.k.SetPluginManager(pm)
	ctx := context.Background()

	list, err := f.k.AdminCall(ctx, localAdminActor(), "plugins.list", nil)
	if err != nil {
		t.Fatalf("plugins.list: %v", err)
	}
	plugins := list["plugins"].([]map[string]any)
	if len(plugins) != 2 {
		t.Fatalf("plugins.list = %+v", plugins)
	}
	var foundPTY bool
	for _, p := range plugins {
		if p["pluginId"] == "pty" {
			foundPTY = true
			if p["builtin"] != true || p["activeVersion"] != "1.1.0" {
				t.Fatalf("builtin pty entry = %+v", p)
			}
		}
	}
	if !foundPTY {
		t.Fatalf("pty missing from plugins.list: %+v", plugins)
	}

	// No repositories configured: available returns an empty summary, while an
	// install operation fails asynchronously with a stable plugin error code.
	avail, err := f.k.AdminCall(ctx, localAdminActor(), "plugins.available", nil)
	if err != nil {
		t.Fatalf("plugins.available: %v", err)
	}
	if reflect.ValueOf(avail["plugins"]).Len() != 0 {
		t.Fatalf("plugins.available = %+v", avail)
	}
	started, err := f.k.AdminCall(ctx, localAdminActor(), "plugins.install", adminParams(t, map[string]any{
		"repoId": "missing", "pluginId": "dev.example.foo", "version": "1.0.0",
	}))
	if err != nil {
		t.Fatalf("plugins.install start: %v", err)
	}
	opID, _ := started["operationId"].(string)
	if opID == "" {
		t.Fatalf("install did not return operationId: %+v", started)
	}
	var final pluginmgr.Operation
	deadline := time.Now().Add(2 * time.Second)
	for {
		current, err := f.k.AdminCall(ctx, localAdminActor(), "plugins.operation", adminParams(t, map[string]any{"operationId": opID}))
		if err != nil {
			t.Fatalf("plugins.operation: %v", err)
		}
		final, _ = current["operation"].(pluginmgr.Operation)
		if final.State == "succeeded" || final.State == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation did not finish: %+v", final)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if final.State != "failed" || final.ErrorCode != "plugin.not_found" {
		t.Fatalf("missing repo install operation = %+v", final)
	}
	jobs, err := f.k.AdminCall(ctx, localAdminActor(), "jobs.list", nil)
	if err != nil {
		t.Fatalf("jobs.list: %v", err)
	}
	if reflect.ValueOf(jobs["jobs"]).Len() != 1 {
		t.Fatalf("jobs.list = %+v", jobs)
	}
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "plugins.operation", adminParams(t, map[string]any{"operationId": "missing"})); adminCode(t, err) != "admin.not_found" {
		t.Fatalf("unknown operation = %v", err)
	}
	// Remote plugin management is allowed for admin+remote-enabled and still
	// returns no local paths in the list projection.
	remote, err := f.k.AdminCall(ctx, remoteAdminActor("admin"), "plugins.list", nil)
	if err != nil {
		t.Fatalf("remote plugins.list: %v", err)
	}
	raw, _ := json.Marshal(remote)
	if bytesContains(raw, f.stateDir) || bytesContains(raw, f.rootA) {
		t.Fatalf("remote plugins.list leaked local path: %s", raw)
	}
	_ = pm.Close(context.Background())
}
