package dshremote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type capturedListRequest struct {
	Type    string `json:"type"`
	RPCID   string `json:"rpcId"`
	Method  string `json:"method"`
	Payload struct {
		Args map[string]json.RawMessage `json:"args"`
	} `json:"payload"`
}

func listHandler(t *testing.T, response []byte, capture *capturedListRequest) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session/list" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		if !verifyTestRequest(r, testSecret) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			http.Error(w, "content type", http.StatusUnsupportedMediaType)
			return
		}
		var req capturedListRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if capture != nil {
			*capture = req
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(response)
	}
}

func TestListSessionsTrimsSortsLimitsAndUsesUnderscoreRequest(t *testing.T) {
	longTitle := strings.Repeat("标题", 100)
	items := []any{
		map[string]any{
			"sessionId": "s-old", "updatedAt": int64(100), "running": false, "blank": false, "agentAvailable": true,
			"cwd": "/home/private/workspace",
			"projections": map[string]any{"values": map[string]any{
				"title": "old title", "tokenUsage": map[string]any{"total": 999}, "contextPressure": map[string]any{"value": 9},
			}},
		},
		map[string]any{
			"sessionId": "s-new", "updatedAt": int64(300), "running": true, "blank": false, "agentAvailable": true,
			"origin": "subagent", "parentSessionId": "s-parent", "formatStatus": "current",
			"cwd":         "/home/private/secret",
			"projections": map[string]any{"values": map[string]any{"title": longTitle}},
		},
		map[string]any{
			"sessionId": "s-mid", "updatedAt": int64(200), "running": false, "blank": true, "agentAvailable": false,
			"projections": map[string]any{"values": map[string]any{}},
		},
	}
	var capture capturedListRequest
	srv := httptest.NewServer(listHandler(t, rpcJSON("1", map[string]any{"items": items}), &capture))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, err := New(srv.URL, cred)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := client.ListSessions(context.Background(), 2)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if capture.Type != "client-request" || capture.RPCID != "1" || capture.Method != "session/list" {
		t.Fatalf("request envelope = %+v", capture)
	}
	if _, ok := capture.Payload.Args["_request"]; !ok {
		t.Fatalf("session/list args missing _request: %v", capture.Payload.Args)
	}
	if _, ok := capture.Payload.Args["request"]; ok {
		t.Fatalf("session/list unexpectedly used request arg: %v", capture.Payload.Args)
	}
	if result.Total != 3 || len(result.Sessions) != 2 {
		t.Fatalf("result total/len = %d/%d, want 3/2", result.Total, len(result.Sessions))
	}
	if result.Sessions[0].SessionID != "s-new" || result.Sessions[1].SessionID != "s-mid" {
		t.Fatalf("order = %+v", result.Sessions)
	}
	first := result.Sessions[0]
	if !first.Running || first.Blank || !first.AgentAvailable || first.Origin != "subagent" || first.ParentSessionID != "s-parent" || first.FormatStatus != "current" {
		t.Fatalf("first summary fields = %+v", first)
	}
	if len([]rune(first.Title)) > MaxTitleRunes+1 {
		t.Fatalf("title length = %d, want bounded", len([]rune(first.Title)))
	}
	encoded, _ := json.Marshal(result)
	text := string(encoded)
	for _, forbidden := range []string{"/home/private", "tokenUsage", "contextPressure", "projections", "cwd"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("trimmed result leaked %q: %s", forbidden, text)
		}
	}
}

