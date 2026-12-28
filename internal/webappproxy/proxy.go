package webappproxy

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
)

const (
	// DefaultCookieName is only a POC default; production should choose an
	// application-specific cookie name on a dedicated app origin.
	DefaultCookieName   = "platform_webapp"
	maxHeaderTokenBytes = 4096
)

// Config describes one POC proxy for one app/view binding. It is intentionally
// single-app/single-view: the real gateway resolves app/view from a server-side
// registration and validates the same claims before proxying.
type Config struct {
	// Upstream must be a loopback HTTP URL with an explicit port and no path.
	// HTTPS upstreams are not accepted by this POC.
	Upstream *url.URL
	// Tokens validates the view-scoped bearer value. Required.
	Tokens TokenValidator
	// AppID, ViewID and Audience are the expected token binding. Required.
	AppID    string
	ViewID   string
	Audience string
	// WorkspaceID is optional; when set, the token must carry exactly it.
	WorkspaceID string
	// AllowedOrigin is the public app origin used for Origin checks and, unless
	// PublicOrigin is set, for rewriting absolute same-app redirects. Required.
	AllowedOrigin string
	// PublicOrigin overrides the scheme/host used to rewrite absolute redirects
	// that point at the upstream. Defaults to AllowedOrigin.
	PublicOrigin string
	// Prefix is an optional path prefix to strip before forwarding, for example
	// "/apps/code-server/view-1". Empty or "/" means the upstream root.
	Prefix string
	// TokenCookieName enables cookie-based authentication in addition to
	// Authorization: Bearer. The named cookie is always stripped before proxying.
	TokenCookieName string
	// Transport optionally overrides the upstream HTTP transport. The default
	// transport never uses environment proxies and disables automatic
	// compression that would interfere with streaming.
	Transport http.RoundTripper
}

// NewHandler validates cfg and returns an http.Handler. It is a POC gateway:
// it authenticates one view token, strips platform credentials, enforces the
// configured app Origin on unsafe/WebSocket requests, rewrites the optional
// path prefix, and reverse-proxies HTTP and WebSocket traffic to a loopback
// upstream. It does not register plugins, issue/revoke tokens, serve bootstrap
// pages, set cookies, or implement workspace/role policy.
func NewHandler(cfg Config) (http.Handler, error) {
	if cfg.Tokens == nil {
		return nil, errors.New("webappproxy: token validator is required")
	}
	if cfg.AppID == "" || cfg.ViewID == "" || cfg.Audience == "" {
		return nil, errors.New("webappproxy: app, view and audience are required")
	}
	if cfg.Upstream == nil {
		return nil, errors.New("webappproxy: upstream is required")
	}
	if err := validateLoopbackUpstream(cfg.Upstream); err != nil {
		return nil, err
	}
	allowedOrigin, err := normalizeOrigin(cfg.AllowedOrigin, "allowed origin")
	if err != nil {
		return nil, err
	}
	publicOrigin := allowedOrigin
	if cfg.PublicOrigin != "" {
		publicOrigin, err = normalizeOrigin(cfg.PublicOrigin, "public origin")
		if err != nil {
			return nil, err
		}
	}
	prefix, err := normalizePrefix(cfg.Prefix)
	if err != nil {
		return nil, err
	}
	if cfg.TokenCookieName != "" && !validCookieName(cfg.TokenCookieName) {
		return nil, errors.New("webappproxy: invalid token cookie name")
	}
	if len(cfg.AppID) > maxClaimLength || len(cfg.ViewID) > maxClaimLength || len(cfg.Audience) > maxClaimLength {
		return nil, errors.New("webappproxy: binding value is too large")
	}

	h := &handler{
		upstream:      cfg.Upstream,
		tokens:        cfg.Tokens,
		appID:         cfg.AppID,
		viewID:        cfg.ViewID,
		audience:      cfg.Audience,
		workspaceID:   cfg.WorkspaceID,
		allowedOrigin: allowedOrigin,
		publicOrigin:  publicOrigin,
		prefix:        prefix,
		cookieName:    cfg.TokenCookieName,
	}
	expected := Expected{AppID: cfg.AppID, ViewID: cfg.ViewID, Audience: cfg.Audience, WorkspaceID: cfg.WorkspaceID}
	h.expected = expected

	transport := cfg.Transport
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			tr := base.Clone()
			tr.Proxy = nil
			tr.DisableCompression = true
			transport = tr
		} else {
			transport = &http.Transport{Proxy: nil, DisableCompression: true}
		}
	}

	rp := &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		ModifyResponse: h.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			// Never echo upstream errors; they can contain host paths or
			// request data. Request logs are intentionally left to the caller,
			// which must redact tokens.
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
		Transport:     transport,
		FlushInterval: -1,
	}
	h.proxy = rp
	return h, nil
}

