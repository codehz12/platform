package dshremote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const markerText = "PRIVATE_MESSAGE_MARKER_DO_NOT_ECHO"

func followRecord(eventType string, seq int64, data map[string]any) map[string]any {
	return map[string]any{
		"type": "event",
		"event": map[string]any{
			"type": eventType,
			"seq":  seq,
			"time": int64(1700000000000 + seq),
			"data": data,
		},
	}
}

// fix the item wrapper in one place so the test helper matches the mux wire
// format exactly.
func muxItem(value any) map[string]any {
	return map[string]any{"type": "item", "streamId": "f1", "value": value}
}

type followOpen struct {
	Type     string `json:"type"`
	StreamID string `json:"streamId"`
	Endpoint string `json:"endpoint"`
	Payload  struct {
		Args map[string]json.RawMessage `json:"args"`
	} `json:"payload"`
}

type followRequestBody struct {
	Address struct {
		Kind      string `json:"kind"`
		SessionID string `json:"sessionId"`
	} `json:"address"`
	MaxMessages int `json:"maxMessages"`
}

func acceptFollow(t *testing.T, w http.ResponseWriter, r *http.Request) (*websocket.Conn, followOpen, followRequestBody, bool) {
	t.Helper()
	if !verifyTestRequest(r, testSecret) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, followOpen{}, followRequestBody{}, false
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return nil, followOpen{}, followRequestBody{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	typ, raw, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		_ = conn.Close(websocket.StatusPolicyViolation, "")
		return nil, followOpen{}, followRequestBody{}, false
	}
	var open followOpen
	if err := json.Unmarshal(raw, &open); err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "")
		return nil, followOpen{}, followRequestBody{}, false
	}
	rawReq, ok := open.Payload.Args["request"]
	if !ok {
		_ = conn.Close(websocket.StatusPolicyViolation, "")
		return nil, followOpen{}, followRequestBody{}, false
	}
	if _, bad := open.Payload.Args["_request"]; bad {
		_ = conn.Close(websocket.StatusPolicyViolation, "")
		return nil, followOpen{}, followRequestBody{}, false
	}
	var req followRequestBody
	if err := json.Unmarshal(rawReq, &req); err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "")
		return nil, followOpen{}, followRequestBody{}, false
	}
	return conn, open, req, true
}

func writeWS(t *testing.T, conn *websocket.Conn, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal ws frame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
}

func TestFollowSessionTrimmedSnapshotAndBoundedEvents(t *testing.T) {
	const sessionID = "session-test-follow"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, open, req, ok := acceptFollow(t, w, r)
		if !ok {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		if open.Type != "open" || open.StreamID != "f1" || open.Endpoint != "session/follow" {
			t.Errorf("open = %+v", open)
		}
		if req.Address.Kind != "session" || req.Address.SessionID != sessionID {
			t.Errorf("follow address = %+v", req.Address)
		}
		if req.MaxMessages != 2 {
			t.Errorf("maxMessages = %d, want 2", req.MaxMessages)
		}
		records := []any{
			followRecord("user/message", 1, map[string]any{"text": markerText, "role": "user"}),
			followRecord("tool/call", 2, map[string]any{"tool": "bash", "input": markerText}),
			followRecord("assistant/message", 3, map[string]any{"text": markerText}),
		}
		writeWS(t, conn, muxItem(map[string]any{
			"type":        "snapshot",
			"header":      map[string]any{"id": sessionID},
			"cursor":      int64(42),
			"records":     records,
			"hasMore":     true,
			"projections": map[string]any{"values": map[string]any{"title": "private-title"}},
		}))
		for i := 0; i < 3; i++ {
			writeWS(t, conn, muxItem(followRecord("assistant/message", int64(10+i), map[string]any{"text": markerText})))
		}
		// Let the client hit its bound and cancel; do not require an end frame.
		readCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		_, _, _ = conn.Read(readCtx)
	}))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	result, err := client.FollowSession(context.Background(), sessionID, 2)
	if err != nil {
		t.Fatalf("FollowSession: %v", err)
	}
	if result.SessionID != sessionID || result.Cursor != 42 || !result.HasMore {
		t.Fatalf("result metadata = %+v", result)
	}
	if len(result.Records) != 2 || !result.Truncated {
		t.Fatalf("records len/truncated = %d/%v, want 2/true", len(result.Records), result.Truncated)
	}
	if len(result.Events) != 2 || result.EventCount != 2 {
		t.Fatalf("events len/count = %d/%d, want 2/2", len(result.Events), result.EventCount)
	}
	if result.Records[0].Type != "user/message" || result.Records[0].Seq != 1 {
		t.Fatalf("record[0] = %+v", result.Records[0])
	}
	for _, record := range append(append([]FollowRecord{}, result.Records...), result.Events...) {
		if record.DataBytes == 0 || len(record.DataKeys) == 0 {
			t.Fatalf("missing metadata: %+v", record)
		}
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), markerText) || strings.Contains(string(encoded), "private-title") {
		t.Fatalf("follow output leaked raw message data: %s", encoded)
	}
	if strings.Contains(string(encoded), `"data"`) {
		t.Fatalf("follow output contains raw data field: %s", encoded)
	}
}

