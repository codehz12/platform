package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"platform/internal/config"
	"platform/pkg/protocol"
)

// Spec is the runtime description of one plugin process. Builtin plugins are
// generated from config.Plugins and started by Start; external plugin specs are
// supplied by the plugin manager through Reconcile.
type Spec struct {
	ID           string
	Version      string
	Command      string
	Args         []string
	Env          map[string]string
	WorkDir      string
	Capabilities []string
	HostAPI      []string
	Builtin      bool
	Managed      bool
	// RestartPolicy is ""/"auto" (existing retry) or "never".
	RestartPolicy string
	Source        string
}

func copySpec(s Spec) Spec {
	out := s
	out.Args = append([]string(nil), s.Args...)
	out.Capabilities = append([]string(nil), s.Capabilities...)
	out.HostAPI = append([]string(nil), s.HostAPI...)
	if s.Env != nil {
		out.Env = make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			out.Env[k] = v
		}
	}
	return out
}

// specFromConfig converts a P0 static builtin declaration to a dynamic Spec.
// Builtins keep shell-free command resolution and inherit the host environment.
func specFromConfig(cs config.PluginSpec) Spec {
	caps := append([]string(nil), cs.Capabilities...)
	if len(caps) == 0 && cs.Capability != "" {
		caps = []string{cs.Capability}
	}
	return Spec{
		ID:            cs.ID,
		Version:       cs.Version,
		Command:       cs.Command,
		Args:          append([]string(nil), cs.Args...),
		Capabilities:  caps,
		HostAPI:       append([]string(nil), cs.HostAPI...),
		Builtin:       true,
		Managed:       cs.Managed,
		RestartPolicy: cs.RestartPolicy,
		Source:        "builtin",
	}
}

func capabilitySet(caps []string) map[string]bool {
	out := make(map[string]bool, len(caps))
	for _, c := range caps {
		out[c] = true
	}
	return out
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	am := capabilitySet(a)
	for _, s := range b {
		if !am[s] {
			return false
		}
	}
	return true
}

func normalizeCapabilityList(caps []string) ([]string, error) {
	if len(caps) == 0 {
		return nil, errors.New("at least one capability is required")
	}
	seen := make(map[string]bool, len(caps))
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		if c == "" || strings.TrimSpace(c) != c || strings.ContainsRune(c, '\x00') {
			return nil, errors.New("capabilities must be non-empty, trimmed strings without NUL")
		}
		if seen[c] {
			return nil, fmt.Errorf("duplicate capability %q", c)
		}
		seen[c] = true
		out = append(out, c)
	}
	return out, nil
}

// Host API token grammar for external manifests (and Spec.HostAPI):
//   - groups: "webapp" => webapp.register/unregister,
//     "instances" => instance.register/unregister,
//     "streams" => stream.open/write,
//     "workspaces" => workspace.list/get,
//     "session" => session.get
//   - short methods: "webapp.register", "webapp.unregister", "session.get",
//     "instance.register", "instance.unregister", "workspace.list",
//     "workspace.get", "stream.open", "stream.write"
//   - full local RPC method names: "host.webapp.register",
//     "host.webapp.unregister", "host.session.get", "host.instance.register",
//     "host.instance.unregister", "host.workspace.list", "host.workspace.get",
//     "host.stream.open", "host.stream.write"
//
// There is no wildcard. Builtin plugins (Spec.Builtin) are allowed all Host API
// methods for P0 compatibility; external plugins receive exactly the union of
// their declared tokens (nil/empty => no Host API).
var hostAPIGroups = map[string][]string{
	"webapp":     {methodHostWebAppRegister, methodHostWebAppUnregister},
	"instances":  {methodHostInstanceRegister, methodHostInstanceUnregister},
	"streams":    {methodHostStreamOpen, methodHostStreamWrite},
	"workspaces": {methodHostWorkspaceList, methodHostWorkspaceGet},
	"session":    {methodHostSessionGet},
}

var hostAPIShort = map[string]string{
	"webapp.register":     methodHostWebAppRegister,
	"webapp.unregister":   methodHostWebAppUnregister,
	"session.get":         methodHostSessionGet,
	"instance.register":   methodHostInstanceRegister,
	"instance.unregister": methodHostInstanceUnregister,
	"workspace.list":      methodHostWorkspaceList,
	"workspace.get":       methodHostWorkspaceGet,
	"stream.open":         methodHostStreamOpen,
	"stream.write":        methodHostStreamWrite,
}