func validateLoopbackUpstream(u *url.URL) error {
	if u == nil {
		return errors.New("webappproxy: upstream is required")
	}
	if u.Scheme != "http" {
		return errors.New("webappproxy: POC upstream must use http on loopback (no TLS upstream)")
	}
	if u.User != nil {
		return errors.New("webappproxy: upstream must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("webappproxy: upstream must not contain query or fragment")
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("webappproxy: upstream must be a base loopback URL without a path")
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" || port == "" {
		return errors.New("webappproxy: upstream must include a loopback host and explicit port")
	}
	if !isLoopbackHost(host) {
		return errors.New("webappproxy: upstream must listen on loopback (127.0.0.0/8, ::1 or localhost)")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func normalizeOrigin(raw, label string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("webappproxy: %s is required", label)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("webappproxy: invalid %s", label)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("webappproxy: %s must use http or https", label)
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("webappproxy: %s must be scheme://host[:port]", label)
	}
	return u.Scheme + "://" + u.Host, nil
}

func normalizePrefix(raw string) (string, error) {
	if raw == "" || raw == "/" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "?#\x00\r\n") || strings.Contains(raw, "//") {
		return "", errors.New("webappproxy: prefix must be an absolute path without query/fragment")
	}
	clean := path.Clean(raw)
	if clean != strings.TrimSuffix(raw, "/") || clean == "/" {
		return "", errors.New("webappproxy: prefix must be a clean path")
	}
	return clean, nil
}

func validCookieName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == '.':
		default:
			return false
		}
		if i == 0 && (r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

type handler struct {
	upstream      *url.URL
	tokens        TokenValidator
	appID         string
	viewID        string
	audience      string
	workspaceID   string
	allowedOrigin string
	publicOrigin  string
	prefix        string
	cookieName    string
	expected      Expected
	proxy         *httputil.ReverseProxy
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect || r.Method == http.MethodTrace {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.hasPrefix(r.URL.Path) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !h.originAllowed(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	token, _, ok := h.requestToken(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	claims, err := h.tokens.Validate(token, h.expected)
	if err != nil || !claimsMatch(claims, h.expected) {
		// Do not distinguish malformed/expired/mismatched tokens to callers.
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	h.proxy.ServeHTTP(w, r)
}

func (h *handler) hasPrefix(urlPath string) bool {
	if h.prefix == "" {
		return true
	}
	return urlPath == h.prefix || strings.HasPrefix(urlPath, h.prefix+"/")
}

func (h *handler) upstreamPath(urlPath string) string {
	if h.prefix == "" {
		return urlPath
	}
	trimmed := strings.TrimPrefix(urlPath, h.prefix)
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

func (h *handler) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin != "" {
		return origin == h.allowedOrigin
	}
	// Safe top-level navigation/GETs do not carry Origin. State-changing requests
	// and WebSocket upgrades must carry exactly the configured app Origin.
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return !isUpgrade(r)
	}
	return false
}

func isUpgrade(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	return headerHasToken(r.Header.Values("Connection"), "upgrade")
}

func headerHasToken(values []string, want string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

func (h *handler) requestToken(r *http.Request) (string, bool, bool) {
	if h.cookieName != "" {
		if c, err := r.Cookie(h.cookieName); err == nil && c.Value != "" {
			if len(c.Value) > maxHeaderTokenBytes {
				return "", true, false
			}
			return c.Value, true, true
		}
	}
	auth := r.Header.Get("Authorization")
	if len(auth) > len("Bearer ")+maxHeaderTokenBytes {
		return "", false, false
	}
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") && strings.TrimSpace(parts[1]) != "" {
		return strings.TrimSpace(parts[1]), false, true
	}
	return "", false, false
}

func claimsMatch(claims Claims, expected Expected) bool {
	if claims.AppID != expected.AppID || claims.ViewID != expected.ViewID || claims.Audience != expected.Audience {
		return false
	}
	if expected.WorkspaceID != "" && claims.WorkspaceID != expected.WorkspaceID {
		return false
	}
	return true
}

func (h *handler) rewrite(pr *httputil.ProxyRequest) {
	pr.SetURL(h.upstream)
	pr.Out.URL.Path = h.upstreamPath(pr.In.URL.Path)
	pr.Out.URL.RawPath = ""
	pr.Out.Host = h.upstream.Host

	// Do not let clients spoof forwarding metadata. The upstream app is on
	// loopback and is not trusted to receive platform credentials.
	for _, name := range []string{
		"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port",
		"X-Real-IP", "Forwarded",
	} {
		pr.Out.Header.Del(name)
	}

	hadCookieToken := false
	if h.cookieName != "" {
		if c, err := pr.In.Cookie(h.cookieName); err == nil && c.Value != "" {
			hadCookieToken = true
		}
		stripCookie(pr.Out, h.cookieName)
	}
	token, _, _ := h.requestToken(pr.In)
	if auth := pr.Out.Header.Get("Authorization"); auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			// A platform bearer token is never an upstream credential. If the
			// platform token was supplied by cookie, an unrelated app Bearer
			// (for example an upstream Basic/Bearer auth) may be preserved.
			if !hadCookieToken || (token != "" && strings.TrimSpace(parts[1]) == token) {
				pr.Out.Header.Del("Authorization")
			}
		}
	}
}

// stripCookie removes every cookie with the given name while preserving other
// app cookies. It is used for the platform view cookie only.
func stripCookie(req *http.Request, name string) {
	cookies := req.Cookies()
	if len(cookies) == 0 {
		return
	}
	kept := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.Name == name {
			continue
		}
		kept = append(kept, c.String())
	}
	if len(kept) == 0 {
		req.Header.Del("Cookie")
		return
	}
	req.Header.Set("Cookie", strings.Join(kept, "; "))
}

func (h *handler) modifyResponse(resp *http.Response) error {
	// The upstream app owns its CSP (code-server/DSH need their own policies).
	// The gateway adds only response hardening that cannot weaken the app's
	// policy; it does not install the PWA's static CSP here.
	resp.Header.Set("X-Content-Type-Options", "nosniff")
	resp.Header.Set("Referrer-Policy", "no-referrer")

	if loc := resp.Header.Get("Location"); loc != "" {
		resp.Header.Set("Location", h.rewriteLocation(loc))
	}
	h.rewriteResponseCookies(resp.Header)
	return nil
}

func (h *handler) rewriteLocation(loc string) string {
	if strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") {
		return h.prefix + loc
	}
	u, err := url.Parse(loc)
	if err != nil || !u.IsAbs() {
		return loc
	}
	if u.Scheme != h.upstream.Scheme || u.Host != h.upstream.Host {
		return loc
	}
	public, err := url.Parse(h.publicOrigin)
	if err != nil {
		return loc
	}
	u.Scheme = public.Scheme
	u.Host = public.Host
	if h.prefix != "" {
		u.Path = h.prefix + u.Path
	}
	return u.String()
}

func (h *handler) rewriteResponseCookies(header http.Header) {
	values := header.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	kept := make([]string, 0, len(values))
	for _, raw := range values {
		c, err := http.ParseSetCookie(raw)
		if err != nil {
			// Do not pass unparsed cookies to the browser; they could carry
			// arbitrary attributes/domains from the upstream.
			continue
		}
		if h.cookieName != "" && c.Name == h.cookieName {
			continue
		}
		// Loopback upstreams have no meaningful public Domain; make cookies
		// host-only on the application origin.
		c.Domain = ""
		if h.prefix != "" {
			switch {
			case c.Path == "" || c.Path == "/":
				c.Path = h.prefix + "/"
			case c.Path == h.prefix || strings.HasPrefix(c.Path, h.prefix+"/"):
				// Already scoped; leave it.
			case strings.HasPrefix(c.Path, "/"):
				c.Path = h.prefix + c.Path
			}
		}
		kept = append(kept, c.String())
	}
	header.Del("Set-Cookie")
	for _, value := range kept {
		header.Add("Set-Cookie", value)
	}
}
