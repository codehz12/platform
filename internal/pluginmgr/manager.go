package pluginmgr

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// BuiltinInfo describes one built-in plugin passed by platformd. Most builtins
// are read-only; Managed marks a built-in that may be enabled/disabled through
// pluginmgr while remaining version/package read-only.
type BuiltinInfo struct {
	ID           string   `json:"id"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
	HostAPI      []string `json:"hostApi,omitempty"`
	Managed      bool     `json:"managed,omitempty"`
}

// RuntimeSpec is the dynamic target description handed to pluginhost. Builtins
// are managed separately and are not included.
type RuntimeSpec struct {
	ID           string
	Version      string
	Command      string
	Args         []string
	Env          map[string]string
	WorkDir      string
	Capabilities []string
	HostAPI      []string
}

// Runtime is implemented by pluginhost (or a test double): reconcile the set
// of enabled external plugins. Reconcile must stop removed/disabled plugins,
// clean their instances/streams, and start/restart changed plugins.
type Runtime interface {
	Reconcile(ctx context.Context, specs []RuntimeSpec) error
}

// BuiltinRuntime is the optional managed-builtin runtime extension. It is
// implemented by pluginhost.Manager for plugins marked Managed and reports
// enable/disable success only after the process transition completed.
type BuiltinRuntime interface {
	SetBuiltinEnabled(ctx context.Context, pluginID string, enabled bool) error
}

// Options configures a Manager. StateDir is the platform state directory; the
// manager owns <StateDir>/plugin-store. Repos and Builtins are local trust
// decisions. Fetch defaults to HTTPFetcher; Now defaults to time.Now.
type Options struct {
	StateDir string
	Repos    []RepoConfig
	Builtins []BuiltinInfo
	Runtime  Runtime
	Fetch    Fetcher
	Now      func() time.Time
	Limits   *Limits
}

const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"

	PhaseDownload  = "download"
	PhaseVerify    = "verify"
	PhaseExtract   = "extract"
	PhaseValidate  = "validate"
	PhaseStore     = "store"
	PhaseReconcile = "reconcile"

	maxOperationHistory = 128
)

// Operation is the serializable status of one asynchronous mutation.
type Operation struct {
	ID           string `json:"operationId"`
	Op           string `json:"op"`
	PluginID     string `json:"pluginId,omitempty"`
	Version      string `json:"version,omitempty"`
	RepoID       string `json:"repoId,omitempty"`
	State        string `json:"state"`
	Phase        string `json:"phase,omitempty"`
	ErrorCode    string `json:"errorCode,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	CreatedAtMs  int64  `json:"createdAtMs"`
	StartedAtMs  int64  `json:"startedAtMs,omitempty"`
	UpdatedAtMs  int64  `json:"updatedAtMs"`
	FinishedAtMs int64  `json:"finishedAtMs,omitempty"`
}

// InstallRequest asks to install a new plugin version. Enable defaults to
// true when nil.
type InstallRequest struct {
	RepoID   string `json:"repoId"`
	PluginID string `json:"pluginId"`
	Version  string `json:"version"`
	Enable   *bool  `json:"enable,omitempty"`
}

// UpdateRequest asks for a new active version of an installed plugin. Version
// empty picks the highest compatible version in the repository; RepoID empty
// uses the active version's source repository.
type UpdateRequest struct {
	PluginID string `json:"pluginId"`
	Version  string `json:"version"`
	RepoID   string `json:"repoId,omitempty"`
}

// EnableRequest switches/enables an installed version (active version if
// Version is empty).
type EnableRequest struct {
	PluginID string `json:"pluginId"`
	Version  string `json:"version,omitempty"`
}

// DisableRequest disables an installed plugin while retaining versions.
type DisableRequest struct {
	PluginID string `json:"pluginId"`
}

// RemoveRequest removes all installed versions of a plugin.
type RemoveRequest struct {
	PluginID string `json:"pluginId"`
}

// RollbackRequest switches to an installed version (previous version if
// Version is empty).
type RollbackRequest struct {
	PluginID string `json:"pluginId"`
	Version  string `json:"version,omitempty"`
}

type opEntry struct {
	op   Operation
	done chan struct{}
}

// Manager is the P1 plugin manager. Mutating operations are asynchronous,
// serialized (one active at a time), and recorded in a bounded history.
type Manager struct {
	stateDir         string
	storeRoot        string
	packagesDir      string
	stagingDir       string
	catalogPath      string
	limits           Limits
	repos            map[string]*repoState
	repoOrder        []*repoState
	builtins         map[string]BuiltinInfo
	builtinOrder     []string
	builtinStatePath string
	managedEnabled   map[string]bool
	runtime          Runtime
	fetchFn          Fetcher
	now              func() time.Time

	ctx    context.Context
	cancel context.CancelFunc

	initMu sync.Mutex

	mu          sync.Mutex
	initialized bool
	closed      bool
	catalog     *catalogFile
	ops         map[string]*opEntry
	opOrder     []string
	activeOp    string
	opSeq       uint64
	wg          sync.WaitGroup
}

