package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"platform/internal/adminrpc"
	"platform/internal/auditlog"
)

func attachAuditLog(t *testing.T, f *adminTestFixture, opts auditlog.Options) (*auditlog.Log, string) {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	path := filepath.Join(f.stateDir, "audit.jsonl")
	log, err := auditlog.Open(path, opts)
	if err != nil {
		t.Fatalf("auditlog.Open: %v", err)
	}
	f.k.deps.Audit = log
	t.Cleanup(func() { _ = log.Close() })
	return log, path
}

func auditList(t *testing.T, k *Kernel, actor adminrpc.Actor, params json.RawMessage) ([]map[string]any, error) {
	t.Helper()
	res, err := k.AdminCall(context.Background(), actor, "audit.list", params)
	if err != nil {
		return nil, err
	}
	raw, ok := res["events"]
	if !ok {
		t.Fatalf("audit.list result missing events: %v", res)
	}
	events, ok := raw.([]map[string]any)
	if !ok {
		t.Fatalf("audit.list events = %T, want []map[string]any", raw)
	}
	return events, nil
}

func testAuditLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestAuditListEmptyAndReadOpsProduceNoEvents(t *testing.T) {
	f := newAdminTestFixture(t, true)
	ctx := context.Background()
	paramsNil, err := f.k.AdminCall(ctx, localAdminActor(), "audit.list", nil)
	if err != nil {
		t.Fatalf("audit.list without log: %v", err)
	}
	if events, ok := paramsNil["events"].([]map[string]any); !ok || len(events) != 0 {
		t.Fatalf("audit.list without log = %v, want empty events", paramsNil)
	}

	log, path := attachAuditLog(t, f, auditlog.Options{})
	events, err := auditList(t, f.k, localAdminActor(), nil)
	if err != nil {
		t.Fatalf("audit.list empty: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("audit.list empty = %v", events)
	}
	events, err = auditList(t, f.k, localAdminActor(), json.RawMessage(`{}`))
	if err != nil || len(events) != 0 {
		t.Fatalf("audit.list {} = %v, %v", events, err)
	}

	// Read-only operations, including audit.list itself, never add audit events.
	readOps := []struct {
		op     string
		params json.RawMessage
	}{
		{"status.get", nil},
		{"instances.list", json.RawMessage(`{"workspaceId":"ws-b"}`)},
		{"workspaces.list", nil},
		{"pluginGrants.list", json.RawMessage(`{"workspaceId":"ws-b"}`)},
		{"plugins.list", nil},
		{"plugins.available", nil},
		{"jobs.list", nil},
		{"jobs.get", json.RawMessage(`{"jobId":"missing-operation"}`)},
		{"devices.list", nil},
		{"audit.list", json.RawMessage(`{"limit":10}`)},
	}
	for _, r := range readOps {
		// Errors for operations that need a plugin manager are fine; the
		// important part is that they are read-only and create no event.
		_, _ = f.k.AdminCall(ctx, localAdminActor(), r.op, r.params)
	}
	if got := log.List(0); len(got) != 0 {
		t.Fatalf("read ops produced audit events: %+v", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 {
		t.Fatalf("audit file after read ops = %q, want empty", raw)
	}
}

func TestAuditListPolicyMatrix(t *testing.T) {
	f := newAdminTestFixture(t, true)
	attachAuditLog(t, f, auditlog.Options{})
	local := localAdminActor()
	managedAdmin := adminrpc.Actor{Remote: true, Role: "admin", DeviceID: "device-admin", Source: "remote"}
	managedOperator := adminrpc.Actor{Remote: true, Role: "operator", DeviceID: "device-op", Source: "remote"}

	if _, err := auditList(t, f.k, local, nil); err != nil {
		t.Fatalf("local audit.list: %v", err)
	}
	if _, err := auditList(t, f.k, managedAdmin, nil); err != nil {
		t.Fatalf("managed admin audit.list: %v", err)
	}
	if _, err := auditList(t, f.k, managedOperator, nil); adminCode(t, err) != "permission.denied" {
		t.Fatalf("managed operator audit.list err = %v", err)
	}
	noRole := adminrpc.Actor{Remote: true, Role: "", DeviceID: "device-x", Source: "remote"}
	if _, err := auditList(t, f.k, noRole, nil); adminCode(t, err) != "permission.denied" {
		t.Fatalf("managed empty-role audit.list err = %v", err)
	}

	// Managed remote admin is rejected while [admin] remote = false; local is not.
	f.cfg.AdminRemote = false
	if _, err := auditList(t, f.k, managedAdmin, nil); adminCode(t, err) != "admin.remote_disabled" {
		t.Fatalf("remote-disabled admin audit.list err = %v", err)
	}
	if _, err := auditList(t, f.k, local, nil); err != nil {
		t.Fatalf("local audit.list with remote disabled: %v", err)
	}

	// Owner mode: any authenticated remote device (stored operator role) and
	// local callers may read the audit list, regardless of [admin] remote.
	f.cfg.AdminMode = "owner"
	if _, err := auditList(t, f.k, managedOperator, nil); err != nil {
		t.Fatalf("owner operator audit.list: %v", err)
	}
	ownerActor := adminrpc.Actor{
		Remote: true, Role: "operator", AccessMode: "owner", EffectiveRole: "owner",
		DeviceID: "device-owner", Source: "remote",
	}
	if _, err := auditList(t, f.k, ownerActor, nil); err != nil {
		t.Fatalf("owner actor audit.list: %v", err)
	}
	if _, err := auditList(t, f.k, local, nil); err != nil {
		t.Fatalf("owner local audit.list: %v", err)
	}
}

func TestAuditListLimitSortAndShape(t *testing.T) {
	f := newAdminTestFixture(t, true)
	log, path := attachAuditLog(t, f, auditlog.Options{})
	// Directly seed events with explicit timestamps so ordering is deterministic.
	seed := []auditlog.Event{
		{Op: "pair", Source: "local", Ok: true, TsMs: 300},
		{Op: "workspaces.update", Source: "remote", DeviceID: "dev-r", Ok: false, Code: "admin.invalid_request",
			AccessMode: "owner", EffectiveRole: "owner", TargetWorkspaceID: "ws-b", TsMs: 200},
		{Op: "plugins.install", Source: "local", Ok: true, TargetDeviceID: "dev-x",
			TargetPluginID: "plugin-1", TargetJobID: "job-1", TsMs: 200},
		{Op: "devices.rename", Source: "local", DeviceID: "dev-l", Ok: true, TargetDeviceID: "dev-t", TsMs: 100},
	}
	for _, ev := range seed {
		if err := log.Append(ev); err != nil {
			t.Fatalf("seed append: %v", err)
		}
	}

	events, err := auditList(t, f.k, localAdminActor(), nil)
	if err != nil {
		t.Fatalf("audit.list: %v", err)
	}
	// tsMs descending, then id descending: 300/id1, 200/id3, 200/id2, 100/id4.
	wantIDs := []uint64{1, 3, 2, 4}
	if len(events) != len(wantIDs) {
		t.Fatalf("events = %d, want %d", len(events), len(wantIDs))
	}
	for i, want := range wantIDs {
		if events[i]["id"] != want {
			t.Fatalf("events[%d].id = %v, want %d (events=%v)", i, events[i]["id"], want, events)
		}
	}

	requiredKeys := []string{"id", "tsMs", "op", "source", "deviceId", "ok", "code"}
	if len(events[0]) != len(requiredKeys) {
		t.Fatalf("required-only event keys = %v, want exactly %v", events[0], requiredKeys)
	}
	for _, key := range requiredKeys {
		if _, ok := events[0][key]; !ok {
			t.Fatalf("required-only event missing %q: %v", key, events[0])
		}
	}
	if events[0]["id"] != uint64(1) || events[0]["tsMs"] != int64(300) ||
		events[0]["op"] != "pair" || events[0]["source"] != "local" ||
		events[0]["deviceId"] != "" || events[0]["ok"] != true || events[0]["code"] != "" {
		t.Fatalf("required-only event values = %v", events[0])
	}
	// Optional fields appear only when non-empty.
	if _, ok := events[0]["accessMode"]; ok {
		t.Fatalf("empty accessMode was emitted: %v", events[0])
	}
	if _, ok := events[0]["targetDeviceId"]; ok {
		t.Fatalf("empty targetDeviceId was emitted: %v", events[0])
	}
	pluginEvent := events[1]
	for _, key := range []string{"targetDeviceId", "targetPluginId", "targetJobId"} {
		if _, ok := pluginEvent[key]; !ok {
			t.Fatalf("plugin event missing %q: %v", key, pluginEvent)
		}
	}
	if len(pluginEvent) != len(requiredKeys)+3 || pluginEvent["targetPluginId"] != "plugin-1" ||
		pluginEvent["targetJobId"] != "job-1" || pluginEvent["targetDeviceId"] != "dev-x" {
		t.Fatalf("plugin event = %v", pluginEvent)
	}
	ownerEvent := events[2]
	if ownerEvent["accessMode"] != "owner" || ownerEvent["effectiveRole"] != "owner" ||
		ownerEvent["targetWorkspaceId"] != "ws-b" || ownerEvent["code"] != "admin.invalid_request" ||
		ownerEvent["ok"] != false || ownerEvent["deviceId"] != "dev-r" || ownerEvent["source"] != "remote" {
		t.Fatalf("owner event = %v", ownerEvent)
	}
	for _, forbidden := range []string{"root", "hostRoot", "name", "url", "path", "content", "secret"} {
		for _, ev := range events {
			if _, ok := ev[forbidden]; ok {
				t.Fatalf("audit event leaked key %q: %v", forbidden, ev)
			}
		}
	}

	limitCases := []struct {
		params string
		want   []uint64
	}{
		{`{}`, []uint64{1, 3, 2, 4}},
		{`{"limit":1}`, []uint64{1}},
		{`{"limit":2}`, []uint64{1, 3}},
		{`{"limit":3}`, []uint64{1, 3, 2}},
		{`{"limit":4}`, []uint64{1, 3, 2, 4}},
		{`{"limit":50}`, []uint64{1, 3, 2, 4}},
		{`{"limit":200}`, []uint64{1, 3, 2, 4}},
	}
	for _, tc := range limitCases {
		events, err := auditList(t, f.k, localAdminActor(), json.RawMessage(tc.params))
		if err != nil {
			t.Fatalf("audit.list %s: %v", tc.params, err)
		}
		if len(events) != len(tc.want) {
			t.Fatalf("audit.list %s = %d events, want %d", tc.params, len(events), len(tc.want))
		}
		for i, want := range tc.want {
			if events[i]["id"] != want {
				t.Fatalf("audit.list %s id[%d] = %v, want %d", tc.params, i, events[i]["id"], want)
			}
		}
	}

	invalid := []string{
		`{"limit":0}`, `{"limit":201}`, `{"limit":-1}`, `{"limit":"5"}`,
		`{"limit":1.5}`, `{"limit":true}`, `{"limit":null}`, `{"limit":[]}`,
		`{"limit":{}}`, `{"limit":1,"extra":1}`, `{"extra":1}`,
		`{"limit":1}{}`, `{"limit":1} trailing`,
	}
	for _, raw := range invalid {
		_, err := auditList(t, f.k, localAdminActor(), json.RawMessage(raw))
		if adminCode(t, err) != "admin.invalid_request" {
			t.Fatalf("audit.list %s err = %v, want admin.invalid_request", raw, err)
		}
	}
	if _, err := auditList(t, f.k, localAdminActor(), json.RawMessage(`{"limit":1} `)); err != nil {
		t.Fatalf("audit.list with trailing whitespace: %v", err)
	}
	if events, err := auditList(t, f.k, localAdminActor(), json.RawMessage(`[1,2]`)); err == nil || adminCode(t, err) != "admin.invalid_request" {
		t.Fatalf("audit.list array = %v, %v", events, err)
	}
	// Invalid read attempts must not add events.
	if st := log.List(0); len(st) != 4 {
		t.Fatalf("audit list after rejected calls = %d events, want 4", len(st))
	}
	// The persisted file still contains only the structured event fields.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"root"`)) || bytes.Contains(data, []byte(`"hostRoot"`)) {
		t.Fatalf("audit file leaked path fields: %s", data)
	}
}

func TestAuditMutatingEventsSuccessFailureAndTargets(t *testing.T) {
	f := newAdminTestFixture(t, true)
	log, path := attachAuditLog(t, f, auditlog.Options{})
	ctx := context.Background()

	// Success: only the target workspace id and fixed event fields are stored.
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "Beta Renamed",
	})); err != nil {
		t.Fatalf("workspaces.update success: %v", err)
	}
	// Failure with secret-looking parameters (label, root). The duplicate
	// workspace id produces admin.conflict and none of those values are logged.
	_, err := f.k.AdminCall(ctx, localAdminActor(), "workspaces.create", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "secret-label-marker", "root": "/secret/root/marker",
		"scopes": []string{"fs.read"},
	}))
	if adminCode(t, err) != "admin.conflict" {
		t.Fatalf("workspaces.create failure err = %v, want admin.conflict", err)
	}

	// devices.rename records the opaque target device id, never the new name.
	targetID, _ := pairAdminDevice(t, f.auth, "operator")
	if _, err := f.k.AdminCall(ctx, localAdminActor(), "devices.rename", adminParams(t, map[string]any{
		"deviceId": targetID, "name": "Secret Device Name",
	})); err != nil {
		t.Fatalf("devices.rename success: %v", err)
	}

	// Failing plugin operation extracts plugin/workspace target ids.
	_, err = f.k.AdminCall(ctx, localAdminActor(), "pluginGrants.set", adminParams(t, map[string]any{
		"pluginId": "plugin-missing", "workspaceId": "ws-b", "scopes": []string{},
	}))
	if adminCode(t, err) != "admin.not_found" {
		t.Fatalf("pluginGrants.set failure err = %v, want admin.not_found", err)
	}

	// Managed remote admin: source/deviceId are recorded, role optionals stay
	// empty for managed actors.
	remote := remoteAdminActor("admin")
	if _, err := f.k.AdminCall(ctx, remote, "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "Remote Label",
	})); err != nil {
		t.Fatalf("remote workspaces.update: %v", err)
	}

	// Owner mode actor carries accessMode/effectiveRole in the event.
	f.cfg.AdminMode = "owner"
	owner := adminrpc.Actor{
		Remote: true, Role: "operator", AccessMode: "owner", EffectiveRole: "owner",
		DeviceID: "dev-owner", Source: "remote",
	}
	if _, err := f.k.AdminCall(ctx, owner, "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "Owner Label",
	})); err != nil {
		t.Fatalf("owner workspaces.update: %v", err)
	}

	events := log.List(0)
	if len(events) != 6 {
		t.Fatalf("mutating events = %d, want 6: %+v", len(events), events)
	}
	// Newest first: owner, remote, pluginGrants.set, devices.rename, create, update.
	want := []struct {
		op     string
		ok     bool
		code   string
		source string
		device string
	}{
		{"workspaces.update", true, "", "remote", "dev-owner"},
		{"workspaces.update", true, "", "remote", "device-admin"},
		{"pluginGrants.set", false, "admin.not_found", "local", ""},
		{"devices.rename", true, "", "local", ""},
		{"workspaces.create", false, "admin.conflict", "local", ""},
		{"workspaces.update", true, "", "local", ""},
	}
	for i, w := range want {
		ev := events[i]
		if ev.Op != w.op || ev.Ok != w.ok || ev.Code != w.code || ev.Source != w.source || ev.DeviceID != w.device {
			t.Fatalf("event[%d] = %+v, want %+v", i, ev, w)
		}
	}
	if events[0].AccessMode != "owner" || events[0].EffectiveRole != "owner" || events[0].TargetWorkspaceID != "ws-b" {
		t.Fatalf("owner event = %+v", events[0])
	}
	if events[1].AccessMode != "" || events[1].EffectiveRole != "" || events[1].TargetWorkspaceID != "ws-b" {
		t.Fatalf("managed remote event = %+v", events[1])
	}
	if events[2].TargetPluginID != "plugin-missing" || events[2].TargetWorkspaceID != "ws-b" {
		t.Fatalf("plugin event targets = %+v", events[2])
	}
	if events[3].TargetDeviceID != targetID {
		t.Fatalf("rename event target = %+v, want %s", events[3], targetID)
	}
	if events[4].TargetWorkspaceID != "ws-b" {
		t.Fatalf("create failure target = %+v", events[4])
	}
	if events[5].TargetWorkspaceID != "ws-b" || events[5].TargetDeviceID != "" ||
		events[5].TargetPluginID != "" || events[5].TargetJobID != "" {
		t.Fatalf("workspace update targets = %+v", events[5])
	}

	// audit.list returns the same records through the admin API, newest first.
	apiEvents, err := auditList(t, f.k, localAdminActor(), adminParams(t, map[string]any{"limit": 10}))
	if err != nil {
		t.Fatalf("audit.list: %v", err)
	}
	if len(apiEvents) != 6 || apiEvents[0]["op"] != "workspaces.update" ||
		apiEvents[0]["targetWorkspaceId"] != "ws-b" || apiEvents[0]["accessMode"] != "owner" {
		t.Fatalf("api audit events = %v", apiEvents)
	}

	// Read ops after the mutations do not add events.
	for _, op := range []string{"status.get", "workspaces.list", "pluginGrants.list", "devices.list"} {
		_, _ = f.k.AdminCall(ctx, localAdminActor(), op, nil)
	}
	if got := len(log.List(0)); got != 6 {
		t.Fatalf("read ops changed event count to %d", got)
	}

	// The persisted file never contains names, labels, roots, URLs or secrets.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{
		"Secret Device Name", "secret-label-marker", "/secret/root/marker",
		"Beta Renamed", "Remote Label", "Owner Label", f.rootA, f.rootB,
	} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("audit file leaked %q: %s", secret, data)
		}
	}
	for _, key := range []string{`"name"`, `"label"`, `"root"`, `"hostRoot"`, `"url"`, `"path"`} {
		if strings.Contains(string(data), key) {
			t.Fatalf("audit file leaked key %q: %s", key, data)
		}
	}
}

