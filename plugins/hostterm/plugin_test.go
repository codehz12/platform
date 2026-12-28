package hostterm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/pkg/pluginkit"
)

type recordedWrite struct {
	StreamID string
	Mode     pluginkit.Mode
	Content  string
	Payload  []byte
}

type fakeHost struct {
	mu         sync.Mutex
	sessionID  string
	registered []string
	opens      []pluginkit.StreamSpec
	writes     []recordedWrite
	seq        int
	changed    chan struct{}
}

func newFakeHost() *fakeHost {
	return &fakeHost{sessionID: "s-1", changed: make(chan struct{}, 1)}
}

func (h *fakeHost) signal() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

func (h *fakeHost) SessionGet(ctx context.Context) (string, string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	return h.sessionID, "/tmp", nil
}

func (h *fakeHost) InstanceRegister(ctx context.Context, capability, instanceID string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	h.mu.Lock()
	h.registered = append(h.registered, instanceID)
	h.mu.Unlock()
	h.signal()
	return nil
}

func (h *fakeHost) InstanceUnregister(ctx context.Context, instanceID string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (h *fakeHost) StreamOpen(ctx context.Context, spec pluginkit.StreamSpec) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	h.mu.Lock()
	h.seq++
	id := fmt.Sprintf("st-%d", h.seq)
	h.opens = append(h.opens, spec)
	h.mu.Unlock()
	h.signal()
	return id, nil
}

func (h *fakeHost) StreamWrite(ctx context.Context, req pluginkit.WriteRequest) (uint64, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	h.mu.Lock()
	h.writes = append(h.writes, recordedWrite{
		StreamID: req.StreamID,
		Mode:     req.Mode,
		Content:  req.Content,
		Payload:  append([]byte(nil), req.Payload...),
	})
	h.mu.Unlock()
	h.signal()
	return uint64(len(h.writes)), nil
}

func (h *fakeHost) waitFor(t *testing.T, what string, pred func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if pred() {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

type fakeAdapter struct {
	mu       sync.Mutex
	sessions []hostSession
	listErr  error
	command  attachSpec
}

func newFakeAdapter() *fakeAdapter {
	return &fakeAdapter{
		sessions: []hostSession{{
			Source: "tmux", Key: "$0", Name: "work", Cols: 80, Rows: 24,
		}},
		command: attachSpec{path: "/bin/sh", args: []string{"-c", script}},
	}
}

const script = "printf 'HOSTTERM-READY-%s\\n' ok\nwhile IFS= read -r line; do printf 'HOSTTERM-ECHO-%s\\n' \"$line\"; done\n"

func (a *fakeAdapter) Source() string { return "tmux" }

func (a *fakeAdapter) List(ctx context.Context) ([]hostSession, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.listErr != nil {
		return nil, a.listErr
	}
	return append([]hostSession(nil), a.sessions...), nil
}

func (a *fakeAdapter) AttachSpec(hostSession) (attachSpec, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.command, nil
}

func newTestPlugin(t *testing.T, adapter *fakeAdapter) (*plugin, *fakeHost) {
	t.Helper()
	h := newFakeHost()
	var adapters []sourceAdapter
	if adapter != nil {
		adapters = []sourceAdapter{adapter}
	}
	p := newWithAdapters(adapters)
	if err := p.Init(context.Background(), h); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return p, h
}

func mustRequest(t *testing.T, p *plugin, op, instanceID string, params map[string]any) map[string]any {
	t.Helper()
	res, err := p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: op,
		InstanceID: instanceID, Params: params,
	})
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	return res.Result
}

func requireHosttermCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	pe, ok := err.(*pluginkit.Error)
	if !ok || pe.Code != code {
		t.Fatalf("error = %#v, want code %s", err, code)
	}
}

func sessionsOf(t *testing.T, res map[string]any) []map[string]any {
	t.Helper()
	raw, ok := res["sessions"].([]map[string]any)
	if !ok {
		t.Fatalf("result = %#v", res)
	}
	return raw
}