var hostAPIMethodsSet = map[string]bool{
	methodHostWebAppRegister:     true,
	methodHostWebAppUnregister:   true,
	methodHostSessionGet:         true,
	methodHostWorkspaceList:      true,
	methodHostWorkspaceGet:       true,
	methodHostInstanceRegister:   true,
	methodHostInstanceUnregister: true,
	methodHostStreamOpen:         true,
	methodHostStreamWrite:        true,
}

// normalizeHostAPITokens expands manifest groups/short names to canonical full
// host.* method names. Unknown tokens are rejected; empty input means no Host
// API access for an external plugin.
func normalizeHostAPITokens(tokens []string) ([]string, error) {
	set := make(map[string]bool)
	for _, raw := range tokens {
		tok := raw
		if tok == "" || strings.TrimSpace(tok) != tok {
			return nil, errors.New("hostApi contains an empty or whitespace-padded token")
		}
		switch {
		case hostAPIGroups[tok] != nil:
			for _, m := range hostAPIGroups[tok] {
				set[m] = true
			}
		case hostAPIShort[tok] != "":
			set[hostAPIShort[tok]] = true
		case hostAPIMethodsSet[tok]:
			set[tok] = true
		default:
			return nil, fmt.Errorf("unsupported Host API token %q", tok)
		}
	}
	out := make([]string, 0, len(set))
	for m := range set {
		out = append(out, m)
	}
	sort.Strings(out)
	return out, nil
}

func validateExternalCommand(command string) error {
	if command == "" {
		return errors.New("command is required")
	}
	if strings.ContainsRune(command, '\x00') {
		return errors.New("command must not contain a NUL byte")
	}
	if !filepath.IsAbs(command) {
		return errors.New("command must be an absolute path for external plugins")
	}
	if !isExecutableFile(filepath.Clean(command)) {
		return errors.New("command is not an executable regular file")
	}
	return nil
}

func validateExternalWorkDir(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	if strings.ContainsRune(dir, '\x00') || !filepath.IsAbs(dir) {
		return "", errors.New("workDir must be an absolute path")
	}
	clean := filepath.Clean(dir)
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", errors.New("workDir must be an existing directory")
	}
	return clean, nil
}

func normalizeEnv(env map[string]string) (map[string]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if k == "" || strings.Contains(k, "=") || strings.ContainsRune(k, '\x00') {
			return nil, errors.New("env contains an invalid variable name")
		}
		if strings.ContainsRune(v, '\x00') {
			return nil, errors.New("env contains a value with a NUL byte")
		}
		out[k] = v
	}
	return out, nil
}

// normalizeExternalSpec validates and canonicalizes an external plugin Spec.
// The returned map is non-nil (possibly empty) so the Host API handler treats
// an external plugin without hostApi as having no Host API access.
func normalizeExternalSpec(spec Spec) (Spec, map[string]bool, error) {
	if spec.Builtin {
		return Spec{}, nil, fmt.Errorf("plugin %q: Reconcile accepts external specs only; Builtin must be false", spec.ID)
	}
	if err := validatePluginID(spec.ID); err != nil {
		return Spec{}, nil, fmt.Errorf("invalid plugin id: %w", err)
	}
	if strings.TrimSpace(spec.Version) == "" || strings.ContainsRune(spec.Version, '\x00') {
		return Spec{}, nil, fmt.Errorf("plugin %q: version is required", spec.ID)
	}
	if err := validateExternalCommand(spec.Command); err != nil {
		return Spec{}, nil, fmt.Errorf("plugin %q: %w", spec.ID, err)
	}
	caps, err := normalizeCapabilityList(spec.Capabilities)
	if err != nil {
		return Spec{}, nil, fmt.Errorf("plugin %q: %w", spec.ID, err)
	}
	hostAPI, err := normalizeHostAPITokens(spec.HostAPI)
	if err != nil {
		return Spec{}, nil, fmt.Errorf("plugin %q: %w", spec.ID, err)
	}
	workDir, err := validateExternalWorkDir(spec.WorkDir)
	if err != nil {
		return Spec{}, nil, fmt.Errorf("plugin %q: %w", spec.ID, err)
	}
	env, err := normalizeEnv(spec.Env)
	if err != nil {
		return Spec{}, nil, fmt.Errorf("plugin %q: %w", spec.ID, err)
	}
	args := append([]string(nil), spec.Args...)
	for _, a := range args {
		if strings.ContainsRune(a, '\x00') {
			return Spec{}, nil, fmt.Errorf("plugin %q: args must not contain NUL", spec.ID)
		}
	}
	out := Spec{
		ID:           spec.ID,
		Version:      spec.Version,
		Command:      filepath.Clean(spec.Command),
		Args:         args,
		Env:          env,
		WorkDir:      workDir,
		Capabilities: caps,
		HostAPI:      hostAPI,
		Builtin:      false,
		Source:       spec.Source,
	}
	if len(out.HostAPI) == 0 {
		out.HostAPI = []string{}
	}
	allowed := make(map[string]bool, len(hostAPI))
	for _, m := range hostAPI {
		allowed[m] = true
	}
	return out, allowed, nil
}