// New validates options and constructs a Manager. It does not touch disk;
// call Init before operations. Init creates the private store directories,
// cleans staging, loads/validates catalog.json and verifies installed package
// files.
func New(opts Options) (*Manager, error) {
	if opts.StateDir == "" || strings.ContainsRune(opts.StateDir, 0) || !filepath.IsAbs(opts.StateDir) {
		return nil, errors.New("pluginmgr: stateDir must be an absolute path")
	}
	stateDir := filepath.Clean(opts.StateDir)
	m := &Manager{
		stateDir:         stateDir,
		storeRoot:        filepath.Join(stateDir, "plugin-store"),
		packagesDir:      filepath.Join(stateDir, "plugin-store", "packages"),
		stagingDir:       filepath.Join(stateDir, "plugin-store", "staging"),
		catalogPath:      filepath.Join(stateDir, "plugin-store", "catalog.json"),
		builtinStatePath: filepath.Join(stateDir, "plugin-store", "builtin-state.json"),
		limits:           normalizeLimits(opts.Limits),
		repos:            make(map[string]*repoState),
		builtins:         make(map[string]BuiltinInfo),
		managedEnabled:   make(map[string]bool),
		runtime:          opts.Runtime,
		fetchFn:          opts.Fetch,
		now:              opts.Now,
		ops:              make(map[string]*opEntry),
	}
	if m.fetchFn == nil {
		m.fetchFn = NewHTTPFetcher()
	}
	if m.now == nil {
		m.now = time.Now
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())

	for _, repoCfg := range opts.Repos {
		rs, err := newRepoState(repoCfg)
		if err != nil {
			return nil, fmt.Errorf("pluginmgr: repository %q: %v", repoCfg.RepoID, err)
		}
		if _, dup := m.repos[repoCfg.RepoID]; dup {
			return nil, fmt.Errorf("pluginmgr: duplicate repository id %q", repoCfg.RepoID)
		}
		m.repos[repoCfg.RepoID] = rs
		m.repoOrder = append(m.repoOrder, rs)
	}
	builtinCapabilities := make(map[string]string)
	for _, b := range opts.Builtins {
		if err := validatePluginID(b.ID); err != nil {
			return nil, errors.New("pluginmgr: invalid builtin plugin id")
		}
		if _, dup := m.builtins[b.ID]; dup {
			return nil, errors.New("pluginmgr: duplicate builtin plugin id")
		}
		if _, err := ParseSemver(b.Version); err != nil {
			return nil, errors.New("pluginmgr: invalid builtin plugin version")
		}
		if err := validateCapabilityList(b.Capabilities); err != nil {
			return nil, errors.New("pluginmgr: invalid builtin capabilities")
		}
		for _, capID := range b.Capabilities {
			// webapp.runtime.v1 is an internal multi-provider contract: each
			// Web-app plugin owns its own app/upstream and the platform graph
			// has no single-capability routing for it (it is filtered from
			// welcome/admin). All other capabilities remain unique.
			if prev, dup := builtinCapabilities[capID]; dup && prev != b.ID && capID != "webapp.runtime.v1" {
				return nil, errors.New("pluginmgr: duplicate builtin capability")
			}
			if capID != "webapp.runtime.v1" {
				builtinCapabilities[capID] = b.ID
			}
		}
		cp := BuiltinInfo{
			ID: b.ID, Version: b.Version,
			Capabilities: append([]string(nil), b.Capabilities...),
			HostAPI:      append([]string(nil), b.HostAPI...), Managed: b.Managed,
		}
		m.builtins[b.ID] = cp
		m.builtinOrder = append(m.builtinOrder, b.ID)
		if b.Managed {
			m.managedEnabled[b.ID] = true
		}
	}
	sort.Strings(m.builtinOrder)
	return m, nil
}

// Init loads and verifies the plugin store. It cleans the staging directory,
// loads catalog.json (failing closed on corruption/unknown schema/missing
// active package), validates all installed manifests against the catalog and
// builtins, and never writes/clears catalog or packages on failure. It does not
// call Runtime.Reconcile; platformd calls SpecsForEnabled afterwards.
func (m *Manager) Init(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.initMu.Lock()
	defer m.initMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("pluginmgr: manager is closed")
	}
	if m.initialized {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	for _, dir := range []string{m.stateDir, m.storeRoot, m.packagesDir, m.stagingDir} {
		if err := ensurePrivateDir(dir); err != nil {
			return errors.New("pluginmgr: private store directory is unavailable")
		}
	}
	if err := clearDirectory(m.stagingDir); err != nil {
		return errors.New("pluginmgr: staging directory cannot be cleaned")
	}
	if _, err := os.Lstat(m.catalogPath); errors.Is(err, os.ErrNotExist) {
		// A missing catalog is only a fresh store. Existing package directories
		// with no catalog are an inconsistent store: fail closed, never silently
		// clear/replace installed packages.
		if entries, rerr := os.ReadDir(m.packagesDir); rerr != nil || len(entries) > 0 {
			return errors.New("pluginmgr: catalog is missing while packages exist")
		}
		if err := saveCatalogFile(m.catalogPath, emptyCatalog()); err != nil {
			return errors.New("pluginmgr: cannot initialize catalog")
		}
	} else if err != nil {
		return errors.New("pluginmgr: catalog file is unavailable")
	}
	cat, err := loadCatalogFile(m.catalogPath)
	if err != nil {
		return fmt.Errorf("pluginmgr: catalog invalid: %v", err)
	}
	if err := validateCatalog(cat, m.builtins); err != nil {
		return fmt.Errorf("pluginmgr: catalog invalid: %v", err)
	}
	if err := m.verifyInstalledPackages(cat); err != nil {
		return fmt.Errorf("pluginmgr: installed package invalid: %v", err)
	}
	if err := m.loadBuiltinState(); err != nil {
		return fmt.Errorf("pluginmgr: builtin state invalid: %v", err)
	}
	m.mu.Lock()
	m.catalog = cat
	m.initialized = true
	m.mu.Unlock()
	return nil
}

func (m *Manager) isInitialized() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initialized
}

func clearDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) verifyInstalledPackages(cat *catalogFile) error {
	ids := make([]string, 0, len(cat.Plugins))
	for id := range cat.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := cat.Plugins[id]
		vers := make([]string, 0, len(p.Versions))
		for ver := range p.Versions {
			vers = append(vers, ver)
		}
		sort.Strings(vers)
		for _, ver := range vers {
			v := p.Versions[ver]
			dir := m.versionDir(id, ver)
			info, err := os.Lstat(dir)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return errors.New("installed version directory is missing or invalid")
			}
			manifest, err := readPackageManifest(dir)
			if err != nil {
				return errors.New("installed package manifest is invalid")
			}
			rawPerms, err := canonicalPermissions(v.Permissions)
			if err != nil {
				return errors.New("catalog permissions are invalid")
			}
			if err := manifestMatchesVersion(manifest, id, v.Version, v.ServerAPI, v.Capabilities, v.HostAPI, rawPerms, v.ClientExtension); err != nil {
				return errors.New("installed manifest does not match catalog")
			}
			if !runtimeEqual(manifest.Runtime, v.Runtime) {
				return errors.New("installed manifest runtime does not match catalog")
			}
		}
	}
	return nil
}

func (m *Manager) snapshotCatalogLocked() *catalogFile {
	return cloneCatalog(m.catalog)
}

func (m *Manager) setCatalogLocked(cat *catalogFile) {
	m.catalog = cat
}

// List returns builtins and installed external plugins (sorted by plugin ID).
// Builtins are read-only entries with Enabled=true, ActiveVersion=Version and
// one synthetic version entry. External entries include all retained versions.
func (m *Manager) List() []ListedPlugin {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ListedPlugin, 0, len(m.builtins))
	for _, id := range m.builtinOrder {
		b := m.builtins[id]
		enabled := true
		if b.Managed {
			enabled = m.managedEnabled[id]
		}
		out = append(out, ListedPlugin{
			PluginID: id, Builtin: true, Managed: b.Managed, Enabled: enabled,
			ActiveVersion: b.Version,
			Versions: []InstalledVersion{{
				Version:      b.Version,
				Capabilities: append([]string(nil), b.Capabilities...),
				HostAPI:      append([]string(nil), b.HostAPI...),
				Permissions:  json.RawMessage(`{}`),
			}},
		})
	}
	if m.initialized && m.catalog != nil {
		out = append(out, catalogListedPlugins(m.catalog)...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PluginID < out[j].PluginID })
	return out
}

