package stream

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"platform/pkg/protocol"
)

// ---------------------------------------------------------------------------
// 测试替身
// ---------------------------------------------------------------------------

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeAttachment struct {
	id       string
	mu       sync.Mutex
	frames   [][]byte
	failNext int
	changed  chan struct{}
}

func newFakeAttachment(id string) *fakeAttachment {
	return &fakeAttachment{id: id, changed: make(chan struct{})}
}

func (a *fakeAttachment) ID() string { return a.id }

func (a *fakeAttachment) Send(raw []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failNext > 0 {
		a.failNext--
		a.wakeLocked()
		return errors.New("fake attachment: send failed")
	}
	a.frames = append(a.frames, append([]byte(nil), raw...))
	a.wakeLocked()
	return nil
}

func (a *fakeAttachment) wakeLocked() {
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *fakeAttachment) failNextSends(n int) {
	a.mu.Lock()
	a.failNext = n
	a.mu.Unlock()
}

func (a *fakeAttachment) snap() (<-chan struct{}, [][]byte, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	frames := make([][]byte, len(a.frames))
	copy(frames, a.frames)
	return a.changed, frames, a.failNext
}

func (a *fakeAttachment) framesSnapshot() [][]byte {
	_, frames, _ := a.snap()
	return frames
}

func (a *fakeAttachment) waitCount(t *testing.T, n int) [][]byte {
	t.Helper()
	waitCond(t, "attachment frame count >= "+strconv.Itoa(n), func() (<-chan struct{}, bool) {
		ch, frames, _ := a.snap()
		return ch, len(frames) >= n
	})
	return a.framesSnapshot()
}

func (a *fakeAttachment) waitAck(t *testing.T, seq uint64) {
	t.Helper()
	waitCond(t, fmt.Sprintf("ack seq %d", seq), func() (<-chan struct{}, bool) {
		ch, frames, _ := a.snap()
		for _, raw := range frames {
			h, _, err := protocol.Decode(raw, protocol.DefaultLimits())
			if err == nil && h.Kind == protocol.KindAck && h.Seq == seq {
				return ch, true
			}
		}
		return ch, false
	})
}

func (a *fakeAttachment) ackCount(seq uint64) int {
	frames := a.framesSnapshot()
	n := 0
	for _, raw := range frames {
		h, _, err := protocol.Decode(raw, protocol.DefaultLimits())
		if err == nil && h.Kind == protocol.KindAck && h.Seq == seq {
			n++
		}
	}
	return n
}

type applyRecord struct {
	pluginID string
	streamID string
	seq      uint64
	frame    InFrame
}

type fakeApplier struct {
	mu          sync.Mutex
	fn          func(context.Context, string, string, uint64, InFrame) error
	calls       []applyRecord
	inFlight    int
	maxInFlight int
	changed     chan struct{}
}

func newFakeApplier(fn func(context.Context, string, string, uint64, InFrame) error) *fakeApplier {
	return &fakeApplier{fn: fn, changed: make(chan struct{})}
}

func (a *fakeApplier) Apply(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error {
	a.mu.Lock()
	a.inFlight++
	if a.inFlight > a.maxInFlight {
		a.maxInFlight = a.inFlight
	}
	a.calls = append(a.calls, applyRecord{pluginID: pluginID, streamID: streamID, seq: seq, frame: f})
	fn := a.fn
	a.wakeLocked()
	a.mu.Unlock()

	var err error
	if fn != nil {
		err = fn(ctx, pluginID, streamID, seq, f)
	}

	a.mu.Lock()
	a.inFlight--
	a.wakeLocked()
	a.mu.Unlock()
	return err
}

func (a *fakeApplier) wakeLocked() {
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *fakeApplier) snap() (<-chan struct{}, []applyRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	calls := make([]applyRecord, len(a.calls))
	copy(calls, a.calls)
	return a.changed, calls
}

func (a *fakeApplier) waitCalls(t *testing.T, n int) []applyRecord {
	t.Helper()
	waitCond(t, "applier calls >= "+strconv.Itoa(n), func() (<-chan struct{}, bool) {
		ch, calls := a.snap()
		return ch, len(calls) >= n
	})
	_, calls := a.snap()
	return calls
}

func (a *fakeApplier) callRecords() []applyRecord {
	_, calls := a.snap()
	return calls
}

func (a *fakeApplier) maxConcurrent() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.maxInFlight
}

type fakeNotifier struct {
	mu      sync.Mutex
	events  []string
	changed chan struct{}
	block   chan struct{} // 非 nil 时 StreamClosed 在此阻塞，用于验证不阻塞关键路径
	started chan struct{} // 非 nil 时 StreamClosed 进入后发信号
}

func newFakeNotifier(block chan struct{}) *fakeNotifier {
	return &fakeNotifier{changed: make(chan struct{}, 1), block: block}
}

func (n *fakeNotifier) StreamClosed(pluginID, streamID string) {
	if n.started != nil {
		select {
		case n.started <- struct{}{}:
		default:
		}
	}
	if n.block != nil {
		<-n.block
	}
	n.mu.Lock()
	n.events = append(n.events, pluginID+":"+streamID)
	n.mu.Unlock()
	select {
	case n.changed <- struct{}{}:
	default:
	}
}

func (n *fakeNotifier) snap() (<-chan struct{}, []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ev := make([]string, len(n.events))
	copy(ev, n.events)
	return n.changed, ev
}

func (n *fakeNotifier) waitEvent(t *testing.T, want string) {
	t.Helper()
	waitCond(t, "notifier event "+want, func() (<-chan struct{}, bool) {
		ch, events := n.snap()
		for _, e := range events {
			if e == want {
				return ch, true
			}
		}
		return ch, false
	})
}

// ---------------------------------------------------------------------------
// 通用测试辅助
// ---------------------------------------------------------------------------

func waitCond(t *testing.T, what string, snap func() (<-chan struct{}, bool)) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		ch, ok := snap()
		if ok {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func waitStreamState(t *testing.T, m *Manager, id, what string, cond func(s *stream) bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		s := m.streams[id]
		if s != nil {
			ch := s.notify
			ok := cond(s)
			m.mu.Unlock()
			if ok {
				return
			}
			select {
			case <-ch:
				continue
			case <-deadline.C:
				t.Fatalf("timed out waiting for %s", what)
			}
		}
		m.mu.Unlock()
		t.Fatalf("stream %s disappeared while waiting for %s", id, what)
	}
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error code %s, got nil", code)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		t.Fatalf("want protocol error code %s, got %T: %v", code, err, err)
	}
	if pe.Code != code {
		t.Fatalf("want error code %s, got %s (%v)", code, pe.Code, err)
	}
}

func newTestManager(t *testing.T, mutate func(*Options)) (*Manager, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	opts := Options{Now: clk.Now, SweepInterval: time.Hour}
	if mutate != nil {
		mutate(&opts)
	}
	m := NewManager(opts)
	t.Cleanup(func() { _ = m.Close() })
	return m, clk
}