func specsEqual(a, b Spec) bool {
	return a.ID == b.ID &&
		a.Version == b.Version &&
		a.Command == b.Command &&
		stringsEqual(a.Args, b.Args) &&
		a.WorkDir == b.WorkDir &&
		a.Builtin == b.Builtin &&
		sameStringSet(a.Capabilities, b.Capabilities) &&
		sameStringSet(a.HostAPI, b.HostAPI) &&
		envEqual(a.Env, b.Env)
}

func stringsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func envEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func validateBuiltinSpec(spec Spec) error {
	if err := validatePluginID(spec.ID); err != nil {
		return err
	}
	if strings.TrimSpace(spec.Version) == "" {
		return fmt.Errorf("plugin %q: version is required", spec.ID)
	}
	if strings.TrimSpace(spec.Command) == "" {
		return fmt.Errorf("plugin %q: command is required", spec.ID)
	}
	if _, err := normalizeCapabilityList(spec.Capabilities); err != nil {
		return fmt.Errorf("plugin %q: %w", spec.ID, err)
	}
	return nil
}

func reconcileCause(pluginID, action string) *protocol.Error {
	return &protocol.Error{
		Code:      "capability.unavailable",
		Message:   "plugin " + pluginID + " is being reconciled (" + action + ")",
		Retryable: true,
		Details:   map[string]any{"reason": "reconcile", "action": action, "pluginId": pluginID},
	}
}

