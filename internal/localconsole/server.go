// Package localconsole implements the temporary loopback HTTP console used by
// `platform console` (design/server/admin.md §6). It serves an inline,
// CSP-protected administrator UI on 127.0.0.1:<ephemeral> and owns only the
// one-time bootstrap token and ephemeral browser sessions in memory. Every
// admin operation is forwarded over the local admin.sock to the same
// AdminService used by the local CLI and remote platform.admin.v1.
package localconsole

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"platform/internal/adminrpc"
	"platform/pkg/protocol"
	"platform/pkg/rpc"
)

const (
	// SectionPlugins is the supported --plugins initial/focus section. It only
	// affects the bootstrap URL fragment and the UI focus; it adds no listener,
	// route, or server-side plugin operation.
	SectionPlugins = "plugins"

	cookieName        = "platform_console"
	bootstrapTokenLen = 32 // 256 bits from crypto/rand
	sessionTokenLen   = 32 // 256 bits; hashed at rest in memory
	csrfTokenLen      = 32 // 256 bits; hashed at rest in memory
	nonceLen          = 16 // CSP nonce bytes (128 bits)
	sessionTTL        = 30 * time.Minute
	adminCallTimeout  = 15 * time.Second
	maxSessionBody    = 4 << 10
	maxAdminBody      = 1 << 20
)

// Server is one temporary loopback console instance. It must be created with
// Start and closed with Close. URL exposes the bootstrap URL whose fragment
// contains the one-time token; the token itself is never served in HTML or
// written by this package.
type Server struct {
	adminSocketPath string
	authority       string
	baseURL         string
	bootstrapURL    string

	mu        sync.Mutex
	tokenHash [sha256.Size]byte
	tokenUsed bool
	sessions  map[[sha256.Size]byte]*consoleSession
	closed    bool
	closeDone chan struct{}
	closeErr  error

	ctx        context.Context
	cancel     context.CancelFunc
	httpServer *http.Server
	serveDone  chan struct{}
}

type consoleSession struct {
	csrfHash  [sha256.Size]byte
	expiresAt time.Time
}

// Options configures one temporary console instance. InitialSection is either
// empty or "plugins"; anything else is rejected so a bad CLI fragment cannot
// make the UI focus an arbitrary/untrusted section.
type Options struct {
	InitialSection string
}

// Start binds a fresh loopback-only listener on 127.0.0.1:0, creates a
// one-time 256-bit bootstrap token (only its hash and the URL string are kept
// in memory) and starts serving the console asynchronously.
//
// adminSocketPath is dialed lazily for each /api/admin call; a missing
// admin.sock does not prevent the console from starting, but operations fail
// with a controlled error until the local AdminService is running.
func Start(adminSocketPath string) (*Server, error) {
	return StartWithOptions(adminSocketPath, Options{})
}

// StartWithOptions is Start with an optional initial UI section. The section
// is validated here and encoded as a bootstrap URL fragment parameter; it does
// not change the listener, routes, authentication, CSP, or AdminService path.
func StartWithOptions(adminSocketPath string, opts Options) (*Server, error) {
	if strings.TrimSpace(adminSocketPath) == "" {
		return nil, errors.New("localconsole: admin socket path is required")
	}
	initialSection := strings.TrimSpace(opts.InitialSection)
	if initialSection != "" && initialSection != SectionPlugins {
		return nil, errors.New("localconsole: unsupported initial section")
	}

	rawToken := make([]byte, bootstrapTokenLen)
	if _, err := rand.Read(rawToken); err != nil {
		return nil, errors.New("localconsole: generate bootstrap token")
	}
	token := base64.RawURLEncoding.EncodeToString(rawToken)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("localconsole: listen on loopback")
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 || tcpAddr.IP == nil || !tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		_ = ln.Close()
		return nil, errors.New("localconsole: unexpected loopback listener address")
	}
	authority := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpAddr.Port))
	baseURL := "http://" + authority

	bootstrapURL := baseURL + "/#token=" + token
	if initialSection == SectionPlugins {
		bootstrapURL += "&section=" + SectionPlugins
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		adminSocketPath: adminSocketPath,
		authority:       authority,
		baseURL:         baseURL,
		bootstrapURL:    bootstrapURL,
		tokenHash:       sha256.Sum256([]byte(token)),
		sessions:        make(map[[sha256.Size]byte]*consoleSession),
		closeDone:       make(chan struct{}),
		ctx:             ctx,
		cancel:          cancel,
		serveDone:       make(chan struct{}),
	}
	s.httpServer = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	// From here on no operation can fail; keep the listener cleanup in one
	// place in case a future edit introduces an error path after Serve starts.
	started := false
	defer func() {
		if !started {
			cancel()
			_ = ln.Close()
		}
	}()
	go func() {
		defer close(s.serveDone)
		_ = s.httpServer.Serve(ln)
	}()
	started = true
	return s, nil
}