func openStream(t *testing.T, m *Manager, pluginID, instanceID string, dir protocol.Direction, retention int) string {
	t.Helper()
	id, err := m.Open(context.Background(), pluginID, OpenSpec{
		SessionID:      "s-1",
		PluginID:       pluginID,
		Capability:     "test.cap",
		InstanceID:     instanceID,
		Direction:      dir,
		Content:        "test.content",
		RetentionBytes: retention,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return id
}

func decodeFrame(t *testing.T, raw []byte) (protocol.Header, []byte) {
	t.Helper()
	h, payload, err := protocol.Decode(raw, protocol.DefaultLimits())
	if err != nil {
		t.Fatalf("protocol.Decode: %v", err)
	}
	return h, payload
}

func decodeAll(t *testing.T, frames [][]byte) []protocol.Header {
	t.Helper()
	out := make([]protocol.Header, 0, len(frames))
	for _, raw := range frames {
		h, _ := decodeFrame(t, raw)
		out = append(out, h)
	}
	return out
}

func withStream(t *testing.T, m *Manager, id string, fn func(s *stream)) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.streams[id]
	if s == nil {
		t.Fatalf("stream %s not found", id)
	}
	fn(s)
}

func ensureNoFrame(t *testing.T, a *fakeAttachment, count int, d time.Duration) {
	t.Helper()
	ch, frames, _ := a.snap()
	if len(frames) > count {
		t.Fatalf("unexpected frame: frame count %d > %d", len(frames), count)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
		ch2, frames2, _ := a.snap()
		if len(frames2) > count {
			t.Fatalf("unexpected frame: frame count %d > %d", len(frames2), count)
		}
		// 可能只是无关状态变化（如发送失败唤醒）；给剩余时间一个兜底，
		// 但不再等待新的状态变化。
		if ch2 != nil {
			select {
			case <-ch2:
				_, frames3, _ := a.snap()
				if len(frames3) > count {
					t.Fatalf("unexpected frame: frame count %d > %d", len(frames3), count)
				}
			case <-timer.C:
			}
		}
	case <-timer.C:
	}
}

// ---------------------------------------------------------------------------
// Open / 配置
// ---------------------------------------------------------------------------

func TestOpenValidationAndDefaults(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) {
		o.RetentionBytes = 100
		o.WindowBytes = 50
		o.MaxStreams = 2
	})
	base := OpenSpec{
		SessionID:  "s-1",
		PluginID:   "p1",
		Capability: "test.cap",
		Direction:  protocol.DirectionServerToClient,
		Content:    "test.content",
	}
	cases := []struct {
		name   string
		plugin string
		mutate func(*OpenSpec)
		code   string
	}{
		{"empty plugin", "", func(s *OpenSpec) {}, "protocol.bad_frame"},
		{"empty session", "p1", func(s *OpenSpec) { s.SessionID = "" }, "protocol.bad_frame"},
		{"empty capability", "p1", func(s *OpenSpec) { s.Capability = "" }, "protocol.bad_frame"},
		{"empty content", "p1", func(s *OpenSpec) { s.Content = "" }, "protocol.bad_frame"},
		{"empty direction", "p1", func(s *OpenSpec) { s.Direction = "" }, "protocol.bad_frame"},
		{"bad direction", "p1", func(s *OpenSpec) { s.Direction = "sideways" }, "protocol.bad_frame"},
		{"negative retention", "p1", func(s *OpenSpec) { s.RetentionBytes = -1 }, "protocol.bad_frame"},
		{"foreign plugin", "p1", func(s *OpenSpec) { s.PluginID = "p2" }, "permission.denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := base
			tc.mutate(&spec)
			_, err := m.Open(context.Background(), tc.plugin, spec)
			wantCode(t, err, tc.code)
		})
	}

	// 零值回退默认。
	mdef, _ := newTestManager(t, nil)
	mdef.mu.Lock()
	if mdef.windowBytes != 256<<10 || mdef.retentionBytes != 1<<20 ||
		mdef.noAttach != 5*time.Minute || mdef.maxStreams != defaultMaxStreams ||
		mdef.maxTotalBytes != defaultMaxTotalBytes || mdef.limits.MaxPayload != 64<<10 {
		t.Fatalf("zero options did not fall back to defaults: %+v limits=%+v", mdef, mdef.limits)
	}
	mdef.mu.Unlock()

	// streamId 不可预测且唯一。
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		id, err := m.Open(context.Background(), "p1", base)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if len(id) < len("st-")+16 || id[:3] != "st-" {
			t.Fatalf("unexpected streamId %q", id)
		}
		if ids[id] {
			t.Fatalf("duplicate streamId %q", id)
		}
		ids[id] = true
	}
	// MaxStreams=2 已满。
	_, err := m.Open(context.Background(), "p1", base)
	wantCode(t, err, "quota.exceeded")

	// retention: 0 用默认、插件可请求更小、超过默认截断。
	mret, _ := newTestManager(t, func(o *Options) { o.RetentionBytes = 100 })
	for _, tc := range []struct {
		request int
		want    int
	}{{0, 100}, {50, 50}, {500, 100}} {
		id := openStream(t, mret, "p1", "", protocol.DirectionServerToClient, tc.request)
		withStream(t, mret, id, func(s *stream) {
			if s.retentionBytes != tc.want {
				t.Fatalf("retention request %d: got %d want %d", tc.request, s.retentionBytes, tc.want)
			}
		})
	}
}

func TestOpenExpiredSweepFreesMaxStreams(t *testing.T) {
	m, clk := newTestManager(t, func(o *Options) { o.MaxStreams = 1 })
	id1 := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	_, err := m.Open(context.Background(), "p1", OpenSpec{SessionID: "s-1", Capability: "c", Direction: protocol.DirectionServerToClient, Content: "x"})
	wantCode(t, err, "quota.exceeded")
	// 未附着流超过保留期后，即使不依赖后台扫描，Open 也会先清理再检查上限。
	clk.Advance(5*time.Minute + time.Nanosecond)
	id2, err := m.Open(context.Background(), "p1", OpenSpec{SessionID: "s-1", Capability: "c", Direction: protocol.DirectionServerToClient, Content: "x"})
	if err != nil {
		t.Fatalf("Open after expiry: %v", err)
	}
	if id1 == id2 {
		t.Fatalf("unexpected reused streamId")
	}
	m.mu.Lock()
	_, oldExists := m.streams[id1]
	_, tomb := m.tombstones[id1]
	m.mu.Unlock()
	if oldExists || !tomb {
		t.Fatalf("expired stream not tombstoned: exists=%v tomb=%v", oldExists, tomb)
	}
}

// ---------------------------------------------------------------------------
// server→client
// ---------------------------------------------------------------------------

func TestServerToClientSeqSendAckEndReap(t *testing.T) {
	m, _ := newTestManager(t, nil)
	id := openStream(t, m, "p1", "i1", protocol.DirectionServerToClient, 0)
	conn := newFakeAttachment("c1")

	from, err := m.Attach(conn, id, 0)
	if err != nil || from != 1 {
		t.Fatalf("Attach: from=%d err=%v", from, err)
	}

	pe := protocol.NewError("pty.exit", "done", false)
	if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Content: "pty.output", Digest: "d1", Payload: []byte("hello")}); err != nil || seq != 1 {
		t.Fatalf("Write 1: seq=%d err=%v", seq, err)
	}
	if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeSnapshot, Content: "pty.output", Payload: []byte("snap")}); err != nil || seq != 2 {
		t.Fatalf("Write 2: seq=%d err=%v", seq, err)
	}
	if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeEnd, Error: pe, Payload: []byte("bye")}); err != nil || seq != 3 {
		t.Fatalf("Write end: seq=%d err=%v", seq, err)
	}

	frames := conn.waitCount(t, 3)
	headers := decodeAll(t, frames)
	for i, h := range headers {
		if h.V != 1 || h.Kind != protocol.KindFrame || h.SessionID != "s-1" || h.StreamID != id || h.Seq != uint64(i+1) {
			t.Fatalf("frame %d header mismatch: %+v", i, h)
		}
	}
	if headers[0].Mode != protocol.ModeDelta || headers[0].Content != "pty.output" || headers[0].Digest != "d1" {
		t.Fatalf("frame 1 fields: %+v", headers[0])
	}
	if headers[1].Mode != protocol.ModeSnapshot || headers[2].Mode != protocol.ModeEnd || headers[2].Error == nil || headers[2].Error.Code != "pty.exit" {
		t.Fatalf("frame modes/error: %+v %+v", headers[1], headers[2])
	}
	_, payload := decodeFrame(t, frames[0])
	if string(payload) != "hello" {
		t.Fatalf("frame 1 payload = %q", payload)
	}

	// end 后拒绝新写。
	_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("late")})
	wantCode(t, err, "stream.closed")

	// ack 1 幂等；ack 超过 sentSeq 明确报错。
	if err := m.Ack(conn, id, 1); err != nil {
		t.Fatalf("Ack 1: %v", err)
	}
	if err := m.Ack(conn, id, 1); err != nil {
		t.Fatalf("Ack 1 (idempotent): %v", err)
	}
	wantCode(t, m.Ack(conn, id, 99), "protocol.bad_frame")
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 1 || len(s.frames) != 2 || s.retainedBytes != len("snap")+len("bye") {
			t.Fatalf("after ack: acked=%d frames=%d retained=%d", s.ackedSeq, len(s.frames), s.retainedBytes)
		}
	})
	// ack 2 后只剩 end 帧；end 帧未确认前流仍可 attach。
	if err := m.Ack(conn, id, 2); err != nil {
		t.Fatalf("Ack 2: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if len(s.frames) != 1 || s.frames[0].seq != 3 {
			t.Fatalf("after ack 2 frames=%v", s.frames)
		}
	})
	// ack end（3）后立即回收，attach 返回 stream.not_found。
	if err := m.Ack(conn, id, 3); err != nil {
		t.Fatalf("Ack 3: %v", err)
	}
	m.mu.Lock()
	_, exists := m.streams[id]
	_, tomb := m.tombstones[id]
	m.mu.Unlock()
	if exists || tomb {
		t.Fatalf("reaped stream should be neither live nor tombstoned: exists=%v tomb=%v", exists, tomb)
	}
	_, err = m.Attach(conn, id, 3)
	wantCode(t, err, "stream.not_found")
}

