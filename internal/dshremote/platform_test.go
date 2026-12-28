package dshremote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestNewProxyValidatesLoopbackOrigin(t *testing.T) {
	for _, raw := range []string{
		"http://192.168.1.5:3080",
		"https://127.0.0.1:3080",
		"http://127.0.0.1:3080/path",
		"http://127.0.0.1",
		"http://user@127.0.0.1:3080",
	} {
		if _, err := NewProxy(raw); err == nil {
			t.Fatalf("NewProxy(%q) succeeded", raw)
		}
	}
	for _, raw := range []string{"http://127.0.0.1:3080", "http://localhost:3080"} {
		if _, err := NewProxy(raw); err != nil {
			t.Fatalf("NewProxy(%q): %v", raw, err)
		}
	}
}

func proxyListHandler(t *testing.T, value any) http.HandlerFunc {
	t.Helper()
	raw := rpcJSON("1", value)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session/list" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		if r.Header.Get("Cookie") != "" {
			http.Error(w, "proxy client must not send a DSH cookie", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}
}

func TestListSessionsPagePagination(t *testing.T) {
	items := []any{
		map[string]any{"sessionId": "s-a", "updatedAt": int64(100), "running": false, "blank": false, "agentAvailable": true, "cwd": "/private", "projections": map[string]any{"values": map[string]any{"title": "a", "tokenUsage": 1}}},
		map[string]any{"sessionId": "s-b", "updatedAt": int64(300), "running": true, "blank": false, "agentAvailable": true},
		map[string]any{"sessionId": "s-c", "updatedAt": int64(200), "running": false, "blank": true, "agentAvailable": false, "origin": "subagent", "parentSessionId": "s-b"},
		map[string]any{"sessionId": "s-d", "updatedAt": int64(100), "running": false, "blank": false, "agentAvailable": true},
		map[string]any{"sessionId": "s-e", "updatedAt": int64(50), "running": false, "blank": false, "agentAvailable": true},
	}
	srv := httptest.NewServer(proxyListHandler(t, map[string]any{"items": items}))
	defer srv.Close()
	client, err := NewProxy(srv.URL)
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	page, err := client.ListSessionsPage(context.Background(), 1, 2)
	if err != nil {
		t.Fatalf("ListSessionsPage: %v", err)
	}
	if page.Total != 5 || page.Offset != 1 || page.Limit != 2 || len(page.Sessions) != 2 || !page.HasMore || page.NextOffset == nil || *page.NextOffset != 3 {
		t.Fatalf("page = %+v", page)
	}
	if page.Sessions[0].SessionID != "s-c" || page.Sessions[1].SessionID != "s-a" {
		t.Fatalf("order = %+v", page.Sessions)
	}
	if page.Sessions[0].Origin != "subagent" || page.Sessions[0].ParentSessionID != "s-b" {
		t.Fatalf("subagent summary = %+v", page.Sessions[0])
	}
	if page.GeneratedAtMs <= 0 {
		t.Fatalf("generatedAtMs = %d", page.GeneratedAtMs)
	}
	encoded, _ := json.Marshal(page)
	for _, forbidden := range []string{"/private", "tokenUsage", "projections", "cwd"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("page leaked %q: %s", forbidden, encoded)
		}
	}
	last, err := client.ListSessionsPage(context.Background(), 4, 2)
	if err != nil {
		t.Fatalf("last page: %v", err)
	}
	if last.HasMore || last.NextOffset != nil || len(last.Sessions) != 1 || last.Offset != 4 {
		t.Fatalf("last page = %+v", last)
	}
	if _, err := client.ListSessionsPage(context.Background(), -1, 20); err == nil {
		t.Fatal("negative offset accepted")
	}
}

func projectEvent(typ string, seq int64, data any) map[string]any {
	return map[string]any{
		"type": "event",
		"event": map[string]any{
			"type": typ,
			"seq":  seq,
			"time": int64(1000 + seq),
			"data": data,
		},
	}
}

