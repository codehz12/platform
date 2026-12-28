package kernel

import (
	"encoding/json"
	"testing"

	"platform/internal/auth"
)

func TestOwnerModeWelcomeAndRemoteManagement(t *testing.T) {
	f := newAdminTestFixture(t, false) // remote flag ignored in owner mode
	f.cfg.AdminMode = "owner"
	operatorID, operatorToken := pairAdminDevice(t, f.auth, "operator")
	targetID, _ := pairAdminDevice(t, f.auth, "operator")

	ws, limits, welcome, ctx, _ := dialAdminWS(t, f, operatorID, operatorToken)
	defer ws.Close(1000, "")
	if welcome.Role != "admin" || welcome.AccessMode != "owner" || !containsString(welcome.Capabilities, "platform.admin.v1") {
		t.Fatalf("owner welcome = role %q accessMode %q caps %v", welcome.Role, welcome.AccessMode, welcome.Capabilities)
	}

	// Owner remote sees host roots (needed for workspace root management).
	status := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-status", "status.get", nil)
	if !status.IsOK() || status.Result == nil {
		t.Fatalf("owner status = %+v", status)
	}
	raw, _ := json.Marshal(status.Result)
	if !bytesContains(raw, f.rootA) || !bytesContains(raw, f.rootB) {
		t.Fatalf("owner status missing hostRoot: %s", raw)
	}
	list := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-ws-list", "workspaces.list", nil)
	if !list.IsOK() || list.Result == nil {
		t.Fatalf("owner workspaces.list = %+v", list)
	}
	raw, _ = json.Marshal(list.Result)
	if !bytesContains(raw, f.rootA) {
		t.Fatalf("owner workspaces.list missing hostRoot: %s", raw)
	}

	// workspace root/create/setDefault/remove are allowed for owner remote.
	newRoot := t.TempDir()
	created := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-ws-create", "workspaces.create", map[string]any{
		"workspaceId": "ws-owner", "label": "Owner", "root": newRoot, "scopes": []string{"fs.read", "fs.write", "pty.exec"},
	})
	if !created.IsOK() {
		t.Fatalf("owner workspaces.create = %+v", created)
	}
	updatedRoot := t.TempDir()
	updated := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-ws-root", "workspaces.update", map[string]any{
		"workspaceId": "ws-owner", "root": updatedRoot, "force": true,
	})
	if !updated.IsOK() {
		t.Fatalf("owner workspaces.update root = %+v", updated)
	}
	def := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-ws-default", "workspaces.setDefault", map[string]any{"workspaceId": "ws-owner"})
	if !def.IsOK() {
		t.Fatalf("owner workspaces.setDefault = %+v", def)
	}
	removed := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-ws-remove", "workspaces.remove", map[string]any{"workspaceId": "ws-b", "force": true})
	if !removed.IsOK() {
		t.Fatalf("owner workspaces.remove = %+v", removed)
	}

	// Pairing and remote revocation are allowed; stored role remains operator.
	paired := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-pair", "pair", map[string]any{})
	if !paired.IsOK() || paired.Result["code"] == "" || paired.Result["role"] != "operator" {
		t.Fatalf("owner pair = %+v", paired)
	}
	revoked := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-revoke", "devices.revoke", map[string]any{"deviceId": targetID})
	if !revoked.IsOK() {
		t.Fatalf("owner devices.revoke = %+v", revoked)
	}
	devices, err := f.auth.ListDevices(true)
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	foundTarget := false
	for _, d := range devices {
		if d.DeviceID == targetID {
			foundTarget = true
			if d.RevokedAtMs == 0 {
				t.Fatalf("target device not revoked: %+v", d)
			}
		}
	}
	if !foundTarget {
		t.Fatal("revoked target device missing")
	}

	// devices.role remains local-only in owner mode; devices.list exposes both
	// stored and effective roles.
	localRole := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-role", "devices.role", map[string]any{"deviceId": operatorID, "role": "admin"})
	if localRole.IsOK() || localRole.Error == nil || localRole.Error.Code != "admin.local_only" {
		t.Fatalf("owner devices.role = %+v", localRole)
	}
	dl := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-devices", "devices.list", map[string]any{})
	if !dl.IsOK() || dl.Result == nil {
		t.Fatalf("owner devices.list = %+v", dl)
	}
	raw, _ = json.Marshal(dl.Result)
	if !bytesContains(raw, "\"role\":\"operator\"") || !bytesContains(raw, "\"effectiveRole\":\"owner\"") || !bytesContains(raw, "\"accessMode\":\"owner\"") {
		t.Fatalf("owner devices.list missing effective role fields: %s", raw)
	}
	if !bytesContains(raw, "\"online\":true") {
		t.Fatalf("owner devices.list missing active connection online flag: %s", raw)
	}
	// Owner remote may rename a device; only the display name changes and the
	// stored role remains operator.
	renamed := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-rename", "devices.rename", map[string]any{
		"deviceId": operatorID, "name": "Owner Desk",
	})
	if !renamed.IsOK() {
		t.Fatalf("owner devices.rename = %+v", renamed)
	}
	stored, err := f.auth.ListDevices(true)
	if err != nil {
		t.Fatalf("ListDevices after rename: %v", err)
	}
	for _, d := range stored {
		if d.DeviceID == operatorID && (d.Name != "Owner Desk" || d.Role != auth.RoleOperator) {
			t.Fatalf("owner rename changed unexpected fields: %+v", d)
		}
	}
	// Unknown operations remain unsupported, and no repository mutation op exists.
	if res := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-unknown", "pluginRepos.set", map[string]any{}); res.IsOK() || res.Error == nil || res.Error.Code != "protocol.unsupported" {
		t.Fatalf("owner unknown op = %+v", res)
	}

	// Stored operator role is preserved; switching back to managed simulates a
	// restart and immediately revokes owner-only remote authority.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.role", adminParams(t, map[string]any{"deviceId": operatorID, "role": "operator"})); err != nil {
		t.Fatalf("local role reset: %v", err)
	}
	f.cfg.AdminMode = "managed"
	denied := adminRequest(t, ctx, ws, limits, f.sess.ID, "managed-after", "status.get", nil)
	if denied.IsOK() || denied.Error == nil || denied.Error.Code != "permission.denied" {
		t.Fatalf("managed downgrade result = %+v", denied)
	}
}