func TestServerToClientWindowBlocksNewFrame(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) { o.WindowBytes = 10 })
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("123456")}); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("abcdef")}); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	// 第一帧 6 字节已发送；第二帧 6 字节会让未确认达到 12 > 10，必须等待 ack。
	conn.waitCount(t, 1)
	ensureNoFrame(t, conn, 1, 30*time.Millisecond)
	withStream(t, m, id, func(s *stream) {
		if s.sentSeq != 1 || s.sentBytes != 6 {
			t.Fatalf("window: sentSeq=%d sentBytes=%d, want 1/6", s.sentSeq, s.sentBytes)
		}
	})
	// ack 1 释放窗口，第二帧到达。
	if err := m.Ack(conn, id, 1); err != nil {
		t.Fatalf("Ack 1: %v", err)
	}
	frames := conn.waitCount(t, 2)
	if h, _ := decodeFrame(t, frames[1]); h.Seq != 2 {
		t.Fatalf("frame 2 seq = %d", h.Seq)
	}
	// 0 字节帧不受窗口阻塞。
	if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta}); err != nil {
		t.Fatalf("Write empty: %v", err)
	}
}

func TestWriteBackpressureRetentionUpdatesAck(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) { o.RetentionBytes = 10; o.WindowBytes = 64 })
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 10)}); err != nil || seq != 1 {
		t.Fatalf("Write 10: seq=%d err=%v", seq, err)
	}
	conn.waitCount(t, 1)

	started := make(chan struct{})
	result := make(chan struct {
		seq uint64
		err error
	}, 1)
	go func() {
		close(started)
		seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("x")})
		result <- struct {
			seq uint64
			err error
		}{seq, err}
	}()
	<-started
	select {
	case r := <-result:
		t.Fatalf("Write should have blocked on retention, got seq=%d err=%v", r.seq, r.err)
	case <-time.After(30 * time.Millisecond):
	}
	// 单帧超过本流保留上限：立即拒绝而不是永远阻塞。
	_, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 11)})
	wantCode(t, err, "quota.exceeded")

	// ack 释放空间后写入完成。
	if err := m.Ack(conn, id, 1); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	select {
	case r := <-result:
		if r.err != nil || r.seq != 2 {
			t.Fatalf("blocked Write = seq %d err %v", r.seq, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("blocked Write not released after ack")
	}
	conn.waitCount(t, 2)
}

func TestWriteTotalCacheRejects(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) {
		o.MaxTotalBytes = 10
		o.RetentionBytes = 100
		o.WindowBytes = 100
	})
	id1 := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	id2 := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	c1 := newFakeAttachment("c1")
	c2 := newFakeAttachment("c2")
	if _, err := m.Attach(c1, id1, 0); err != nil {
		t.Fatalf("Attach 1: %v", err)
	}
	if _, err := m.Attach(c2, id2, 0); err != nil {
		t.Fatalf("Attach 2: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id1, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 6)}); err != nil {
		t.Fatalf("Write stream 1: %v", err)
	}
	_, err := m.Write(context.Background(), "p1", id2, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 5)})
	wantCode(t, err, "quota.exceeded")
	c1.waitCount(t, 1)
	// 释放第一个流后可以写入。
	if err := m.Ack(c1, id1, 1); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id2, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 5)}); err != nil {
		t.Fatalf("Write stream 2 after ack: %v", err)
	}
	c2.waitCount(t, 1)
}

func TestWriteOwnershipDirectionAndValidation(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) { o.ProtocolLimits.MaxPayload = 4 })
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	_, err := m.Write(context.Background(), "p2", id, OutFrame{Mode: protocol.ModeDelta})
	wantCode(t, err, "permission.denied")
	_, err = m.Write(context.Background(), "p1", "missing", OutFrame{Mode: protocol.ModeDelta})
	wantCode(t, err, "stream.not_found")
	_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("12345")})
	wantCode(t, err, "protocol.bad_frame")
	_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: "bogus"})
	wantCode(t, err, "protocol.bad_frame")
	_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta})
	if err != nil {
		t.Fatalf("valid write: %v", err)
	}

	c2s := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	_, err = m.Write(context.Background(), "p1", c2s, OutFrame{Mode: protocol.ModeDelta})
	wantCode(t, err, "stream.wrong_direction")
}

func TestAttachCursorRetransmitAndOldAttachment(t *testing.T) {
	m, _ := newTestManager(t, nil)
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn1 := newFakeAttachment("c1")
	if from, err := m.Attach(conn1, id, 0); err != nil || from != 1 {
		t.Fatalf("Attach c1: from=%d err=%v", from, err)
	}
	for i := 0; i < 3; i++ {
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte{byte('a' + i)}}); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	conn1.waitCount(t, 3)
	if err := m.Ack(conn1, id, 1); err != nil {
		t.Fatalf("Ack 1: %v", err)
	}

	// cursor=2 在 [acked=1, sent=3] 内：Attach 把 ackedSeq 推进到 2、
	// 释放 ≤2 的帧（不重发 1/2），从 3 补发。
	conn2 := newFakeAttachment("c2")
	from, err := m.Attach(conn2, id, 2)
	if err != nil || from != 3 {
		t.Fatalf("Attach c2: from=%d err=%v", from, err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 2 {
			t.Fatalf("Attach cursor did not advance ackedSeq: got %d, want 2", s.ackedSeq)
		}
		if len(s.frames) != 1 || s.frames[0].seq != 3 {
			t.Fatalf("Attach cursor did not release frames <= cursor: %+v", s.frames)
		}
	})
	frames := conn2.waitCount(t, 1)
	if h, _ := decodeFrame(t, frames[0]); h.Seq != 3 {
		t.Fatalf("retransmitted seq = %d, want 3", h.Seq)
	}

	// 旧连接迟到 ack 被忽略。
	if err := m.Ack(conn1, id, 3); err != nil {
		t.Fatalf("old Ack: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 2 {
			t.Fatalf("old ack advanced ackedSeq to %d", s.ackedSeq)
		}
		if s.attID != "c2" {
			t.Fatalf("old ack changed attachment to %q", s.attID)
		}
	})
	// 新连接 ack 生效。
	if err := m.Ack(conn2, id, 3); err != nil {
		t.Fatalf("Ack c2: %v", err)
	}

	// 游标越界：高于已发送或低于已确认都返回 stream.expired。
	_, err = m.Attach(newFakeAttachment("c3"), id, 4)
	wantCode(t, err, "stream.expired")
	_, err = m.Attach(newFakeAttachment("c4"), id, 0)
	wantCode(t, err, "stream.expired")
	// 游标等于已发送：fromSeq=sentSeq+1，且不补发旧帧。
	conn4 := newFakeAttachment("c4b")
	from, err = m.Attach(conn4, id, 3)
	if err != nil || from != 4 {
		t.Fatalf("Attach c4: from=%d err=%v", from, err)
	}
	ensureNoFrame(t, conn4, 0, 30*time.Millisecond)
	// 新帧只发给新附着。
	if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("d")}); err != nil {
		t.Fatalf("Write 4: %v", err)
	}
	conn4.waitCount(t, 1)
	ensureNoFrame(t, conn2, 1, 30*time.Millisecond) // conn2 只有之前补发的 1 帧
	if err := m.Ack(conn2, id, 4); err != nil {     // 旧附着 ack 被忽略
		t.Fatalf("old Ack 4: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 3 {
			t.Fatalf("old ack 4 advanced to %d", s.ackedSeq)
		}
	})
	if err := m.Ack(conn4, id, 4); err != nil {
		t.Fatalf("Ack c4: %v", err)
	}
	// 不存在的流。
	_, err = m.Attach(conn4, "st-missing", 0)
	wantCode(t, err, "stream.not_found")
}

func TestNoAttachRetainsFramesAndSendFailureWaitsReattach(t *testing.T) {
	m, _ := newTestManager(t, nil)
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	// 无附着时写入仍保留，不丢帧。
	if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("one")}); err != nil || seq != 1 {
		t.Fatalf("Write 1: seq=%d err=%v", seq, err)
	}
	if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("two")}); err != nil || seq != 2 {
		t.Fatalf("Write 2: seq=%d err=%v", seq, err)
	}
	good := newFakeAttachment("good")
	if from, err := m.Attach(good, id, 0); err != nil || from != 1 {
		t.Fatalf("Attach good: from=%d err=%v", from, err)
	}
	good.waitCount(t, 2)

	// 发送失败：保留未确认缓存并解除附着，等待重附着后补发。
	id2 := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	bad := newFakeAttachment("bad")
	bad.failNextSends(1)
	if _, err := m.Attach(bad, id2, 0); err != nil {
		t.Fatalf("Attach bad: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id2, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("retry")}); err != nil {
		t.Fatalf("Write retry: %v", err)
	}
	waitStreamState(t, m, id2, "attachment cleared after send failure", func(s *stream) bool { return s.att == nil })
	withStream(t, m, id2, func(s *stream) {
		if len(s.frames) != 1 || s.ackedSeq != 0 || s.sentSeq != 1 {
			t.Fatalf("after send failure: frames=%d acked=%d sent=%d", len(s.frames), s.ackedSeq, s.sentSeq)
		}
	})
	good2 := newFakeAttachment("good2")
	if from, err := m.Attach(good2, id2, 0); err != nil || from != 1 {
		t.Fatalf("Attach good2: from=%d err=%v", from, err)
	}
	frames := good2.waitCount(t, 1)
	if h, payload := decodeFrame(t, frames[0]); h.Seq != 1 || string(payload) != "retry" {
		t.Fatalf("resent frame: %+v payload=%q", h, payload)
	}
}

