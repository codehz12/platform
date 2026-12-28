// Package dshproxy runs the loopback authentication/translation proxy owned by
// the built-in DSH plugin. It never touches platform cookies or client auth;
// it only injects the plugin-held DSH credential and rewrites the DSH
// Host/Origin fence between the platform gateway and the DSH Web process.
package dshproxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Upstream is the narrow surface of the DSH process/adapter needed here.
type Upstream interface {
	Ready() bool
	UpstreamURL() *url.URL
	CookieHeader() string
	UpdateCookies(resp *http.Response)
}

// Server is the plugin-owned loopback reverse proxy.
type Server struct {
	upstream Upstream
	log      *slog.Logger

	mu        sync.Mutex
	listener  net.Listener
	http      *http.Server
	started   bool
	closed    bool
	done      chan struct{}
	closeOnce sync.Once
}

// New constructs a stopped proxy; it does not bind until Start.
func New(upstream Upstream, logger *slog.Logger) (*Server, error) {
	if upstream == nil {
		return nil, errors.New("dshproxy: upstream is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{upstream: upstream, log: logger, done: make(chan struct{})}, nil
}

// Start binds an ephemeral loopback port and serves HTTP/WebSocket requests.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed || s.started {
		s.mu.Unlock()
		return errors.New("dshproxy: server already started or closed")
	}
	s.mu.Unlock()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return errors.New("dshproxy: server closed")
	}
	s.listener = ln
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	srv := s.http
	s.started = true
	s.mu.Unlock()
	go func() {
		_ = srv.Serve(ln)
		s.closeOnce.Do(func() { close(s.done) })
	}()
	return nil
}

// URL returns the loopback proxy origin (no trailing slash), or "" before Start.
func (s *Server) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return "http://" + s.listener.Addr().String()
}

// Shutdown stops the listener and HTTP server. It never touches the DSH process.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	srv := s.http
	ln := s.listener
	s.mu.Unlock()
	if srv != nil {
		_ = srv.Shutdown(ctx)
	}
	if ln != nil {
		_ = ln.Close()
		select {
		case <-s.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// ServeHTTP proxies one request/WebSocket to the current DSH upstream. Only
// loopback client addresses are accepted (the listener is loopback-only; this
// is defense in depth for misconfigured forwarding).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemote(r.RemoteAddr) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect || r.Method == http.MethodTrace {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	upstream := s.upstream.UpstreamURL()
	if upstream == nil || !s.upstream.Ready() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	upstreamOrigin := upstream.Scheme + "://" + upstream.Host
	public := &url.URL{Scheme: "http", Host: r.Host}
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
			if jar := s.upstream.CookieHeader(); jar != "" {
				pr.Out.Header.Set("Cookie", jar)
			}
			if pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", upstreamOrigin)
			}
			pr.Out.Header.Set("Sec-Fetch-Site", "same-origin")
			pr.Out.Header.Del("Referer")
		},
		ModifyResponse: func(resp *http.Response) error {
			s.upstream.UpdateCookies(resp)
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
			if loc := resp.Header.Get("Location"); loc != "" {
				resp.Header.Set("Location", rewriteUpstreamLocation(loc, upstream, public))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
		Transport:     newTransport(),
		FlushInterval: -1,
	}
	rp.ServeHTTP(w, r)
}

func newTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		tr := base.Clone()
		tr.Proxy = nil
		tr.DisableCompression = true
		return tr
	}
	return &http.Transport{Proxy: nil, DisableCompression: true}
}

func rewriteUpstreamLocation(loc string, upstream, public *url.URL) string {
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

func isLoopbackRemote(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
