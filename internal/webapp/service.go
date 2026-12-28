// Package webapp implements the platform Web application registry, the
// webapp.v1 view/session service, and its loopback public gateway. The
// gateway authenticates the browser with platform_webapp sessions and proxies
// to a registered loopback upstream; application credentials (for example DSH
// cookies) stay owned by the registerng plugin's own loopback proxy.
package webapp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"platform/pkg/protocol"
)

const (
	// Capability is the platform-reserved capability implemented by Service.
	Capability = "webapp.v1"
	// AppIDDSH is the built-in DSH app id; the service itself is generic.
	AppIDDSH = "dsh"
	// CookieName is the browser-facing app-origin gateway session cookie.
	CookieName = "platform_webapp"
	// BootstrapPath and SessionPath are platform-owned app-origin routes.
	BootstrapPath = "/__platform/bootstrap"
	SessionPath   = "/__platform/session"
	// BootstrapTTL is the one-time token lifetime.
	BootstrapTTL = 15 * time.Minute
	// SessionTTL is the absolute gateway/browser session lifetime.
	SessionTTL = 12 * time.Hour
)

// AppRegistration is the metadata a trusted plugin registers for one Web
// application. UpstreamURL is the plugin's own loopback auth proxy, never the
// application's raw port and never a credential.
type AppRegistration struct {
	AppID       string
	Name        string
	PluginID    string
	UpstreamURL string
}

// Options configures the webapp service/gateway.
type Options struct {
	PWAOrigin string
	Origin    string
	Listen    string
	Now       func() time.Time
	Logger    *slog.Logger
	// WrapListener optionally wraps the accepted loopback listener (used by
	// platformd for per-app traffic accounting). It must preserve net.Listener.
	WrapListener func(net.Listener) net.Listener
}

// registeredApp is one validated app and its immutable loopback upstream.
type registeredApp struct {
	info     AppRegistration
	upstream *url.URL
}

var appIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// AppInfo is one webapp.v1/list entry. WorkspaceID is intentionally omitted in
// this slice (DSH is not workspace-isolated).
type AppInfo struct {
	AppID    string `json:"appId"`
	Name     string `json:"name"`
	PluginID string `json:"pluginId"`
	State    string `json:"state"`
}

// ListResult is the webapp.v1/list result.
type ListResult struct {
	Apps []AppInfo `json:"apps"`
}

// OpenResult is the webapp.v1/open and renew result.
type OpenResult struct {
	ViewID        string `json:"viewId"`
	AppID         string `json:"appId"`
	Origin        string `json:"origin"`
	BootstrapPath string `json:"bootstrapPath"`
	AppPath       string `json:"appPath"`
	Audience      string `json:"audience"`
	Token         string `json:"token"`
	ExpiresAtMs   int64  `json:"expiresAtMs"`
}

// CloseResult is the webapp.v1/close result.
type CloseResult struct {
	Closed bool `json:"closed"`
}

type viewRecord struct {
	id        string
	deviceID  string
	appID     string
	expiresAt time.Time
}

type tokenRecord struct {
	viewID    string
	deviceID  string
	appID     string
	audience  string
	expiresAt time.Time
}

type sessionRecord struct {
	raw       string
	viewID    string
	deviceID  string
	appID     string
	expiresAt time.Time
}

// Service implements webapp.v1 and the app-origin gateway.
type Service struct {
	opts      Options
	log       *slog.Logger
	origin    *url.URL
	pwa       *url.URL
	originStr string
	pwaStr    string

	mu           sync.Mutex
	views        map[string]*viewRecord
	active       map[string]string // deviceID+"\x00"+appID -> viewID
	tokens       map[[sha256.Size]byte]*tokenRecord
	sessions     map[[sha256.Size]byte]*sessionRecord
	gatewayReady bool
	closed       bool

	listener   net.Listener
	httpServer *http.Server
	serveDone  chan struct{}
	closeCh    chan struct{}
	closeOnce  sync.Once
	transport  http.RoundTripper

	apps      map[string]*registeredApp
	rootAppID string
}

