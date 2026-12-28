// Package dshremote is the Phase 0 read-only semantic client for an existing
// DSH Web (0.2.1-rc.2) over its loopback /api and /api/remote.mux endpoints.
// It reuses the platform's attach-mode browser-session auth and never exposes
// the credential or raw message payloads to callers.
package dshremote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"platform/internal/dsh"
)

const (
	// DefaultLimit is the default number of session summaries returned.
	DefaultLimit = 20
	// MaxLimit caps one list response.
	MaxLimit = 100
	// MaxTitleRunes bounds each title in a summary.
	MaxTitleRunes = 160

	defaultHTTPTimeout   = 15 * time.Second
	maxRPCResponseBytes  = 8 << 20
	maxErrorMessageRunes = 200
)

// Client is a read-only DSH API client. It does not launch or stop DSH.
type Client struct {
	base *url.URL
	auth *dsh.BrowserSessionAuth
	http *http.Client
}

// New constructs a client bound to an existing loopback DSH Web and its
// attach credentials file. It does not contact the server. This constructor is
// for the developer POC CLI; platformd uses NewProxy with the managed DSH
// plugin's loopback auth proxy.
func New(attachOrigin, secretFile string) (*Client, error) {
	auth, err := dsh.NewBrowserSessionAuth(attachOrigin, secretFile)
	if err != nil {
		return nil, err
	}
	base := auth.UpstreamURL()
	if base == nil {
		return nil, errors.New("dshremote: missing upstream")
	}
	transport := &http.Transport{Proxy: nil}
	return &Client{
		base: base,
		auth: auth,
		http: &http.Client{Timeout: defaultHTTPTimeout, Transport: transport},
	}, nil
}

// NewProxy constructs a client for the managed DSH plugin's loopback auth
// proxy. It has no DSH secret/cookie: the plugin injects the upstream
// credential. proxyOrigin must be a loopback http:// origin with an explicit
// port and no path/query/fragment/userinfo.
func NewProxy(proxyOrigin string) (*Client, error) {
	base, err := parseProxyOrigin(proxyOrigin)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{Proxy: nil}
	return &Client{
		base: base,
		http: &http.Client{Timeout: defaultHTTPTimeout, Transport: transport},
	}, nil
}

func parseProxyOrigin(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, errors.New("dshremote: proxy origin must be a loopback http:// origin")
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("dshremote: proxy origin must be a loopback http:// origin")
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#") || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("dshremote: proxy origin must be a loopback http:// origin")
	}
	if u.Port() == "" {
		return nil, errors.New("dshremote: proxy origin must include an explicit port")
	}
	host := u.Hostname()
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, errors.New("dshremote: proxy origin must be a loopback http:// origin")
		}
	}
	return &url.URL{Scheme: "http", Host: strings.ToLower(u.Host)}, nil
}

// SessionSummary is the trimmed, mobile-facing subset of one DSH Session row.
// It deliberately omits cwd, projections, token usage, context pressure and
// all message content.
type SessionSummary struct {
	SessionID       string `json:"sessionId"`
	Title           string `json:"title,omitempty"`
	UpdatedAt       int64  `json:"updatedAt"`
	Running         bool   `json:"running"`
	Blank           bool   `json:"blank"`
	AgentAvailable  bool   `json:"agentAvailable"`
	FormatStatus    string `json:"formatStatus,omitempty"`
	ParentSessionID string `json:"parentSessionId,omitempty"`
	Origin          string `json:"origin,omitempty"`
}

// ListResult is the bounded list response plus the total server-side count.
type ListResult struct {
	Total    int              `json:"total"`
	Sessions []SessionSummary `json:"sessions"`
}

// RemoteError is a DSH business error (result.ok=false) or stream error.
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string {
	if e == nil {
		return "dshremote: remote error"
	}
	if e.Code != "" && e.Message != "" {
		return "dshremote: " + e.Code + ": " + e.Message
	}
	if e.Code != "" {
		return "dshremote: " + e.Code
	}
	return "dshremote: remote error"
}

