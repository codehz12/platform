package kernel

import (
	"context"
	"sync"
	"testing"
	"time"

	"platform/pkg/protocol"
)

type fakeDSHRemote struct {
	mu          sync.Mutex
	ready       bool
	calls       []string
	offset      int
	limit       int
	sessionID   string
	maxMessages int
	listErr     error
	snapErr     error
}

func (f *fakeDSHRemote) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready
}

func (f *fakeDSHRemote) List(_ context.Context, offset, limit int) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "sessions.list")
	f.offset, f.limit = offset, limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	return map[string]any{
		"sessions": []any{}, "total": 0, "offset": offset, "limit": limit,
		"hasMore": false, "generatedAtMs": int64(123),
	}, nil
}

func (f *fakeDSHRemote) Snapshot(_ context.Context, sessionID string, maxMessages int) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "sessions.snapshot")
	f.sessionID, f.maxMessages = sessionID, maxMessages
	if f.snapErr != nil {
		return nil, f.snapErr
	}
	return map[string]any{
		"sessionId": sessionID, "cursor": 0, "hasMore": false, "messages": []any{},
		"omittedRecords": 0, "truncated": false, "generatedAtMs": int64(123),
	}, nil
}

func TestE2EDSHRemoteProtocolAndWelcome(t *testing.T) {
	fake := &fakeDSHRemote{ready: true}
	s := newE2EStackWithOptions(t, e2eStackOptions{dshRemote: fake})
	dev := s.pairDevice("dshremote-e2e")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if !e2eContains(welcome.Capabilities, "dshremote.v1") {
		t.Fatalf("welcome capabilities = %v, want dshremote.v1", welcome.Capabilities)
	}
	if e2eContains(welcome.Capabilities, webappRuntimeCapability) {
		t.Fatalf("welcome leaked internal runtime capability: %v", welcome.Capabilities)
	}
	if _, _ = c.requestOK(ctx, "dshremote.v1", "sessions.list", "", map[string]any{"limit": 10, "offset": 5}, nil); fake.limit != 10 || fake.offset != 5 {
		t.Fatalf("service list params = offset %d limit %d, want 5/10", fake.offset, fake.limit)
	}
	if _, _ = c.requestOK(ctx, "dshremote.v1", "sessions.snapshot", "", map[string]any{"sessionId": "session-abc", "maxMessages": 3}, nil); fake.sessionID != "session-abc" || fake.maxMessages != 3 {
		t.Fatalf("service snapshot params = %q/%d", fake.sessionID, fake.maxMessages)
	}
	if _, _ = c.requestOK(ctx, "dshremote.v1", "sessions.list", "", nil, nil); fake.limit != 20 || fake.offset != 0 {
		t.Fatalf("default list params = offset %d limit %d, want 0/20", fake.offset, fake.limit)
	}
	if _, _ = c.requestOK(ctx, "dshremote.v1", "sessions.snapshot", "", map[string]any{"sessionId": "session-abc"}, nil); fake.maxMessages != 20 {
		t.Fatalf("default snapshot maxMessages = %d, want 20", fake.maxMessages)
	}

	c.expectError(ctx, "dshremote.v1", "sessions.page", "", map[string]any{"sessionId": "session-abc"}, "protocol.unsupported")
	for name, params := range map[string]map[string]any{
		"unknown field":      {"limit": 20, "extra": 1},
		"limit zero":         {"limit": 0},
		"limit too large":    {"limit": 51},
		"limit fractional":   {"limit": 1.5},
		"offset negative":    {"offset": -1},
		"offset too large":   {"offset": 10001},
		"missing session":    {},
		"session wrong type": {"sessionId": 7},
		"session bad chars":  {"sessionId": "session/abc"},
		"maxMessages zero":   {"sessionId": "session-abc", "maxMessages": 0},
		"maxMessages large":  {"sessionId": "session-abc", "maxMessages": 51},
		"snapshot unknown":   {"sessionId": "session-abc", "extra": true},
	} {
		op := "sessions.list"
		if _, ok := params["sessionId"]; ok || name == "missing session" || name == "session wrong type" || name == "session bad chars" || name == "maxMessages zero" || name == "maxMessages large" || name == "snapshot unknown" {
			op = "sessions.snapshot"
		}
		c.expectError(ctx, "dshremote.v1", op, "", params, "dshremote.invalid_request")
	}
	fake.listErr = protocol.NewError("dshremote.session_not_found", "missing", false)
	c.expectError(ctx, "dshremote.v1", "sessions.list", "", nil, "dshremote.session_not_found")
	fake.listErr = nil
	fake.snapErr = protocol.NewError("dshremote.unavailable", "down", true)
	c.expectError(ctx, "dshremote.v1", "sessions.snapshot", "", map[string]any{"sessionId": "session-abc"}, "dshremote.unavailable")
}

func TestE2EDSHRemoteHiddenWhenNotReady(t *testing.T) {
	fake := &fakeDSHRemote{ready: false}
	s := newE2EStackWithOptions(t, e2eStackOptions{dshRemote: fake})
	dev := s.pairDevice("dshremote-hidden")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if e2eContains(welcome.Capabilities, "dshremote.v1") {
		t.Fatalf("not-ready service advertised dshremote.v1: %v", welcome.Capabilities)
	}
	c.expectError(ctx, "dshremote.v1", "sessions.list", "", nil, "dshremote.unavailable")
	if len(fake.calls) != 0 {
		t.Fatalf("not-ready service was called: %v", fake.calls)
	}
}

func TestE2EDSHRemoteNilKeepsP0P1(t *testing.T) {
	s := newE2EStackWithOptions(t, e2eStackOptions{})
	dev := s.pairDevice("dshremote-nil")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, welcome := s.connect(ctx, dev)
	if e2eContains(welcome.Capabilities, "dshremote.v1") {
		t.Fatalf("nil service advertised dshremote.v1: %v", welcome.Capabilities)
	}
	c.expectError(ctx, "dshremote.v1", "sessions.list", "", nil, "dshremote.unavailable")
}