func TestListSessionsBusinessErrorAndProtocolFailures(t *testing.T) {
	t.Run("business error", func(t *testing.T) {
		srv := httptest.NewServer(listHandler(t, rpcErrorJSON("1", "session/unavailable", "no agent"), nil))
		defer srv.Close()
		cred := writeTestCredentials(t, testSecret, 0o600)
		client, _ := New(srv.URL, cred)
		_, err := client.ListSessions(context.Background(), 5)
		var remote *RemoteError
		if !errors.As(err, &remote) || remote.Code != "session/unavailable" {
			t.Fatalf("error = %v, want RemoteError session/unavailable", err)
		}
		if strings.Contains(err.Error(), "dsh-auth-") || strings.Contains(err.Error(), "test-secret") {
			t.Fatalf("error leaked credential: %v", err)
		}
	})
	cases := []struct {
		name string
		body string
	}{
		{"invalid json", "{"},
		{"wrong envelope type", `{"type":"client-request","rpcId":"1","result":{"ok":true,"value":{"items":[]}}}`},
		{"wrong rpc id", `{"type":"server-response","rpcId":"2","result":{"ok":true,"value":{"items":[]}}}`},
		{"missing ok", `{"type":"server-response","rpcId":"1","result":{"value":{"items":[]}}}`},
		{"success without value", `{"type":"server-response","rpcId":"1","result":{"ok":true}}`},
		{"missing items", `{"type":"server-response","rpcId":"1","result":{"ok":true,"value":{}}}`},
		{"item missing required field", `{"type":"server-response","rpcId":"1","result":{"ok":true,"value":{"items":[{"sessionId":"s"}]}}}`},
		{"item bad title", `{"type":"server-response","rpcId":"1","result":{"ok":true,"value":{"items":[{"sessionId":"s","updatedAt":1,"running":false,"blank":false,"agentAvailable":true,"projections":{"values":{"title":7}}}]}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(listHandler(t, []byte(tc.body), nil))
			defer srv.Close()
			cred := writeTestCredentials(t, testSecret, 0o600)
			client, _ := New(srv.URL, cred)
			if _, err := client.ListSessions(context.Background(), 5); err == nil {
				t.Fatalf("malformed response was accepted")
			} else if strings.Contains(err.Error(), "dsh-auth-") || strings.Contains(err.Error(), string(testSecret)) {
				t.Fatalf("error leaked credential: %v", err)
			}
		})
	}
}

func TestListSessionsAuthFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	_, err := client.ListSessions(context.Background(), 5)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized {
		t.Fatalf("error = %v, want HTTP 401", err)
	}
	if strings.Contains(err.Error(), "dsh-auth-") || strings.Contains(err.Error(), "v1.") {
		t.Fatalf("error leaked cookie: %v", err)
	}
}

func TestListSessionsOutputStaysSmall(t *testing.T) {
	items := make([]any, 137)
	for i := range items {
		items[i] = map[string]any{
			"sessionId":      "session-" + strings.Repeat("a", 36),
			"updatedAt":      int64(1000 + i),
			"running":        i%2 == 0,
			"blank":          false,
			"agentAvailable": true,
			"projections": map[string]any{"values": map[string]any{
				"title":      strings.Repeat("x", 31),
				"tokenUsage": map[string]any{"total": 12345},
			}},
			"cwd": "/home/private/workspace",
		}
	}
	srv := httptest.NewServer(listHandler(t, rpcJSON("1", map[string]any{"items": items}), nil))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	for _, limit := range []int{20, 50} {
		result, err := client.ListSessions(context.Background(), limit)
		if err != nil {
			t.Fatalf("ListSessions(%d): %v", limit, err)
		}
		encoded, _ := json.Marshal(result)
		if len(encoded) >= 30*1024 {
			t.Fatalf("limit %d output = %d bytes, want < 30 KiB", limit, len(encoded))
		}
	}
}

func TestNewRejectsBadCredentials(t *testing.T) {
	if _, err := New("http://192.168.1.5:3080", writeTestCredentials(t, testSecret, 0o600)); err == nil {
		t.Fatal("non-loopback attach origin accepted")
	}
	if _, err := New("http://127.0.0.1:3080", writeTestCredentials(t, testSecret, 0o644)); err == nil {
		t.Fatal("world-readable secret accepted")
	}
}
