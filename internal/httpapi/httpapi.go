// Package httpapi 提供只监听回环地址的 HTTP/WS 入口：
// `/` 静态 PWA、`/ws` WebSocket 会话、`/api/pair`、`/api/auth/challenge`、
// `/api/auth/token`（design/security/pairing.md）。
//
// 依赖方向：httpapi → auth（接口）/ pkg/protocol / pkg/websocket；它不知道
// 内核类型，通过 Core 接口调用 ServeConn，由 cmd/platformd 注入 *kernel.Kernel。
//
// 实现路由、Origin/方法/Content-Type 检查、统一错误体、PWA 静态文件与
// 调用链（handler → auth 方法 / Core.ServeConn）；帧/流逻辑在内核与下层。
package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/coder/websocket"

	"platform/internal/auth"
	"platform/pkg/protocol"
)

const maxAuthBodyBytes = 64 << 10

// Core 是 WebSocket 会话处理入口，由 *kernel.Kernel 实现。
type Core interface {
	ServeConn(ctx context.Context, conn *websocket.Conn)
}

// ExtensionResourceProvider reads one immutable static resource of an enabled
// client extension. httpapi deliberately treats every provider error as a
// generic 404 so no host/package details can leak.
type ExtensionResourceProvider interface {
	ReadExtensionResource(extensionID, version, resourceVersion, relPath string) ([]byte, string, error)
}

// Options 是 HTTP 入口的装配参数。
type Options struct {
	PWAOrigin string
	StaticDir string
	Auth      auth.Auth
	Core      Core
	// ExtensionResources serves signed package client/ resources at
	// /extensions/<id>/<version>/<resourceVersion>/<relPath>. Nil => 404.
	ExtensionResources ExtensionResourceProvider
	// FrameSources optionally adds exact HTTPS origins to the PWA static CSP
	// frame-src directive (Wave 3: configured webapps.origin). Invalid values
	// are ignored; empty preserves the P0/P1 CSP byte-for-byte.
	FrameSources []string
}

// Server 持有路由表与依赖。
type Server struct {
	opts         Options
	mux          *http.ServeMux
	frameSources []string
	staticCSP    string
}

// New 构造 HTTP 入口并注册全部路由。
func New(opts Options) *Server {
	s := &Server{opts: opts, frameSources: validFrameSources(opts.FrameSources)}
	s.staticCSP = buildStaticCSP(s.frameSources)
	mux := http.NewServeMux()
	// 路由必须存在；更具体的 /ws 与 /api/* 优先于 "/"。
	mux.HandleFunc("/", s.handleStatic)
	mux.HandleFunc("/ws", s.handleWS)
	mux.HandleFunc("/api/pair", s.handlePair)
	mux.HandleFunc("/api/auth/challenge", s.handleChallenge)
	mux.HandleFunc("/api/auth/token", s.handleToken)
	// Extension resources are unauthenticated immutable static files from
	// signed packages; the dedicated handler enforces their own CSP/cache.
	mux.HandleFunc("/extensions/", s.handleExtensionResource)
	s.mux = mux
	return s
}

// Handler 返回可挂到 http.Server 的路由处理器。
//
// Extension resource paths are intercepted before ServeMux's path-cleaning
// redirects so malformed/traversal shapes are a deterministic 404 (never a
// canonicalized path that could select a different resource).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/extensions/") {
			s.handleExtensionResource(w, r)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

// -----------------------------------------------------------------------------
// 静态 PWA 与 WebSocket
// -----------------------------------------------------------------------------

// staticCSP 是 PWA 静态响应的内容安全策略（design/security/sandbox.md、
// design/client/pwa.md、test-plan SEC-PWA-01）。
//
// 脚本、连接、worker、对象、base、frame 与表单都限制为同源/禁止，允许项
// 只有：
//   - script-src 'self'：Vite 产物全部是外部 ES 模块，无内联脚本、无 eval；
//   - style-src 'self' 'unsafe-inline'：xterm.js 运行时用 createElement("style")
//     注入主题/尺寸样式并在元素上写行内 style；CSP 会拦截动态 <style>，而
//     内容依赖运行时尺寸/主题，无法用 hash/nonce。脚本策略不因此放宽。
//   - img-src 'self' data: blob:：PWA 图标/内置图片可用 data URI；browser.v1 的
//     截图由同源 Blob URL 显示（不引外部图片，不放开 connect-src/script-src）。
//
// 该策略只挂在静态资源上；/api/* 与 /ws 不经过这里的响应头。
// extensionResourceCSP applies only to signed client extension static
// resources, never to the PWA static entry. Extension HTML is rendered inside
// an isolated sandbox/opaque origin; inline scripts/styles are allowed only
// for the extension's own bundled resources and there is no network/connect,
// object, font, media or top-level form access.
const extensionResourceCSP = "default-src 'none'; " +
	"script-src 'unsafe-inline'; " +
	"style-src 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"font-src 'none'; " +
	"connect-src 'none'; " +
	"media-src 'none'; " +
	"object-src 'none'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'self'"