func TestAckWrongDirectionAndUnknown(t *testing.T) {
	m, _ := newTestManager(t, nil)
	c2s := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, c2s, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	wantCode(t, m.Ack(conn, c2s, 1), "stream.wrong_direction")
	// 未知流 ack 被忽略。
	if err := m.Ack(conn, "st-missing", 1); err != nil {
		t.Fatalf("Ack unknown: %v", err)
	}
	// s2c 流上来自非当前附着的 ack 被忽略（不推进）。
	s2c := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	if _, err := m.Attach(conn, s2c, 0); err != nil {
		t.Fatalf("Attach s2c: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", s2c, OutFrame{Mode: protocol.ModeDelta}); err != nil {
		t.Fatalf("Write s2c: %v", err)
	}
	if err := m.Ack(newFakeAttachment("other"), s2c, 1); err != nil {
		t.Fatalf("Ack other: %v", err)
	}
	withStream(t, m, s2c, func(s *stream) {
		if s.ackedSeq != 0 {
			t.Fatalf("other conn ack advanced ackedSeq to %d", s.ackedSeq)
		}
	})
}

// ---------------------------------------------------------------------------
// 附着、过期、DetachAll、通知
// ---------------------------------------------------------------------------

func TestDetachDetachAllExpiryAndTombstone(t *testing.T) {
	m, clk := newTestManager(t, func(o *Options) { o.NoAttachRetention = 5 * time.Minute })
	notifier := newFakeNotifier(nil)
	m.SetNotifier(notifier)

	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn1 := newFakeAttachment("c1")
	if _, err := m.Attach(conn1, id, 0); err != nil {
		t.Fatalf("Attach c1: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("x")}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	conn1.waitCount(t, 1)
	// Detach 旧连接不解除当前附着。
	if err := m.Detach(newFakeAttachment("stale"), id); err != nil {
		t.Fatalf("Detach stale: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.att == nil || s.attID != "c1" {
			t.Fatalf("stale detach cleared attachment")
		}
	})
	if err := m.Detach(conn1, id); err != nil {
		t.Fatalf("Detach c1: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.att != nil {
			t.Fatalf("att not cleared")
		}
	})

	// 4 分钟后仍可重附着（从 cursor 0 补发 seq 1）。
	clk.Advance(4 * time.Minute)
	conn2 := newFakeAttachment("c2")
	if from, err := m.Attach(conn2, id, 0); err != nil || from != 1 {
		t.Fatalf("Attach c2 after 4m: from=%d err=%v", from, err)
	}
	conn2.waitCount(t, 1)
	// 旧连接此时 detach/ack 均不影响新附着。
	if err := m.Detach(conn1, id); err != nil {
		t.Fatalf("Detach c1 again: %v", err)
	}
	if err := m.Ack(conn1, id, 1); err != nil {
		t.Fatalf("Ack c1: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.att == nil || s.attID != "c2" || s.ackedSeq != 0 {
			t.Fatalf("stale conn interfered: attID=%q acked=%d", s.attID, s.ackedSeq)
		}
	})

	// DetachAll 解除全部流的附着并开始计时。
	id2 := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	if _, err := m.Attach(conn2, id2, 0); err != nil {
		t.Fatalf("Attach id2: %v", err)
	}
	m.DetachAll(conn2)
	withStream(t, m, id, func(s *stream) {
		if s.att != nil {
			t.Fatalf("id still attached after DetachAll")
		}
	})
	withStream(t, m, id2, func(s *stream) {
		if s.att != nil {
			t.Fatalf("id2 still attached after DetachAll")
		}
	})

	// 恰好 5 分钟：不算“超过”，仍可附着。
	clk.Advance(5 * time.Minute)
	conn3 := newFakeAttachment("c3")
	if _, err := m.Attach(conn3, id, 0); err != nil {
		t.Fatalf("Attach at exact retention should succeed: %v", err)
	}
	// 重新 detach 会重置无附着计时；再过超过 5 分钟后过期。
	m.Detach(conn3, id)
	clk.Advance(5*time.Minute + time.Nanosecond)
	m.sweepExpired(clk.Now())
	m.mu.Lock()
	_, exists := m.streams[id]
	_, tomb := m.tombstones[id]
	total := m.totalBytes
	m.mu.Unlock()
	if exists || !tomb {
		t.Fatalf("expired stream: exists=%v tomb=%v", exists, tomb)
	}
	if total != 0 {
		// id2 仍持有 0 字节；这里只验证已清理流的字节已从总量扣除。
		t.Fatalf("totalBytes after expiry = %d, want 0", total)
	}
	_, err := m.Attach(newFakeAttachment("c4"), id, 0)
	wantCode(t, err, "stream.expired")
	_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta})
	wantCode(t, err, "stream.closed")
	notifier.waitEvent(t, "p1:"+id)

	// 从未附着的流也按创建时间起算无附着保留期（懒过期，不依赖扫描）。
	id3 := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	clk.Advance(5*time.Minute + time.Second)
	_, err = m.Attach(newFakeAttachment("c5"), id3, 0)
	wantCode(t, err, "stream.expired")
	notifier.waitEvent(t, "p1:"+id3)

	// 不存在的 id 是 not_found，与 expired 区分。
	_, err = m.Attach(newFakeAttachment("c6"), "st-never-existed", 0)
	wantCode(t, err, "stream.not_found")
}

func TestNotifierDoesNotBlockCriticalPath(t *testing.T) {
	m, clk := newTestManager(t, nil)
	block := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(block) }) }
	t.Cleanup(unblock)
	notifier := newFakeNotifier(block)
	m.SetNotifier(notifier)

	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	clk.Advance(5*time.Minute + time.Second)
	m.sweepExpired(clk.Now()) // 通知 worker 会在 block 上阻塞

	// 通知器被阻塞时，Open 仍能立刻完成（不持锁等待通知器）。
	done := make(chan struct{})
	go func() {
		_, _ = m.Open(context.Background(), "p1", OpenSpec{SessionID: "s-1", Capability: "c", Direction: protocol.DirectionServerToClient, Content: "x"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Open blocked by notifier")
	}
	unblock()
	notifier.waitEvent(t, "p1:"+id)
}

func TestCloseDoesNotWaitForBlockedNotifier(t *testing.T) {
	m, clk := newTestManager(t, nil)
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(block) }) }
	t.Cleanup(unblock)
	notifier := newFakeNotifier(block)
	notifier.started = started
	m.SetNotifier(notifier)

	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	clk.Advance(5*time.Minute + time.Second)
	m.sweepExpired(clk.Now())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("notifier was not invoked")
	}

	closeDone := make(chan struct{})
	go func() {
		_ = m.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Close blocked on a busy Notifier")
	}
	unblock()
	notifier.waitEvent(t, "p1:"+id)
}

// ---------------------------------------------------------------------------
// client→server
// ---------------------------------------------------------------------------