// New validates static options and constructs the service (it does not bind
// the gateway or register apps).
func New(opts Options) (*Service, error) {
	origin, err := parseHTTPSOrigin(opts.Origin)
	if err != nil {
		return nil, errors.New("webapp: invalid origin")
	}
	pwa, err := parseHTTPSOrigin(opts.PWAOrigin)
	if err != nil {
		return nil, errors.New("webapp: invalid pwa origin")
	}
	if !strings.EqualFold(origin.Hostname(), pwa.Hostname()) {
		return nil, errors.New("webapp: origin must use the same hostname as pwa origin")
	}
	if normalizedPort(origin) == normalizedPort(pwa) {
		return nil, errors.New("webapp: origin must differ from pwa origin")
	}
	if err := validateLoopbackListen(opts.Listen); err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Service{
		opts:      opts,
		log:       opts.Logger,
		origin:    origin,
		pwa:       pwa,
		originStr: origin.Scheme + "://" + strings.ToLower(origin.Host),
		pwaStr:    pwa.Scheme + "://" + strings.ToLower(pwa.Host),
		views:     make(map[string]*viewRecord),
		active:    make(map[string]string),
		tokens:    make(map[[sha256.Size]byte]*tokenRecord),
		sessions:  make(map[[sha256.Size]byte]*sessionRecord),
		serveDone: make(chan struct{}),
		closeCh:   make(chan struct{}),
		transport: newUpstreamTransport(),
		apps:      make(map[string]*registeredApp),
	}, nil
}

func parseHTTPSOrigin(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, errors.New("invalid origin")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("invalid origin")
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("invalid origin")
	}
	if p := u.Port(); p != "" {
		port, err := net.LookupPort("tcp", p)
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("invalid origin")
		}
	}
	return u, nil
}

func normalizedPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return "443"
}

func validateLoopbackListen(listen string) error {
	if strings.TrimSpace(listen) == "" {
		return errors.New("webapp: listen address is required")
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil || host == "" || port == "" {
		return errors.New("webapp: listen must be a host:port")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("webapp: listen must bind a loopback address")
	}
	return nil
}

// Start binds the loopback gateway and starts serving. No app is registered
// yet; the service becomes Ready when a plugin registers one.
func (s *Service) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("webapp: service is closed")
	}
	if s.listener != nil {
		s.mu.Unlock()
		return errors.New("webapp: gateway already started")
	}
	s.mu.Unlock()
	ln, err := net.Listen("tcp", s.opts.Listen)
	if err != nil {
		return err
	}
	if s.opts.WrapListener != nil {
		ln = s.opts.WrapListener(ln)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return errors.New("webapp: service is closed")
	}
	s.listener = ln
	s.gatewayReady = true
	s.httpServer = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	srv := s.httpServer
	s.mu.Unlock()
	go func() {
		_ = srv.Serve(ln)
		close(s.serveDone)
	}()
	return nil
}

// Addr returns the bound gateway address (useful in tests), or "" before Start.
func (s *Service) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Origin returns the configured application origin.
func (s *Service) Origin() string { return s.originStr }

// Ready reports gateway-bound + at least one registered app; welcome
// advertises webapp.v1 only while this is true.
func (s *Service) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyLocked()
}

// RegisterApp validates and publishes one application registration. A1 allows
// one root application; a second app id conflicts. Re-registering the same
// app for the same plugin replaces its upstream and revokes old views.
func (s *Service) RegisterApp(pluginID string, reg AppRegistration) error {
	if strings.TrimSpace(pluginID) == "" || strings.TrimSpace(pluginID) != pluginID || strings.ContainsRune(pluginID, 0) {
		return protocol.NewError("webapp.invalid_request", "plugin id is required", false)
	}
	if err := validateAppRegistration(pluginID, reg); err != nil {
		return err
	}
	upstream, err := validateUpstreamURL(reg.UpstreamURL)
	if err != nil {
		return err
	}
	reg.PluginID = pluginID
	reg.Name = strings.TrimSpace(reg.Name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return protocol.NewError("webapp.unavailable", "web application service is closed", true)
	}
	if existing, ok := s.apps[reg.AppID]; ok {
		if existing.info.PluginID != pluginID {
			return protocol.NewError("webapp.app_conflict", "app id is registered by another plugin", false)
		}
		existing.info = reg
		existing.upstream = upstream
		s.revokeAppLocked(reg.AppID)
		return nil
	}
	if s.rootAppID != "" || len(s.apps) != 0 {
		return protocol.NewError("webapp.app_conflict", "only one root web app is supported", false)
	}
	s.apps[reg.AppID] = &registeredApp{info: reg, upstream: upstream}
	s.rootAppID = reg.AppID
	return nil
}