// Repositories returns a copy of configured repositories in configuration
// order. Public keys are local trust configuration.
func (m *Manager) Repositories() []RepoConfig {
	out := make([]RepoConfig, 0, len(m.repoOrder))
	for _, r := range m.repoOrder {
		out = append(out, RepoConfig{
			RepoID: r.config.RepoID, IndexURL: r.config.IndexURL,
			PublicKeys: append([]string(nil), r.config.PublicKeys...),
		})
	}
	return out
}

// SpecsForEnabled returns RuntimeSpecs for all enabled active external
// plugins. Builtins are not included. Command/WorkDir are absolute paths inside
// plugin-store; Args/Env/HostAPI are copied from the manifest.
func (m *Manager) SpecsForEnabled() []RuntimeSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.specsForCatalogLocked(m.catalog)
}

func (m *Manager) specsForCatalogLocked(cat *catalogFile) []RuntimeSpec {
	if cat == nil {
		return nil
	}
	ids := make([]string, 0, len(cat.Plugins))
	for id := range cat.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]RuntimeSpec, 0)
	for _, id := range ids {
		p := cat.Plugins[id]
		if p == nil || !p.Enabled || p.ActiveVersion == "" {
			continue
		}
		v := p.Versions[p.ActiveVersion]
		if v == nil {
			continue
		}
		dir := m.versionDir(id, v.Version)
		spec := RuntimeSpec{
			ID: id, Version: v.Version,
			Command:      filepath.Join(dir, filepath.FromSlash(v.Runtime.Command)),
			Args:         append([]string(nil), v.Runtime.Args...),
			Env:          cloneStringMap(v.Runtime.Env),
			Capabilities: append([]string(nil), v.Capabilities...),
			HostAPI:      append([]string(nil), v.HostAPI...),
		}
		switch v.Runtime.WorkDir {
		case "":
		case ".":
			spec.WorkDir = dir
		default:
			spec.WorkDir = filepath.Join(dir, filepath.FromSlash(v.Runtime.WorkDir))
		}
		out = append(out, spec)
	}
	return out
}

func (m *Manager) specsForCatalog(cat *catalogFile) []RuntimeSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.specsForCatalogLocked(cat)
}

// ReconcileEnabled applies Runtime.Reconcile with the current enabled external
// specs. Init does not call it; platformd uses it after startup when it wants
// to load already-enabled external plugins. It never changes the catalog.
func (m *Manager) ReconcileEnabled(ctx context.Context) error {
	m.mu.Lock()
	if !m.initialized || m.catalog == nil {
		m.mu.Unlock()
		return pluginError(CodeInvalidRequest, "plugin manager is not initialized")
	}
	cat := m.catalog
	m.mu.Unlock()
	return m.reconcileCatalog(ctx, cat)
}

func (m *Manager) reconcileCatalog(ctx context.Context, cat *catalogFile) error {
	if m.runtime == nil {
		return pluginError(CodeCapabilityUnavailable, "plugin runtime is not configured")
	}
	specs := m.specsForCatalog(cat)
	if err := m.runtime.Reconcile(ctx, specs); err != nil {
		return pluginError(CodeCapabilityUnavailable, "plugin runtime reconcile failed")
	}
	return nil
}

func (m *Manager) checkCapabilityConflicts(pluginID string, caps []string, enabled bool, cat *catalogFile, ignoreID string) error {
	if enabled {
		if len(caps) == 0 {
			return pluginError(CodeInvalidManifest, "enabled plugin must declare at least one capability")
		}
	}
	capSet := make(map[string]bool, len(caps))
	for _, c := range caps {
		capSet[c] = true
	}
	for _, b := range m.builtins {
		for _, c := range b.Capabilities {
			if capSet[c] {
				return pluginError(CodeCapabilityConflict, "capability conflicts with a builtin plugin")
			}
		}
	}
	if !enabled {
		return nil
	}
	for id, p := range cat.Plugins {
		if id == ignoreID || p == nil || !p.Enabled {
			continue
		}
		active := p.Versions[p.ActiveVersion]
		if active == nil {
			continue
		}
		for _, c := range active.Capabilities {
			if capSet[c] {
				return pluginError(CodeCapabilityConflict, "capability conflicts with another enabled plugin")
			}
		}
	}
	return nil
}

func cloneManifestRuntime(rt RuntimeManifest) RuntimeManifest {
	return RuntimeManifest{
		Type: rt.Type, Command: rt.Command,
		Args: append([]string(nil), rt.Args...), WorkDir: rt.WorkDir,
		Env: cloneStringMap(rt.Env),
	}
}

func (m *Manager) nowMs() int64 {
	ms := m.now().UnixMilli()
	if ms <= 0 {
		ms = 1
	}
	return ms
}

func randomOperationID() (string, error) {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", errors.New("random id failed")
	}
	return "op-" + hex.EncodeToString(b[:]), nil
}

// startOperation registers and launches one asynchronous mutating operation.
// It rejects concurrent mutations synchronously with
// plugin.operation_in_progress; all execution errors are recorded in the
// Operation and returned by WaitOperation (or by Operation's error fields).
func (m *Manager) startOperation(ctx context.Context, opName, pluginID, version, repoID string, fn func(ctx context.Context, opID string, setPhase func(string), setTarget func(repoID, version string)) error) (Operation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Operation{}, pluginError(CodeOperationCanceled, "operation canceled")
	}
	m.mu.Lock()
	if !m.initialized {
		m.mu.Unlock()
		return Operation{}, pluginError(CodeInvalidRequest, "plugin manager is not initialized")
	}
	if m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		return Operation{}, pluginError(CodeStoreFailed, "plugin manager is closed")
	}
	if m.activeOp != "" {
		m.mu.Unlock()
		return Operation{}, pluginError(CodeOperationInProgress, "another plugin operation is in progress")
	}
	id, err := randomOperationID()
	if err != nil {
		m.mu.Unlock()
		return Operation{}, pluginError(CodeStoreFailed, "could not allocate operation id")
	}
	now := m.nowMs()
	op := Operation{ID: id, Op: opName, PluginID: pluginID, Version: version, RepoID: repoID, State: StateQueued, CreatedAtMs: now, UpdatedAtMs: now}
	entry := &opEntry{op: op, done: make(chan struct{})}
	m.ops[id] = entry
	m.opOrder = append(m.opOrder, id)
	m.opSeq++
	m.activeOp = id
	m.wg.Add(1)
	m.mu.Unlock()

	go m.executeOperation(id, fn)
	return op, nil
}

