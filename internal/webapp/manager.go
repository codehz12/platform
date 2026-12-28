package webapp

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"platform/pkg/protocol"
)

// AppBinding is platform-owned configuration for one Web application. Each
// binding gets a dedicated HTTPS origin and loopback gateway listener; the app
// lives at the root path. Plugins register upstream metadata but cannot choose
// origins/listeners.
type AppBinding struct {
	AppID    string
	PluginID string
	Origin   string
	Listen   string
	AppPath  string
}

// ManagerOptions configures the multi-app Web application manager.
type ManagerOptions struct {
	PWAOrigin string
	Bindings  []AppBinding
	Now       func() time.Time
	Logger    *slog.Logger
	// WrapListener optionally wraps each app's gateway listener with a
	// platform-provided observer. appID identifies the binding.
	WrapListener func(appID string, ln net.Listener) net.Listener
}

type appRuntime struct {
	binding AppBinding
	svc     *Service
}

type managerView struct {
	appID    string
	deviceID string
}

// Manager owns one single-app Service per platform-configured binding and
// aggregates the public webapp.v1 operations across them. It is also the
// hostapi.WebAppRegistrar target (via the platformd adapter).
type Manager struct {
	opts ManagerOptions
	log  *slog.Logger

	mu       sync.Mutex
	apps     map[string]*appRuntime
	byPlugin map[string][]*appRuntime
	views    map[string]managerView
	closed   bool
	observer func(appID string)
}

// NewManager validates bindings and constructs a manager. It does not bind
// listeners or register apps.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	m := &Manager{
		opts:     opts,
		log:      opts.Logger,
		apps:     make(map[string]*appRuntime),
		byPlugin: make(map[string][]*appRuntime),
		views:    make(map[string]managerView),
	}
	seenOrigins := make(map[string]string)
	seenListens := make(map[string]string)
	for _, b := range opts.Bindings {
		if !appIDPattern.MatchString(b.AppID) {
			return nil, errors.New("webapp: invalid binding app id")
		}
		if strings.TrimSpace(b.PluginID) == "" || strings.TrimSpace(b.PluginID) != b.PluginID {
			return nil, errors.New("webapp: invalid binding plugin id")
		}
		if b.AppPath == "" {
			b.AppPath = "/"
		}
		if b.AppPath != "/" {
			return nil, errors.New("webapp: only root app path is supported")
		}
		if _, exists := m.apps[b.AppID]; exists {
			return nil, errors.New("webapp: duplicate binding app id")
		}
		// Service.New performs origin/listen syntax, PWA-host/port-difference,
		// and loopback-listener validation. Keep one Service per binding.
		var wrap func(net.Listener) net.Listener
		if opts.WrapListener != nil {
			appID := b.AppID
			wrap = func(ln net.Listener) net.Listener {
				return opts.WrapListener(appID, ln)
			}
		}
		svc, err := New(Options{
			PWAOrigin:    opts.PWAOrigin,
			Origin:       b.Origin,
			Listen:       b.Listen,
			Now:          opts.Now,
			Logger:       opts.Logger,
			WrapListener: wrap,
		})
		if err != nil {
			return nil, err
		}
		originKey := strings.ToLower(svc.Origin())
		if prev, ok := seenOrigins[originKey]; ok {
			return nil, protocol.NewError("webapp.app_conflict", "duplicate app origin for "+prev, false)
		}
		seenOrigins[originKey] = b.AppID
		listenNorm := strings.ToLower(b.Listen)
		if prev, ok := seenListens[listenNorm]; ok {
			return nil, protocol.NewError("webapp.app_conflict", "duplicate app listen for "+prev, false)
		}
		seenListens[listenNorm] = b.AppID
		rt := &appRuntime{binding: b, svc: svc}
		m.apps[b.AppID] = rt
		m.byPlugin[b.PluginID] = append(m.byPlugin[b.PluginID], rt)
	}
	return m, nil
}