func TestClientToServerIngestApplyAckAndEnd(t *testing.T) {
	m, clk := newTestManager(t, nil)
	ap := newFakeApplier(nil)
	m.SetApplier(ap)
	notifier := newFakeNotifier(nil)
	m.SetNotifier(notifier)

	id := openStream(t, m, "p1", "i1", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	// client→server 的 fromSeq 由 appliedSeq 决定，客户端 cursor 不用于回退。
	if from, err := m.Attach(conn, id, 99); err != nil || from != 1 {
		t.Fatalf("Attach: from=%d err=%v", from, err)
	}

	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Content: "pty.input", Payload: []byte("ls\n")}); err != nil {
		t.Fatalf("Ingest 1: %v", err)
	}
	ap.waitCalls(t, 1)
	conn.waitAck(t, 1)
	calls := ap.callRecords()
	if calls[0].pluginID != "p1" || calls[0].streamID != id || calls[0].seq != 1 ||
		string(calls[0].frame.Payload) != "ls\n" || calls[0].frame.StreamID != id {
		t.Fatalf("apply 1 args: %+v", calls[0])
	}

	// end 也要 apply 成功后才 ack 并结束。
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeEnd, Payload: []byte("exit\n")}); err != nil {
		t.Fatalf("Ingest end: %v", err)
	}
	ap.waitCalls(t, 2)
	conn.waitAck(t, 2)
	withStream(t, m, id, func(s *stream) {
		if !s.ended || s.appliedSeq != 2 || s.endSeq != 2 {
			t.Fatalf("after end: ended=%v applied=%d endSeq=%d", s.ended, s.appliedSeq, s.endSeq)
		}
	})
	// 结束后的帧被拒绝（不重复 apply）。
	before := len(ap.callRecords())
	err := m.Ingest(conn, InFrame{StreamID: id, Seq: 3, Mode: protocol.ModeDelta})
	wantCode(t, err, "stream.closed")
	if got := len(ap.callRecords()); got != before {
		t.Fatalf("ended stream applied extra frame: calls %d -> %d", before, got)
	}
	// Ack 对 client→server 流返回 wrong_direction。
	wantCode(t, m.Ack(conn, id, 1), "stream.wrong_direction")
	// 已正常结束的流仍可 attach 供游标恢复，fromSeq=appliedSeq+1。
	conn2 := newFakeAttachment("c2")
	if from, err := m.Attach(conn2, id, 0); err != nil || from != 3 {
		t.Fatalf("Attach ended c2s: from=%d err=%v", from, err)
	}
	// click 旧连接 ingest 被拒。
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 3, Mode: protocol.ModeDelta}), "stream.closed")
	// 无附着保留期满后过期。
	m.DetachAll(conn2)
	clk.Advance(5*time.Minute + time.Second)
	_, err = m.Attach(newFakeAttachment("c3"), id, 0)
	wantCode(t, err, "stream.expired")
	notifier.waitEvent(t, "p1:"+id)
}

func TestClientToServerDuplicateGapModeAndUnattached(t *testing.T) {
	m, clk := newTestManager(t, func(o *Options) { o.ProtocolLimits.MaxPayload = 8 })
	ap := newFakeApplier(nil)
	m.SetApplier(ap)
	id := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("a")}); err != nil {
		t.Fatalf("Ingest 1: %v", err)
	}
	ap.waitCalls(t, 1)
	conn.waitAck(t, 1)

	// 重复 seq：不重复 apply，重发累计 ack。
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("a")}); err != nil {
		t.Fatalf("duplicate Ingest: %v", err)
	}
	conn.waitAck(t, 1)
	ensureNoFrame(t, conn, 2, 30*time.Millisecond) // 1 个原 ack + 1 个重发 ack
	if got := len(ap.callRecords()); got != 1 {
		t.Fatalf("duplicate applied: calls = %d", got)
	}
	// 缺口/乱序。
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 3, Mode: protocol.ModeDelta}), "protocol.bad_frame")
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 0, Mode: protocol.ModeDelta}), "protocol.bad_frame")
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: "bogus"}), "protocol.bad_frame")
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeDelta, Payload: make([]byte, 9)}), "protocol.bad_frame")
	// 非当前附着/未附着连接。
	wantCode(t, m.Ingest(newFakeAttachment("stale"), InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeDelta}), "stream.closed")
	// 方向不符。
	s2c := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	if _, err := m.Attach(conn, s2c, 0); err != nil {
		t.Fatalf("Attach s2c: %v", err)
	}
	wantCode(t, m.Ingest(conn, InFrame{StreamID: s2c, Seq: 1, Mode: protocol.ModeDelta}), "stream.wrong_direction")
	// 未知流。
	wantCode(t, m.Ingest(conn, InFrame{StreamID: "st-missing", Seq: 1, Mode: protocol.ModeDelta}), "stream.not_found")
	// 未附着流。
	id2 := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id2, Seq: 1, Mode: protocol.ModeDelta}), "stream.closed")
	// 过期后 Ingest 返回 stream.closed（墓碑）。
	clk.Advance(5*time.Minute + time.Second)
	m.sweepExpired(clk.Now())
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id2, Seq: 1, Mode: protocol.ModeDelta}), "stream.closed")
}

func TestClientToServerNilApplierAndSetApplier(t *testing.T) {
	m, _ := newTestManager(t, nil)
	id := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("a")})
	wantCode(t, err, "internal")
	withStream(t, m, id, func(s *stream) {
		if len(s.inbound) != 0 {
			t.Fatalf("frame queued without applier")
		}
	})
	ap := newFakeApplier(nil)
	m.SetApplier(ap)
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("a")}); err != nil {
		t.Fatalf("Ingest after SetApplier: %v", err)
	}
	ap.waitCalls(t, 1)
	conn.waitAck(t, 1)
}

func TestClientToServerSerialApplyAndDuplicateWhileQueued(t *testing.T) {
	m, _ := newTestManager(t, nil)
	release := make(chan struct{})
	ap := newFakeApplier(func(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	m.SetApplier(ap)
	id := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	for seq := uint64(1); seq <= 2; seq++ {
		if err := m.Ingest(conn, InFrame{StreamID: id, Seq: seq, Mode: protocol.ModeDelta, Payload: []byte{byte('a' + seq)}}); err != nil {
			t.Fatalf("Ingest %d: %v", seq, err)
		}
	}
	ap.waitCalls(t, 1)
	// 第一帧仍在 apply：第二帧必须排队等待，不能并发 apply。
	if got := len(ap.callRecords()); got != 1 {
		t.Fatalf("concurrent apply: calls=%d", got)
	}
	// 已入队但未应用的重复帧：忽略并重发当前累计 ack（appliedSeq=0，不发 ack）。
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeDelta, Payload: []byte("c")}); err != nil {
		t.Fatalf("duplicate queued Ingest: %v", err)
	}
	if got := len(ap.callRecords()); got != 1 {
		t.Fatalf("queued duplicate started apply: calls=%d", got)
	}
	if frames := conn.framesSnapshot(); len(frames) != 0 {
		t.Fatalf("unexpected frame before first apply completes: %d", len(frames))
	}
	close(release)
	ap.waitCalls(t, 2)
	conn.waitAck(t, 1)
	conn.waitAck(t, 2)
	if got := ap.maxConcurrent(); got != 1 {
		t.Fatalf("max concurrent apply = %d, want 1", got)
	}
	calls := ap.callRecords()
	if len(calls) != 2 || calls[0].seq != 1 || calls[1].seq != 2 {
		t.Fatalf("apply order: %+v", calls)
	}
}

func TestClientToServerWindowAndTotalLimits(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) {
		o.WindowBytes = 10
		o.MaxTotalBytes = 100
	})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	ap := newFakeApplier(func(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	m.SetApplier(ap)
	id := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: make([]byte, 6)}); err != nil {
		t.Fatalf("Ingest 1: %v", err)
	}
	ap.waitCalls(t, 1)
	// 未确认窗口 10：6+6>10 拒绝。
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeDelta, Payload: make([]byte, 6)}), "quota.exceeded")
	unblock()
	ap.waitCalls(t, 1)
	conn.waitAck(t, 1)
	// ack 释放窗口后可继续。
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeDelta, Payload: make([]byte, 6)}); err != nil {
		t.Fatalf("Ingest 2 after first applied: %v", err)
	}
	conn.waitAck(t, 2)
}

func TestApplyFailureClosesStreamWithoutAck(t *testing.T) {
	m, _ := newTestManager(t, nil)
	boom := errors.New("apply failed")
	ap := newFakeApplier(func(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error {
		return boom
	})
	m.SetApplier(ap)
	notifier := newFakeNotifier(nil)
	m.SetNotifier(notifier)
	id := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("x")}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	notifier.waitEvent(t, "p1:"+id)
	// 不发送任何 ack。
	if frames := conn.framesSnapshot(); len(frames) != 0 {
		t.Fatalf("apply failure produced frames: %d", len(frames))
	}
	m.mu.Lock()
	_, exists := m.streams[id]
	_, tomb := m.tombstones[id]
	m.mu.Unlock()
	if exists || !tomb {
		t.Fatalf("failed stream: exists=%v tomb=%v", exists, tomb)
	}
	_, err := m.Attach(conn, id, 0)
	wantCode(t, err, "stream.expired")
	wantCode(t, m.Ingest(conn, InFrame{StreamID: id, Seq: 2, Mode: protocol.ModeDelta}), "stream.closed")
}

// ---------------------------------------------------------------------------
// 生命周期：CloseInstance / ClosePlugin / Close
// ---------------------------------------------------------------------------