func (m *Manager) executeOperation(id string, fn func(ctx context.Context, opID string, setPhase func(string), setTarget func(repoID, version string)) error) {
	defer m.wg.Done()
	m.mu.Lock()
	entry, ok := m.ops[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	now := m.nowMs()
	entry.op.State = StateRunning
	entry.op.UpdatedAtMs = now
	if entry.op.StartedAtMs == 0 {
		entry.op.StartedAtMs = now
	}
	m.mu.Unlock()

	setPhase := func(phase string) {
		m.mu.Lock()
		if e, ok := m.ops[id]; ok {
			e.op.Phase = phase
			e.op.UpdatedAtMs = m.nowMs()
		}
		m.mu.Unlock()
	}
	setTarget := func(repoID, version string) {
		m.mu.Lock()
		if e, ok := m.ops[id]; ok {
			if repoID != "" {
				e.op.RepoID = repoID
			}
			if version != "" {
				e.op.Version = version
			}
			e.op.UpdatedAtMs = m.nowMs()
		}
		m.mu.Unlock()
	}

	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = pluginError(CodeStoreFailed, "plugin operation failed")
			}
		}()
		err = fn(m.ctx, id, setPhase, setTarget)
	}()

	m.finishOperation(id, err)
}

func (m *Manager) finishOperation(id string, opErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.ops[id]
	if !ok {
		return
	}
	now := m.nowMs()
	if opErr != nil {
		code, msg := operationFailure(opErr)
		e.op.State = StateFailed
		e.op.ErrorCode = code
		e.op.ErrorMessage = msg
	} else {
		e.op.State = StateSucceeded
		e.op.ErrorCode = ""
		e.op.ErrorMessage = ""
	}
	e.op.UpdatedAtMs = now
	e.op.FinishedAtMs = now
	if m.activeOp == id {
		m.activeOp = ""
	}
	m.pruneOperationsLocked()
	close(e.done)
}

func (m *Manager) pruneOperationsLocked() {
	if len(m.opOrder) <= maxOperationHistory {
		return
	}
	remove := make(map[string]bool)
	for _, id := range m.opOrder {
		if len(m.opOrder)-len(remove) <= maxOperationHistory {
			break
		}
		if id == m.activeOp {
			continue
		}
		e := m.ops[id]
		if e == nil {
			remove[id] = true
			continue
		}
		select {
		case <-e.done:
			remove[id] = true
		default:
		}
	}
	if len(remove) == 0 {
		return
	}
	kept := m.opOrder[:0]
	for _, id := range m.opOrder {
		if remove[id] {
			delete(m.ops, id)
			continue
		}
		kept = append(kept, id)
	}
	m.opOrder = kept
}

// Operation returns a snapshot of an operation.
func (m *Manager) Operation(ctx context.Context, id string) (Operation, bool) {
	if ctx != nil && ctx.Err() != nil {
		return Operation{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.ops[id]
	if !ok {
		return Operation{}, false
	}
	return e.op, true
}

// Jobs returns snapshots of retained operations in creation order.
func (m *Manager) Jobs() []Operation {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Operation, 0, len(m.opOrder))
	for _, id := range m.opOrder {
		if e, ok := m.ops[id]; ok {
			out = append(out, e.op)
		}
	}
	return out
}

// WaitOperation waits until the operation completes or ctx is done. A failed
// operation returns its snapshot and a *protocol.Error with the recorded plugin
// error code/message.
func (m *Manager) WaitOperation(ctx context.Context, id string) (Operation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	e, ok := m.ops[id]
	if !ok {
		m.mu.Unlock()
		return Operation{}, pluginError(CodeOperationNotFound, "operation not found")
	}
	done := e.done
	m.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		m.mu.Lock()
		current := Operation{}
		if e2, ok := m.ops[id]; ok {
			current = e2.op
		}
		m.mu.Unlock()
		return current, ctx.Err()
	}
	m.mu.Lock()
	e, ok = m.ops[id]
	var op Operation
	if ok {
		op = e.op
	}
	m.mu.Unlock()
	if !ok {
		return Operation{}, pluginError(CodeOperationNotFound, "operation not found")
	}
	if op.State == StateFailed {
		return op, operationError(op)
	}
	return op, nil
}

// Close rejects new operations, cancels in-flight downloads/reconcile contexts
// and waits for the active operation goroutine to finish or ctx to expire.
// Close is idempotent.
func (m *Manager) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		m.cancel()
	}
	m.mu.Unlock()
	waitDone := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---- request validation / operations ----

func defaultEnable(b *bool) bool {
	return b == nil || *b
}

// Install starts an asynchronous install of a plugin version from a configured
// repository. Enable defaults true; an incompatible package can only be
// installed with Enable=false (future Enable rejects it).
func (m *Manager) Install(ctx context.Context, req InstallRequest) (Operation, error) {
	if !validateRepoID(req.RepoID) {
		return Operation{}, pluginError(CodeInvalidRequest, "valid repoId is required")
	}
	if err := validatePluginID(req.PluginID); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "valid pluginId is required")
	}
	if _, builtin := m.builtins[req.PluginID]; builtin {
		return Operation{}, pluginError(CodeInvalidRequest, "builtin plugins are read-only")
	}
	if req.Version == "" {
		return Operation{}, pluginError(CodeInvalidRequest, "version is required")
	}
	if _, err := ParseSemver(req.Version); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "version must be a semantic version")
	}
	enable := defaultEnable(req.Enable)
	return m.startOperation(ctx, "install", req.PluginID, req.Version, req.RepoID,
		func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
			return m.runInstall(opCtx, req, enable, setPhase)
		})
}

func (m *Manager) findIndexPluginVersion(repoID string) (*repoState, error) {
	r, ok := m.repos[repoID]
	if !ok {
		return nil, pluginError(CodeNotFound, "repository not found")
	}
	return r, nil
}

// fetchIndexFor runs fetchVerifiedIndex with phase callbacks.
func (m *Manager) fetchIndexFor(ctx context.Context, repo *repoState, setPhase func(string)) (*verifiedIndex, error) {
	return m.fetchVerifiedIndex(ctx, repo, setPhase)
}

// chooseLatestCompatible picks the highest version whose serverApi is
// compatible with platform API 1. If explicit is nonempty it must match and
// be compatible.
func chooseLatestCompatible(p *indexPlugin, explicit string) (*indexVersion, error) {
	if explicit != "" {
		v, ok := p.findVersion(explicit)
		if !ok {
			return nil, pluginError(CodeVersionNotFound, "version not found in repository")
		}
		compat, err := ServerAPICompatible(v.ServerAPI)
		if err != nil || !compat {
			return nil, pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", v.ServerAPI, PlatformAPIVersion))
		}
		return v, nil
	}
	versions := sortVersionsDesc(p.Versions)
	for i := range versions {
		compat, err := ServerAPICompatible(versions[i].ServerAPI)
		if err == nil && compat {
			return &versions[i], nil
		}
	}
	return nil, pluginError(CodeIncompatible, fmt.Sprintf("no compatible version for platform API %s", PlatformAPIVersion))
}

type stagedPackage struct {
	dir      string
	manifest *Manifest
}