// HTTPError is a non-200 DSH transport response. The response body is never
// included (it can contain host details).
type HTTPError struct {
	Status int
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("dshremote: HTTP %d", e.Status)
}

// ProtocolError is a malformed or unsupported DSH response/frame. Reason is a
// fixed description, never raw response content.
type ProtocolError struct {
	Reason string
}

func (e *ProtocolError) Error() string {
	if e.Reason == "" {
		return "dshremote: protocol error"
	}
	return "dshremote: protocol error: " + e.Reason
}

func protocolError(reason string) error { return &ProtocolError{Reason: reason} }

type rpcRequest struct {
	Type    string `json:"type"`
	RPCID   string `json:"rpcId"`
	Method  string `json:"method"`
	Payload struct {
		Args json.RawMessage `json:"args"`
	} `json:"payload"`
}

type rpcResponse struct {
	Type   string          `json:"type"`
	RPCID  string          `json:"rpcId"`
	Result json.RawMessage `json:"result"`
}

type rpcResult struct {
	OK      *bool           `json:"ok"`
	Value   json.RawMessage `json:"value"`
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details"`
	Error   *struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

type rawListValue struct {
	Items *[]json.RawMessage `json:"items"`
}

type rawSessionSummary struct {
	SessionID       *string `json:"sessionId"`
	UpdatedAt       *int64  `json:"updatedAt"`
	AgentAvailable  *bool   `json:"agentAvailable"`
	FormatStatus    *string `json:"formatStatus"`
	Running         *bool   `json:"running"`
	Blank           *bool   `json:"blank"`
	ParentSessionID *string `json:"parentSessionId"`
	Origin          *string `json:"origin"`
	Projections     *struct {
		Values map[string]json.RawMessage `json:"values"`
	} `json:"projections"`
}

// ListSessions calls POST /api/session/list with args._request and returns
// updatedAt-descending summaries. limit <= 0 uses DefaultLimit; > MaxLimit is
// capped. The raw projections/cwd fields never leave this function.
func (c *Client) ListSessions(ctx context.Context, limit int) (ListResult, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	summaries, err := c.allSessions(ctx)
	if err != nil {
		return ListResult{}, err
	}
	total := len(summaries)
	if len(summaries) > limit {
		summaries = summaries[:limit]
	}
	if summaries == nil {
		summaries = []SessionSummary{}
	}
	return ListResult{Total: total, Sessions: summaries}, nil
}

// allSessions fetches and validates the full DSH session list, then sorts it
// by updatedAt descending and sessionId ascending. The raw projections/cwd
// never leave this function. Callers slice the returned summaries.
func (c *Client) allSessions(ctx context.Context) ([]SessionSummary, error) {
	argsRaw, err := json.Marshal(map[string]any{"_request": map[string]any{}})
	if err != nil {
		return nil, errors.New("dshremote: cannot encode list request")
	}
	var value rawListValue
	if err := c.call(ctx, "session/list", argsRaw, &value); err != nil {
		return nil, err
	}
	if value.Items == nil {
		return nil, protocolError("session list value has no items array")
	}
	summaries := make([]SessionSummary, 0, len(*value.Items))
	for _, raw := range *value.Items {
		summary, err := parseSessionSummary(raw)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	sort.SliceStable(summaries, func(i, j int) bool {
		if summaries[i].UpdatedAt != summaries[j].UpdatedAt {
			return summaries[i].UpdatedAt > summaries[j].UpdatedAt
		}
		return summaries[i].SessionID < summaries[j].SessionID
	})
	return summaries, nil
}

func parseSessionSummary(raw json.RawMessage) (SessionSummary, error) {
	var item rawSessionSummary
	if err := json.Unmarshal(raw, &item); err != nil {
		return SessionSummary{}, protocolError("malformed session item")
	}
	if item.SessionID == nil || *item.SessionID == "" {
		return SessionSummary{}, protocolError("session item has no sessionId")
	}
	if item.UpdatedAt == nil || item.AgentAvailable == nil || item.Running == nil || item.Blank == nil {
		return SessionSummary{}, protocolError("session item is missing required fields")
	}
	summary := SessionSummary{
		SessionID:      *item.SessionID,
		UpdatedAt:      *item.UpdatedAt,
		Running:        *item.Running,
		Blank:          *item.Blank,
		AgentAvailable: *item.AgentAvailable,
	}
	if item.FormatStatus != nil && *item.FormatStatus != "" {
		summary.FormatStatus = *item.FormatStatus
	}
	if item.ParentSessionID != nil && *item.ParentSessionID != "" {
		summary.ParentSessionID = *item.ParentSessionID
	}
	if item.Origin != nil && *item.Origin != "" {
		summary.Origin = *item.Origin
	}
	if item.Projections != nil {
		if rawTitle, ok := item.Projections.Values["title"]; ok && len(rawTitle) > 0 && string(rawTitle) != "null" {
			var title string
			if err := json.Unmarshal(rawTitle, &title); err != nil {
				return SessionSummary{}, protocolError("session title is not a string")
			}
			summary.Title = truncateRunes(title, MaxTitleRunes)
		}
	}
	return summary, nil
}

func truncateRunes(value string, max int) string {
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	r := []rune(value)
	return string(r[:max]) + "…"
}

func (c *Client) call(ctx context.Context, method string, args json.RawMessage, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	body, err := json.Marshal(rpcRequest{
		Type:   "client-request",
		RPCID:  "1",
		Method: method,
		Payload: struct {
			Args json.RawMessage `json:"args"`
		}{Args: args},
	})
	if err != nil {
		return errors.New("dshremote: cannot encode request")
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		reqCtx, cancel = context.WithTimeout(ctx, defaultHTTPTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.base.String()+"/api/"+method, bytes.NewReader(body))
	if err != nil {
		return errors.New("dshremote: cannot build request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", c.origin())
	if c.auth != nil {
		cookie, err := c.auth.CookieHeader()
		if err != nil {
			return err
		}
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("dshremote: request failed")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRPCResponseBytes+1))
	if readErr != nil {
		return errors.New("dshremote: cannot read response")
	}
	if len(raw) > maxRPCResponseBytes {
		return protocolError("response exceeds the POC size limit")
	}
	if resp.StatusCode != http.StatusOK {
		return &HTTPError{Status: resp.StatusCode}
	}
	var envelope rpcResponse
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return protocolError("response is not valid JSON")
	}
	if envelope.Type != "server-response" {
		return protocolError("response type is not server-response")
	}
	if envelope.RPCID != "1" {
		return protocolError("response rpcId does not match")
	}
	if len(envelope.Result) == 0 {
		return protocolError("response has no result")
	}
	var result rpcResult
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return protocolError("response result is malformed")
	}
	if result.OK == nil {
		return protocolError("response result has no ok flag")
	}
	if !*result.OK {
		code := result.Code
		message := result.Message
		// DSH 0.2.1 gateway serializes business failures as
		// result.error {code,message,details}; accept the older flattened
		// shape as well so a minor DSH change does not turn a clear business
		// error into a protocol error.
		if result.Error != nil {
			code = result.Error.Code
			message = result.Error.Message
		}
		if code == "" {
			return protocolError("business error has no code")
		}
		return &RemoteError{Code: code, Message: truncateRunes(message, maxErrorMessageRunes)}
	}
	if len(result.Value) == 0 || string(result.Value) == "null" {
		return protocolError("successful response has no value")
	}
	if err := json.Unmarshal(result.Value, out); err != nil {
		return protocolError("response value is malformed")
	}
	return nil
}

func (c *Client) origin() string {
	return c.base.Scheme + "://" + c.base.Host
}