const staticCSP = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"worker-src 'self'; " +
	"manifest-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"frame-ancestors 'none'; " +
	"form-action 'self'"

// setStaticSecurityHeaders 为静态 PWA 响应设置 CSP 与基础安全/缓存头。
// 入口 HTML 与未加哈希的顶层文件用 no-cache，Vite 的 /assets/ 带内容哈希，
// 可长期缓存。API/WS 不调用此函数。
func setStaticSecurityHeaders(w http.ResponseWriter, r *http.Request, csp string) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")

	clean := path.Clean("/" + r.URL.Path)
	switch {
	case clean == "/" || path.Ext(clean) == ".html":
		h.Set("Cache-Control", "no-cache")
	case strings.HasPrefix(clean, "/assets/"):
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		h.Set("Cache-Control", "no-cache")
	}
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.StaticDir == "" {
		// 静态资源目录由配置（web.dir）提供；缺失时明确报错，不返回 200 空页。
		http.Error(w, "httpapi: static PWA directory is not configured", http.StatusServiceUnavailable)
		return
	}
	setStaticSecurityHeaders(w, r, s.staticCSP)
	http.FileServer(http.Dir(s.opts.StaticDir)).ServeHTTP(w, r)
}

// parseExtensionResourcePath parses the URL-decoded path
// /extensions/<id>/<version>/<resourceVersion>/<relPath...>. Every segment
// must be non-empty; relPath keeps its internal slashes. Any malformed shape is
// simply not found.
func parseExtensionResourcePath(rawPath string) (extensionID, version, resourceVersion, relPath string, ok bool) {
	const prefix = "/extensions/"
	if !strings.HasPrefix(rawPath, prefix) {
		return "", "", "", "", false
	}
	rest := strings.TrimPrefix(rawPath, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) < 5 {
		return "", "", "", "", false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.ContainsRune(p, '\\') || strings.ContainsRune(p, '\x00') {
			return "", "", "", "", false
		}
	}
	relPath = strings.Join(parts[3:], "/")
	if !strings.HasPrefix(relPath, "client/") || len(relPath) <= len("client/") {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], relPath, true
}

// handleExtensionResource serves GET/HEAD for one static client extension
// resource. Provider errors are always a generic 404 (no detail/path leak).
func (s *Server) handleExtensionResource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	extensionID, version, resourceVersion, relPath, ok := parseExtensionResourcePath(r.URL.Path)
	if !ok || s.opts.ExtensionResources == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	data, mimeType, err := s.opts.ExtensionResources.ReadExtensionResource(extensionID, version, resourceVersion, relPath)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", extensionResourceCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("Content-Type", mimeType)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

// handleWS 校验 Origin 并升级 WebSocket，然后把连接交给 Core.ServeConn。
//
// 设计约定：非配置来源在完成升级后立即以 1008 permission.denied 关闭，
// 以便客户端读到受控 Close code。这里先手动校验 Origin，因此 Accept 时
// 关闭库内的同源检查（InsecureSkipVerify），避免 Host/Tailscale 反代 host
// 差异导致的误拒。
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, protocol.NewError("permission.denied", "WebSocket requires GET", false))
		return
	}
	if s.opts.Core == nil {
		writeError(w, http.StatusServiceUnavailable, protocol.NewError("unavailable", "httpapi: core is not configured", false))
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		// Accept 已经写了 HTTP 错误响应。
		return
	}
	if !s.originAllowed(r) {
		_ = conn.Close(websocket.StatusPolicyViolation, "permission.denied")
		return
	}
	// 握手、认证与帧循环都在内核；httpapi 不解析协议帧。
	s.opts.Core.ServeConn(r.Context(), conn)
}