// downloadAndStage performs download, hash/size verification, safe extraction,
// manifest parse, index comparison and capability/conflict checks, returning a
// staged package directory. It never mutates catalog/packages. On error the
// staging directory is removed.
func (m *Manager) downloadAndStage(ctx context.Context, repo *repoState, p *indexPlugin, v *indexVersion, oldCat *catalogFile, enable bool, setPhase func(string)) (*stagedPackage, error) {
	if setPhase != nil {
		setPhase(PhaseDownload)
	}
	if v.Package.Size > m.limits.MaxPackageBytes {
		return nil, pluginError(CodeDownloadFailed, "package exceeds configured size limit")
	}
	data, err := m.fetch(ctx, v.resolvedPackageURL, m.limits.MaxPackageBytes)
	if err != nil {
		if m.ctx.Err() != nil || ctx.Err() != nil {
			return nil, pluginError(CodeOperationCanceled, "operation canceled")
		}
		return nil, pluginError(CodeDownloadFailed, "package download failed")
	}
	if setPhase != nil {
		setPhase(PhaseVerify)
	}
	if int64(len(data)) != v.Package.Size {
		return nil, pluginError(CodeHashMismatch, "package size does not match repository index")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != v.Package.SHA256 {
		return nil, pluginError(CodeHashMismatch, "package hash does not match repository index")
	}
	stage, err := os.MkdirTemp(m.stagingDir, "pkg-")
	if err != nil {
		return nil, pluginError(CodeStoreFailed, "staging directory cannot be created")
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	if setPhase != nil {
		setPhase(PhaseExtract)
	}
	if err := extractTarGz(ctx, stage, data, m.limits); err != nil {
		return nil, err
	}
	if setPhase != nil {
		setPhase(PhaseValidate)
	}
	manifest, err := readPackageManifest(stage)
	if err != nil {
		return nil, err
	}
	if err := manifestMatchesVersion(manifest, p.ID, v.Version, v.ServerAPI, v.Capabilities, v.HostAPI, v.Permissions, v.ClientExtension); err != nil {
		return nil, err
	}
	if enable {
		compat, err := ServerAPICompatible(manifest.ServerAPI)
		if err != nil || !compat {
			return nil, pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", manifest.ServerAPI, PlatformAPIVersion))
		}
	}
	if err := m.checkCapabilityConflicts(p.ID, manifest.Capabilities, enable, oldCat, p.ID); err != nil {
		return nil, err
	}
	cleanup = false
	return &stagedPackage{dir: stage, manifest: manifest}, nil
}

func (m *Manager) moveStagedToPackage(stageDir, pluginID, version string) error {
	if err := ensurePrivateDir(m.pluginPackageRoot(pluginID)); err != nil {
		return pluginError(CodeStoreFailed, "plugin package directory cannot be created")
	}
	target := m.versionDir(pluginID, version)
	if _, err := os.Lstat(target); err == nil {
		return pluginError(CodeAlreadyInstalled, "package version directory already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return pluginError(CodeStoreFailed, "package target cannot be inspected")
	}
	if err := os.Rename(stageDir, target); err != nil {
		return pluginError(CodeStoreFailed, "package cannot be stored")
	}
	return nil
}

func (m *Manager) runInstall(ctx context.Context, req InstallRequest, enable bool, setPhase func(string)) error {
	repo, err := m.findIndexPluginVersion(req.RepoID)
	if err != nil {
		return err
	}
	vi, err := m.fetchIndexFor(ctx, repo, setPhase)
	if err != nil {
		return err
	}
	p, ok := vi.findPlugin(req.PluginID)
	if !ok {
		return pluginError(CodeNotFound, "plugin not found in repository")
	}
	v, ok := p.findVersion(req.Version)
	if !ok {
		return pluginError(CodeVersionNotFound, "version not found in repository")
	}
	if enable {
		compat, err := ServerAPICompatible(v.ServerAPI)
		if err != nil || !compat {
			return pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", v.ServerAPI, PlatformAPIVersion))
		}
	}
	m.mu.Lock()
	oldCat := m.snapshotCatalogLocked()
	m.mu.Unlock()
	if _, exists := oldCat.Plugins[req.PluginID]; exists {
		return pluginError(CodeAlreadyInstalled, "plugin is already installed")
	}
	if err := m.checkCapabilityConflicts(req.PluginID, v.Capabilities, enable, oldCat, ""); err != nil {
		return err
	}
	if target := m.versionDir(req.PluginID, req.Version); pathExists(target) {
		return pluginError(CodeAlreadyInstalled, "package version directory already exists")
	}
	staged, err := m.downloadAndStage(ctx, repo, p, v, oldCat, enable, setPhase)
	if err != nil {
		return err
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(staged.dir)
		}
	}()
	if err := ctx.Err(); err != nil {
		return pluginError(CodeOperationCanceled, "operation canceled")
	}
	setPhase(PhaseStore)
	if err := m.moveStagedToPackage(staged.dir, req.PluginID, req.Version); err != nil {
		return err
	}
	cleanupStage = false
	target := m.versionDir(req.PluginID, req.Version)
	newCat := cloneCatalog(oldCat)
	newCat.Plugins[req.PluginID] = &catalogPlugin{
		Enabled: enable, ActiveVersion: req.Version,
		Versions: map[string]*catalogVersion{
			req.Version: catalogVersionFromManifest(staged.manifest, req.RepoID, v.Package.SHA256, v.Package.Size, m.nowMs()),
		},
	}
	if enable {
		setPhase(PhaseReconcile)
	}
	if err := m.persistAndApplyCatalog(ctx, oldCat, newCat, enable); err != nil {
		_ = os.RemoveAll(target)
		_ = os.Remove(m.pluginPackageRoot(req.PluginID))
		return err
	}
	return nil
}

// Update starts an asynchronous update/version switch for an installed plugin.
// Version empty selects the highest compatible version in the source repo.
func (m *Manager) Update(ctx context.Context, req UpdateRequest) (Operation, error) {
	if err := validatePluginID(req.PluginID); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "valid pluginId is required")
	}
	if _, builtin := m.builtins[req.PluginID]; builtin {
		return Operation{}, pluginError(CodeInvalidRequest, "builtin plugins are read-only")
	}
	if req.Version != "" {
		if _, err := ParseSemver(req.Version); err != nil {
			return Operation{}, pluginError(CodeInvalidRequest, "version must be a semantic version")
		}
	}
	if req.RepoID != "" && !validateRepoID(req.RepoID) {
		return Operation{}, pluginError(CodeInvalidRequest, "invalid repoId")
	}
	return m.startOperation(ctx, "update", req.PluginID, req.Version, req.RepoID,
		func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
			return m.runUpdate(opCtx, req, setPhase, setTarget)
		})
}