func TestAdminAuditTargetsOnlyIDs(t *testing.T) {
	cases := []struct {
		name   string
		params string
		want   adminAuditTargets
	}{
		{"all", `{"deviceId":"dev-1","workspaceId":"ws-1","pluginId":"plugin-1","jobId":"job-1","name":"secret-name","root":"/secret/root","url":"https://user:pass@example.test/a","path":"a/b","cookie":"secret"}`, adminAuditTargets{"dev-1", "ws-1", "plugin-1", "job-1"}},
		{"nonStrings", `{"deviceId":123,"workspaceId":null,"pluginId":["p"],"jobId":{"id":"j"}}`, adminAuditTargets{}},
		{"nestedOnly", `{"target":{"deviceId":"dev-1"},"params":{"workspaceId":"ws-1"}}`, adminAuditTargets{}},
		{"malformed", `{"deviceId":`, adminAuditTargets{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := adminAuditTargetsFromParams(json.RawMessage(tc.params)); got != tc.want {
				t.Fatalf("targets = %+v, want %+v", got, tc.want)
			}
		})
	}
	if got := adminAuditTargetsFromParams(nil); got != (adminAuditTargets{}) {
		t.Fatalf("nil params targets = %+v", got)
	}
	if got := adminAuditTargetsFromParams(json.RawMessage(`null`)); got != (adminAuditTargets{}) {
		t.Fatalf("null params targets = %+v", got)
	}
}