// -----------------------------------------------------------------------------
// 配对与认证 API
// -----------------------------------------------------------------------------

type pairRequest struct {
	Code      string          `json:"code"`
	Name      string          `json:"name"`
	PublicKey json.RawMessage `json:"publicKey"`
}

type pairResponse struct {
	DeviceID string `json:"deviceId"`
}

// handlePair：解析 JSON → auth.Pair → {"deviceId":...}。
func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if !s.prepareAPI(w, r, http.MethodPost) {
		return
	}
	if s.opts.Auth == nil {
		writeError(w, http.StatusServiceUnavailable, protocol.NewError("unavailable", "httpapi: auth is not configured", false))
		return
	}
	var req pairRequest
	if perr := decodeJSONBody(w, r, &req); perr != nil {
		writeError(w, statusForError(perr), perr)
		return
	}
	if req.Code == "" || len(req.PublicKey) == 0 || string(req.PublicKey) == "null" {
		writeError(w, http.StatusBadRequest,
			protocol.NewError("auth.invalid_request", "code and publicKey are required", false))
		return
	}
	deviceID, err := s.opts.Auth.Pair(r.Context(), req.Code, req.Name, []byte(req.PublicKey))
	if err != nil {
		perr := asProtocolError(err)
		writeError(w, statusForError(perr), perr)
		return
	}
	writeJSON(w, http.StatusOK, pairResponse{DeviceID: deviceID})
}

type challengeRequest struct {
	DeviceID string `json:"deviceId"`
}

type challengeResponse struct {
	Nonce       string `json:"nonce"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}

// handleChallenge：解析 JSON → auth.Challenge → {"nonce":...,"expiresAtMs":...}。
func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	if !s.prepareAPI(w, r, http.MethodPost) {
		return
	}
	if s.opts.Auth == nil {
		writeError(w, http.StatusServiceUnavailable, protocol.NewError("unavailable", "httpapi: auth is not configured", false))
		return
	}
	var req challengeRequest
	if perr := decodeJSONBody(w, r, &req); perr != nil {
		writeError(w, statusForError(perr), perr)
		return
	}
	if req.DeviceID == "" {
		writeError(w, http.StatusBadRequest, protocol.NewError("auth.invalid_request", "deviceId is required", false))
		return
	}
	nonce, expiresAtMs, err := s.opts.Auth.Challenge(r.Context(), req.DeviceID)
	if err != nil {
		perr := asProtocolError(err)
		writeError(w, statusForError(perr), perr)
		return
	}
	writeJSON(w, http.StatusOK, challengeResponse{Nonce: nonce, ExpiresAtMs: expiresAtMs})
}

type tokenRequest struct {
	DeviceID  string `json:"deviceId"`
	Nonce     string `json:"nonce"`
	Signature string `json:"signature"`
}

type tokenResponse struct {
	Token       string `json:"token"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}

// handleToken：解析 JSON、base64url 解码签名 → auth.IssueToken →
// {"token":...,"expiresAtMs":...}。token 不写日志、不进 URL。
func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if !s.prepareAPI(w, r, http.MethodPost) {
		return
	}
	if s.opts.Auth == nil {
		writeError(w, http.StatusServiceUnavailable, protocol.NewError("unavailable", "httpapi: auth is not configured", false))
		return
	}
	var req tokenRequest
	if perr := decodeJSONBody(w, r, &req); perr != nil {
		writeError(w, statusForError(perr), perr)
		return
	}
	if req.DeviceID == "" || req.Nonce == "" || req.Signature == "" {
		writeError(w, http.StatusBadRequest,
			protocol.NewError("auth.invalid_request", "deviceId, nonce and signature are required", false))
		return
	}
	signature, err := base64.RawURLEncoding.DecodeString(req.Signature)
	if err != nil {
		writeError(w, http.StatusBadRequest,
			protocol.NewError("auth.invalid_request", "signature must be unpadded base64url", false))
		return
	}
	token, expiresAtMs, err := s.opts.Auth.IssueToken(r.Context(), req.DeviceID, req.Nonce, signature)
	if err != nil {
		perr := asProtocolError(err)
		writeError(w, statusForError(perr), perr)
		return
	}
	writeJSON(w, http.StatusOK, tokenResponse{Token: token, ExpiresAtMs: expiresAtMs})
}