func TestHosttermListRegistersStableIDsAndSorts(t *testing.T) {
	adapter := newFakeAdapter()
	adapter.sessions = []hostSession{
		{Source: "tmux", Key: "$0", Name: "no-created", Cols: 80, Rows: 24},
		{Source: "tmux", Key: "$1", Name: "created", Cols: 90, Rows: 30, CreatedAtMs: 2000, HasCreated: true},
		{Source: "tmux", Key: "$2", Name: "older", Cols: 80, Rows: 24, CreatedAtMs: 1000, HasCreated: true},
	}
	p, h := newTestPlugin(t, adapter)

	first := sessionsOf(t, mustRequest(t, p, "list", "", nil))
	if len(first) != 3 {
		t.Fatalf("first list = %#v", first)
	}
	if first[0]["name"] != "older" || first[1]["name"] != "created" || first[2]["name"] != "no-created" {
		t.Fatalf("sort order = %v, %v, %v", first[0]["name"], first[1]["name"], first[2]["name"])
	}
	ids := []string{first[0]["instanceId"].(string), first[1]["instanceId"].(string), first[2]["instanceId"].(string)}
	for _, id := range ids {
		if !strings.HasPrefix(id, "ht-") || len(id) != 35 {
			t.Fatalf("instanceId = %q", id)
		}
	}
	h.mu.Lock()
	if len(h.registered) != 3 {
		t.Fatalf("registered = %v", h.registered)
	}
	h.mu.Unlock()
	second := sessionsOf(t, mustRequest(t, p, "list", "", nil))
	if second[0]["instanceId"] != first[0]["instanceId"] || second[1]["instanceId"] != first[1]["instanceId"] || second[2]["instanceId"] != first[2]["instanceId"] {
		t.Fatalf("ids not stable: first=%v second=%v", first, second)
	}
	h.mu.Lock()
	if len(h.registered) != 3 {
		t.Fatalf("re-list registered duplicates: %v", h.registered)
	}
	h.mu.Unlock()
	if len(mustRequest(t, p, "list", "", nil)["sessions"].([]map[string]any)) != 3 {
		t.Fatal("unexpected sessions")
	}
}

func TestHosttermAttachResizeInputAndDetach(t *testing.T) {
	adapter := newFakeAdapter()
	p, h := newTestPlugin(t, adapter)
	list := sessionsOf(t, mustRequest(t, p, "list", "", nil))
	id := list[0]["instanceId"].(string)

	att := mustRequest(t, p, "attach", id, map[string]any{"cols": 90, "rows": 30})
	attachmentID, _ := att["attachmentId"].(string)
	if attachmentID == "" || !strings.HasPrefix(attachmentID, "ha-") {
		t.Fatalf("attachmentId = %q", attachmentID)
	}
	if att["cols"] != 90 || att["rows"] != 30 {
		t.Fatalf("attach sizes = %#v", att)
	}
	streams := att["streams"].(map[string]any)
	outID := streams["output"].(map[string]any)["streamId"].(string)
	inID := streams["input"].(map[string]any)["streamId"].(string)

	h.mu.Lock()
	if len(h.opens) != 2 || h.opens[0].Capability != pluginCapability ||
		h.opens[0].Content != contentOutput || h.opens[1].Content != contentInput || h.opens[0].InstanceID != id {
		t.Fatalf("stream opens = %#v", h.opens)
	}
	if len(h.writes) == 0 || h.writes[0].StreamID != outID || h.writes[0].Mode != modeReset || h.writes[0].Content != contentOutput {
		t.Fatalf("first writes = %#v", h.writes)
	}
	h.mu.Unlock()

	h.waitFor(t, "mux client initial output", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.writes {
			if w.StreamID == outID && w.Mode == modeDelta && bytes.Contains(w.Payload, []byte("HOSTTERM-READY-ok")) {
				return true
			}
		}
		return false
	})

	if err := p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: inID, Mode: modeDelta, Content: contentInput, Payload: []byte("ping\n"),
	}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	h.waitFor(t, "mux client echo", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.writes {
			if w.StreamID == outID && w.Mode == modeDelta && bytes.Contains(w.Payload, []byte("HOSTTERM-ECHO-ping")) {
				return true
			}
		}
		return false
	})

	resized := mustRequest(t, p, "resize", id, map[string]any{"attachmentId": attachmentID, "cols": 100, "rows": 40})
	if resized["cols"] != 100 || resized["rows"] != 40 {
		t.Fatalf("resize result = %#v", resized)
	}
	if got := mustRequest(t, p, "detach", id, map[string]any{"attachmentId": attachmentID}); got["detached"] != true {
		t.Fatalf("detach result = %#v", got)
	}
	h.waitFor(t, "hostterm end frame", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.writes {
			if w.StreamID == outID && w.Mode == modeEnd && w.Content == contentExit {
				var payload struct {
					Reason string `json:"reason"`
				}
				if json.Unmarshal(w.Payload, &payload) == nil && payload.Reason == "detached" {
					return true
				}
			}
		}
		return false
	})
	// Idempotent detach and no kill operation.
	if got := mustRequest(t, p, "detach", id, map[string]any{"attachmentId": attachmentID}); got["detached"] != true {
		t.Fatalf("second detach = %#v", got)
	}
	if got := mustRequest(t, p, "detach", id, map[string]any{"attachmentId": "ha-missing"}); got["detached"] != true {
		t.Fatalf("missing detach = %#v", got)
	}
	if _, err := p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: "kill", InstanceID: id,
	}); err == nil {
		t.Fatal("kill operation should be unsupported")
	} else {
		requireHosttermCode(t, err, "protocol.unsupported")
	}
}