// UnregisterApp removes an app owned by pluginID and revokes every view,
// bootstrap token and gateway session for it. Missing apps are idempotent.
func (s *Service) UnregisterApp(pluginID, appID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.apps[appID]
	if !ok {
		return nil
	}
	if app.info.PluginID != pluginID {
		return protocol.NewError("webapp.app_not_found", "app not found", false)
	}
	s.removeAppLocked(appID)
	return nil
}

// UnregisterPlugin removes every app owned by pluginID. It is the cleanup
// hook used when a plugin stops, crashes or is disabled.
func (s *Service) UnregisterPlugin(pluginID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0)
	for id, app := range s.apps {
		if app.info.PluginID == pluginID {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		s.removeAppLocked(id)
	}
}

func (s *Service) removeAppLocked(appID string) {
	s.revokeAppLocked(appID)
	delete(s.apps, appID)
	if s.rootAppID == appID {
		s.rootAppID = ""
	}
}

// revokeAppLocked removes every view/token/session for appID. Caller holds mu.
func (s *Service) revokeAppLocked(appID string) {
	ids := make([]string, 0)
	for id, view := range s.views {
		if view.appID == appID {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		s.revokeViewLocked(id)
	}
}

func validateAppRegistration(pluginID string, reg AppRegistration) error {
	if !appIDPattern.MatchString(reg.AppID) {
		return protocol.NewError("webapp.invalid_request", "invalid app id", false)
	}
	name := strings.TrimSpace(reg.Name)
	if name == "" || name != reg.Name || len(name) > 128 {
		return protocol.NewError("webapp.invalid_request", "invalid app name", false)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return protocol.NewError("webapp.invalid_request", "invalid app name", false)
		}
	}
	return nil
}

func validateUpstreamURL(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, protocol.NewError("webapp.invalid_request", "invalid upstream url", false)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return nil, protocol.NewError("webapp.invalid_request", "invalid upstream url", false)
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") {
		return nil, protocol.NewError("webapp.invalid_request", "invalid upstream url", false)
	}
	port := u.Port()
	if port == "" {
		return nil, protocol.NewError("webapp.invalid_request", "upstream url requires an explicit port", false)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, protocol.NewError("webapp.invalid_request", "invalid upstream port", false)
	}
	host := u.Hostname()
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, protocol.NewError("webapp.invalid_request", "upstream url must be loopback", false)
		}
	}
	return &url.URL{Scheme: "http", Host: strings.ToLower(u.Host)}, nil
}

// LookupApp returns the currently registered app metadata and loopback
// upstream. It is an internal platform hook (not exposed via webapp.v1 or
// admin) for server-side semantic clients such as dshremote.
func (s *Service) LookupApp() (AppRegistration, *url.URL, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.rootAppID == "" {
		return AppRegistration{}, nil, false
	}
	app := s.apps[s.rootAppID]
	if app == nil {
		return AppRegistration{}, nil, false
	}
	u := *app.upstream
	return app.info, &u, true
}

// rootTarget returns a copy of the single registered root app target.
func (s *Service) rootTarget() (*registeredApp, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.rootAppID == "" {
		return nil, false
	}
	app := s.apps[s.rootAppID]
	if app == nil {
		return nil, false
	}
	return &registeredApp{info: app.info, upstream: &url.URL{Scheme: app.upstream.Scheme, Host: app.upstream.Host}}, true
}

// List returns the registered apps. It does not require admin; every
// authenticated paired device may call it. An empty registry returns [].
func (s *Service) List(deviceID string) (ListResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.apps))
	for id := range s.apps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	state := "unavailable"
	if s.readyLocked() {
		state = "ready"
	}
	apps := make([]AppInfo, 0, len(ids))
	for _, id := range ids {
		app := s.apps[id]
		apps = append(apps, AppInfo{
			AppID:    app.info.AppID,
			Name:     app.info.Name,
			PluginID: app.info.PluginID,
			State:    state,
		})
	}
	return ListResult{Apps: apps}, nil
}