func snapshotProjectionHandler(t *testing.T, records []any, maxMessages int) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/remote.mux" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		typ, raw, err := conn.Read(ctx)
		if err != nil || typ != websocket.MessageText {
			return
		}
		var open muxOpenFrame
		if json.Unmarshal(raw, &open) != nil || open.StreamID != "f1" || open.Endpoint != "session/follow" {
			return
		}
		if open.Payload.Args.Request.Address.Kind != "session" {
			t.Errorf("open request = %+v", open.Payload.Args.Request)
		}
		_ = maxMessages
		writeWS(t, conn, muxItem(map[string]any{
			"type":    "snapshot",
			"header":  map[string]any{"id": open.Payload.Args.Request.Address.SessionID},
			"cursor":  int64(42),
			"records": records,
			"hasMore": false,
		}))
	}
}

func TestSnapshotProjectsWhitelistedMessagesOnly(t *testing.T) {
	const sessionID = "session-projection-test"
	records := []any{
		projectEvent("user/message", 1, map[string]any{
			"content": []any{
				map[string]any{"type": "text", "text": "hello"},
				map[string]any{"type": "image", "attachment": map[string]any{"path": "/secret/image.png"}},
				map[string]any{"type": "file", "attachment": map[string]any{"path": "/secret/file.bin"}},
			},
			"source": map[string]any{"kind": "user"},
		}),
		projectEvent("assistant/message", 2, map[string]any{
			"message": map[string]any{"content": []any{
				map[string]any{"type": "reasoning", "text": "SECRET_REASONING"},
				map[string]any{"type": "text", "text": "visible answer"},
				map[string]any{"type": "tool-call", "name": "bash", "arguments": "SECRET_ARGS"},
			}},
		}),
		projectEvent("tool/call", 3, map[string]any{"callId": "call-1", "name": "bash", "arguments": "SECRET_CALL_ARGS"}),
		projectEvent("tool/result", 4, map[string]any{
			"message": map[string]any{
				"content":    []any{map[string]any{"type": "text", "text": "out"}},
				"isError":    false,
				"toolCallId": "call-1",
				"source":     map[string]any{"kind": "tool", "callId": "call-1"},
			},
			"meta": map[string]any{"secret": "SECRET_META"},
		}),
		projectEvent("job/registered", 5, map[string]any{"secret": "SECRET_JOB"}),
		projectEvent("user/message", 6, map[string]any{
			"content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 2001)}},
			"source":  map[string]any{"kind": "goal"},
		}),
	}
	srv := httptest.NewServer(snapshotProjectionHandler(t, records, 10))
	defer srv.Close()
	client, err := NewProxy(srv.URL)
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	result, err := client.Snapshot(context.Background(), sessionID, 10)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.SessionID != sessionID || result.Cursor != 42 || result.HasMore || result.OmittedRecords != 1 || !result.Truncated || len(result.Messages) != 5 {
		t.Fatalf("result = %+v", result)
	}
	if result.Messages[0].Kind != "user" || result.Messages[0].Attachments == nil || result.Messages[0].Attachments.Images != 1 || result.Messages[0].Attachments.Files != 1 {
		t.Fatalf("user message = %+v", result.Messages[0])
	}
	assistant := result.Messages[1]
	if assistant.Kind != "assistant" || assistant.Text != "visible answer" || len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0] != "bash" {
		t.Fatalf("assistant = %+v", assistant)
	}
	call := result.Messages[2]
	if call.Kind != "tool_call" || call.ToolName != "bash" {
		t.Fatalf("tool call = %+v", call)
	}
	res := result.Messages[3]
	if res.Kind != "tool_result" || res.ToolName != "bash" || res.IsError == nil || *res.IsError || res.Text != "out" {
		t.Fatalf("tool result = %+v", res)
	}
	ctxMsg := result.Messages[4]
	if ctxMsg.Kind != "context" || !ctxMsg.Truncated || len([]rune(ctxMsg.Text)) != MaxMessageTextRunes {
		t.Fatalf("context message = %+v (len=%d)", ctxMsg, len([]rune(ctxMsg.Text)))
	}
	encoded, _ := json.Marshal(result)
	for _, forbidden := range []string{"SECRET_", "/secret", "arguments", "reasoning", "projections"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("snapshot leaked %q: %s", forbidden, encoded)
		}
	}
}