func TestHosttermAttachSessionNotFoundAndValidation(t *testing.T) {
	adapter := newFakeAdapter()
	p, _ := newTestPlugin(t, adapter)
	list := sessionsOf(t, mustRequest(t, p, "list", "", nil))
	id := list[0]["instanceId"].(string)
	_, err := p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: "attach", InstanceID: id,
		Params: map[string]any{"cols": 0},
	})
	requireHosttermCode(t, err, "hostterm.invalid_size")

	adapter.mu.Lock()
	adapter.sessions = nil
	adapter.mu.Unlock()
	_, err = p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: "attach", InstanceID: id,
	})
	requireHosttermCode(t, err, "hostterm.session_not_found")

	_, err = p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: "resize", InstanceID: id,
		Params: map[string]any{"attachmentId": "ha-missing", "cols": 10, "rows": 10},
	})
	requireHosttermCode(t, err, "hostterm.attachment_not_found")
}

func TestHosttermStreamClosedNoticeReleasesAttachment(t *testing.T) {
	adapter := newFakeAdapter()
	p, h := newTestPlugin(t, adapter)
	id := sessionsOf(t, mustRequest(t, p, "list", "", nil))[0]["instanceId"].(string)
	att := mustRequest(t, p, "attach", id, nil)
	streams := att["streams"].(map[string]any)
	inID := streams["input"].(map[string]any)["streamId"].(string)
	_ = inID

	// Simulate the kernel expiring the client's stream after a disconnect.
	notice := []byte(`{"streamId":"` + streams["output"].(map[string]any)["streamId"].(string) + `"}`)
	if err := p.HandleNotice(context.Background(), "plugin.stream.closed", notice); err != nil {
		t.Fatalf("HandleNotice: %v", err)
	}
	p.mu.Lock()
	if len(p.attachments) != 0 || len(p.byStream) != 0 {
		p.mu.Unlock()
		t.Fatalf("attachment/stream maps not cleared")
	}
	p.mu.Unlock()
	h.waitFor(t, "detached end frame from notice", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.writes {
			if w.Mode == modeEnd && w.Content == contentExit {
				var payload struct {
					Reason string `json:"reason"`
				}
				if json.Unmarshal(w.Payload, &payload) == nil && payload.Reason == "detached" {
					return true
				}
			}
		}
		return false
	})
	// Re-delivering the notice is harmless.
	if err := p.HandleNotice(context.Background(), "plugin.stream.closed", notice); err != nil {
		t.Fatalf("repeat HandleNotice: %v", err)
	}
	if err := p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: inID, Mode: modeDelta, Payload: []byte("x")}); err == nil {
		t.Fatal("Apply after notice should fail")
	} else {
		requireHosttermCode(t, err, "stream.not_found")
	}
}

func TestHosttermUnavailableAndNoAdapters(t *testing.T) {
	if caps := newWithAdapters(nil).Capabilities(); len(caps) != 0 {
		t.Fatalf("no-adapter caps = %v", caps)
	}
	h := newFakeHost()
	p := newWithAdapters(nil)
	if err := p.Init(context.Background(), h); err == nil {
		t.Fatal("Init without adapters should fail")
	}
	adapter := newFakeAdapter()
	adapter.listErr = fmt.Errorf("socket permission denied /run/screen")
	p2, _ := newTestPlugin(t, adapter)
	_, err := p2.HandleRequest(context.Background(), pluginkit.Request{
		SessionID: "s-1", Capability: pluginCapability, Op: "list",
	})
	requireHosttermCode(t, err, "hostterm.unavailable")
}

func TestHosttermShutdownEndsAttachments(t *testing.T) {
	adapter := newFakeAdapter()
	p, h := newTestPlugin(t, adapter)
	id := sessionsOf(t, mustRequest(t, p, "list", "", nil))[0]["instanceId"].(string)
	att := mustRequest(t, p, "attach", id, nil)
	outID := att["streams"].(map[string]any)["output"].(map[string]any)["streamId"].(string)
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	h.waitFor(t, "shutdown end frame", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.writes {
			if w.StreamID == outID && w.Mode == modeEnd {
				return true
			}
		}
		return false
	})
}