func TestCloseInstanceAndClosePlugin(t *testing.T) {
	m, _ := newTestManager(t, nil)
	notifier := newFakeNotifier(nil)
	m.SetNotifier(notifier)
	ap := newFakeApplier(nil)
	m.SetApplier(ap)

	p1Open := openStream(t, m, "p1", "i1", protocol.DirectionServerToClient, 0)
	p1Ended := openStream(t, m, "p1", "i1", protocol.DirectionServerToClient, 0)
	if _, err := m.Write(context.Background(), "p1", p1Ended, OutFrame{Mode: protocol.ModeEnd}); err != nil {
		t.Fatalf("Write end: %v", err)
	}
	p1Other := openStream(t, m, "p1", "i2", protocol.DirectionServerToClient, 0)
	p1Tmp := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	p1In := openStream(t, m, "p1", "i1", protocol.DirectionClientToServer, 0)
	p1InEnded := openStream(t, m, "p1", "i1", protocol.DirectionClientToServer, 0)
	p2 := openStream(t, m, "p2", "i1", protocol.DirectionServerToClient, 0)

	// 正常结束的输入流：应用 end 并收到 ack。
	inConn := newFakeAttachment("in")
	if _, err := m.Attach(inConn, p1InEnded, 0); err != nil {
		t.Fatalf("Attach inEnded: %v", err)
	}
	if err := m.Ingest(inConn, InFrame{StreamID: p1InEnded, Seq: 1, Mode: protocol.ModeEnd}); err != nil {
		t.Fatalf("Ingest end: %v", err)
	}
	ap.waitCalls(t, 1)
	inConn.waitAck(t, 1)

	cause := protocol.NewError("pty.exited", "process exited", false)
	m.CloseInstance("p1", "i1", cause)

	// 未结束的 s2c 流补发带 cause 的 end，保留到 ack。
	endConn := newFakeAttachment("end")
	if from, err := m.Attach(endConn, p1Open, 0); err != nil || from != 1 {
		t.Fatalf("Attach p1Open: from=%d err=%v", from, err)
	}
	frames := endConn.waitCount(t, 1)
	h, payload := decodeFrame(t, frames[0])
	if h.Kind != protocol.KindFrame || h.Mode != protocol.ModeEnd || h.Seq != 1 || h.Error == nil || h.Error.Code != "pty.exited" || h.Error.Message != "process exited" || len(payload) != 0 {
		t.Fatalf("cause end frame: %+v payload=%q", h, payload)
	}
	if err := m.Ack(endConn, p1Open, 1); err != nil {
		t.Fatalf("Ack end: %v", err)
	}
	_, err := m.Attach(endConn, p1Open, 1)
	wantCode(t, err, "stream.not_found")

	// 已正常结束的 s2c 流不被追加第二条 end。
	withStream(t, m, p1Ended, func(s *stream) {
		if len(s.frames) != 1 || !s.ended {
			t.Fatalf("already ended stream got extra frames: %d", len(s.frames))
		}
	})
	// 其它实例/空实例/其它插件不受 CloseInstance 影响。
	for _, id := range []string{p1Other, p1Tmp, p2} {
		withStream(t, m, id, func(s *stream) {
			if s.ended {
				t.Fatalf("stream %s unexpectedly ended", id)
			}
		})
	}
	// 未结束的 c2s 流关闭：Attach 得 expired，Ingest 得 closed，并通知。
	_, err = m.Attach(newFakeAttachment("in2"), p1In, 0)
	wantCode(t, err, "stream.expired")
	wantCode(t, m.Ingest(inConn, InFrame{StreamID: p1In, Seq: 1, Mode: protocol.ModeDelta}), "stream.closed")
	notifier.waitEvent(t, "p1:"+p1In)
	// 已正常结束的 c2s 流保留：fromSeq = appliedSeq+1。
	connEnded := newFakeAttachment("inEnded2")
	if from, err := m.Attach(connEnded, p1InEnded, 0); err != nil || from != 2 {
		t.Fatalf("Attach p1InEnded after instance close: from=%d err=%v", from, err)
	}

	// ClosePlugin：该插件全部流（含无实例流）；非协议 cause 映射 capability.unavailable。
	m.ClosePlugin("p1", errors.New("plugin crashed"))
	for _, id := range []string{p1Other, p1Tmp} {
		withStream(t, m, id, func(s *stream) {
			if !s.ended {
				t.Fatalf("stream %s not ended by ClosePlugin", id)
			}
		})
		conn := newFakeAttachment("end-" + id)
		if from, err := m.Attach(conn, id, 0); err != nil || from != 1 {
			t.Fatalf("Attach %s: from=%d err=%v", id, from, err)
		}
		frames := conn.waitCount(t, 1)
		h, _ := decodeFrame(t, frames[0])
		if h.Mode != protocol.ModeEnd || h.Error == nil || h.Error.Code != "capability.unavailable" || h.Error.Message != "plugin crashed" {
			t.Fatalf("plugin close end frame for %s: %+v", id, h)
		}
		// 未 ack 前仍可重新 attach（重建补发）。
		conn2 := newFakeAttachment("end2-" + id)
		if _, err := m.Attach(conn2, id, 0); err != nil {
			t.Fatalf("reattach before ack: %v", err)
		}
	}
	// 其它插件不受影响。
	if _, err := m.Write(context.Background(), "p2", p2, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("ok")}); err != nil {
		t.Fatalf("p2 Write after ClosePlugin(p1): %v", err)
	}
	// 已正常结束的输入流仍然保留。
	if from, err := m.Attach(newFakeAttachment("inEnded3"), p1InEnded, 0); err != nil || from != 2 {
		t.Fatalf("p1InEnded after ClosePlugin: from=%d err=%v", from, err)
	}
}

func TestCloseInstanceNilAndWrappedProtocolCause(t *testing.T) {
	m, _ := newTestManager(t, nil)
	// nil cause → capability.unavailable。
	idNil := openStream(t, m, "p1", "i1", protocol.DirectionServerToClient, 0)
	m.CloseInstance("p1", "i1", nil)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, idNil, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	h, _ := decodeFrame(t, conn.waitCount(t, 1)[0])
	if h.Error == nil || h.Error.Code != "capability.unavailable" {
		t.Fatalf("nil cause mapping: %+v", h.Error)
	}
	// 包装的 *protocol.Error 原样使用。
	idWrap := openStream(t, m, "p1", "i2", protocol.DirectionServerToClient, 0)
	inner := protocol.NewError("pty.exited", "bye", false)
	m.CloseInstance("p1", "i2", fmt.Errorf("wrap: %w", inner))
	conn2 := newFakeAttachment("c2")
	if _, err := m.Attach(conn2, idWrap, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	h, _ = decodeFrame(t, conn2.waitCount(t, 1)[0])
	if h.Error == nil || h.Error.Code != "pty.exited" || h.Error.Message != "bye" {
		t.Fatalf("wrapped cause mapping: %+v", h.Error)
	}
}

func TestClosePluginClosesInputAndCancelsApply(t *testing.T) {
	m, _ := newTestManager(t, nil)
	started := make(chan struct{})
	ap := newFakeApplier(func(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-ctx.Done()
		return ctx.Err()
	})
	m.SetApplier(ap)
	notifier := newFakeNotifier(nil)
	m.SetNotifier(notifier)
	id := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := m.Ingest(conn, InFrame{StreamID: id, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("x")}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("apply did not start")
	}
	m.ClosePlugin("p1", errors.New("crash"))
	// Apply 上下文被取消，worker 退出；流已关闭（不 ack）。
	notifier.waitEvent(t, "p1:"+id)
	if frames := conn.framesSnapshot(); len(frames) != 0 {
		t.Fatalf("canceled apply produced ack: %d", len(frames))
	}
	_, err := m.Attach(conn, id, 0)
	wantCode(t, err, "stream.expired")
}

// ---------------------------------------------------------------------------
// 并发与关闭
// ---------------------------------------------------------------------------

func TestConcurrentWritesProduceContiguousSeq(t *testing.T) {
	m, _ := newTestManager(t, nil)
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn := newFakeAttachment("c1")
	if _, err := m.Attach(conn, id, 0); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	const writers = 4
	const perWriter = 25
	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				_, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte{byte('a' + w)}})
				if err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Write: %v", err)
	}
	total := writers * perWriter
	frames := conn.waitCount(t, total)
	headers := decodeAll(t, frames)
	for i, h := range headers {
		if h.Seq != uint64(i+1) {
			t.Fatalf("frame %d has seq %d", i, h.Seq)
		}
	}
	if err := m.Ack(conn, id, uint64(total)); err != nil {
		t.Fatalf("Ack total: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if len(s.frames) != 0 || s.retainedBytes != 0 || s.sentBytes != 0 || s.ackedSeq != uint64(total) {
			t.Fatalf("after ack all: frames=%d retained=%d sent=%d acked=%d", len(s.frames), s.retainedBytes, s.sentBytes, s.ackedSeq)
		}
	})
}