// Open creates/replaces the device/app view and returns a one-time bootstrap
// token. The token is only returned here; only its hash is stored.
func (s *Service) Open(deviceID, appID string) (OpenResult, error) {
	if strings.TrimSpace(deviceID) == "" {
		return OpenResult{}, protocol.NewError("webapp.invalid_request", "device id is required", false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.gatewayReady {
		return OpenResult{}, protocol.NewError("webapp.unavailable", "web application is unavailable", true)
	}
	if _, ok := s.apps[appID]; !ok {
		return OpenResult{}, protocol.NewError("webapp.app_not_found", "app not found", false)
	}
	key := deviceID + "\x00" + appID
	if old := s.active[key]; old != "" {
		s.revokeViewLocked(old)
	}
	now := s.opts.Now()
	viewID := "wa-view-" + randomToken(18)
	view := &viewRecord{id: viewID, deviceID: deviceID, appID: appID, expiresAt: now.Add(SessionTTL)}
	raw, rec := s.newBootstrapLocked(view, now)
	s.views[viewID] = view
	s.active[key] = viewID
	s.tokens[hashToken(raw)] = rec
	return s.openResultLocked(view, raw, rec.expiresAt), nil
}

// Renew issues a new bootstrap token for the same view/session; it never
// extends the view/session 12h absolute limit.
func (s *Service) Renew(deviceID, viewID string) (OpenResult, error) {
	if strings.TrimSpace(deviceID) == "" || strings.TrimSpace(viewID) == "" {
		return OpenResult{}, protocol.NewError("webapp.invalid_request", "device id and view id are required", false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.readyLocked() {
		return OpenResult{}, protocol.NewError("webapp.unavailable", "web application is unavailable", true)
	}
	now := s.opts.Now()
	view := s.views[viewID]
	if view == nil || view.deviceID != deviceID || !now.Before(view.expiresAt) {
		if view != nil && view.deviceID == deviceID && !now.Before(view.expiresAt) {
			s.revokeViewLocked(viewID)
		}
		return OpenResult{}, protocol.NewError("webapp.view_not_found", "web app view not found", false)
	}
	for h, rec := range s.tokens {
		if rec.viewID == viewID {
			delete(s.tokens, h)
		}
	}
	raw, rec := s.newBootstrapLocked(view, now)
	s.tokens[hashToken(raw)] = rec
	return s.openResultLocked(view, raw, rec.expiresAt), nil
}

// Close revokes the caller's view/tokens/session. It is idempotent and never
// reveals whether a view exists for another device.
func (s *Service) Close(deviceID, viewID string) (CloseResult, error) {
	if strings.TrimSpace(deviceID) == "" || strings.TrimSpace(viewID) == "" {
		return CloseResult{}, protocol.NewError("webapp.invalid_request", "device id and view id are required", false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.views[viewID]
	if view != nil && view.deviceID == deviceID {
		s.revokeViewLocked(viewID)
	}
	return CloseResult{Closed: true}, nil
}

// RevokeDevice invalidates all views/tokens/sessions for a revoked device.
func (s *Service) RevokeDevice(deviceID string) {
	if deviceID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0)
	for id, view := range s.views {
		if view.deviceID == deviceID {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		s.revokeViewLocked(id)
	}
}

func (s *Service) newBootstrapLocked(view *viewRecord, now time.Time) (string, *tokenRecord) {
	raw := randomToken(32)
	return raw, &tokenRecord{
		viewID:    view.id,
		deviceID:  view.deviceID,
		appID:     view.appID,
		audience:  s.originStr,
		expiresAt: now.Add(BootstrapTTL),
	}
}

func (s *Service) openResultLocked(view *viewRecord, token string, expiresAt time.Time) OpenResult {
	return OpenResult{
		ViewID:        view.id,
		AppID:         view.appID,
		Origin:        s.originStr,
		BootstrapPath: BootstrapPath,
		AppPath:       "/",
		Audience:      s.originStr,
		Token:         token,
		ExpiresAtMs:   expiresAt.UnixMilli(),
	}
}

func (s *Service) readyLocked() bool {
	return !s.closed && s.gatewayReady && len(s.apps) > 0
}

// revokeViewLocked removes a view, its bootstrap tokens, sessions and active
// mapping. Caller holds s.mu.
func (s *Service) revokeViewLocked(viewID string) {
	view := s.views[viewID]
	if view == nil {
		return
	}
	delete(s.views, viewID)
	key := view.deviceID + "\x00" + view.appID
	if s.active[key] == viewID {
		delete(s.active, key)
	}
	for h, rec := range s.tokens {
		if rec.viewID == viewID {
			delete(s.tokens, h)
		}
	}
	for h, rec := range s.sessions {
		if rec.viewID == viewID {
			delete(s.sessions, h)
		}
	}
}

func (s *Service) revokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.views = make(map[string]*viewRecord)
	s.active = make(map[string]string)
	s.tokens = make(map[[sha256.Size]byte]*tokenRecord)
	s.sessions = make(map[[sha256.Size]byte]*sessionRecord)
}

// ConsumeBootstrap validates and consumes a one-time bootstrap token and
// returns the gateway session cookie value. If a valid session already exists
// for the view (renew), it is reused; otherwise a new one is created.
func (s *Service) ConsumeBootstrap(rawToken string) (string, error) {
	if rawToken == "" || len(rawToken) > 4096 {
		return "", errors.New("unauthorized")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.readyLocked() {
		return "", errors.New("unauthorized")
	}
	now := s.opts.Now()
	h := hashToken(rawToken)
	rec := s.tokens[h]
	if rec == nil {
		return "", errors.New("unauthorized")
	}
	delete(s.tokens, h)
	if !now.Before(rec.expiresAt) {
		return "", errors.New("unauthorized")
	}
	view := s.views[rec.viewID]
	if view == nil || view.deviceID != rec.deviceID || view.appID != rec.appID || !now.Before(view.expiresAt) {
		return "", errors.New("unauthorized")
	}
	for _, sess := range s.sessions {
		if sess.viewID == view.id && now.Before(sess.expiresAt) {
			return sess.raw, nil
		}
	}
	raw := randomToken(32)
	expires := view.expiresAt
	if cap := now.Add(SessionTTL); cap.Before(expires) {
		expires = cap
	}
	s.sessions[hashToken(raw)] = &sessionRecord{
		raw: raw, viewID: view.id, deviceID: view.deviceID, appID: view.appID, expiresAt: expires,
	}
	return raw, nil
}

// ValidateSession resolves a platform_webapp browser cookie to a live session.
func (s *Service) ValidateSession(raw string) (bool, error) {
	if raw == "" || len(raw) > 4096 {
		return false, errors.New("unauthorized")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.readyLocked() {
		return false, errors.New("unauthorized")
	}
	now := s.opts.Now()
	h := hashToken(raw)
	rec := s.sessions[h]
	if rec == nil {
		return false, errors.New("unauthorized")
	}
	if !now.Before(rec.expiresAt) {
		delete(s.sessions, h)
		return false, errors.New("unauthorized")
	}
	view := s.views[rec.viewID]
	if view == nil || view.deviceID != rec.deviceID || view.appID != rec.appID || !now.Before(view.expiresAt) {
		delete(s.sessions, h)
		return false, errors.New("unauthorized")
	}
	return true, nil
}

// Shutdown shuts down the gateway and revokes all in-memory views/tokens/
// sessions. App processes belong to plugins.
func (s *Service) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.gatewayReady = false
	s.views = make(map[string]*viewRecord)
	s.active = make(map[string]string)
	s.tokens = make(map[[sha256.Size]byte]*tokenRecord)
	s.sessions = make(map[[sha256.Size]byte]*sessionRecord)
	ln := s.listener
	srv := s.httpServer
	s.mu.Unlock()
	s.closeOnce.Do(func() { close(s.closeCh) })
	if srv != nil {
		_ = srv.Shutdown(ctx)
	}
	if ln != nil {
		_ = ln.Close()
		select {
		case <-s.serveDone:
		case <-ctx.Done():
		}
	}
	return nil
}

func randomToken(bytes int) string {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failure is fatal for security tokens; panic is caught by
		// the process boundary rather than issuing a predictable credential.
		panic("webapp: secure random unavailable")
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func hashToken(raw string) [sha256.Size]byte { return sha256.Sum256([]byte(raw)) }