func (m *Manager) runUpdate(ctx context.Context, req UpdateRequest, setPhase func(string), setTarget func(string, string)) error {
	m.mu.Lock()
	oldCat := m.snapshotCatalogLocked()
	m.mu.Unlock()
	p := oldCat.Plugins[req.PluginID]
	if p == nil {
		return pluginError(CodeNotInstalled, "plugin is not installed")
	}
	oldActive := p.ActiveVersion
	oldPrevious := p.PreviousVersion
	enabled := p.Enabled

	var (
		targetVersion string
		installed     = false
		repo          *repoState
		vi            *verifiedIndex
		indexPlugin   *indexPlugin
		indexVer      *indexVersion
	)

	if req.Version != "" && p.Versions[req.Version] != nil {
		targetVersion = req.Version
		installed = true
	} else {
		repoID := req.RepoID
		if repoID == "" {
			if active := p.Versions[oldActive]; active != nil {
				repoID = active.SourceRepoID
			}
		}
		if repoID == "" {
			return pluginError(CodeNotFound, "source repository is not configured")
		}
		var err error
		repo, err = m.findIndexPluginVersion(repoID)
		if err != nil {
			return err
		}
		vi, err = m.fetchIndexFor(ctx, repo, setPhase)
		if err != nil {
			return err
		}
		ip, ok := vi.findPlugin(req.PluginID)
		if !ok {
			return pluginError(CodeNotFound, "plugin not found in repository")
		}
		indexPlugin = ip
		if req.Version == "" {
			iv, err := chooseLatestCompatible(ip, "")
			if err != nil {
				return err
			}
			indexVer = iv
		} else {
			iv, ok := ip.findVersion(req.Version)
			if !ok {
				return pluginError(CodeVersionNotFound, "version not found in repository")
			}
			indexVer = iv
		}
		targetVersion = indexVer.Version
		setTarget(repo.config.RepoID, targetVersion)
		if p.Versions[targetVersion] != nil {
			installed = true
		}
	}
	if installed {
		v := p.Versions[targetVersion]
		if v == nil {
			return pluginError(CodeVersionNotFound, "version not installed")
		}
		compat, err := ServerAPICompatible(v.ServerAPI)
		if err != nil || !compat {
			return pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", v.ServerAPI, PlatformAPIVersion))
		}
		if err := m.checkCapabilityConflicts(req.PluginID, v.Capabilities, enabled, oldCat, req.PluginID); err != nil {
			return err
		}
		if targetVersion == oldActive {
			// Already active; preserve enabled state with no reconcile.
			return nil
		}
		newCat := cloneCatalog(oldCat)
		np := newCat.Plugins[req.PluginID]
		np.ActiveVersion = targetVersion
		np.PreviousVersion = oldActive
		if np.PreviousVersion == targetVersion {
			np.PreviousVersion = oldPrevious
		}
		if enabled {
			setPhase(PhaseReconcile)
		}
		if err := m.persistAndApplyCatalog(ctx, oldCat, newCat, enabled); err != nil {
			return err
		}
		return nil
	}

	// Need to download and store a new version from the verified index.
	if repo == nil {
		repoID := req.RepoID
		if repoID == "" {
			if active := p.Versions[oldActive]; active != nil {
				repoID = active.SourceRepoID
			}
		}
		if repoID == "" {
			return pluginError(CodeNotFound, "source repository is not configured")
		}
		var err error
		repo, err = m.findIndexPluginVersion(repoID)
		if err != nil {
			return err
		}
		vi, err = m.fetchIndexFor(ctx, repo, setPhase)
		if err != nil {
			return err
		}
		ip, ok := vi.findPlugin(req.PluginID)
		if !ok {
			return pluginError(CodeNotFound, "plugin not found in repository")
		}
		indexPlugin = ip
		if req.Version == "" {
			iv, err := chooseLatestCompatible(ip, "")
			if err != nil {
				return err
			}
			indexVer = iv
		} else {
			iv, ok := ip.findVersion(req.Version)
			if !ok {
				return pluginError(CodeVersionNotFound, "version not found in repository")
			}
			indexVer = iv
		}
		targetVersion = indexVer.Version
		setTarget(repo.config.RepoID, targetVersion)
	}
	_ = indexPlugin
	if indexVer == nil {
		return pluginError(CodeVersionNotFound, "version not found in repository")
	}
	compat, err := ServerAPICompatible(indexVer.ServerAPI)
	if err != nil || !compat {
		return pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", indexVer.ServerAPI, PlatformAPIVersion))
	}
	if err := m.checkCapabilityConflicts(req.PluginID, indexVer.Capabilities, enabled, oldCat, req.PluginID); err != nil {
		return err
	}
	if target := m.versionDir(req.PluginID, targetVersion); pathExists(target) {
		return pluginError(CodeAlreadyInstalled, "package version directory already exists")
	}
	staged, err := m.downloadAndStage(ctx, repo, indexPlugin, indexVer, oldCat, enabled, setPhase)
	if err != nil {
		return err
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(staged.dir)
		}
	}()
	if err := ctx.Err(); err != nil {
		return pluginError(CodeOperationCanceled, "operation canceled")
	}
	setPhase(PhaseStore)
	if err := m.moveStagedToPackage(staged.dir, req.PluginID, targetVersion); err != nil {
		return err
	}
	cleanupStage = false
	target := m.versionDir(req.PluginID, targetVersion)
	newCat := cloneCatalog(oldCat)
	np := newCat.Plugins[req.PluginID]
	np.Versions[targetVersion] = catalogVersionFromManifest(staged.manifest, repo.config.RepoID, indexVer.Package.SHA256, indexVer.Package.Size, m.nowMs())
	np.ActiveVersion = targetVersion
	if oldActive != targetVersion {
		np.PreviousVersion = oldActive
	}
	if enabled {
		setPhase(PhaseReconcile)
	}
	if err := m.persistAndApplyCatalog(ctx, oldCat, newCat, enabled); err != nil {
		_ = os.RemoveAll(target)
		return err
	}
	return nil
}

// Enable starts an asynchronous enable (optionally switching active version).
func (m *Manager) Enable(ctx context.Context, req EnableRequest) (Operation, error) {
	if err := validatePluginID(req.PluginID); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "valid pluginId is required")
	}
	if b, builtin := m.builtins[req.PluginID]; builtin {
		if !b.Managed {
			return Operation{}, pluginError(CodeInvalidRequest, "builtin plugins are read-only")
		}
		return m.startOperation(ctx, "enable", req.PluginID, b.Version, "",
			func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
				return m.runManagedEnable(opCtx, req.PluginID, setPhase, setTarget)
			})
	}
	if req.Version != "" {
		if _, err := ParseSemver(req.Version); err != nil {
			return Operation{}, pluginError(CodeInvalidRequest, "version must be a semantic version")
		}
	}
	return m.startOperation(ctx, "enable", req.PluginID, req.Version, "",
		func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
			return m.runEnable(opCtx, req, setPhase, setTarget)
		})
}

