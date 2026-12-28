package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"platform/internal/adminrpc"
	"platform/internal/auditlog"
	"platform/internal/auth"
	"platform/internal/instance"
	"platform/internal/pluginmgr"
	"platform/internal/workspace"
	"platform/pkg/protocol"
)

const adminCapability = "platform.admin.v1"

var _ adminrpc.AdminCaller = (*Kernel)(nil)

// WorkspaceChangeResult is returned by the platformd-installed hook after a
// registry mutation. The hook propagates the snapshot to HostAPI and reloads
// fs/pty plugins when requested; warnings are surfaced to the admin caller.
type WorkspaceChangeResult struct {
	Reloaded []string
	Warnings []string
}

// SetWorkspaces replaces the runtime registry snapshot.
func (k *Kernel) SetWorkspaces(reg *workspace.Registry) {
	var cloned *workspace.Registry
	if reg != nil {
		cloned = reg.Clone()
	}
	k.workspaceMu.Lock()
	k.workspaces = cloned
	k.workspaceMu.Unlock()
	// The webtask core service owns its own registry snapshot. Propagate the
	// new snapshot when the concrete dependency supports it so enabling,
	// disabling or removing a workspace is effective without a restart.
	if updater, ok := k.deps.WebTask.(interface{ SetWorkspaces(*workspace.Registry) }); ok {
		updater.SetWorkspaces(cloned)
	}
}

func (k *Kernel) workspaceRegistry() *workspace.Registry {
	k.workspaceMu.RLock()
	defer k.workspaceMu.RUnlock()
	return k.workspaces
}

// SetWorkspaceChangeHook installs the platformd callback that updates HostAPI
// and reloads workspace-aware plugins after registry changes. Called once at
// startup before serving requests.
func (k *Kernel) SetWorkspaceChangeHook(hook func(*workspace.Registry, bool) WorkspaceChangeResult) {
	k.workspaceHookMu.Lock()
	k.workspaceHook = hook
	k.workspaceHookMu.Unlock()
}

func (k *Kernel) workspaceChangeHook() func(*workspace.Registry, bool) WorkspaceChangeResult {
	k.workspaceHookMu.RLock()
	defer k.workspaceHookMu.RUnlock()
	return k.workspaceHook
}

var adminKnownOps = map[string]bool{
	"status.get": true, "instances.list": true, "audit.list": true,
	"workspaces.list": true, "workspaces.update": true, "workspaces.create": true,
	"workspaces.remove": true, "workspaces.setDefault": true,
	"pluginGrants.list": true, "pluginGrants.set": true,
	"plugins.list": true, "plugins.available": true, "plugins.install": true, "plugins.update": true,
	"plugins.remove": true, "plugins.enable": true, "plugins.disable": true, "plugins.rollback": true,
	"plugins.operation": true, "jobs.list": true, "jobs.get": true,
	"pluginSettings.get": true, "pluginSettings.update": true, "pluginSettings.reset": true,
	"devices.list": true, "pair": true, "devices.role": true, "devices.rename": true, "devices.revoke": true,
}

var adminLocalOnlyOps = map[string]bool{
	"pair": true, "devices.role": true, "devices.revoke": true,
	"workspaces.create": true, "workspaces.remove": true, "workspaces.setDefault": true,
	"pluginSettings.get": true, "pluginSettings.update": true, "pluginSettings.reset": true,
}

var adminMutatingOps = map[string]bool{
	"pair": true, "devices.role": true, "devices.rename": true, "devices.revoke": true,
	"workspaces.update": true, "workspaces.create": true, "workspaces.remove": true,
	"workspaces.setDefault": true, "pluginGrants.set": true,
	"plugins.install": true, "plugins.update": true, "plugins.remove": true,
	"plugins.enable": true, "plugins.disable": true, "plugins.rollback": true,
	"pluginSettings.update": true, "pluginSettings.reset": true,
}

func adminErr(code, message string) error {
	// All admin-facing errors are protocol errors with the admin.* namespace
	// (or permission/unsupported/bad_frame where specified).
	return protocol.NewError(code, message, false)
}

func adminError(err error) error {
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	if errors.As(err, &pe) && pe != nil {
		return pe
	}
	switch {
	case errors.Is(err, workspace.ErrWorkspaceNotFound):
		return adminErr("admin.not_found", "workspace not found")
	case errors.Is(err, workspace.ErrConflict):
		return adminErr("admin.conflict", "workspace change conflicts with current registry")
	case errors.Is(err, workspace.ErrInvalid):
		return adminErr("admin.invalid_request", "invalid workspace change")
	default:
		return adminErr("internal", "admin operation failed")
	}
}

func decodeAdminParams(raw json.RawMessage, out any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return adminErr("admin.invalid_request", "invalid admin params")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return adminErr("admin.invalid_request", "invalid admin params")
	}
	return nil
}