// URL returns the one-time bootstrap URL (with the token in the fragment).
// Callers should print it once; this package never logs it.
func (s *Server) URL() string {
	if s == nil {
		return ""
	}
	return s.bootstrapURL
}

// Close stops accepting connections and shuts down the HTTP server. Active
// request contexts derive from the server context and are canceled first so
// in-flight admin calls abort; Shutdown waits for handlers within ctx, and the
// listener is force-closed if ctx expires. Close is safe to call more than
// once and concurrently.
func (s *Server) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		select {
		case <-done:
			s.mu.Lock()
			err := s.closeErr
			s.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
	err := s.httpServer.Shutdown(ctx)
	if err != nil {
		_ = s.httpServer.Close()
	}
	select {
	case <-s.serveDone:
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		}
	}

	s.mu.Lock()
	for key := range s.sessions {
		delete(s.sessions, key)
	}
	s.tokenUsed = true
	s.tokenHash = [sha256.Size]byte{}
	s.closeErr = err
	close(s.closeDone)
	s.mu.Unlock()
	return err
}

// apiError is the stable error envelope returned by the console API.
type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorResponse struct {
	OK    bool     `json:"ok"`
	Error apiError `json:"error"`
}

type successResponse struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{OK: false, Error: apiError{Code: code, Message: message}})
}

func writeAPIErrorForRequest(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeAPIError(w, status, code, message)
		return
	}
	http.Error(w, message, status)
}

func newNonce() (string, error) {
	buf := make([]byte, nonceLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func setSecurityHeaders(w http.ResponseWriter, nonce string) {
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+"'; "+
			"connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
}

// serveHTTP is the single HTTP entry point. Host and optional Origin are
// validated before any route or body is processed; no CORS headers are ever
// emitted.
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	setSecurityHeaders(w, nonce)

	if r.Host != s.authority {
		writeAPIErrorForRequest(w, r, http.StatusForbidden, "permission.denied", "invalid host")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.baseURL {
		writeAPIErrorForRequest(w, r, http.StatusForbidden, "permission.denied", "invalid origin")
		return
	}

	switch r.URL.Path {
	case "/":
		s.handleRoot(w, r, nonce)
	case "/api/session":
		s.handleSession(w, r)
	case "/api/admin":
		s.handleAdmin(w, r)
	default:
		writeAPIErrorForRequest(w, r, http.StatusNotFound, "console.not_found", "not found")
	}
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request, nonce string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIErrorForRequest(w, r, http.StatusMethodNotAllowed, "console.method_not_allowed", "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, strings.ReplaceAll(consoleHTML, "{{NONCE}}", nonce))
}

// decodeJSONBody decodes exactly one JSON object with a bounded body and no
// trailing JSON values. Unknown fields are rejected by the caller's struct
// tags only when the caller opts in via DisallowUnknownFields.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "console.method_not_allowed", "method not allowed")
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSONBody(w, r, &body, maxSessionBody); err != nil {
		writeAPIError(w, http.StatusBadRequest, "console.invalid_request", "invalid session request")
		return
	}
	if !s.consumeBootstrapToken(body.Token) {
		writeAPIError(w, http.StatusUnauthorized, "console.invalid_token", "invalid or expired bootstrap token")
		return
	}
	cookieValue, csrfToken, err := s.createSession()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "unavailable", "console session creation failed")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    cookieValue,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, struct {
		CSRFToken string `json:"csrfToken"`
	}{CSRFToken: csrfToken})
}

func (s *Server) consumeBootstrapToken(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.tokenUsed || token == "" {
		return false
	}
	hash := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(hash[:], s.tokenHash[:]) != 1 {
		return false
	}
	s.tokenUsed = true
	s.tokenHash = [sha256.Size]byte{}
	return true
}

func randomToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *Server) createSession() (cookieValue, csrfToken string, err error) {
	cookieValue, err = randomToken(sessionTokenLen)
	if err != nil {
		return "", "", err
	}
	csrfToken, err = randomToken(csrfTokenLen)
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	cookieKey := sha256.Sum256([]byte(cookieValue))
	entry := &consoleSession{
		csrfHash:  sha256.Sum256([]byte(csrfToken)),
		expiresAt: now.Add(sessionTTL),
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", "", errors.New("console is closed")
	}
	for key, sess := range s.sessions {
		if now.After(sess.expiresAt) {
			delete(s.sessions, key)
		}
	}
	s.sessions[cookieKey] = entry
	s.mu.Unlock()
	return cookieValue, csrfToken, nil
}

// authorizeRequest verifies the session cookie and constant-time CSRF token.
// It performs cleanup for expired entries and never exposes secret values.
func (s *Server) authorizeRequest(r *http.Request) bool {
	cookie, err := r.Cookie(cookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	csrfHeader := r.Header.Get("X-CSRF-Token")
	if csrfHeader == "" {
		return false
	}
	key := sha256.Sum256([]byte(cookie.Value))
	csrfHash := sha256.Sum256([]byte(csrfHeader))
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[key]
	if !ok {
		return false
	}
	if now.After(sess.expiresAt) {
		delete(s.sessions, key)
		return false
	}
	return subtle.ConstantTimeCompare(csrfHash[:], sess.csrfHash[:]) == 1
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, http.StatusMethodNotAllowed, "console.method_not_allowed", "method not allowed")
		return
	}
	if !s.authorizeRequest(r) {
		writeAPIError(w, http.StatusForbidden, "permission.denied", "valid console session and CSRF token are required")
		return
	}
	var body struct {
		Op     string          `json:"op"`
		Params json.RawMessage `json:"params"`
	}
	if err := decodeJSONBody(w, r, &body, maxAdminBody); err != nil {
		writeAPIError(w, http.StatusBadRequest, "console.invalid_request", "invalid admin request")
		return
	}
	if strings.TrimSpace(body.Op) == "" {
		writeAPIError(w, http.StatusBadRequest, "admin.invalid_request", "op is required")
		return
	}

	callCtx, cancel := context.WithTimeout(r.Context(), adminCallTimeout)
	defer cancel()
	client := adminrpc.NewClient(s.adminSocketPath)
	defer func() { _ = client.Close() }()
	var params any
	if len(body.Params) > 0 {
		params = body.Params
	}
	raw, err := client.AdminCall(callCtx, body.Op, params)
	if err != nil {
		code, message := s.adminErrorInfo(err)
		writeAPIError(w, adminErrorStatus(code), code, message)
		return
	}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if !json.Valid(raw) {
		writeAPIError(w, http.StatusBadGateway, "unavailable", "admin service returned an invalid result")
		return
	}
	writeJSON(w, http.StatusOK, successResponse{OK: true, Result: raw})
}

func (s *Server) adminErrorInfo(err error) (code, message string) {
	var re *rpc.Error
	if errors.As(err, &re) && re != nil {
		code, message = re.Code, re.Message
	} else {
		var pe *protocol.Error
		if errors.As(err, &pe) && pe != nil {
			code, message = pe.Code, pe.Message
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "unavailable", "admin call timed out"
	}
	if errors.Is(err, context.Canceled) && code == "" {
		return "unavailable", "admin call canceled"
	}
	if code == "" {
		return "unavailable", "admin service is unavailable"
	}
	if message == "" {
		message = "admin operation failed"
	}
	// Defensive: never echo local socket paths even if a lower layer includes
	// one in an error message.
	if s.adminSocketPath != "" {
		message = strings.ReplaceAll(message, s.adminSocketPath, "[admin.sock]")
	}
	return code, message
}

func adminErrorStatus(code string) int {
	switch code {
	case "permission.denied", "admin.local_only", "admin.remote_disabled":
		return http.StatusForbidden
	case "admin.invalid_request", "protocol.bad_frame", "protocol.unsupported":
		return http.StatusBadRequest
	case "admin.not_found":
		return http.StatusNotFound
	case "admin.conflict", "busy":
		return http.StatusConflict
	default:
		return http.StatusBadGateway
	}
}