// -----------------------------------------------------------------------------
// 校验、响应与错误体
// -----------------------------------------------------------------------------

// prepareAPI 设置 no-store 并校验方法、Origin、Content-Type。
// 返回 false 时已经写出统一的错误体。
func (s *Server) prepareAPI(w http.ResponseWriter, r *http.Request, method string) bool {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != method {
		writeError(w, http.StatusMethodNotAllowed,
			protocol.NewError("auth.invalid_request", "method not allowed", false))
		return false
	}
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden,
			protocol.NewError("permission.denied", "origin is not allowed", false))
		return false
	}
	if !isJSONContentType(r) {
		writeError(w, http.StatusBadRequest,
			protocol.NewError("auth.invalid_request", "Content-Type must be application/json", false))
		return false
	}
	return true
}

// originAllowed 只接受配置的 PWA 源（精确匹配，PWAOrigin 不带路径/尾斜杠）。
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin != "" && s.opts.PWAOrigin != "" && origin == s.opts.PWAOrigin
}

// isJSONContentType 接受 application/json（可带 charset 等参数）。
func isJSONContentType(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return mediaType == "application/json"
}

// decodeJSONBody 解码单个 JSON 请求体（大小受限）。失败统一为
// auth.invalid_request，不泄露底层错误细节。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) *protocol.Error {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return protocol.NewError("auth.invalid_request", "invalid JSON request body", false)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return protocol.NewError("auth.invalid_request", "request body must contain a single JSON object", false)
	}
	return nil
}

// errorBody 是冻结的错误对象：{code, message, retryable, details}。
type errorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details"`
}

// errorEnvelope 是非 2xx 响应体的统一结构：{"error":{...}}。
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

// writeError 写出统一错误体；details 缺省为空对象 {}。
func writeError(w http.ResponseWriter, status int, perr *protocol.Error) {
	if perr == nil {
		perr = protocol.NewError("internal", "unknown error", false)
	}
	details := perr.Details
	if details == nil {
		details = map[string]any{}
	}
	writeJSON(w, status, errorEnvelope{Error: errorBody{
		Code:      perr.Code,
		Message:   perr.Message,
		Retryable: perr.Retryable,
		Details:   details,
	}})
}

// writeJSON 写 JSON 响应并统一设置 no-store / Content-Type。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// asProtocolError 把 auth 返回的错误归一化为协议错误。
func asProtocolError(err error) *protocol.Error {
	if err == nil {
		return nil
	}
	var perr *protocol.Error
	if errors.As(err, &perr) {
		return perr
	}
	return protocol.NewError("internal", err.Error(), false)
}

// statusForError 把协议错误码映射到 HTTP 状态码；程序判断仍以 code 为准。
func statusForError(perr *protocol.Error) int {
	if perr == nil {
		return http.StatusInternalServerError
	}
	switch perr.Code {
	case "auth.invalid_request", "protocol.bad_frame", "protocol.unsupported":
		return http.StatusBadRequest
	case "auth.failed", "auth.expired":
		return http.StatusUnauthorized
	case "auth.revoked", "permission.denied":
		return http.StatusForbidden
	case "auth.rate_limited":
		return http.StatusTooManyRequests
	case "unavailable", "internal", "capability.unavailable", "busy":
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// validFrameSources keeps only exact HTTPS origins usable in a CSP token.
// Values are validated (no paths/quotes/semicolons/userinfo) and deduplicated;
// invalid entries are ignored rather than injected into a response header.
func validFrameSources(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n;'\"\\") {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil ||
			u.Opaque != "" || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
			u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
			continue
		}
		if p := u.Port(); p != "" {
			n, perr := strconv.Atoi(p)
			if perr != nil || n < 1 || n > 65535 {
				continue
			}
		}
		origin := u.Scheme + "://" + u.Host
		if seen[origin] {
			continue
		}
		seen[origin] = true
		out = append(out, origin)
	}
	return out
}

func buildStaticCSP(frameSources []string) string {
	if len(frameSources) == 0 {
		return staticCSP
	}
	return staticCSP + "; frame-src 'self' " + strings.Join(frameSources, " ")
}