func TestAuditAppendFailureDoesNotAffectAdminOperation(t *testing.T) {
	f := newAdminTestFixture(t, true)
	dir := filepath.Join(t.TempDir(), "audit")
	path := filepath.Join(dir, "audit.jsonl")
	var buf bytes.Buffer
	log, err := auditlog.Open(path, auditlog.Options{Logger: testAuditLogger(&buf)})
	if err != nil {
		t.Fatalf("auditlog.Open: %v", err)
	}
	f.k.deps.Audit = log
	t.Cleanup(func() { _ = log.Close() })
	// Make the next audit append fail at the filesystem level (works as root
	// too, because the directory simply disappears).
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := f.k.AdminCall(context.Background(), localAdminActor(), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "Still Works",
	})); err != nil {
		t.Fatalf("admin operation was affected by audit write failure: %v", err)
	}
	if got := log.List(0); len(got) != 1 || got[0].Op != "workspaces.update" || !got[0].Ok {
		t.Fatalf("in-memory audit event missing after write failure: %+v", got)
	}
	// A denied mutating attempt still reaches the in-memory timeline and keeps
	// its policy error when the audit write fails.
	_, err = f.k.AdminCall(context.Background(), remoteAdminActor("operator"), "devices.rename", adminParams(t, map[string]any{
		"deviceId": "target-denied", "name": "Secret Denied",
	}))
	if adminCode(t, err) != "permission.denied" {
		t.Fatalf("denied attempt affected by audit write failure: %v", err)
	}
	got := log.List(0)
	if len(got) != 2 || got[0].Op != "devices.rename" || got[0].Ok ||
		got[0].Code != "permission.denied" || got[0].TargetDeviceID != "target-denied" {
		t.Fatalf("in-memory denied audit event missing after write failure: %+v", got)
	}
	if warn := buf.String(); !strings.Contains(warn, "audit log") {
		t.Fatalf("expected audit write warning, got: %s", warn)
	}
}