// Start binds every configured gateway listener before plugins start. If any
// listener fails, already-started services are shut down.
func (m *Manager) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("webapp: manager is closed")
	}
	runtimes := make([]*appRuntime, 0, len(m.apps))
	for _, rt := range m.apps {
		runtimes = append(runtimes, rt)
	}
	m.mu.Unlock()
	sort.Slice(runtimes, func(i, j int) bool { return runtimes[i].binding.AppID < runtimes[j].binding.AppID })
	started := make([]*appRuntime, 0, len(runtimes))
	for _, rt := range runtimes {
		if err := rt.svc.Start(ctx); err != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			for i := len(started) - 1; i >= 0; i-- {
				_ = started[i].svc.Shutdown(shutdownCtx)
			}
			cancel()
			return err
		}
		started = append(started, rt)
	}
	return nil
}

// Shutdown stops all app gateways and revokes their in-memory views.
func (m *Manager) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	runtimes := make([]*appRuntime, 0, len(m.apps))
	for _, rt := range m.apps {
		runtimes = append(runtimes, rt)
	}
	m.views = make(map[string]managerView)
	m.mu.Unlock()
	var errs []error
	for _, rt := range runtimes {
		if err := rt.svc.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Addr returns the bound listener for appID (useful in tests).
func (m *Manager) Addr(appID string) string {
	m.mu.Lock()
	rt := m.apps[appID]
	m.mu.Unlock()
	if rt == nil {
		return ""
	}
	return rt.svc.Addr()
}

// Ready reports whether at least one configured app is registered and its
// gateway is bound; webapp.v1 is advertised only then.
func (m *Manager) Ready() bool {
	m.mu.Lock()
	runtimes := make([]*appRuntime, 0, len(m.apps))
	for _, rt := range m.apps {
		runtimes = append(runtimes, rt)
	}
	m.mu.Unlock()
	for _, rt := range runtimes {
		if rt.svc.Ready() {
			return true
		}
	}
	return false
}

// RegisterApp validates plugin ownership against the platform binding and
// registers the upstream with that app's service. A different plugin cannot
// register a configured app; an unconfigured app id is rejected.
func (m *Manager) RegisterApp(pluginID string, reg AppRegistration) error {
	if reg.AppID == "" {
		return protocol.NewError("webapp.invalid_request", "app id is required", false)
	}
	m.mu.Lock()
	rt := m.apps[reg.AppID]
	m.mu.Unlock()
	if rt == nil {
		return protocol.NewError("webapp.app_not_configured", "web app is not configured", false)
	}
	if pluginID != rt.binding.PluginID {
		return protocol.NewError("permission.denied", "plugin is not allowed to register this app", false)
	}
	if err := rt.svc.RegisterApp(pluginID, reg); err != nil {
		return err
	}
	m.notifyApp(reg.AppID)
	return nil
}

// UnregisterApp removes an app owned by pluginID from its service and drops
// Manager's view routing entries for it. Missing apps are idempotent.
func (m *Manager) UnregisterApp(pluginID, appID string) error {
	m.mu.Lock()
	rt := m.apps[appID]
	m.mu.Unlock()
	if rt == nil {
		return nil
	}
	_, _, wasRegistered := rt.svc.LookupApp()
	err := rt.svc.UnregisterApp(pluginID, appID)
	if err == nil {
		m.dropAppViews(appID)
		if wasRegistered {
			m.notifyApp(appID)
		}
	}
	return err
}

// UnregisterPlugin removes every app owned by pluginID across all services.
func (m *Manager) UnregisterPlugin(pluginID string) {
	m.mu.Lock()
	runtimes := append([]*appRuntime(nil), m.byPlugin[pluginID]...)
	if len(runtimes) == 0 {
		for _, rt := range m.apps {
			if rt.svc != nil {
				runtimes = append(runtimes, rt)
			}
		}
	}
	m.mu.Unlock()
	notifyIDs := make([]string, 0, len(runtimes))
	for _, rt := range runtimes {
		if info, _, ok := rt.svc.LookupApp(); ok && info.PluginID == pluginID {
			notifyIDs = append(notifyIDs, info.AppID)
		}
		rt.svc.UnregisterPlugin(pluginID)
	}
	m.dropPluginViews(pluginID)
	for _, id := range notifyIDs {
		m.notifyApp(id)
	}
}

// LookupApp returns the currently registered plugin/upstream for appID. It is
// an internal hook for server-side semantic clients; it never exposes app
// metadata through webapp.v1/admin.
func (m *Manager) LookupApp(appID string) (pluginID, upstreamURL string, ok bool) {
	m.mu.Lock()
	rt := m.apps[appID]
	m.mu.Unlock()
	if rt == nil {
		return "", "", false
	}
	info, upstream, found := rt.svc.LookupApp()
	if !found {
		return "", "", false
	}
	return info.PluginID, upstream.String(), true
}

// SetAppObserver installs an optional callback invoked outside Manager locks
// after an app registers/unregisters (including plugin-cleanup removals). The
// callback receives only the app ID; call LookupApp to read current state.
func (m *Manager) SetAppObserver(fn func(appID string)) {
	m.mu.Lock()
	m.observer = fn
	m.mu.Unlock()
}

func (m *Manager) notifyApp(appID string) {
	m.mu.Lock()
	fn := m.observer
	m.mu.Unlock()
	if fn != nil {
		fn(appID)
	}
}

func (m *Manager) dropAppViews(appID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, v := range m.views {
		if v.appID == appID {
			delete(m.views, id)
		}
	}
}

func (m *Manager) dropPluginViews(pluginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, v := range m.views {
		if rt := m.apps[v.appID]; rt != nil && (rt.binding.PluginID == pluginID || rt.binding.AppID == pluginID) {
			delete(m.views, id)
		}
	}
}

// List aggregates registered apps across all bindings, sorted by appId. It
// returns no entry for a configured but not-yet-registered app.
func (m *Manager) List(deviceID string) (ListResult, error) {
	m.mu.Lock()
	runtimes := make([]*appRuntime, 0, len(m.apps))
	for _, rt := range m.apps {
		runtimes = append(runtimes, rt)
	}
	m.mu.Unlock()
	var all []AppInfo
	for _, rt := range runtimes {
		res, err := rt.svc.List(deviceID)
		if err != nil {
			return ListResult{}, err
		}
		all = append(all, res.Apps...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].AppID < all[j].AppID })
	return ListResult{Apps: all}, nil
}