func (m *Manager) runEnable(ctx context.Context, req EnableRequest, setPhase func(string), setTarget func(string, string)) error {
	m.mu.Lock()
	oldCat := m.snapshotCatalogLocked()
	m.mu.Unlock()
	p := oldCat.Plugins[req.PluginID]
	if p == nil {
		return pluginError(CodeNotInstalled, "plugin is not installed")
	}
	target := req.Version
	if target == "" {
		target = p.ActiveVersion
	}
	v := p.Versions[target]
	if v == nil {
		return pluginError(CodeVersionNotFound, "version not installed")
	}
	setTarget("", target)
	compat, err := ServerAPICompatible(v.ServerAPI)
	if err != nil || !compat {
		return pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", v.ServerAPI, PlatformAPIVersion))
	}
	if err := m.checkCapabilityConflicts(req.PluginID, v.Capabilities, true, oldCat, req.PluginID); err != nil {
		return err
	}
	if p.Enabled && p.ActiveVersion == target {
		return nil
	}
	newCat := cloneCatalog(oldCat)
	np := newCat.Plugins[req.PluginID]
	oldActive := np.ActiveVersion
	np.Enabled = true
	np.ActiveVersion = target
	if target != oldActive {
		np.PreviousVersion = oldActive
	}
	setPhase(PhaseReconcile)
	return m.persistAndApplyCatalog(ctx, oldCat, newCat, true)
}

// Disable stops a plugin and removes its runtime spec while retaining files.
func (m *Manager) Disable(ctx context.Context, req DisableRequest) (Operation, error) {
	if err := validatePluginID(req.PluginID); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "valid pluginId is required")
	}
	if b, builtin := m.builtins[req.PluginID]; builtin {
		if !b.Managed {
			return Operation{}, pluginError(CodeInvalidRequest, "builtin plugins are read-only")
		}
		return m.startOperation(ctx, "disable", req.PluginID, b.Version, "",
			func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
				return m.runManagedDisable(opCtx, req.PluginID, setPhase, setTarget)
			})
	}
	return m.startOperation(ctx, "disable", req.PluginID, "", "",
		func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
			m.mu.Lock()
			oldCat := m.snapshotCatalogLocked()
			m.mu.Unlock()
			p := oldCat.Plugins[req.PluginID]
			if p == nil {
				return pluginError(CodeNotInstalled, "plugin is not installed")
			}
			if !p.Enabled {
				return nil
			}
			newCat := cloneCatalog(oldCat)
			newCat.Plugins[req.PluginID].Enabled = false
			setPhase(PhaseReconcile)
			return m.persistAndApplyCatalog(opCtx, oldCat, newCat, true)
		})
}

// Remove stops a plugin (if enabled) and removes its stored versions.
func (m *Manager) Remove(ctx context.Context, req RemoveRequest) (Operation, error) {
	if err := validatePluginID(req.PluginID); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "valid pluginId is required")
	}
	if _, builtin := m.builtins[req.PluginID]; builtin {
		return Operation{}, pluginError(CodeInvalidRequest, "builtin plugins are read-only")
	}
	return m.startOperation(ctx, "remove", req.PluginID, "", "",
		func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
			return m.runRemove(opCtx, req.PluginID, setPhase)
		})
}

func (m *Manager) runRemove(ctx context.Context, pluginID string, setPhase func(string)) error {
	m.mu.Lock()
	oldCat := m.snapshotCatalogLocked()
	m.mu.Unlock()
	oldPlugin := oldCat.Plugins[pluginID]
	if oldPlugin == nil {
		return pluginError(CodeNotInstalled, "plugin is not installed")
	}
	newCat := cloneCatalog(oldCat)
	delete(newCat.Plugins, pluginID)
	pluginDir := m.pluginPackageRoot(pluginID)
	trash := ""
	if pathExists(pluginDir) {
		trash = filepath.Join(m.stagingDir, "remove-"+randomSuffix())
		if err := os.Rename(pluginDir, trash); err != nil {
			return pluginError(CodeStoreFailed, "plugin package directory cannot be removed")
		}
	}
	success := false
	defer func() {
		if !success && trash != "" && !pathExists(pluginDir) {
			_ = os.Rename(trash, pluginDir)
		}
		if success && trash != "" {
			_ = os.RemoveAll(trash)
		}
	}()
	// Save new catalog and reconcile; on failure restore old catalog/runtime.
	// Removing a disabled plugin does not change runtime specs, so it skips
	// Runtime.Reconcile entirely.
	if oldPlugin.Enabled {
		setPhase(PhaseReconcile)
	}
	if err := saveCatalogFile(m.catalogPath, newCat); err != nil {
		return pluginError(CodeStoreFailed, "catalog save failed")
	}
	m.mu.Lock()
	m.setCatalogLocked(newCat)
	m.mu.Unlock()
	if oldPlugin.Enabled {
		if err := m.reconcileCatalog(ctx, newCat); err != nil {
			_ = saveCatalogFile(m.catalogPath, oldCat)
			m.mu.Lock()
			m.setCatalogLocked(oldCat)
			m.mu.Unlock()
			_ = m.reconcileCatalog(ctx, oldCat)
			return err
		}
	}
	success = true
	return nil
}

// Rollback switches active version to an installed version (or previousVersion
// when req.Version is empty).
func (m *Manager) Rollback(ctx context.Context, req RollbackRequest) (Operation, error) {
	if err := validatePluginID(req.PluginID); err != nil {
		return Operation{}, pluginError(CodeInvalidRequest, "valid pluginId is required")
	}
	if _, builtin := m.builtins[req.PluginID]; builtin {
		return Operation{}, pluginError(CodeInvalidRequest, "builtin plugins are read-only")
	}
	if req.Version != "" {
		if _, err := ParseSemver(req.Version); err != nil {
			return Operation{}, pluginError(CodeInvalidRequest, "version must be a semantic version")
		}
	}
	return m.startOperation(ctx, "rollback", req.PluginID, req.Version, "",
		func(opCtx context.Context, opID string, setPhase func(string), setTarget func(string, string)) error {
			return m.runRollback(opCtx, req, setPhase, setTarget)
		})
}

func (m *Manager) runRollback(ctx context.Context, req RollbackRequest, setPhase func(string), setTarget func(string, string)) error {
	m.mu.Lock()
	oldCat := m.snapshotCatalogLocked()
	m.mu.Unlock()
	p := oldCat.Plugins[req.PluginID]
	if p == nil {
		return pluginError(CodeNotInstalled, "plugin is not installed")
	}
	target := req.Version
	if target == "" {
		target = p.PreviousVersion
	}
	if target == "" || p.Versions[target] == nil {
		return pluginError(CodeVersionNotFound, "rollback version is not installed")
	}
	setTarget("", target)
	if target == p.ActiveVersion {
		return nil
	}
	v := p.Versions[target]
	compat, err := ServerAPICompatible(v.ServerAPI)
	if err != nil || !compat {
		return pluginError(CodeIncompatible, fmt.Sprintf("plugin requires serverApi %s, platform provides %s", v.ServerAPI, PlatformAPIVersion))
	}
	if err := m.checkCapabilityConflicts(req.PluginID, v.Capabilities, p.Enabled, oldCat, req.PluginID); err != nil {
		return err
	}
	newCat := cloneCatalog(oldCat)
	np := newCat.Plugins[req.PluginID]
	oldActive := np.ActiveVersion
	np.ActiveVersion = target
	np.PreviousVersion = oldActive
	if p.Enabled {
		setPhase(PhaseReconcile)
	}
	return m.persistAndApplyCatalog(ctx, oldCat, newCat, p.Enabled)
}

func randomSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "tmp"
	}
	return hex.EncodeToString(b[:])
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// persistAndApplyCatalog atomically writes newCat, publishes it in memory and
// (when reconcile is true) applies Runtime.Reconcile. On save or reconcile
// failure it restores oldCat on disk and in memory; a reconcile failure also
// asks Runtime to restore old specs. Callers handle package directory rollback.
func (m *Manager) persistAndApplyCatalog(ctx context.Context, oldCat, newCat *catalogFile, reconcile bool) error {
	if err := ctx.Err(); err != nil {
		return pluginError(CodeOperationCanceled, "operation canceled")
	}
	if err := saveCatalogFile(m.catalogPath, newCat); err != nil {
		return pluginError(CodeStoreFailed, "catalog save failed")
	}
	m.mu.Lock()
	m.setCatalogLocked(newCat)
	m.mu.Unlock()
	if !reconcile {
		return nil
	}
	if err := m.reconcileCatalog(ctx, newCat); err != nil {
		_ = saveCatalogFile(m.catalogPath, oldCat)
		m.mu.Lock()
		m.setCatalogLocked(oldCat)
		m.mu.Unlock()
		restoreCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = m.reconcileCatalog(restoreCtx, oldCat)
		cancel()
		return err
	}
	return nil
}

const builtinStateSchemaVersion = 1

type builtinStateFile struct {
	SchemaVersion int                        `json:"schemaVersion"`
	Builtins      map[string]builtinStateRec `json:"builtins"`
}

type builtinStateRec struct {
	Enabled bool `json:"enabled"`
}

// loadBuiltinState loads plugin-store/builtin-state.json. A missing file means
// every managed builtin defaults to enabled; corruption or an unsupported
// schema fails closed. Unknown builtin ids are ignored but preserved on write.
func (m *Manager) loadBuiltinState() error {
	if _, err := os.Lstat(m.builtinStatePath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return errors.New("builtin state file is unavailable")
	}
	info, err := os.Stat(m.builtinStatePath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("builtin state path is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return errors.New("builtin state file must not be accessible by other users")
	}
	raw, err := os.ReadFile(m.builtinStatePath)
	if err != nil || len(raw) == 0 || len(raw) > 64<<10 {
		return errors.New("builtin state file is unreadable")
	}
	var doc builtinStateFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return errors.New("builtin state is not valid JSON")
	}
	if doc.SchemaVersion != builtinStateSchemaVersion || doc.Builtins == nil {
		return errors.New("builtin state schema is unsupported")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Preserve unknown ids so disabling a managed builtin in local config does
	// not erase its persisted state; only configured managed builtins are
	// exposed via List/ManagedBuiltinStates.
	for id, rec := range doc.Builtins {
		m.managedEnabled[id] = rec.Enabled
	}
	return nil
}

// ManagedBuiltinStates returns the current enabled state of configured managed
// builtins for platformd to hand to pluginhost before Start.
func (m *Manager) ManagedBuiltinStates() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool)
	for _, id := range m.builtinOrder {
		if b := m.builtins[id]; b.Managed {
			out[id] = m.managedEnabled[id]
		}
	}
	return out
}

// saveBuiltinStateLocked atomically writes builtin-state.json. Caller holds mu.
func (m *Manager) saveBuiltinStateLocked() error {
	doc := builtinStateFile{SchemaVersion: builtinStateSchemaVersion, Builtins: make(map[string]builtinStateRec)}
	for id, enabled := range m.managedEnabled {
		doc.Builtins[id] = builtinStateRec{Enabled: enabled}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return errors.New("builtin state encode failed")
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(m.storeRoot, ".builtin-state-*.tmp")
	if err != nil {
		return errors.New("builtin state temp file failed")
	}
	name := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return errors.New("builtin state chmod failed")
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errors.New("builtin state write failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("builtin state close failed")
	}
	if err := os.Rename(name, m.builtinStatePath); err != nil {
		return errors.New("builtin state save failed")
	}
	cleanup = false
	return nil
}

func (m *Manager) runManagedEnable(ctx context.Context, id string, setPhase func(string), setTarget func(string, string)) error {
	b, ok := m.builtins[id]
	if !ok || !b.Managed {
		return pluginError(CodeInvalidRequest, "builtin plugin is read-only")
	}
	rt, ok := m.runtime.(BuiltinRuntime)
	if !ok {
		return pluginError(CodeCapabilityUnavailable, "managed builtin runtime is not configured")
	}
	setTarget("", b.Version)
	setPhase(PhaseReconcile)
	m.mu.Lock()
	already := m.managedEnabled[id]
	m.mu.Unlock()
	if err := rt.SetBuiltinEnabled(ctx, id, true); err != nil {
		return pluginError(CodeCapabilityUnavailable, "managed builtin could not be enabled")
	}
	m.mu.Lock()
	m.managedEnabled[id] = true
	err := m.saveBuiltinStateLocked()
	if err != nil {
		m.managedEnabled[id] = already
		m.mu.Unlock()
		_ = rt.SetBuiltinEnabled(context.Background(), id, already)
		return pluginError(CodeStoreFailed, "builtin state save failed")
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) runManagedDisable(ctx context.Context, id string, setPhase func(string), setTarget func(string, string)) error {
	b, ok := m.builtins[id]
	if !ok || !b.Managed {
		return pluginError(CodeInvalidRequest, "builtin plugin is read-only")
	}
	m.mu.Lock()
	alreadyDisabled := !m.managedEnabled[id]
	m.mu.Unlock()
	if alreadyDisabled {
		return nil
	}
	rt, ok := m.runtime.(BuiltinRuntime)
	if !ok {
		return pluginError(CodeCapabilityUnavailable, "managed builtin runtime is not configured")
	}
	setTarget("", b.Version)
	setPhase(PhaseReconcile)
	if err := rt.SetBuiltinEnabled(ctx, id, false); err != nil {
		return pluginError(CodeCapabilityUnavailable, "managed builtin could not be disabled")
	}
	m.mu.Lock()
	m.managedEnabled[id] = false
	err := m.saveBuiltinStateLocked()
	if err != nil {
		m.managedEnabled[id] = true
		m.mu.Unlock()
		_ = rt.SetBuiltinEnabled(context.Background(), id, true)
		return pluginError(CodeStoreFailed, "builtin state save failed")
	}
	m.mu.Unlock()
	return nil
}
