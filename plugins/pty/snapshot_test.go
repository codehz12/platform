package pty

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
)

func ptestOutputWrites(h *ptestHost, streamID string) []ptestWriteRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []ptestWriteRecord
	for _, w := range h.writes {
		if w.StreamID == streamID {
			out = append(out, w)
		}
	}
	return out
}

func TestTerminalScreenSnapshotRendersVisibleScreen(t *testing.T) {
	s := newTerminalScreen(20, 4)
	s.write([]byte("hello\r\n\x1b[31mred\x1b[0m"))
	snap, ok := s.snapshot(1 << 20)
	if !ok {
		t.Fatal("snapshot unexpectedly rejected")
	}
	if !bytes.Contains(snap, []byte("hello")) || !bytes.Contains(snap, []byte("red")) {
		t.Fatalf("snapshot missing screen text: %q", snap)
	}
	if !bytes.HasPrefix(snap, []byte("\x1b[?1049l\x1b[2J\x1b[H")) {
		t.Fatalf("snapshot prefix = %q", snap[:min(len(snap), 40)])
	}

	// Reconstruct into a fresh emulator and verify visible content/cursor.
	out := vt.NewEmulator(20, 4)
	if _, err := out.Write(snap); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	if !strings.Contains(out.String(), "hello") || !strings.Contains(out.String(), "red") {
		t.Fatalf("reconstructed screen = %q", out.String())
	}
	if _, ok := s.snapshot(len(snap) - 1); ok {
		t.Fatal("snapshot larger than maxBytes should be rejected")
	}
}

func TestTerminalScreenSnapshotIncludesAltScreenMode(t *testing.T) {
	s := newTerminalScreen(20, 3)
	s.write([]byte("\x1b[?1049h\x1b[2J\x1b[HALT"))
	snap, ok := s.snapshot(1 << 20)
	if !ok {
		t.Fatal("snapshot unexpectedly rejected")
	}
	if !bytes.HasPrefix(snap, []byte("\x1b[?1049h")) {
		t.Fatalf("alt snapshot prefix = %q", snap[:min(len(snap), 30)])
	}
	if !bytes.Contains(snap, []byte("ALT")) {
		t.Fatalf("alt snapshot missing text: %q", snap)
	}
	// Leave alt screen again: subsequent snapshot must release it.
	s.write([]byte("\x1b[?1049l"))
	snap, ok = s.snapshot(1 << 20)
	if !ok || !bytes.HasPrefix(snap, []byte("\x1b[?1049l")) {
		t.Fatalf("normal snapshot prefix = %q ok=%v", snap[:min(len(snap), 30)], ok)
	}
}

func TestPTYAttachSnapshotAfterOutputAndLiveFallback(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	first := ptestMustAttach(t, p, id, nil)

	// Live/default attach stays reset-first (P0 compatibility).
	liveWrites := ptestOutputWrites(h, first.outID)
	if len(liveWrites) == 0 || liveWrites[0].Mode != modeReset || len(liveWrites[0].Payload) != 0 {
		t.Fatalf("default attach first frame = %+v", liveWrites)
	}

	ptestMustApply(t, p, first.inID, "printf 'SNAPSHOT-OK-%s\\n' 42\n")
	ptestWaitOutputContains(t, h, first.outID, "SNAPSHOT-OK-42", 5*time.Second)

	second := ptestMustAttach(t, p, id, map[string]any{"restore": "snapshot"})
	writes := ptestOutputWrites(h, second.outID)
	if len(writes) == 0 {
		t.Fatal("snapshot attach wrote no frame")
	}
	if writes[0].Mode != modeSnapshot || writes[0].Content != contentOutput {
		t.Fatalf("snapshot first frame = %+v", writes[0])
	}
	if !bytes.Contains(writes[0].Payload, []byte("SNAPSHOT-OK-42")) {
		t.Fatalf("snapshot payload missing prior output: %q", writes[0].Payload)
	}
	// Delta frames after the snapshot must not repeat the replayed history.
	for _, w := range writes[1:] {
		if w.Mode == modeSnapshot {
			t.Fatalf("unexpected second snapshot frame: %+v", w)
		}
		if w.Mode == modeDelta && bytes.Contains(w.Payload, []byte("SNAPSHOT-OK-42")) {
			t.Fatalf("history was replayed again as delta: %q", w.Payload)
		}
	}

	// Explicit live and unknown restore values keep the P0 reset-first path.
	for _, restore := range []any{"live", "bogus", 1} {
		att := ptestMustAttach(t, p, id, map[string]any{"restore": restore})
		w := ptestOutputWrites(h, att.outID)
		if len(w) == 0 || w[0].Mode != modeReset || len(w[0].Payload) != 0 {
			t.Fatalf("restore=%v first frame = %+v", restore, w)
		}
	}
}

func TestPTYAttachSnapshotFallbackWhenTooLarge(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	first := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, first.inID, "printf 'TOO-BIG-SNAPSHOT-%s\\n' abc\n")
	ptestWaitOutputContains(t, h, first.outID, "TOO-BIG-SNAPSHOT-abc", 5*time.Second)

	ptestWithVar(t, &maxSnapshotBytes, 16)
	att := ptestMustAttach(t, p, id, map[string]any{"restore": "snapshot"})
	w := ptestOutputWrites(h, att.outID)
	if len(w) == 0 || w[0].Mode != modeReset || len(w[0].Payload) != 0 {
		t.Fatalf("oversized snapshot first frame = %+v", w)
	}
}

func TestPTYSnapshotDoesNotRepeatOrLoseOutputOrder(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	first := ptestMustAttach(t, p, id, nil)
	second := ptestMustAttach(t, p, id, map[string]any{"restore": "snapshot"})

	// The first frame on the new stream is always snapshot or reset.
	writes := ptestOutputWrites(h, second.outID)
	if len(writes) == 0 || (writes[0].Mode != modeSnapshot && writes[0].Mode != modeReset) {
		t.Fatalf("first frame = %+v", writes)
	}
	ptestMustApply(t, p, second.inID, "printf 'AFTER-ATTACH-%s\\n' ok\n")
	ptestWaitOutputContains(t, h, second.outID, "AFTER-ATTACH-ok", 5*time.Second)
	writes = ptestOutputWrites(h, second.outID)
	if writes[0].Mode != modeSnapshot && writes[0].Mode != modeReset {
		t.Fatalf("first frame changed after later output: %+v", writes[0])
	}
	for _, w := range writes[1:] {
		if w.Mode != modeDelta {
			t.Fatalf("unexpected non-delta after first frame: %+v", w)
		}
	}
	_ = first
}