// ExternalSpecs returns a sorted snapshot of the currently managed external
// specs (including a plugin whose last startup failed but remains supervised).
func (m *Manager) ExternalSpecs() []Spec {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Spec, 0, len(m.externalSpecs))
	for _, s := range m.externalSpecs {
		out = append(out, copySpec(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// IsBuiltin reports whether pluginID is a configured P0/builtin plugin.
func (m *Manager) IsBuiltin(pluginID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.plugins[pluginID]; ok && p != nil {
		return p.spec.Builtin
	}
	if m.cfg != nil {
		_, configured := m.cfg.Plugins[pluginID]
		return configured
	}
	return false
}

// Provider returns the unique healthy plugin providing capability, or false if
// none or more than one healthy provider exists.
func (m *Manager) Provider(capability string) (pluginID string, ok bool) {
	if m == nil || capability == "" {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	found := ""
	count := 0
	for id, p := range m.plugins {
		if p == nil || !p.healthy || p.disabled || p.failed || p.run == nil {
			continue
		}
		if capabilitySet(p.caps)[capability] {
			found = id
			count++
		}
	}
	if count != 1 {
		return "", false
	}
	return found, true
}

// Provides reports whether pluginID's current configured spec declares
// capability. It is independent of transient health so the Host API policy can
// reject a wrong capability even while a plugin is restarting; unknown plugins
// and undeclared capabilities return false.
func (m *Manager) Provides(pluginID, capability string) bool {
	if m == nil || pluginID == "" || capability == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.plugins[pluginID]
	return ok && p != nil && capabilitySet(p.spec.Capabilities)[capability]
}

// Reconcile applies the complete desired external plugin set while leaving
// builtins untouched. It requires Start to have completed. New/changed specs
// run in fresh supervised processes; removed/changed old processes are stopped
// cleanly (no crash accounting), OnPluginDown is fired synchronously with
// reason=reconcile, and replacement processes start only after that hook.
// Failures are aggregated; successfully started plugins stay running and failed
// ones remain supervised (or disabled on handshake mismatch) for normal retry
// policy. Validation/conflict errors are returned before changing anything.
func (m *Manager) Reconcile(ctx context.Context, specs []Spec) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m == nil {
		return protocol.NewError("capability.unavailable", "pluginhost: manager is nil", true)
	}
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	m.mu.Lock()
	started := m.started
	stopping := m.stopping || m.stopDone != nil
	builtinIDs := make(map[string]bool)
	builtinCaps := make(map[string]bool)
	curExternal := make(map[string]Spec, len(m.externalSpecs))
	curPlugins := make(map[string]*managedPlugin, len(m.externalSpecs))
	for id, p := range m.plugins {
		if p == nil {
			continue
		}
		if p.spec.Builtin {
			builtinIDs[id] = true
			for _, c := range p.spec.Capabilities {
				builtinCaps[c] = true
			}
			continue
		}
		if s, ok := m.externalSpecs[id]; ok {
			curExternal[id] = copySpec(s)
			curPlugins[id] = p
		}
	}
	m.mu.Unlock()
	if !started {
		return protocol.NewError("capability.unavailable", "pluginhost: manager is not started", true)
	}
	if stopping {
		return protocol.NewError("capability.unavailable", "pluginhost: manager is stopping", true)
	}
	// Validate the complete desired set before touching any live plugin.
	desired := make(map[string]Spec, len(specs))
	desiredPolicy := make(map[string]map[string]bool, len(specs))
	capOwner := make(map[string]string)
	var errs []error
	for i, raw := range specs {
		norm, policy, err := normalizeExternalSpec(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("spec[%d]: %w", i, err))
			continue
		}
		if builtinIDs[norm.ID] {
			errs = append(errs, fmt.Errorf("plugin %q conflicts with a builtin plugin", norm.ID))
			continue
		}
		if _, dup := desired[norm.ID]; dup {
			errs = append(errs, fmt.Errorf("duplicate plugin id %q", norm.ID))
			continue
		}
		conflict := false
		for _, c := range norm.Capabilities {
			if builtinCaps[c] {
				errs = append(errs, fmt.Errorf("plugin %q capability %q conflicts with a builtin", norm.ID, c))
				conflict = true
				continue
			}
			if owner, ok := capOwner[c]; ok {
				errs = append(errs, fmt.Errorf("plugin %q capability %q conflicts with plugin %q", norm.ID, c, owner))
				conflict = true
				continue
			}
		}
		if conflict {
			continue
		}
		for _, c := range norm.Capabilities {
			capOwner[c] = norm.ID
		}
		desired[norm.ID] = norm
		desiredPolicy[norm.ID] = policy
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	ids := make([]string, 0, len(curExternal))
	for id := range curExternal {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	toRemove := make([]string, 0)
	replacement := make(map[string]bool)
	for _, id := range ids {
		next, keep := desired[id]
		if keep && specsEqual(curExternal[id], next) {
			continue
		}
		toRemove = append(toRemove, id)
		if keep {
			replacement[id] = true
		}
	}
	addIDs := make([]string, 0)
	for id := range desired {
		old, have := curExternal[id]
		if have && specsEqual(old, desired[id]) {
			continue
		}
		addIDs = append(addIDs, id)
	}
	sort.Strings(addIDs)
	if len(addIDs) > 0 && (m.cfg == nil || strings.TrimSpace(m.cfg.RuntimeDir) == "") {
		return errors.New("pluginhost: runtime dir is not configured")
	}

	// Stop removed/changed old processes first, firing the hook synchronously
	// before any replacement process is launched.
	var results []error
	for _, id := range toRemove {
		p := curPlugins[id]
		if p == nil {
			continue
		}
		action := "remove"
		if replacement[id] {
			action = "replace"
		}
		ok, err := m.removeExternal(ctx, p, action)
		if err != nil {
			results = append(results, err)
			if ctx.Err() != nil || m.isStopping() {
				return errors.Join(results...)
			}
			continue
		}
		if ok {
			m.mu.Lock()
			delete(m.externalSpecs, id)
			m.mu.Unlock()
		}
	}

	// Launch all additions (including replacements) concurrently, then wait
	// for each plugin's first healthy/failure signal.
	type pendingAdd struct {
		id string
		p  *managedPlugin
	}
	added := make([]pendingAdd, 0, len(addIDs))
	for _, id := range addIDs {
		spec := desired[id]
		m.mu.Lock()
		if m.stopping || m.stopDone != nil {
			m.mu.Unlock()
			results = append(results, protocol.NewError("capability.unavailable", "pluginhost: manager is stopping", true))
			break
		}
		p := m.newManagedPlugin(spec, desiredPolicy[id])
		m.plugins[id] = p
		if m.externalSpecs == nil {
			m.externalSpecs = make(map[string]Spec)
		}
		m.externalSpecs[id] = copySpec(spec)
		m.wg.Add(1)
		go m.supervise(p)
		m.mu.Unlock()
		added = append(added, pendingAdd{id: id, p: p})
	}
	addedIDs := make(map[string]bool, len(added))
	for _, add := range added {
		addedIDs[add.id] = true
		if err := m.waitFirstStarted(ctx, add.p); err != nil {
			results = append(results, err)
			if ctx.Err() != nil || m.isStopping() {
				break
			}
			continue
		}
		if err := m.pluginStartStateError(add.id); err != nil {
			results = append(results, err)
		}
	}
	// Unchanged plugins are not restarted, but an unhealthy one still makes the
	// desired set unhealthy for this reconcile result.
	for id := range desired {
		if addedIDs[id] || ctx.Err() != nil {
			continue
		}
		if err := m.pluginStartStateError(id); err != nil {
			results = append(results, fmt.Errorf("existing plugin %q: %w", id, err))
		}
	}
	if len(results) > 0 {
		return errors.Join(results...)
	}
	return nil
}

// removeExternal cancels the plugin's supervisor, waits for clean process/run
// disposal, removes it only when not replaced/kept, then fires OnPluginDown once
// synchronously with reason=reconcile. It reports whether the old entry is ready
// to be deleted (the caller deletes externalSpecs after a successful wait).
func (m *Manager) removeExternal(ctx context.Context, p *managedPlugin, action string) (bool, error) {
	m.mu.Lock()
	p.cancel()
	done := p.superDone
	m.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	m.mu.Lock()
	if cur := m.plugins[p.id]; cur == p {
		delete(m.plugins, p.id)
	}
	m.mu.Unlock()
	m.fireHookSync(p.id, reconcileCause(p.id, action))
	return true, nil
}

// waitFirstStarted waits for the supervisor's first launch outcome (healthy,
// disabled, or first startup failure with retry scheduled).
func (m *Manager) waitFirstStarted(ctx context.Context, p *managedPlugin) error {
	select {
	case <-p.firstCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.ctx.Done():
		return protocol.NewError("capability.unavailable", "pluginhost: manager is stopping", true)
	}
}

func (m *Manager) pluginStartStateError(pluginID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.plugins[pluginID]
	if p == nil {
		return protocol.NewError("capability.unavailable", "plugin "+pluginID+" failed to start", true)
	}
	if p.healthy && !p.disabled && !p.failed && p.run != nil {
		return nil
	}
	if p.disabled {
		msg := "plugin " + pluginID + " was rejected during handshake"
		if p.errMsg != "" {
			msg += ": " + p.errMsg
		}
		return protocol.NewError("capability.version", msg, false)
	}
	reason := "start_failed"
	switch {
	case p.failed:
		reason = "failed"
	case p.restarting:
		reason = "restarting"
	}
	return &protocol.Error{
		Code:      "capability.unavailable",
		Message:   "plugin " + pluginID + " failed to start",
		Retryable: true,
		Details:   map[string]any{"reason": reason, "pluginId": pluginID},
	}
}

// externalEnv builds the process environment: builtins inherit the complete
// host environment; external plugins receive only Spec.Env plus optional safe
// defaults PATH/TZ from the host (explicit Spec.Env wins).
func (m *Manager) externalEnv(spec Spec) []string {
	if spec.Builtin {
		if len(spec.Env) == 0 {
			return os.Environ()
		}
		env := make(map[string]string)
		for _, entry := range os.Environ() {
			if k, v, ok := strings.Cut(entry, "="); ok {
				env[k] = v
			}
		}
		for k, v := range spec.Env {
			env[k] = v
		}
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			out = append(out, k+"="+env[k])
		}
		return out
	}
	env := make(map[string]string)
	for _, key := range []string{"PATH", "TZ"} {
		if v, ok := os.LookupEnv(key); ok {
			env[key] = v
		}
	}
	for k, v := range spec.Env {
		env[k] = v
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}