func TestFollowSessionEndsAndIdleAreBounded(t *testing.T) {
	const sessionID = "session-test-end"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, ok := acceptFollow(t, w, r)
		if !ok {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		writeWS(t, conn, muxItem(map[string]any{
			"type":        "snapshot",
			"header":      map[string]any{"id": sessionID},
			"cursor":      int64(7),
			"records":     []any{followRecord("user/message", 1, map[string]any{"text": markerText})},
			"hasMore":     false,
			"projections": map[string]any{},
		}))
		writeWS(t, conn, muxItem(followRecord("assistant/message", 2, map[string]any{"text": markerText})))
		writeWS(t, conn, map[string]any{"type": "end", "streamId": "f1"})
	}))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	result, err := client.FollowSession(context.Background(), sessionID, 5)
	if err != nil {
		t.Fatalf("FollowSession end: %v", err)
	}
	if !result.Ended || len(result.Events) != 1 || result.EventCount != 1 {
		t.Fatalf("result = %+v", result)
	}

	// Snapshot then silence: the client must return after its short idle window
	// instead of waiting for the overall context timeout.
	idleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, ok := acceptFollow(t, w, r)
		if !ok {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		writeWS(t, conn, muxItem(map[string]any{
			"type":        "snapshot",
			"header":      map[string]any{"id": sessionID},
			"cursor":      int64(9),
			"records":     []any{},
			"hasMore":     false,
			"projections": map[string]any{},
		}))
		readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, _, _ = conn.Read(readCtx)
	}))
	defer idleSrv.Close()
	idleClient, _ := New(idleSrv.URL, cred)
	start := time.Now()
	idleResult, err := idleClient.FollowSession(context.Background(), sessionID, 5)
	if err != nil {
		t.Fatalf("FollowSession idle: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("idle follow took %s, want bounded short read", time.Since(start))
	}
	if idleResult.Cursor != 9 || idleResult.Ended || len(idleResult.Events) != 0 {
		t.Fatalf("idle result = %+v", idleResult)
	}
}

func TestFollowSessionAuthErrorAndMalformed(t *testing.T) {
	cred := writeTestCredentials(t, testSecret, 0o600)

	t.Run("auth failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()
		client, _ := New(srv.URL, cred)
		_, err := client.FollowSession(context.Background(), "session-auth", 2)
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized {
			t.Fatalf("error = %v, want HTTP 401", err)
		}
		if strings.Contains(err.Error(), "dsh-auth-") {
			t.Fatalf("error leaked cookie: %v", err)
		}
	})

	for _, tc := range []struct {
		name  string
		frame any
	}{
		{"malformed json", "{"},
		{"wrong stream", map[string]any{"type": "item", "streamId": "other", "value": map[string]any{}}},
		{"unsupported type", map[string]any{"type": "item", "streamId": "f1", "value": map[string]any{"type": "weird"}}},
		{"malformed event", map[string]any{"type": "item", "streamId": "f1", "value": map[string]any{"type": "event", "event": map[string]any{"type": "x"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, _, _, ok := acceptFollow(t, w, r)
				if !ok {
					return
				}
				defer conn.Close(websocket.StatusNormalClosure, "")
				if s, ok := tc.frame.(string); ok {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					_ = conn.Write(ctx, websocket.MessageText, []byte(s))
					return
				}
				writeWS(t, conn, tc.frame)
			}))
			defer srv.Close()
			client, _ := New(srv.URL, cred)
			if _, err := client.FollowSession(context.Background(), "session-malformed", 2); err == nil {
				t.Fatal("malformed follow response was accepted")
			}
		})
	}
}

func TestFollowSessionClampsMaxMessagesAndChecksContext(t *testing.T) {
	const sessionID = "session-test-bound"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, req, ok := acceptFollow(t, w, r)
		if !ok {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		if req.MaxMessages != MaxMaxMessages {
			t.Errorf("maxMessages = %d, want clamp %d", req.MaxMessages, MaxMaxMessages)
		}
		writeWS(t, conn, muxItem(map[string]any{
			"type":        "snapshot",
			"header":      map[string]any{"id": sessionID},
			"cursor":      int64(1),
			"records":     []any{},
			"hasMore":     false,
			"projections": map[string]any{},
		}))
		writeWS(t, conn, map[string]any{"type": "end", "streamId": "f1"})
	}))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	if _, err := client.FollowSession(context.Background(), sessionID, 9999); err != nil {
		t.Fatalf("FollowSession clamp: %v", err)
	}
	if _, err := client.FollowSession(context.Background(), "bad/session", 2); err == nil {
		t.Fatal("invalid session id accepted")
	}
}

func TestFollowSessionStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, ok := acceptFollow(t, w, r)
		if !ok {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		writeWS(t, conn, map[string]any{
			"type": "error", "streamId": "f1",
			"error": map[string]any{"code": "session/not-found", "message": "missing", "details": map[string]any{}},
		})
	}))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	_, err := client.FollowSession(context.Background(), "session-missing", 2)
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.Code != "session/not-found" {
		t.Fatalf("error = %v, want RemoteError session/not-found", err)
	}
	if strings.Contains(err.Error(), "dsh-auth-") {
		t.Fatalf("error leaked cookie: %v", err)
	}
}

func TestFollowSessionCloseBeforeSnapshot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, ok := acceptFollow(t, w, r)
		if !ok {
			return
		}
		_ = conn.Close(websocket.StatusGoingAway, "")
	}))
	defer srv.Close()
	cred := writeTestCredentials(t, testSecret, 0o600)
	client, _ := New(srv.URL, cred)
	if _, err := client.FollowSession(context.Background(), "session-closed", 2); err == nil {
		t.Fatal("closed stream before snapshot was accepted")
	}
}