func TestAuditListNilLogPermitsMutations(t *testing.T) {
	f := newAdminTestFixture(t, true)
	if _, err := f.k.AdminCall(context.Background(), localAdminActor(), "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "No Audit Log",
	})); err != nil {
		t.Fatalf("workspaces.update with nil audit log: %v", err)
	}
	events, err := auditList(t, f.k, localAdminActor(), nil)
	if err != nil || len(events) != 0 {
		t.Fatalf("audit.list with nil audit log = %v, %v", events, err)
	}
}

func TestAuditRecordsDeniedMutatingAttemptsOnce(t *testing.T) {
	f := newAdminTestFixture(t, true)
	log, path := attachAuditLog(t, f, auditlog.Options{})
	ctx := context.Background()
	admin := remoteAdminActor("admin")
	operator := adminrpc.Actor{Remote: true, Role: "operator", DeviceID: "device-op", Source: "remote"}

	expectEvents := func(t *testing.T, want int) []auditlog.Event {
		t.Helper()
		events := log.List(0)
		if len(events) != want {
			t.Fatalf("audit events = %d, want %d: %+v", len(events), want, events)
		}
		return events
	}

	// Managed operator: permission.denied with targets extracted from params.
	_, err := f.k.AdminCall(ctx, operator, "devices.rename", adminParams(t, map[string]any{
		"deviceId": "target-op", "name": "Secret Operator Name",
	}))
	if adminCode(t, err) != "permission.denied" {
		t.Fatalf("operator devices.rename = %v", err)
	}
	events := expectEvents(t, 1)
	ev := events[0]
	if ev.Op != "devices.rename" || ev.Source != "remote" || ev.DeviceID != "device-op" ||
		ev.Ok || ev.Code != "permission.denied" || ev.TargetDeviceID != "target-op" {
		t.Fatalf("operator denial event = %+v", ev)
	}
	if ev.AccessMode != "" || ev.EffectiveRole != "" || ev.TargetWorkspaceID != "" ||
		ev.TargetPluginID != "" || ev.TargetJobID != "" {
		t.Fatalf("operator denial event has unexpected optionals: %+v", ev)
	}

	// Operator with a workspace target on another mutating op.
	_, err = f.k.AdminCall(ctx, operator, "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "label": "Secret Operator Label",
	}))
	if adminCode(t, err) != "permission.denied" {
		t.Fatalf("operator workspaces.update = %v", err)
	}
	events = expectEvents(t, 2)
	if ev := events[0]; ev.Op != "workspaces.update" || ev.Code != "permission.denied" ||
		ev.TargetWorkspaceID != "ws-b" || ev.DeviceID != "device-op" {
		t.Fatalf("operator workspace denial event = %+v", ev)
	}

	// Remote-disabled admin denial is audited with its target.
	f.cfg.AdminRemote = false
	_, err = f.k.AdminCall(ctx, admin, "devices.rename", adminParams(t, map[string]any{
		"deviceId": "target-disabled", "name": "Secret Disabled Name",
	}))
	if adminCode(t, err) != "admin.remote_disabled" {
		t.Fatalf("remote-disabled devices.rename = %v", err)
	}
	f.cfg.AdminRemote = true
	events = expectEvents(t, 3)
	if ev := events[0]; ev.Op != "devices.rename" || ev.Code != "admin.remote_disabled" ||
		ev.DeviceID != "device-admin" || ev.Source != "remote" || ev.TargetDeviceID != "target-disabled" || ev.Ok {
		t.Fatalf("remote-disabled denial event = %+v", ev)
	}

	// Remote admin local-only operation (by op and by root field).
	_, err = f.k.AdminCall(ctx, admin, "devices.role", adminParams(t, map[string]any{
		"deviceId": "target-role", "role": "admin",
	}))
	if adminCode(t, err) != "admin.local_only" {
		t.Fatalf("remote devices.role = %v", err)
	}
	events = expectEvents(t, 4)
	if ev := events[0]; ev.Op != "devices.role" || ev.Code != "admin.local_only" ||
		ev.TargetDeviceID != "target-role" || ev.Ok {
		t.Fatalf("local-only device event = %+v", ev)
	}
	_, err = f.k.AdminCall(ctx, admin, "workspaces.update", adminParams(t, map[string]any{
		"workspaceId": "ws-b", "root": "/secret/root/marker",
	}))
	if adminCode(t, err) != "admin.local_only" {
		t.Fatalf("remote root update = %v", err)
	}
	events = expectEvents(t, 5)
	if ev := events[0]; ev.Op != "workspaces.update" || ev.Code != "admin.local_only" ||
		ev.TargetWorkspaceID != "ws-b" || ev.Ok {
		t.Fatalf("local-only root event = %+v", ev)
	}

	// Unknown and read-only operations, including audit.list, add nothing.
	_, _ = f.k.AdminCall(ctx, operator, "no.such.op", adminParams(t, map[string]any{"deviceId": "x"}))
	_, _ = f.k.AdminCall(ctx, admin, "status.get", nil)
	_, _ = f.k.AdminCall(ctx, admin, "workspaces.list", nil)
	_, _ = f.k.AdminCall(ctx, admin, "audit.list", nil)
	expectEvents(t, 5)

	// audit.list returns the denied attempts newest first and never doubles them.
	apiEvents, err := auditList(t, f.k, localAdminActor(), adminParams(t, map[string]any{"limit": 20}))
	if err != nil {
		t.Fatalf("audit.list: %v", err)
	}
	if len(apiEvents) != 5 {
		t.Fatalf("audit.list events = %d, want 5: %v", len(apiEvents), apiEvents)
	}
	wantCodes := []string{"admin.local_only", "admin.local_only", "admin.remote_disabled", "permission.denied", "permission.denied"}
	for i, want := range wantCodes {
		if apiEvents[i]["ok"] != false || apiEvents[i]["code"] != want {
			t.Fatalf("audit.list event[%d] = %v, want denied %s", i, apiEvents[i], want)
		}
	}
	if apiEvents[3]["targetWorkspaceId"] != "ws-b" || apiEvents[4]["targetDeviceId"] != "target-op" {
		t.Fatalf("audit.list denied targets = %v", apiEvents)
	}

	// No secrets, display names, roots, URLs or param payloads on disk.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{
		"Secret Operator Name", "Secret Operator Label", "Secret Disabled Name",
		"/secret/root/marker",
	} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("audit file leaked %q: %s", secret, data)
		}
	}
	for _, key := range []string{`"name"`, `"label"`, `"root"`, `"hostRoot"`, `"url"`, `"path"`, `"params"`} {
		if strings.Contains(string(data), key) {
			t.Fatalf("audit file leaked key %q: %s", key, data)
		}
	}
}