func adminRawHasKey(raw json.RawMessage, key string) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// AdminCall is the transport-neutral AdminService. Local adminrpc and remote
// platform.admin.v1 both call it; role/remote/local-only policy lives here.
func (k *Kernel) AdminCall(ctx context.Context, actor adminrpc.Actor, op string, params json.RawMessage) (result map[string]any, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Register the audit defer before every policy check so denied mutating
	// attempts are recorded exactly once alongside successes and business
	// failures. Read-only and unknown operations never create audit events.
	if adminMutatingOps[op] {
		defer func() {
			k.recordAdminAudit(actor, op, params, err)
		}()
	}
	owner := k.ownerMode()
	if actor.Remote {
		if owner {
			// In owner mode every authenticated paired device is an effective
			// owner. The stored role is carried only for audit/back-compat.
			if op == "devices.role" {
				return nil, adminErr("admin.local_only", "operation is local-only")
			}
		} else {
			if actor.Role != string(auth.RoleAdmin) {
				return nil, adminErr("permission.denied", "admin role is required")
			}
			if k.deps.Cfg == nil || !k.deps.Cfg.AdminRemote {
				return nil, adminErr("admin.remote_disabled", "remote admin is disabled")
			}
			if adminLocalOnlyOps[op] || (op == "workspaces.update" && adminRawHasKey(params, "root")) {
				return nil, adminErr("admin.local_only", "operation is local-only")
			}
		}
	}
	if !adminKnownOps[op] {
		return nil, adminErr("protocol.unsupported", "unsupported admin operation")
	}

	switch op {
	case "status.get":
		res, e := k.adminStatus(ctx, k.hideHostRoot(actor.Remote))
		return res, adminError(e)
	case "audit.list":
		res, e := k.adminAuditList(params)
		return res, adminError(e)
	case "instances.list":
		res, e := k.adminInstancesList(params)
		return res, adminError(e)
	case "workspaces.list":
		return k.adminWorkspacesList(k.hideHostRoot(actor.Remote)), nil
	case "workspaces.update":
		res, e := k.adminWorkspacesUpdate(ctx, actor, params)
		return res, adminError(e)
	case "workspaces.create":
		res, e := k.adminWorkspacesCreate(ctx, params)
		return res, adminError(e)
	case "workspaces.remove":
		res, e := k.adminWorkspacesRemove(ctx, params)
		return res, adminError(e)
	case "workspaces.setDefault":
		res, e := k.adminWorkspacesSetDefault(ctx, params)
		return res, adminError(e)
	case "pluginGrants.list":
		res, e := k.adminPluginGrantsList(params)
		return res, adminError(e)
	case "pluginGrants.set":
		res, e := k.adminPluginGrantsSet(ctx, params)
		return res, adminError(e)
	case "plugins.list":
		return map[string]any{"plugins": k.adminPluginList()}, nil
	case "plugins.available":
		res, e := k.adminPluginsAvailable(ctx, params)
		return res, adminError(e)
	case "plugins.install":
		res, e := k.adminPluginInstall(ctx, params)
		return res, adminError(e)
	case "plugins.update":
		res, e := k.adminPluginUpdate(ctx, params)
		return res, adminError(e)
	case "plugins.remove":
		res, e := k.adminPluginRemove(ctx, params)
		return res, adminError(e)
	case "plugins.enable":
		res, e := k.adminPluginEnable(ctx, params)
		return res, adminError(e)
	case "plugins.disable":
		res, e := k.adminPluginDisable(ctx, params)
		return res, adminError(e)
	case "plugins.rollback":
		res, e := k.adminPluginRollback(ctx, params)
		return res, adminError(e)
	case "plugins.operation":
		res, e := k.adminPluginOperation(ctx, params)
		return res, adminError(e)
	case "jobs.list":
		return k.adminJobsList(), nil
	case "jobs.get":
		res, e := k.adminJobGet(ctx, params)
		return res, adminError(e)
	case "pluginSettings.get":
		res, e := k.adminPluginSettingsGet(params)
		return res, adminError(e)
	case "pluginSettings.update":
		res, e := k.adminPluginSettingsUpdate(params)
		return res, adminError(e)
	case "pluginSettings.reset":
		res, e := k.adminPluginSettingsReset(params)
		return res, adminError(e)
	case "devices.list":
		res, e := k.adminDevicesList(params)
		return res, adminError(e)
	case "pair":
		res, e := k.adminPair(ctx, params)
		return res, adminError(e)
	case "devices.role":
		res, e := k.adminDevicesRole(ctx, params)
		return res, adminError(e)
	case "devices.rename":
		res, e := k.adminDevicesRename(ctx, params)
		return res, adminError(e)
	case "devices.revoke":
		res, e := k.adminDevicesRevoke(ctx, params)
		return res, adminError(e)
	default:
		return nil, adminErr("protocol.unsupported", "unsupported admin operation")
	}
}

const (
	auditListDefaultLimit = 50
	auditListMaxLimit     = 200
)

func adminErrCode(err error) string {
	if err == nil {
		return ""
	}
	var pe *protocol.Error
	if errors.As(err, &pe) && pe != nil {
		return pe.Code
	}
	return "internal"
}

// adminAttemptLogAttrs builds the structured slog attributes for one admin
// attempt. Only opaque target identifiers are extracted from params; display
// names, roots, URLs, tokens and all other parameters are ignored.
func adminAttemptLogAttrs(actor adminrpc.Actor, op string, params json.RawMessage, err error) []any {
	attrs := []any{"op", op, "source", actor.Source, "deviceId", actor.DeviceID, "ok", err == nil, "code", adminErrCode(err)}
	if actor.AccessMode != "" || actor.EffectiveRole != "" {
		attrs = append(attrs, "role", actor.Role, "accessMode", actor.AccessMode, "effectiveRole", actor.EffectiveRole)
	}
	targets := adminAuditTargetsForOp(op, params)
	if targets.device != "" {
		attrs = append(attrs, "targetDeviceId", targets.device)
	}
	if targets.workspace != "" {
		attrs = append(attrs, "targetWorkspaceId", targets.workspace)
	}
	if targets.plugin != "" {
		attrs = append(attrs, "targetPluginId", targets.plugin)
	}
	if targets.job != "" {
		attrs = append(attrs, "targetJobId", targets.job)
	}
	return attrs
}

// recordAdminAudit writes the slog audit line and the bounded auditlog event
// for a mutating admin attempt (success, business failure or policy denial).
func (k *Kernel) recordAdminAudit(actor adminrpc.Actor, op string, params json.RawMessage, err error) {
	slog.Info("admin operation", adminAttemptLogAttrs(actor, op, params, err)...)
	if k.deps.Audit == nil {
		return
	}
	targets := adminAuditTargetsForOp(op, params)
	// Audit persistence is best-effort: a write failure is logged by auditlog
	// and never changes the admin operation result.
	_ = k.deps.Audit.Append(auditlog.Event{
		Op:                op,
		Source:            actor.Source,
		DeviceID:          actor.DeviceID,
		Ok:                err == nil,
		Code:              adminErrCode(err),
		AccessMode:        actor.AccessMode,
		EffectiveRole:     actor.EffectiveRole,
		TargetDeviceID:    targets.device,
		TargetWorkspaceID: targets.workspace,
		TargetPluginID:    targets.plugin,
		TargetJobID:       targets.job,
	})
}

// adminAuditTargets holds only the opaque target identifiers that may be
// recorded in an audit event. Display names, roots, URLs, credentials and
// payload/content parameters are never extracted.
type adminAuditTargets struct {
	device    string
	workspace string
	plugin    string
	job       string
}

// adminAuditTargetsForOp applies the per-op projection before target
// extraction. pluginSettings.* params carry configuration values rather than
// opaque target IDs, so they are never projected into logs or audit even when
// a malformed request injects a known target-key name.
func adminAuditTargetsForOp(op string, params json.RawMessage) adminAuditTargets {
	if strings.HasPrefix(op, "pluginSettings.") {
		return adminAuditTargets{}
	}
	return adminAuditTargetsFromParams(params)
}