func TestCloseIdempotentWakesWaitersAndNoGoroutineLeak(t *testing.T) {
	base := runtime.NumGoroutine()
	clk := newFakeClock()
	m := NewManager(Options{Now: clk.Now, SweepInterval: time.Hour, RetentionBytes: 1, WindowBytes: 1, ProtocolLimits: protocol.Limits{MaxPayload: 1}})
	t.Cleanup(func() { _ = m.Close() })

	applyStarted := make(chan struct{})
	ap := newFakeApplier(func(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error {
		select {
		case <-applyStarted:
		default:
			close(applyStarted)
		}
		<-ctx.Done()
		return ctx.Err()
	})
	m.SetApplier(ap)

	// 一个 c2s 流的 apply 被阻塞（等待 ctx 取消）。
	in := openStream(t, m, "p1", "", protocol.DirectionClientToServer, 0)
	inConn := newFakeAttachment("in")
	if _, err := m.Attach(inConn, in, 0); err != nil {
		t.Fatalf("Attach in: %v", err)
	}
	if err := m.Ingest(inConn, InFrame{StreamID: in, Seq: 1, Mode: protocol.ModeDelta, Payload: []byte("x")}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	select {
	case <-applyStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("apply did not start")
	}

	// 一个 s2c 流的写入被保留上限背压阻塞（有附着时等待，而不是过期）。
	out := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	outConn := newFakeAttachment("out")
	if _, err := m.Attach(outConn, out, 0); err != nil {
		t.Fatalf("Attach out: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", out, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("x")}); err != nil {
		t.Fatalf("first Write: %v", err)
	}
	blocked := make(chan error, 1)
	go func() {
		_, err := m.Write(context.Background(), "p1", out, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("y")})
		blocked <- err
	}()
	// 给阻塞的 Write 一点时间进入 select；Close 必须能唤醒它。
	time.Sleep(20 * time.Millisecond)

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-blocked:
		if err == nil {
			t.Fatalf("blocked Write returned nil after Close")
		}
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != "unavailable" {
			t.Fatalf("blocked Write error = %v, want unavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("blocked Write not woken by Close")
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// 关闭后所有操作明确失败，不假成功。
	_, err := m.Open(context.Background(), "p1", OpenSpec{SessionID: "s-1", Capability: "c", Direction: protocol.DirectionServerToClient, Content: "x"})
	wantCode(t, err, "unavailable")
	_, err = m.Attach(newFakeAttachment("late"), out, 0)
	wantCode(t, err, "unavailable")
	wantCode(t, m.Ingest(newFakeAttachment("late2"), InFrame{StreamID: in, Seq: 1, Mode: protocol.ModeDelta}), "unavailable")

	// goroutine 回落到基线附近（允许少量运行时/测试框架抖动）。
	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.GC()
		got := runtime.NumGoroutine()
		if got <= base+2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines after Close = %d, baseline = %d", got, base)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// 断线/无附着保留窗口溢出（T-REC-02 / T-STR-05）
// ---------------------------------------------------------------------------

func TestDetachedWriteOverflowExpiresStream(t *testing.T) {
	t.Run("exact retention accepted then attach recovers", func(t *testing.T) {
		m, _ := newTestManager(t, func(o *Options) {
			o.RetentionBytes = 10
			o.WindowBytes = 64
		})
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		// 无附着：6 + 4 恰好等于 retention，仍可保留。
		if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("123456")}); err != nil || seq != 1 {
			t.Fatalf("Write 6 detached: seq=%d err=%v", seq, err)
		}
		if seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("7890")}); err != nil || seq != 2 {
			t.Fatalf("Write 4 detached: seq=%d err=%v", seq, err)
		}
		withStream(t, m, id, func(s *stream) {
			if s.att != nil || s.retainedBytes != 10 || len(s.frames) != 2 {
				t.Fatalf("detached exact retention: att=%v retained=%d frames=%d", s.att, s.retainedBytes, len(s.frames))
			}
		})

		// 仍可附着并按 cursor 补发全部缓存。
		conn := newFakeAttachment("c1")
		from, err := m.Attach(conn, id, 0)
		if err != nil || from != 1 {
			t.Fatalf("Attach after exact retention: from=%d err=%v", from, err)
		}
		frames := conn.waitCount(t, 2)
		for i, frame := range frames {
			h, _ := decodeFrame(t, frame)
			if h.Seq != uint64(i+1) {
				t.Fatalf("recovered frame %d seq=%d", i, h.Seq)
			}
		}
		withStream(t, m, id, func(s *stream) {
			if s.retainedBytes != 10 {
				t.Fatalf("retained bytes after attach=%d, want 10", s.retainedBytes)
			}
		})
	})

	t.Run("overflow while detached expires stream", func(t *testing.T) {
		m, _ := newTestManager(t, func(o *Options) {
			o.RetentionBytes = 10
			o.WindowBytes = 64
		})
		notifier := newFakeNotifier(nil)
		m.SetNotifier(notifier)
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 6)}); err != nil {
			t.Fatalf("Write 6 detached: %v", err)
		}
		// 6+5 > 10 且无附着：不等待，流不可恢复，Write 得 stream.closed。
		_, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 5)})
		wantCode(t, err, "stream.closed")

		m.mu.Lock()
		_, exists := m.streams[id]
		_, tomb := m.tombstones[id]
		total := m.totalBytes
		m.mu.Unlock()
		if exists || !tomb {
			t.Fatalf("overflowing detached stream: exists=%v tomb=%v", exists, tomb)
		}
		if total != 0 {
			t.Fatalf("totalBytes after overflow = %d, want 0", total)
		}
		_, err = m.Attach(newFakeAttachment("c1"), id, 0)
		wantCode(t, err, "stream.expired")
		_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta})
		wantCode(t, err, "stream.closed")
		notifier.waitEvent(t, "p1:"+id)
	})

	t.Run("single frame larger than retention while detached expires", func(t *testing.T) {
		m, _ := newTestManager(t, func(o *Options) {
			o.RetentionBytes = 10
			o.WindowBytes = 64
		})
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		_, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 11)})
		wantCode(t, err, "stream.closed")
		_, err = m.Attach(newFakeAttachment("c1"), id, 0)
		wantCode(t, err, "stream.expired")
	})

	t.Run("pending write wakes on detach and expires", func(t *testing.T) {
		m, _ := newTestManager(t, func(o *Options) {
			o.RetentionBytes = 10
			o.WindowBytes = 64
		})
		notifier := newFakeNotifier(nil)
		m.SetNotifier(notifier)
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		conn := newFakeAttachment("c1")
		if _, err := m.Attach(conn, id, 0); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 10)}); err != nil {
			t.Fatalf("Write 10 attached: %v", err)
		}
		conn.waitCount(t, 1)

		started := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			close(started)
			_, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("x")})
			result <- err
		}()
		<-started
		// 有附着且保留满：必须等待 ack，不立即过期。
		select {
		case err := <-result:
			t.Fatalf("Write should have been backpressured, got %v", err)
		case <-time.After(30 * time.Millisecond):
		}
		// Detach 唤醒等待者：无附着且空间不足 → 按溢出规则过期。
		if err := m.Detach(conn, id); err != nil {
			t.Fatalf("Detach: %v", err)
		}
		select {
		case err := <-result:
			wantCode(t, err, "stream.closed")
		case <-time.After(2 * time.Second):
			t.Fatalf("pending Write was not woken by Detach")
		}
		m.mu.Lock()
		_, exists := m.streams[id]
		_, tomb := m.tombstones[id]
		m.mu.Unlock()
		if exists || !tomb {
			t.Fatalf("pending write overflow: exists=%v tomb=%v", exists, tomb)
		}
		_, err := m.Attach(newFakeAttachment("c2"), id, 0)
		wantCode(t, err, "stream.expired")
		notifier.waitEvent(t, "p1:"+id)
	})

	t.Run("attached slow consumer still backpressures without loss", func(t *testing.T) {
		m, _ := newTestManager(t, func(o *Options) {
			o.RetentionBytes = 10
			o.WindowBytes = 64
		})
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		conn := newFakeAttachment("c1")
		if _, err := m.Attach(conn, id, 0); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 10)}); err != nil {
			t.Fatalf("Write 10 attached: %v", err)
		}
		conn.waitCount(t, 1)

		started := make(chan struct{})
		type writeResult struct {
			seq uint64
			err error
		}
		result := make(chan writeResult, 1)
		go func() {
			close(started)
			seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("z")})
			result <- writeResult{seq, err}
		}()
		<-started
		select {
		case r := <-result:
			t.Fatalf("Write should block while attached and retention full, got seq=%d err=%v", r.seq, r.err)
		case <-time.After(30 * time.Millisecond):
		}
		// 流仍存在，缓存未被丢弃。
		withStream(t, m, id, func(s *stream) {
			if s.ended || len(s.frames) != 1 || s.retainedBytes != 10 || s.att == nil {
				t.Fatalf("attached slow consumer state: ended=%v frames=%d retained=%d att=%v", s.ended, len(s.frames), s.retainedBytes, s.att)
			}
		})
		if err := m.Ack(conn, id, 1); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		select {
		case r := <-result:
			if r.err != nil || r.seq != 2 {
				t.Fatalf("blocked Write after ack: seq=%d err=%v", r.seq, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("attached Write not released by ack")
		}
		frames := conn.waitCount(t, 2)
		if h, _ := decodeFrame(t, frames[1]); h.Seq != 2 {
			t.Fatalf("frame 2 seq=%d", h.Seq)
		}
		withStream(t, m, id, func(s *stream) {
			if len(s.frames) != 1 || s.frames[0].seq != 2 || s.retainedBytes != 1 {
				t.Fatalf("after ack+write: frames=%d retained=%d", len(s.frames), s.retainedBytes)
			}
		})
	})
}

