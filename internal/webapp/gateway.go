package webapp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// bootstrapHTML is the platform-owned app-origin bootstrap page. It contains
// no token, cookie, device key, DSH script, or external resource. The two
// placeholders are replaced per request with a nonce and the configured PWA
// origin (JSON-escaped).
const bootstrapHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Web 应用</title>
<style>body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;margin:0;padding:2rem;background:#111827;color:#e5e7eb}main{max-width:32rem;margin:4rem auto}p{color:#9ca3af}</style>
</head><body><main><h1>Web 应用</h1><p id="status">正在准备会话…</p></main>
<script nonce="__NONCE__">
(function () {
  "use strict";
  var pwaOrigin = __PWA_ORIGIN__;
  var status = document.getElementById("status");
  function postReady() {
    try { window.parent.postMessage({type: "platform.webapp.ready"}, pwaOrigin); } catch (e) {}
  }
  window.addEventListener("message", function (event) {
    if (event.origin !== pwaOrigin || event.source !== window.parent) return;
    var data = event.data;
    if (!data || data.type !== "platform.webapp.token" || typeof data.token !== "string" || data.token.length < 1 || data.token.length > 4096) return;
    var token = data.token;
    fetch("/__platform/session", {
      method: "POST",
      credentials: "same-origin",
      cache: "no-store",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({token: token})
    }).then(function (response) {
      if (response.status === 204) { window.location.replace("/"); return; }
      throw new Error("session");
    }).catch(function () {
      if (status) status.textContent = "会话已过期，请重新打开";
    });
  });
  postReady();
})();
</script></body></html>`

// ServeHTTP implements the app-origin gateway routes and reverse proxy.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodConnect || r.Method == http.MethodTrace {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.hostAllowed(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !s.originAllowed(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case BootstrapPath:
		s.serveBootstrap(w, r)
	case SessionPath:
		s.serveSession(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/__platform/") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		s.serveProxy(w, r)
	}
}

func (s *Service) hostAllowed(r *http.Request) bool {
	if r.Host == "" {
		return false
	}
	return strings.EqualFold(r.Host, s.origin.Host)
}

func (s *Service) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin != "" && origin != s.originStr {
		return false
	}
	if origin == "" {
		// State-changing browser requests and WebSocket upgrades must carry the
		// exact application Origin. Safe navigations/GETs may omit it.
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			if r.Method != http.MethodGet || !isUpgrade(r) {
				return true
			}
		}
		return false
	}
	return true
}

func isUpgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" && strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

func (s *Service) serveBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.rootTarget(); !ok {
		http.NotFound(w, r)
		return
	}
	nonce := randomToken(16)
	pwaJSON, _ := json.Marshal(s.pwaStr)
	html := strings.ReplaceAll(bootstrapHTML, "__NONCE__", nonce)
	html = strings.ReplaceAll(html, "__PWA_ORIGIN__", string(pwaJSON))
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'unsafe-inline'; frame-ancestors "+s.pwaStr+"; base-uri 'none'; form-action 'none'; connect-src 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = io.WriteString(w, html)
}

func (s *Service) serveSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.rootTarget(); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("Origin") != s.originStr {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var body struct {
		Token string `json:"token"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || strings.TrimSpace(body.Token) == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	raw, err := s.ConsumeBootstrap(body.Token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    raw,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(SessionTTL / time.Second),
	})
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) serveProxy(w http.ResponseWriter, r *http.Request) {
	app, ok := s.rootTarget()
	if !ok {
		http.NotFound(w, r)
		return
	}
	cookie, err := r.Cookie(CookieName)
	if err != nil || cookie.Value == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	okSession, err := s.ValidateSession(cookie.Value)
	if err != nil || !okSession {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	upstream := app.upstream
	upstreamOrigin := upstream.Scheme + "://" + upstream.Host
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.URL.Path = pr.In.URL.Path
			pr.Out.URL.RawPath = pr.In.URL.RawPath
			pr.Out.Host = upstream.Host
			for _, name := range []string{
				"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Real-IP", "Forwarded",
			} {
				pr.Out.Header.Del(name)
			}
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			if pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", upstreamOrigin)
			}
			pr.Out.Header.Set("Sec-Fetch-Site", "same-origin")
			pr.Out.Header.Del("Referer")
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			for _, name := range []string{
				"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials",
				"Access-Control-Allow-Headers", "Access-Control-Allow-Methods",
				"Access-Control-Expose-Headers", "Access-Control-Max-Age",
			} {
				resp.Header.Del(name)
			}
			resp.Header.Set("X-Content-Type-Options", "nosniff")
			resp.Header.Set("Referrer-Policy", "no-referrer")
			resp.Header.Set("Content-Security-Policy", mergeFrameAncestors(resp.Header.Get("Content-Security-Policy"), s.pwaStr))
			if loc := resp.Header.Get("Location"); loc != "" {
				resp.Header.Set("Location", rewriteUpstreamLocation(loc, upstream, s.origin))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
		Transport:     s.transport,
		FlushInterval: -1,
	}
	rp.ServeHTTP(w, r)
}

func newUpstreamTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		tr := base.Clone()
		tr.Proxy = nil
		tr.DisableCompression = true
		return tr
	}
	return &http.Transport{Proxy: nil, DisableCompression: true}
}

// mergeFrameAncestors keeps every upstream CSP directive (worker-src,
// connect-src, script-src, ...), removes any upstream frame-ancestors, and
// appends the platform PWA origin as the only allowed ancestor. If upstream
// had no CSP, the result contains only frame-ancestors.
func mergeFrameAncestors(csp, pwaOrigin string) string {
	directives := make([]string, 0, 8)
	trimmed := strings.TrimSpace(csp)
	if trimmed != "" {
		for _, part := range strings.Split(trimmed, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			fields := strings.Fields(part)
			if len(fields) > 0 && strings.EqualFold(fields[0], "frame-ancestors") {
				continue
			}
			directives = append(directives, part)
		}
	}
	directives = append(directives, "frame-ancestors "+pwaOrigin)
	return strings.Join(directives, "; ")
}

func rewriteUpstreamLocation(loc string, upstream *url.URL, public *url.URL) string {
	u, err := url.Parse(loc)
	if err != nil || !u.IsAbs() {
		return loc
	}
	if u.Scheme != upstream.Scheme || u.Host != upstream.Host {
		return loc
	}
	u.Scheme = public.Scheme
	u.Host = public.Host
	return u.String()
}