func adminAuditTargetsFromParams(params json.RawMessage) adminAuditTargets {
	if len(bytes.TrimSpace(params)) == 0 {
		return adminAuditTargets{}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(params, &m); err != nil {
		return adminAuditTargets{}
	}
	get := func(key string) string {
		raw, ok := m[key]
		if !ok {
			return ""
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return ""
		}
		return s
	}
	return adminAuditTargets{
		device:    get("deviceId"),
		workspace: get("workspaceId"),
		plugin:    get("pluginId"),
		job:       get("jobId"),
	}
}

func (k *Kernel) adminAuditList(params json.RawMessage) (map[string]any, error) {
	var p struct {
		Limit json.RawMessage `json:"limit"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	limit := auditListDefaultLimit
	if raw := bytes.TrimSpace(p.Limit); len(raw) > 0 {
		n, err := strconv.Atoi(string(raw))
		if err != nil || n < 1 || n > auditListMaxLimit {
			return nil, adminErr("admin.invalid_request", "limit must be an integer between 1 and 200")
		}
		limit = n
	}
	var events []auditlog.Event
	if k.deps.Audit != nil {
		events = k.deps.Audit.List(limit)
	}
	out := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		out = append(out, auditEventEntry(ev))
	}
	return map[string]any{"events": out}, nil
}

func auditEventEntry(ev auditlog.Event) map[string]any {
	entry := map[string]any{
		"id":       ev.ID,
		"tsMs":     ev.TsMs,
		"op":       ev.Op,
		"source":   ev.Source,
		"deviceId": ev.DeviceID,
		"ok":       ev.Ok,
		"code":     ev.Code,
	}
	if ev.AccessMode != "" {
		entry["accessMode"] = ev.AccessMode
	}
	if ev.EffectiveRole != "" {
		entry["effectiveRole"] = ev.EffectiveRole
	}
	if ev.TargetDeviceID != "" {
		entry["targetDeviceId"] = ev.TargetDeviceID
	}
	if ev.TargetWorkspaceID != "" {
		entry["targetWorkspaceId"] = ev.TargetWorkspaceID
	}
	if ev.TargetPluginID != "" {
		entry["targetPluginId"] = ev.TargetPluginID
	}
	if ev.TargetJobID != "" {
		entry["targetJobId"] = ev.TargetJobID
	}
	return entry
}

func (k *Kernel) adminSession() (string, bool) {
	sess, ok := k.currentSession()
	if !ok {
		return "", false
	}
	return sess.ID, true
}

func (k *Kernel) adminInstanceList() []instance.InstanceMeta {
	if k.deps.Instances == nil {
		return nil
	}
	if lister, ok := k.deps.Instances.(interface {
		List() []instance.InstanceMeta
	}); ok {
		return lister.List()
	}
	return nil
}

func (k *Kernel) activeDataInstanceCount() int {
	count := 0
	for _, meta := range k.adminInstanceList() {
		if meta.Capability == "fs.v1" || meta.Capability == "pty.v1" {
			count++
		}
	}
	return count
}

func (k *Kernel) adminInstanceCounts() (total int, byCap map[string]int, byWorkspace map[string]map[string]int) {
	byCap = map[string]int{}
	byWorkspace = map[string]map[string]int{}
	for _, meta := range k.adminInstanceList() {
		total++
		byCap[meta.Capability]++
		if meta.WorkspaceID != "" {
			if byWorkspace[meta.WorkspaceID] == nil {
				byWorkspace[meta.WorkspaceID] = map[string]int{}
			}
			byWorkspace[meta.WorkspaceID][meta.Capability]++
		}
	}
	return total, byCap, byWorkspace
}

func (k *Kernel) activeConnectionCount() int {
	k.connsMu.Lock()
	defer k.connsMu.Unlock()
	return len(k.conns)
}

// activeDeviceIDs returns the set of deviceIds bound to currently active
// connections (authenticated WSS connections). The connection table is
// snapshotted under connsMu; unauthenticated connections have an empty
// deviceId and are never included.
func (k *Kernel) activeDeviceIDs() map[string]struct{} {
	k.connsMu.Lock()
	defer k.connsMu.Unlock()
	ids := make(map[string]struct{}, len(k.conns))
	for c := range k.conns {
		if id := c.deviceIDValue(); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids
}

func (k *Kernel) SetPluginManager(pm *pluginmgr.Manager) {
	k.pluginMgrMu.Lock()
	k.pluginManager = pm
	k.pluginMgrMu.Unlock()
}

func (k *Kernel) pluginManagerSnapshot() *pluginmgr.Manager {
	k.pluginMgrMu.RLock()
	defer k.pluginMgrMu.RUnlock()
	return k.pluginManager
}

func pluginStatusState(healthy, disabled, failed, restarting bool) string {
	switch {
	case healthy:
		return "ready"
	case disabled:
		return "disabled"
	case failed:
		return "failed"
	case restarting:
		return "restarting"
	default:
		return "unavailable"
	}
}

// adminPluginList merges pluginmgr's catalog (builtins + installed versions)
// with pluginhost health. It never includes package paths or credentials.
func (k *Kernel) adminPluginList() []map[string]any {
	statusByID := map[string]pluginStatusView{}
	if k.deps.Plugins != nil {
		for _, ps := range k.deps.Plugins.Status() {
			v := pluginStatusView{
				PluginID: ps.PluginID, Healthy: ps.Healthy, Failed: ps.Failed,
				Disabled: ps.Disabled, Restarting: ps.Restarting, Code: ps.Code,
				Capabilities: append([]string(nil), ps.Capabilities...),
			}
			v.State = pluginStatusState(v.Healthy, v.Disabled, v.Failed, v.Restarting)
			if k.deps.Cfg != nil {
				if spec, ok := k.deps.Cfg.Plugins[ps.PluginID]; ok {
					v.Version = spec.Version
				}
			}
			statusByID[ps.PluginID] = v
		}
	}
	entries := map[string]map[string]any{}
	if pm := k.pluginManagerSnapshot(); pm != nil {
		for _, lp := range pm.List() {
			entry := map[string]any{
				"pluginId":      lp.PluginID,
				"builtin":       lp.Builtin,
				"managed":       lp.Managed,
				"enabled":       lp.Enabled,
				"activeVersion": lp.ActiveVersion,
				"version":       lp.ActiveVersion,
				"healthy":       false,
				"source":        "plugin-store",
			}
			if lp.Builtin {
				entry["source"] = "builtin"
			}
			if lp.PreviousVersion != "" {
				entry["previousVersion"] = lp.PreviousVersion
			}
			versions := make([]map[string]any, 0, len(lp.Versions))
			var activeCapabilities, activeHostAPI []string
			var activePermissions json.RawMessage
			var activeExtension any
			var activeRepoID string
			for _, v := range lp.Versions {
				vm := map[string]any{
					"version":       v.Version,
					"sourceRepoId":  v.SourceRepoID,
					"sha256":        v.SHA256,
					"size":          v.Size,
					"installedAtMs": v.InstalledAtMs,
					"serverApi":     v.ServerAPI,
					"capabilities":  append([]string{}, v.Capabilities...),
					"hostApi":       append([]string{}, v.HostAPI...),
				}
				if len(v.Permissions) > 0 && string(v.Permissions) != "null" {
					vm["permissions"] = v.Permissions
				}
				if v.ClientExtension != nil {
					vm["clientExtension"] = v.ClientExtension
				}
				if v.Version == lp.ActiveVersion {
					activeCapabilities = append([]string(nil), v.Capabilities...)
					activeHostAPI = append([]string(nil), v.HostAPI...)
					activePermissions = v.Permissions
					if v.ClientExtension != nil {
						activeExtension = v.ClientExtension
					}
					activeRepoID = v.SourceRepoID
				}
				versions = append(versions, vm)
			}
			entry["versions"] = versions
			if len(activeCapabilities) > 0 {
				entry["capabilities"] = activeCapabilities
			}
			if len(activeHostAPI) > 0 {
				entry["hostApi"] = activeHostAPI
			}
			if len(activePermissions) > 0 && string(activePermissions) != "null" {
				entry["permissions"] = activePermissions
			}
			if activeExtension != nil {
				entry["clientExtension"] = activeExtension
			}
			if activeRepoID != "" {
				entry["sourceRepoId"] = activeRepoID
			}
			if st, ok := statusByID[lp.PluginID]; ok {
				entry["healthy"] = st.Healthy
				entry["failed"] = st.Failed
				entry["disabled"] = st.Disabled
				entry["restarting"] = st.Restarting
				entry["state"] = st.State
				entry["code"] = st.Code
				if len(st.Capabilities) > 0 {
					entry["capabilities"] = st.Capabilities
				}
			} else {
				state := "unavailable"
				if !lp.Enabled {
					state = "disabled"
				}
				entry["state"] = state
				entry["failed"] = false
				entry["disabled"] = !lp.Enabled
				entry["restarting"] = false
				entry["code"] = ""
			}
			entries[lp.PluginID] = entry
		}
	}
	// Keep status-only plugins (minimal test assemblies or transient dynamic
	// plugins not in the catalog snapshot) visible for compatibility.
	for id, st := range statusByID {
		if _, ok := entries[id]; ok {
			continue
		}
		entry := map[string]any{
			"pluginId":     st.PluginID,
			"version":      st.Version,
			"healthy":      st.Healthy,
			"failed":       st.Failed,
			"disabled":     st.Disabled,
			"restarting":   st.Restarting,
			"capabilities": st.Capabilities,
			"state":        st.State,
			"code":         st.Code,
			"source":       "plugin-store",
			"enabled":      true,
			"builtin":      false,
		}
		if k.deps.Cfg != nil {
			if _, ok := k.deps.Cfg.Plugins[id]; ok {
				entry["source"] = "builtin"
				entry["builtin"] = true
			}
		}
		entries[id] = entry
	}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, entries[id])
	}
	return out
}

type pluginStatusView struct {
	PluginID     string
	Version      string
	Healthy      bool
	Failed       bool
	Disabled     bool
	Restarting   bool
	Code         string
	Capabilities []string
	State        string
}

func (k *Kernel) adminDeviceSummary() (map[string]any, error) {
	summary := map[string]any{"total": 0, "admin": 0, "revoked": 0, "activeConnections": k.activeConnectionCount()}
	if k.deps.Auth == nil {
		return summary, nil
	}
	devices, err := k.deps.Auth.ListDevices(true)
	if err != nil {
		return nil, err
	}
	total, admins, revoked := 0, 0, 0
	for _, d := range devices {
		if d.RevokedAtMs != 0 {
			revoked++
			continue
		}
		total++
		if d.Role == auth.RoleAdmin {
			admins++
		}
	}
	summary["total"] = total
	summary["admin"] = admins
	summary["revoked"] = revoked
	return summary, nil
}

func workspaceEntry(reg *workspace.Registry, ws workspace.Workspace, hideHostRoot bool) map[string]any {
	entry := map[string]any{
		"workspaceId": ws.ID,
		"label":       ws.Label,
		"state":       workspace.ProbeState(ws.HostRoot),
		"scopes":      append([]string(nil), ws.Scopes...),
		"enabled":     ws.Enabled,
		"default":     ws.ID == reg.DefaultWorkspaceID,
	}
	if !hideHostRoot {
		entry["hostRoot"] = ws.HostRoot
		if ws.Legacy {
			entry["legacy"] = true
		}
	}
	return entry
}

func (k *Kernel) adminStatus(ctx context.Context, hideHostRoot bool) (map[string]any, error) {
	_ = ctx
	reg := k.workspaceRegistry()
	revision := uint64(0)
	defaultID := ""
	workspaces := make([]map[string]any, 0)
	total, byCap, byWS := k.adminInstanceCounts()
	if reg != nil {
		revision = reg.Revision
		defaultID = reg.DefaultWorkspaceID
		for _, ws := range reg.Workspaces {
			entry := workspaceEntry(reg, ws, hideHostRoot)
			counts := byWS[ws.ID]
			if counts == nil {
				counts = map[string]int{}
			}
			wsTotal := 0
			for _, n := range counts {
				wsTotal += n
			}
			entry["instances"] = map[string]any{"total": wsTotal, "byCapability": counts}
			workspaces = append(workspaces, entry)
		}
	}
	devices, err := k.adminDeviceSummary()
	if err != nil {
		return nil, err
	}
	headers := map[string]any{
		"ready":              false,
		"revision":           revision,
		"defaultWorkspaceId": defaultID,
		"workspaces":         workspaces,
		"instances":          map[string]any{"total": total, "byCapability": byCap},
		"plugins":            k.adminPluginList(),
		"devices":            devices,
		"jobs":               map[string]any{"running": 0},
	}
	if sid, ok := k.adminSession(); ok {
		headers["ready"] = true
		headers["sessionId"] = sid
	}
	return headers, nil
}

func (k *Kernel) adminInstancesList(params json.RawMessage) (map[string]any, error) {
	var p struct {
		WorkspaceID string `json:"workspaceId"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	metas := k.adminInstanceList()
	out := make([]map[string]any, 0, len(metas))
	for _, meta := range metas {
		if p.WorkspaceID != "" && meta.WorkspaceID != p.WorkspaceID {
			continue
		}
		out = append(out, map[string]any{
			"instanceId":     meta.InstanceID,
			"capability":     meta.Capability,
			"pluginId":       meta.PluginID,
			"workspaceId":    meta.WorkspaceID,
			"registeredAtMs": meta.RegisteredAtMs,
		})
	}
	return map[string]any{"instances": out}, nil
}

func (k *Kernel) adminWorkspacesList(hideHostRoot bool) map[string]any {
	reg := k.workspaceRegistry()
	revision := uint64(0)
	defaultID := ""
	out := make([]map[string]any, 0)
	if reg != nil {
		revision = reg.Revision
		defaultID = reg.DefaultWorkspaceID
		for _, ws := range reg.Workspaces {
			out = append(out, workspaceEntry(reg, ws, hideHostRoot))
		}
	}
	return map[string]any{"revision": revision, "defaultWorkspaceId": defaultID, "workspaces": out}
}

func (k *Kernel) saveRegistry(reg *workspace.Registry) error {
	if k.deps.Cfg == nil || k.deps.Cfg.StateDir == "" {
		return adminErr("internal", "state directory is unavailable")
	}
	if err := workspace.Save(filepath.Join(k.deps.Cfg.StateDir, "workspaces.json"), reg); err != nil {
		return adminErr("internal", "failed to persist workspace registry")
	}
	return nil
}

// applyRegistryChange publishes the new registry and invokes the platformd
// hook (HostAPI snapshot + plugin reload). The hook is intentionally invoked
// while holding adminMu so concurrent mutations serialize their plugin reloads.
func (k *Kernel) applyRegistryChange(reg *workspace.Registry, reload bool) WorkspaceChangeResult {
	k.SetWorkspaces(reg)
	hook := k.workspaceChangeHook()
	if hook == nil {
		return WorkspaceChangeResult{}
	}
	return hook(reg, reload)
}

func adminChangeResult(reg *workspace.Registry, change WorkspaceChangeResult, stopped int) map[string]any {
	return map[string]any{
		"revision":         reg.Revision,
		"stoppedInstances": stopped,
		"reloadedPlugins":  change.Reloaded,
		"warnings":         change.Warnings,
	}
}

func (k *Kernel) adminWorkspacesUpdate(ctx context.Context, actor adminrpc.Actor, params json.RawMessage) (map[string]any, error) {
	var p struct {
		WorkspaceID string    `json:"workspaceId"`
		Label       *string   `json:"label"`
		Scopes      *[]string `json:"scopes"`
		Enabled     *bool     `json:"enabled"`
		Root        *string   `json:"root"`
		Force       bool      `json:"force"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.WorkspaceID == "" {
		return nil, adminErr("admin.invalid_request", "workspaceId is required")
	}
	k.adminMu.Lock()
	defer k.adminMu.Unlock()
	old := k.workspaceRegistry()
	if old == nil {
		return nil, adminErr("unavailable", "workspace registry is not loaded")
	}
	reload := p.Scopes != nil || p.Enabled != nil || p.Root != nil
	next, err := workspace.UpdateWorkspace(old, p.WorkspaceID, workspace.WorkspaceUpdate{Label: p.Label, Scopes: p.Scopes, Enabled: p.Enabled, HostRoot: p.Root}, time.Now().UnixMilli())
	if err != nil {
		return nil, adminError(err)
	}
	if reload && k.activeDataInstanceCount() > 0 && !p.Force {
		return nil, adminErr("admin.conflict", "active instances exist; use force to reload plugins")
	}
	if err := k.saveRegistry(next); err != nil {
		return nil, err
	}
	stopped := 0
	if reload {
		stopped = k.activeDataInstanceCount()
	}
	change := k.applyRegistryChange(next, reload)
	result := adminChangeResult(next, change, stopped)
	result["workspaceId"] = p.WorkspaceID
	if ws, ok := next.WorkspaceByID(p.WorkspaceID); ok {
		entry := workspaceEntry(next, ws, k.hideHostRoot(actor.Remote))
		result["workspace"] = entry
	}
	return result, nil
}

func (k *Kernel) adminWorkspacesCreate(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		WorkspaceID string   `json:"workspaceId"`
		Label       string   `json:"label"`
		Root        string   `json:"root"`
		Scopes      []string `json:"scopes"`
		Force       bool     `json:"force"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	k.adminMu.Lock()
	defer k.adminMu.Unlock()
	old := k.workspaceRegistry()
	if old == nil {
		return nil, adminErr("unavailable", "workspace registry is not loaded")
	}
	next, err := workspace.CreateWorkspace(old, workspace.Seed{ID: p.WorkspaceID, Label: p.Label, Root: p.Root, Scopes: p.Scopes}, time.Now().UnixMilli())
	if err != nil {
		return nil, adminError(err)
	}
	if k.activeDataInstanceCount() > 0 && !p.Force {
		return nil, adminErr("admin.conflict", "active instances exist; use force to reload plugins")
	}
	if err := k.saveRegistry(next); err != nil {
		return nil, err
	}
	stopped := k.activeDataInstanceCount()
	change := k.applyRegistryChange(next, true)
	result := adminChangeResult(next, change, stopped)
	result["workspaceId"] = p.WorkspaceID
	return result, nil
}

func (k *Kernel) adminWorkspacesRemove(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		WorkspaceID string `json:"workspaceId"`
		Force       bool   `json:"force"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.WorkspaceID == "" {
		return nil, adminErr("admin.invalid_request", "workspaceId is required")
	}
	k.adminMu.Lock()
	defer k.adminMu.Unlock()
	old := k.workspaceRegistry()
	if old == nil {
		return nil, adminErr("unavailable", "workspace registry is not loaded")
	}
	next, err := workspace.RemoveWorkspace(old, p.WorkspaceID, time.Now().UnixMilli())
	if err != nil {
		return nil, adminError(err)
	}
	if k.activeDataInstanceCount() > 0 && !p.Force {
		return nil, adminErr("admin.conflict", "active instances exist; use force to reload plugins")
	}
	if err := k.saveRegistry(next); err != nil {
		return nil, err
	}
	stopped := k.activeDataInstanceCount()
	change := k.applyRegistryChange(next, true)
	result := adminChangeResult(next, change, stopped)
	result["workspaceId"] = p.WorkspaceID
	return result, nil
}

func (k *Kernel) adminWorkspacesSetDefault(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		WorkspaceID string `json:"workspaceId"`
		Force       bool   `json:"force"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.WorkspaceID == "" {
		return nil, adminErr("admin.invalid_request", "workspaceId is required")
	}
	k.adminMu.Lock()
	defer k.adminMu.Unlock()
	old := k.workspaceRegistry()
	if old == nil {
		return nil, adminErr("unavailable", "workspace registry is not loaded")
	}
	next, err := workspace.SetDefaultWorkspace(old, p.WorkspaceID, time.Now().UnixMilli())
	if err != nil {
		return nil, adminError(err)
	}
	if k.activeDataInstanceCount() > 0 && !p.Force {
		return nil, adminErr("admin.conflict", "active instances exist; use force to reload plugins")
	}
	if err := k.saveRegistry(next); err != nil {
		return nil, err
	}
	stopped := k.activeDataInstanceCount()
	change := k.applyRegistryChange(next, true)
	result := adminChangeResult(next, change, stopped)
	result["workspaceId"] = p.WorkspaceID
	return result, nil
}

func (k *Kernel) adminPluginIDs() []string {
	set := map[string]bool{}
	if k.deps.Cfg != nil {
		for id := range k.deps.Cfg.Plugins {
			set[id] = true
		}
	}
	if reg := k.workspaceRegistry(); reg != nil {
		for id := range reg.PluginGrants {
			set[id] = true
		}
	}
	// P1f: external providers (installed/enabled or disabled) are dynamic and
	// not present in the static config map; include pluginhost reports so
	// grants can target them and plugins.list/available stay coherent.
	if k.deps.Plugins != nil {
		for _, ps := range k.deps.Plugins.Status() {
			if ps.PluginID != "" {
				set[ps.PluginID] = true
			}
		}
	}
	if pm := k.pluginManagerSnapshot(); pm != nil {
		for _, lp := range pm.List() {
			if lp.PluginID != "" {
				set[lp.PluginID] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (k *Kernel) adminPluginGrantsList(params json.RawMessage) (map[string]any, error) {
	var p struct {
		PluginID    string `json:"pluginId"`
		WorkspaceID string `json:"workspaceId"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	reg := k.workspaceRegistry()
	if reg == nil {
		return nil, adminErr("unavailable", "workspace registry is not loaded")
	}
	pluginIDs := k.adminPluginIDs()
	if p.PluginID != "" {
		if !contains(pluginIDs, p.PluginID) {
			return nil, adminErr("admin.not_found", "plugin not found")
		}
		pluginIDs = []string{p.PluginID}
	}
	workspaces := reg.Workspaces
	if p.WorkspaceID != "" {
		if _, ok := reg.WorkspaceByID(p.WorkspaceID); !ok {
			return nil, adminErr("admin.not_found", "workspace not found")
		}
		ws, _ := reg.WorkspaceByID(p.WorkspaceID)
		workspaces = []workspace.Workspace{ws}
	}
	grants := make([]map[string]any, 0)
	for _, pluginID := range pluginIDs {
		for _, ws := range workspaces {
			scopes := []string{}
			if reg.PluginGrants[pluginID] != nil {
				if list, ok := reg.PluginGrants[pluginID][ws.ID]; ok {
					scopes = append(scopes, list...)
				}
			}
			effective := reg.EffectiveScopes(pluginID, ws.ID)
			grants = append(grants, map[string]any{
				"pluginId":        pluginID,
				"workspaceId":     ws.ID,
				"scopes":          scopes,
				"effectiveScopes": effective,
			})
		}
	}
	return map[string]any{"revision": reg.Revision, "grants": grants}, nil
}

func contains(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func effectiveScopesByWorkspace(reg *workspace.Registry, pluginID string) map[string]string {
	out := map[string]string{}
	if reg == nil {
		return out
	}
	for _, ws := range reg.Workspaces {
		out[ws.ID] = strings.Join(reg.EffectiveScopes(pluginID, ws.ID), ",")
	}
	return out
}

func (k *Kernel) adminPluginGrantsSet(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		PluginID    string   `json:"pluginId"`
		WorkspaceID string   `json:"workspaceId"`
		Scopes      []string `json:"scopes"`
		Force       bool     `json:"force"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.PluginID == "" || p.WorkspaceID == "" {
		return nil, adminErr("admin.invalid_request", "pluginId and workspaceId are required")
	}
	if !contains(k.adminPluginIDs(), p.PluginID) {
		return nil, adminErr("admin.not_found", "plugin not found")
	}
	k.adminMu.Lock()
	defer k.adminMu.Unlock()
	old := k.workspaceRegistry()
	if old == nil {
		return nil, adminErr("unavailable", "workspace registry is not loaded")
	}
	if _, ok := old.WorkspaceByID(p.WorkspaceID); !ok {
		return nil, adminErr("admin.not_found", "workspace not found")
	}
	before := effectiveScopesByWorkspace(old, p.PluginID)
	next, err := workspace.SetPluginGrants(old, p.PluginID, p.WorkspaceID, p.Scopes, time.Now().UnixMilli())
	if err != nil {
		return nil, adminError(err)
	}
	after := effectiveScopesByWorkspace(next, p.PluginID)
	reload := false
	for id := range before {
		if before[id] != after[id] {
			reload = true
			break
		}
	}
	for id := range after {
		if before[id] != after[id] {
			reload = true
			break
		}
	}
	if reload && k.activeDataInstanceCount() > 0 && !p.Force {
		return nil, adminErr("admin.conflict", "active instances exist; use force to reload plugins")
	}
	if err := k.saveRegistry(next); err != nil {
		return nil, err
	}
	stopped := 0
	if reload {
		stopped = k.activeDataInstanceCount()
	}
	change := k.applyRegistryChange(next, reload)
	result := adminChangeResult(next, change, stopped)
	result["pluginId"] = p.PluginID
	result["workspaceId"] = p.WorkspaceID
	storedScopes := []string{}
	if grants, ok := next.PluginGrants[p.PluginID]; ok {
		if scopes, ok := grants[p.WorkspaceID]; ok {
			storedScopes = append(storedScopes, scopes...)
		}
	}
	result["scopes"] = storedScopes
	result["effectiveScopes"] = next.EffectiveScopes(p.PluginID, p.WorkspaceID)
	return result, nil
}

func (k *Kernel) adminDevicesList(params json.RawMessage) (map[string]any, error) {
	var p struct {
		IncludeRevoked bool `json:"includeRevoked"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if k.deps.Auth == nil {
		return map[string]any{"devices": []any{}}, nil
	}
	devices, err := k.deps.Auth.ListDevices(p.IncludeRevoked)
	if err != nil {
		return nil, adminError(err)
	}
	accessMode := k.accessMode()
	activeDevices := k.activeDeviceIDs()
	out := make([]map[string]any, 0, len(devices))
	for _, d := range devices {
		role := string(d.Role)
		if role == "" {
			role = string(auth.RoleOperator)
		}
		_, online := activeDevices[d.DeviceID]
		out = append(out, map[string]any{
			"deviceId":      d.DeviceID,
			"name":          d.Name,
			"role":          role,
			"effectiveRole": k.effectiveRole(role, d.RevokedAtMs != 0),
			"accessMode":    accessMode,
			"online":        online,
			"createdAtMs":   d.CreatedAtMs,
			"lastSeenMs":    d.LastSeenMs,
			"revokedAtMs":   d.RevokedAtMs,
		})
	}
	return map[string]any{"devices": out}, nil
}

func (k *Kernel) adminPair(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		Role string `json:"role"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.Role == "" {
		p.Role = string(auth.RoleOperator)
	}
	if !auth.ValidRole(p.Role) {
		return nil, adminErr("admin.invalid_request", "invalid role")
	}
	if k.deps.Auth == nil {
		return nil, adminErr("internal", "auth manager is not configured")
	}
	if k.deps.Cfg == nil || strings.TrimSpace(k.deps.Cfg.PWAOrigin) == "" {
		return nil, adminErr("internal", "pwa.origin is not configured")
	}
	var code string
	var expiresAtMs int64
	var err error
	if p.Role == string(auth.RoleOperator) {
		code, expiresAtMs, err = k.deps.Auth.NewPairingCode(k.deps.Cfg.Timeouts.PairingCodeTTL)
	} else {
		ra, ok := k.deps.Auth.(auth.RoleAuth)
		if !ok {
			return nil, adminErr("unavailable", "admin pairing is not supported by the configured auth manager")
		}
		code, expiresAtMs, err = ra.NewPairingCodeWithRole(k.deps.Cfg.Timeouts.PairingCodeTTL, p.Role)
	}
	if err != nil {
		return nil, adminError(err)
	}
	origin := strings.TrimRight(k.deps.Cfg.PWAOrigin, "/")
	return map[string]any{
		"code":        code,
		"url":         origin + "/#pair=" + code,
		"expiresAtMs": expiresAtMs,
		"role":        p.Role,
	}, nil
}

func (k *Kernel) adminDevicesRole(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		DeviceID string `json:"deviceId"`
		Role     string `json:"role"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.DeviceID == "" || !auth.ValidRole(p.Role) {
		return nil, adminErr("admin.invalid_request", "deviceId and a valid role are required")
	}
	if k.deps.Auth == nil {
		return nil, adminErr("internal", "auth manager is not configured")
	}
	ra, ok := k.deps.Auth.(auth.RoleAuth)
	if !ok {
		return nil, adminErr("unavailable", "device roles are not supported by the configured auth manager")
	}
	devices, err := k.deps.Auth.ListDevices(true)
	if err != nil {
		return nil, adminError(err)
	}
	found := false
	for _, d := range devices {
		if d.DeviceID != p.DeviceID {
			continue
		}
		found = true
		if d.RevokedAtMs != 0 {
			return nil, adminErr("admin.invalid_request", "revoked device role cannot be changed")
		}
		break
	}
	if !found {
		return nil, adminErr("admin.not_found", "device not found")
	}
	if err := ra.SetRole(ctx, p.DeviceID, p.Role); err != nil {
		var pe *protocol.Error
		if errors.As(err, &pe) && pe != nil {
			switch pe.Code {
			case "auth.failed":
				return nil, adminErr("admin.not_found", "device not found")
			case "auth.revoked":
				return nil, adminErr("admin.invalid_request", "revoked device role cannot be changed")
			case "auth.invalid_request":
				return nil, adminErr("admin.invalid_request", "invalid role")
			}
		}
		return nil, adminErr("unavailable", "device role update failed")
	}
	return map[string]any{"deviceId": p.DeviceID, "role": p.Role}, nil
}

func (k *Kernel) adminDevicesRename(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		DeviceID string          `json:"deviceId"`
		Name     json.RawMessage `json:"name"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.DeviceID == "" {
		return nil, adminErr("admin.invalid_request", "deviceId is required")
	}
	// name is optional; when present it must be a JSON string (empty allowed).
	// Missing name behaves as empty and clears the display name.
	name := ""
	if len(p.Name) > 0 {
		if bytes.Equal(bytes.TrimSpace(p.Name), []byte("null")) {
			return nil, adminErr("admin.invalid_request", "name must be a string")
		}
		if err := json.Unmarshal(p.Name, &name); err != nil {
			return nil, adminErr("admin.invalid_request", "name must be a string")
		}
	}
	if k.deps.Auth == nil {
		return nil, adminErr("internal", "auth manager is not configured")
	}
	ra, ok := k.deps.Auth.(auth.RenameAuth)
	if !ok {
		return nil, adminErr("unavailable", "device rename is not supported by the configured auth manager")
	}
	if err := ra.Rename(ctx, p.DeviceID, name); err != nil {
		// auth.failed (unknown device), auth.invalid_request (bad name) and
		// unavailable (store failure) are preserved for callers.
		return nil, adminError(err)
	}
	return map[string]any{}, nil
}

func (k *Kernel) adminDevicesRevoke(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	var p struct {
		DeviceID string `json:"deviceId"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	if p.DeviceID == "" {
		return nil, adminErr("admin.invalid_request", "deviceId is required")
	}
	if k.deps.Auth == nil {
		return nil, adminErr("internal", "auth manager is not configured")
	}
	if err := k.deps.Auth.Revoke(ctx, p.DeviceID); err != nil {
		return nil, adminError(err)
	}
	return map[string]any{}, nil
}

// handleAdminCapability handles remote platform.admin.v1 requests. It
// re-reads the device record on every request so role downgrade/revocation is
// effective immediately. AdminCall re-checks role/remote/local-only policy.
func handleAdminCapability(k *Kernel, c *kernelConn, h protocol.Header, payload []byte) {
	if len(payload) != 0 {
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.bad_frame", "admin requests must not carry a payload", false))
		return
	}
	if k.deps.Auth == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("internal", "kernel: auth manager is not configured", false))
		return
	}
	deviceID := c.deviceIDValue()
	devices, err := k.deps.Auth.ListDevices(true)
	if err != nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("internal", "kernel: device state is unavailable", false))
		return
	}
	role := ""
	active := false
	for _, d := range devices {
		if d.DeviceID != deviceID || d.RevokedAtMs != 0 {
			continue
		}
		active = true
		role = string(d.Role)
		if role == "" {
			role = string(auth.RoleOperator)
		}
		break
	}
	if !active {
		message := "admin role is required"
		if k.ownerMode() {
			message = "device is not authorized"
		}
		k.writeResult(c, h, nil, nil, protocol.NewError("permission.denied", message, false))
		return
	}
	actor := adminrpc.Actor{Remote: true, Role: role, DeviceID: deviceID, Source: "remote"}
	if k.ownerMode() {
		actor.AccessMode = "owner"
		actor.EffectiveRole = "owner"
	}
	// Role, remote-switch and local-only policy are enforced (and audited) by
	// AdminCall so remote denials take the same path as local calls.
	var params json.RawMessage
	if h.Params != nil {
		raw, merr := json.Marshal(h.Params)
		if merr != nil {
			k.writeResult(c, h, nil, nil, protocol.NewError("admin.invalid_request", "invalid admin params", false))
			return
		}
		params = raw
	}
	result, callErr := k.AdminCall(c.ctx, actor, h.Op, params)
	if callErr != nil {
		k.writeResult(c, h, nil, nil, asProtocolError(callErr))
		return
	}
	k.writeResult(c, h, result, nil, nil)
}

func (k *Kernel) requirePluginManager() (*pluginmgr.Manager, error) {
	pm := k.pluginManagerSnapshot()
	if pm == nil {
		return nil, adminErr("unavailable", "plugin manager is not configured")
	}
	return pm, nil
}

func pluginOperationResult(op pluginmgr.Operation) map[string]any {
	return map[string]any{"operationId": op.ID, "operation": op}
}

func (k *Kernel) adminPluginsAvailable(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var p struct {
		RepoID string `json:"repoId"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	available, err := pm.Available(ctx, p.RepoID)
	if err != nil {
		return nil, adminError(err)
	}
	return map[string]any{"plugins": available}, nil
}

func (k *Kernel) adminPluginInstall(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var req pluginmgr.InstallRequest
	if err := decodeAdminParams(params, &req); err != nil {
		return nil, err
	}
	op, err := pm.Install(ctx, req)
	if err != nil {
		return nil, adminError(err)
	}
	return pluginOperationResult(op), nil
}

func (k *Kernel) adminPluginUpdate(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var req pluginmgr.UpdateRequest
	if err := decodeAdminParams(params, &req); err != nil {
		return nil, err
	}
	op, err := pm.Update(ctx, req)
	if err != nil {
		return nil, adminError(err)
	}
	return pluginOperationResult(op), nil
}

func (k *Kernel) adminPluginRemove(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var req pluginmgr.RemoveRequest
	if err := decodeAdminParams(params, &req); err != nil {
		return nil, err
	}
	op, err := pm.Remove(ctx, req)
	if err != nil {
		return nil, adminError(err)
	}
	return pluginOperationResult(op), nil
}

func (k *Kernel) adminPluginEnable(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var req pluginmgr.EnableRequest
	if err := decodeAdminParams(params, &req); err != nil {
		return nil, err
	}
	op, err := pm.Enable(ctx, req)
	if err != nil {
		return nil, adminError(err)
	}
	return pluginOperationResult(op), nil
}

func (k *Kernel) adminPluginDisable(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var req pluginmgr.DisableRequest
	if err := decodeAdminParams(params, &req); err != nil {
		return nil, err
	}
	op, err := pm.Disable(ctx, req)
	if err != nil {
		return nil, adminError(err)
	}
	return pluginOperationResult(op), nil
}

func (k *Kernel) adminPluginRollback(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var req pluginmgr.RollbackRequest
	if err := decodeAdminParams(params, &req); err != nil {
		return nil, err
	}
	op, err := pm.Rollback(ctx, req)
	if err != nil {
		return nil, adminError(err)
	}
	return pluginOperationResult(op), nil
}

func (k *Kernel) adminPluginOperation(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	pm, err := k.requirePluginManager()
	if err != nil {
		return nil, err
	}
	var p struct {
		OperationID string `json:"operationId"`
		JobID       string `json:"jobId"`
	}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	id := p.OperationID
	if id == "" {
		id = p.JobID
	}
	if id == "" {
		return nil, adminErr("admin.invalid_request", "operationId is required")
	}
	op, ok := pm.Operation(ctx, id)
	if !ok {
		return nil, adminErr("admin.not_found", "operation not found")
	}
	return map[string]any{"operation": op, "operationId": op.ID}, nil
}

func (k *Kernel) adminJobGet(ctx context.Context, params json.RawMessage) (map[string]any, error) {
	return k.adminPluginOperation(ctx, params)
}

func (k *Kernel) adminJobsList() map[string]any {
	pm := k.pluginManagerSnapshot()
	if pm == nil {
		return map[string]any{"jobs": []pluginmgr.Operation{}}
	}
	return map[string]any{"jobs": pm.Jobs()}
}