// Open routes to the app's service and records the global view->app binding.
func (m *Manager) Open(deviceID, appID string) (OpenResult, error) {
	m.mu.Lock()
	rt := m.apps[appID]
	m.mu.Unlock()
	if rt == nil {
		return OpenResult{}, protocol.NewError("webapp.app_not_found", "app not found", false)
	}
	res, err := rt.svc.Open(deviceID, appID)
	if err != nil {
		return OpenResult{}, err
	}
	m.mu.Lock()
	m.views[res.ViewID] = managerView{appID: appID, deviceID: deviceID}
	m.mu.Unlock()
	return res, nil
}

// Renew routes by the global view id.
func (m *Manager) Renew(deviceID, viewID string) (OpenResult, error) {
	m.mu.Lock()
	v, ok := m.views[viewID]
	rt := m.apps[v.appID]
	m.mu.Unlock()
	if !ok || rt == nil {
		return OpenResult{}, protocol.NewError("webapp.view_not_found", "web app view not found", false)
	}
	return rt.svc.Renew(deviceID, viewID)
}

// Close routes by the global view id and removes matching routing entries.
func (m *Manager) Close(deviceID, viewID string) (CloseResult, error) {
	m.mu.Lock()
	v, ok := m.views[viewID]
	rt := m.apps[v.appID]
	m.mu.Unlock()
	if !ok || rt == nil {
		return CloseResult{}, protocol.NewError("webapp.view_not_found", "web app view not found", false)
	}
	res, err := rt.svc.Close(deviceID, viewID)
	if err == nil && v.deviceID == deviceID {
		m.mu.Lock()
		delete(m.views, viewID)
		m.mu.Unlock()
	}
	return res, err
}

// RevokeDevice invalidates every view/session for a revoked device across all
// apps and drops its routing entries.
func (m *Manager) RevokeDevice(deviceID string) {
	if deviceID == "" {
		return
	}
	m.mu.Lock()
	runtimes := make([]*appRuntime, 0, len(m.apps))
	for _, rt := range m.apps {
		runtimes = append(runtimes, rt)
	}
	for id, v := range m.views {
		if v.deviceID == deviceID {
			delete(m.views, id)
		}
	}
	m.mu.Unlock()
	for _, rt := range runtimes {
		rt.svc.RevokeDevice(deviceID)
	}
}