// ---------------------------------------------------------------------------
// Attach cursor 视为已应用确认
// ---------------------------------------------------------------------------

func TestAttachCursorAdvancesAckAndReleasesBackpressure(t *testing.T) {
	m, _ := newTestManager(t, func(o *Options) {
		o.RetentionBytes = 10
		o.WindowBytes = 64
	})
	id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
	conn1 := newFakeAttachment("c1")
	if _, err := m.Attach(conn1, id, 0); err != nil {
		t.Fatalf("Attach c1: %v", err)
	}
	if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 10)}); err != nil {
		t.Fatalf("Write 10: %v", err)
	}
	conn1.waitCount(t, 1)

	started := make(chan struct{})
	type writeResult struct {
		seq uint64
		err error
	}
	result := make(chan writeResult, 1)
	go func() {
		close(started)
		seq, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: make([]byte, 5)})
		result <- writeResult{seq, err}
	}()
	<-started
	select {
	case r := <-result:
		t.Fatalf("Write should block while retained=10: seq=%d err=%v", r.seq, r.err)
	case <-time.After(30 * time.Millisecond):
	}

	// cursor=1 表示客户端已应用 seq1：ackedSeq 推进到 1，释放 10 字节，
	// 被保留上限阻塞的写者被唤醒。
	conn2 := newFakeAttachment("c2")
	from, err := m.Attach(conn2, id, 1)
	if err != nil || from != 2 {
		t.Fatalf("Attach c2: from=%d err=%v", from, err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 1 {
			t.Fatalf("ackedSeq after attach cursor=1: got %d", s.ackedSeq)
		}
	})
	select {
	case r := <-result:
		if r.err != nil || r.seq != 2 {
			t.Fatalf("blocked Write after Attach cursor: seq=%d err=%v", r.seq, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Write not released by Attach cursor advancing ackedSeq")
	}
	frames := conn2.waitCount(t, 1)
	if h, _ := decodeFrame(t, frames[0]); h.Seq != 2 {
		t.Fatalf("frame sent to c2 seq=%d, want 2", h.Seq)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 1 || len(s.frames) != 1 || s.frames[0].seq != 2 || s.retainedBytes != 5 {
			t.Fatalf("state after cursor advance + new write: acked=%d frames=%v retained=%d", s.ackedSeq, s.frames, s.retainedBytes)
		}
	})

	// 旧连接迟到 ack 仍被忽略。
	if err := m.Ack(conn1, id, 2); err != nil {
		t.Fatalf("old Ack: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 1 {
			t.Fatalf("old ack advanced ackedSeq to %d", s.ackedSeq)
		}
	})
	// ackedSeq 已推进到 1，再声称 cursor=0 低于 ackedSeq，返回 stream.expired。
	_, err = m.Attach(newFakeAttachment("c3"), id, 0)
	wantCode(t, err, "stream.expired")
	// 新连接 ack 释放剩余帧。
	if err := m.Ack(conn2, id, 2); err != nil {
		t.Fatalf("Ack c2: %v", err)
	}
	withStream(t, m, id, func(s *stream) {
		if s.ackedSeq != 2 || len(s.frames) != 0 || s.retainedBytes != 0 {
			t.Fatalf("after ack 2: acked=%d frames=%d retained=%d", s.ackedSeq, len(s.frames), s.retainedBytes)
		}
	})
}

func TestAttachCursorCoveringEndReclaimsSafely(t *testing.T) {
	t.Run("cursor covers end frame", func(t *testing.T) {
		m, _ := newTestManager(t, nil)
		notifier := newFakeNotifier(nil)
		m.SetNotifier(notifier)
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		conn1 := newFakeAttachment("c1")
		if _, err := m.Attach(conn1, id, 0); err != nil {
			t.Fatalf("Attach c1: %v", err)
		}
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("a")}); err != nil {
			t.Fatalf("Write delta: %v", err)
		}
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeEnd}); err != nil {
			t.Fatalf("Write end: %v", err)
		}
		conn1.waitCount(t, 2)

		// 客户端声称已应用 end（cursor=2=sentSeq）：本次 Attach 仍成功，
		// 但流随即按正常完成回收（不记墓碑）。
		conn2 := newFakeAttachment("c2")
		from, err := m.Attach(conn2, id, 2)
		if err != nil || from != 3 {
			t.Fatalf("Attach covering end: from=%d err=%v", from, err)
		}
		m.mu.Lock()
		_, exists := m.streams[id]
		_, tomb := m.tombstones[id]
		total := m.totalBytes
		m.mu.Unlock()
		if exists || tomb {
			t.Fatalf("stream after attach covering end: exists=%v tomb=%v", exists, tomb)
		}
		if total != 0 {
			t.Fatalf("totalBytes after reaping = %d, want 0", total)
		}
		_, err = m.Attach(conn2, id, 2)
		wantCode(t, err, "stream.not_found")
		// 已回收流不在表内且不记墓碑：后续 Write 同属 stream.not_found
		// （end 尚在保留期时写入才会得到 stream.closed）。
		_, err = m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta})
		wantCode(t, err, "stream.not_found")
	})

	t.Run("cursor before end keeps and resends end", func(t *testing.T) {
		m, _ := newTestManager(t, nil)
		id := openStream(t, m, "p1", "", protocol.DirectionServerToClient, 0)
		conn1 := newFakeAttachment("c1")
		if _, err := m.Attach(conn1, id, 0); err != nil {
			t.Fatalf("Attach c1: %v", err)
		}
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeDelta, Payload: []byte("a")}); err != nil {
			t.Fatalf("Write delta: %v", err)
		}
		if _, err := m.Write(context.Background(), "p1", id, OutFrame{Mode: protocol.ModeEnd}); err != nil {
			t.Fatalf("Write end: %v", err)
		}
		conn1.waitCount(t, 2)

		conn2 := newFakeAttachment("c2")
		from, err := m.Attach(conn2, id, 1)
		if err != nil || from != 2 {
			t.Fatalf("Attach c2 cursor=1: from=%d err=%v", from, err)
		}
		frames := conn2.waitCount(t, 1)
		h, _ := decodeFrame(t, frames[0])
		if h.Seq != 2 || h.Mode != protocol.ModeEnd {
			t.Fatalf("retransmitted frame: %+v", h)
		}
		withStream(t, m, id, func(s *stream) {
			if s.ackedSeq != 1 || len(s.frames) != 1 || s.frames[0].seq != 2 {
				t.Fatalf("state after cursor=1 on ended stream: acked=%d frames=%v", s.ackedSeq, s.frames)
			}
		})
		// 旧连接迟到 ack 忽略；新连接 ack end 后正常回收。
		if err := m.Ack(conn1, id, 2); err != nil {
			t.Fatalf("old Ack: %v", err)
		}
		withStream(t, m, id, func(s *stream) {
			if s.ackedSeq != 1 {
				t.Fatalf("old ack advanced ackedSeq to %d", s.ackedSeq)
			}
		})
		if err := m.Ack(conn2, id, 2); err != nil {
			t.Fatalf("Ack end: %v", err)
		}
		m.mu.Lock()
		_, exists := m.streams[id]
		_, tomb := m.tombstones[id]
		m.mu.Unlock()
		if exists || tomb {
			t.Fatalf("after end ack: exists=%v tomb=%v", exists, tomb)
		}
		_, err = m.Attach(conn2, id, 2)
		wantCode(t, err, "stream.not_found")
	})
}