func TestSnapshotDropsNewestWindowAndBounds64KiB(t *testing.T) {
	const sessionID = "session-limit-test"
	records := make([]any, 0, 50)
	for i := 1; i <= 50; i++ {
		records = append(records, projectEvent("user/message", int64(i), map[string]any{
			"content": []any{map[string]any{"type": "text", "text": strings.Repeat("界", 2000)}},
			"source":  map[string]any{"kind": "user"},
		}))
	}
	srv := httptest.NewServer(snapshotProjectionHandler(t, records, 50))
	defer srv.Close()
	client, _ := NewProxy(srv.URL)
	result, err := client.Snapshot(context.Background(), sessionID, 2)
	if err != nil {
		t.Fatalf("Snapshot max 2: %v", err)
	}
	if len(result.Messages) != 2 || !result.Truncated || !result.HasMore {
		t.Fatalf("max 2 result len/truncated/hasMore = %d/%v/%v", len(result.Messages), result.Truncated, result.HasMore)
	}
	// maxMessages 50 with large runes must still fit the hard 64KiB response.
	srv2 := httptest.NewServer(snapshotProjectionHandler(t, records, 50))
	defer srv2.Close()
	client2, _ := NewProxy(srv2.URL)
	result2, err := client2.Snapshot(context.Background(), sessionID, 50)
	if err != nil {
		t.Fatalf("Snapshot max 50: %v", err)
	}
	encoded, _ := json.Marshal(result2)
	if len(encoded) > MaxSnapshotBytes {
		t.Fatalf("snapshot bytes = %d, want <= %d", len(encoded), MaxSnapshotBytes)
	}
	if !result2.Truncated || !result2.HasMore || len(result2.Messages) == 0 {
		t.Fatalf("bounded snapshot = len %d truncated=%v hasMore=%v", len(result2.Messages), result2.Truncated, result2.HasMore)
	}
}

func TestSnapshotSubagentFallbackUsesParentAddress(t *testing.T) {
	const sessionID = "child-session"
	var connections atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session/list" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(rpcJSON("1", map[string]any{"items": []any{
				map[string]any{"sessionId": sessionID, "updatedAt": int64(1), "running": false, "blank": false, "agentAvailable": false, "origin": "subagent", "parentSessionId": "parent-session"},
			}}))
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		typ, raw, err := conn.Read(ctx)
		if err != nil || typ != websocket.MessageText {
			return
		}
		var open muxOpenFrame
		if json.Unmarshal(raw, &open) != nil {
			return
		}
		if connections.Add(1) == 1 {
			if open.Payload.Args.Request.Address.Kind != "session" {
				t.Errorf("first address = %+v", open.Payload.Args.Request.Address)
			}
			writeWS(t, conn, map[string]any{"type": "error", "streamId": "f1", "error": map[string]any{"code": "session/agent-busy", "message": "subagent"}})
			return
		}
		addr := open.Payload.Args.Request.Address
		if addr.Kind != "subagent" || addr.ParentSessionID != "parent-session" || addr.ChildSessionID != sessionID || addr.Mode != "unknown" {
			t.Errorf("fallback address = %+v", addr)
		}
		writeWS(t, conn, muxItem(map[string]any{
			"type": "snapshot", "header": map[string]any{"id": sessionID}, "cursor": int64(3), "hasMore": false,
			"records": []any{projectEvent("user/message", 1, map[string]any{"content": []any{map[string]any{"type": "text", "text": "child"}}, "source": map[string]any{"kind": "user"}})},
		}))
	}))
	defer srv.Close()
	client, _ := NewProxy(srv.URL)
	result, err := client.Snapshot(context.Background(), sessionID, 5)
	if err != nil {
		t.Fatalf("subagent Snapshot: %v", err)
	}
	if result.SessionID != sessionID || len(result.Messages) != 1 || result.Messages[0].Text != "child" {
		t.Fatalf("result = %+v", result)
	}
}

func TestSnapshotMalformedKnownEventFailsClosed(t *testing.T) {
	const sessionID = "session-malformed"
	srv := httptest.NewServer(snapshotProjectionHandler(t, []any{projectEvent("assistant/message", 1, map[string]any{"message": map[string]any{"content": "not-array"}})}, 5))
	defer srv.Close()
	client, _ := NewProxy(srv.URL)
	_, err := client.Snapshot(context.Background(), sessionID, 5)
	var pErr *ProtocolError
	if !errors.As(err, &pErr) {
		t.Fatalf("error = %v, want ProtocolError", err)
	}
}