func TestOwnerModeIgnoresRemoteFlagForLocalAndStoredRoles(t *testing.T) {
	f := newAdminTestFixture(t, false)
	f.cfg.AdminMode = "owner"
	operatorID, operatorToken := pairAdminDevice(t, f.auth, "operator")
	ws, limits, welcome, ctx, _ := dialAdminWS(t, f, operatorID, operatorToken)
	defer ws.Close(1000, "")
	if welcome.AccessMode != "owner" || !containsString(welcome.Capabilities, "platform.admin.v1") {
		t.Fatalf("owner welcome = %+v", welcome)
	}
	// Even without [admin] remote, a previously disabled remote flag does not
	// block owner devices.
	if f.cfg.AdminRemote {
		t.Fatal("fixture unexpectedly has AdminRemote")
	}
	res := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-even-remote-off", "jobs.list", nil)
	if !res.IsOK() {
		t.Fatalf("owner jobs.list = %+v", res)
	}
	// Local adminrpc device projection carries effectiveRole/accessMode.
	infos, err := f.k.ListDevices(ctx, false)
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(infos) == 0 {
		t.Fatal("no devices")
	}
	for _, d := range infos {
		if d.AccessMode != "owner" || d.EffectiveRole != "owner" || d.Role != string(auth.RoleOperator) {
			t.Fatalf("owner device info = %+v", d)
		}
	}
}

func TestOwnerWorkspaceRootsAreVisibleButManagedRemainsHidden(t *testing.T) {
	f := newAdminTestFixture(t, false)
	f.cfg.AdminMode = "owner"
	operatorID, token := pairAdminDevice(t, f.auth, "operator")
	ws, limits, _, ctx, _ := dialAdminWS(t, f, operatorID, token)
	defer ws.Close(1000, "")
	_ = operatorID
	// owner hostRoot exported; managed regression is covered by
	// TestRemoteAdminWelcomeAndPolicy. This test just ensures the owner response
	// contains absolute roots.
	res := adminRequest(t, ctx, ws, limits, f.sess.ID, "owner-root-visible", "workspaces.list", nil)
	raw, _ := json.Marshal(res.Result)
	if !bytesContains(raw, "\"hostRoot\"") {
		t.Fatalf("owner workspaces.list lacks hostRoot: %s", raw)
	}
}