func TestRemoteAdminDenialsAreAuditedThroughProtocol(t *testing.T) {
	f := newAdminTestFixture(t, true)
	log, _ := attachAuditLog(t, f, auditlog.Options{})
	adminID, adminToken := pairAdminDevice(t, f.auth, "admin")
	operatorID, operatorToken := pairAdminDevice(t, f.auth, "operator")
	targetID, _ := pairAdminDevice(t, f.auth, "operator")

	// Operator: authenticated device but not admin.
	ows, olimits, _, octx, _ := dialAdminWS(t, f, operatorID, operatorToken)
	res := adminRequest(t, octx, ows, olimits, f.sess.ID, "op-rename", "devices.rename", map[string]any{
		"deviceId": targetID, "name": "Secret Name",
	})
	if res.IsOK() || res.Error == nil || res.Error.Code != "permission.denied" {
		t.Fatalf("operator remote rename = %+v", res)
	}
	_ = ows.Close(1000, "")

	// Admin: local-only and remote-disabled denials both go through AdminCall.
	aws, alimits, _, actx, _ := dialAdminWS(t, f, adminID, adminToken)
	res = adminRequest(t, actx, aws, alimits, f.sess.ID, "admin-role", "devices.role", map[string]any{
		"deviceId": targetID, "role": "admin",
	})
	if res.IsOK() || res.Error == nil || res.Error.Code != "admin.local_only" {
		t.Fatalf("admin remote local-only role = %+v", res)
	}
	f.cfg.AdminRemote = false
	res = adminRequest(t, actx, aws, alimits, f.sess.ID, "admin-rename", "devices.rename", map[string]any{
		"deviceId": targetID, "name": "Other Secret",
	})
	if res.IsOK() || res.Error == nil || res.Error.Code != "admin.remote_disabled" {
		t.Fatalf("admin remote-disabled rename = %+v", res)
	}
	// Unknown operations and reads still do not add audit events.
	_ = adminRequest(t, actx, aws, alimits, f.sess.ID, "admin-unknown", "no.such.op", map[string]any{"deviceId": targetID})
	_ = adminRequest(t, actx, aws, alimits, f.sess.ID, "admin-read", "devices.list", nil)
	_ = aws.Close(1000, "")

	events := log.List(0)
	if len(events) != 3 {
		t.Fatalf("remote audit events = %d, want 3: %+v", len(events), events)
	}
	want := []struct {
		op, code, device, target string
	}{
		{"devices.rename", "admin.remote_disabled", adminID, targetID},
		{"devices.role", "admin.local_only", adminID, targetID},
		{"devices.rename", "permission.denied", operatorID, targetID},
	}
	for i, w := range want {
		ev := events[i]
		if ev.Op != w.op || ev.Code != w.code || ev.DeviceID != w.device ||
			ev.TargetDeviceID != w.target || ev.Source != "remote" || ev.Ok {
			t.Fatalf("remote event[%d] = %+v, want %+v", i, ev, w)
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.k.Shutdown(shutdownCtx)
}

func TestAdminAuditSlogRecordsDenials(t *testing.T) {
	f := newAdminTestFixture(t, true)
	attachAuditLog(t, f, auditlog.Options{})
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	_, err := f.k.AdminCall(context.Background(), remoteAdminActor("operator"), "devices.rename", adminParams(t, map[string]any{
		"deviceId": "target-slog", "name": "Secret Slog Name",
	}))
	if adminCode(t, err) != "permission.denied" {
		t.Fatalf("operator denial = %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"admin operation", "op=devices.rename", "source=remote", "deviceId=device-admin",
		"ok=false", "code=permission.denied", "targetDeviceId=target-slog",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("slog denial missing %q: %s", want, out)
		}
	}
	for _, forbidden := range []string{"Secret Slog Name", "name=", "root=", "url="} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("slog denial leaked %q: %s", forbidden, out)
		}
	}

	// Unknown and read-only operations are neither audited nor logged through
	// the admin audit path.
	for _, tc := range []struct {
		op     string
		params json.RawMessage
	}{
		{"no.such.op", nil},
		{"status.get", nil},
		{"workspaces.list", nil},
		{"audit.list", nil},
	} {
		buf.Reset()
		_, _ = f.k.AdminCall(context.Background(), localAdminActor(), tc.op, tc.params)
		if strings.Contains(buf.String(), "admin operation") {
			t.Fatalf("%s was recorded as an admin audit attempt: %s", tc.op, buf.String())
		}
	}
}
