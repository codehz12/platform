package kernel

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"platform/pkg/protocol"
)

// TestE2EUploadAcceptsMaxPayloadFrame is the regression test for the upload
// reconnect loop seen on Android/PWA: the browser sends stream frames sized at
// the server-advertised welcome.limits.maxPayload (64 KiB by default). The
// WebSocket library's own default read limit is only 32 KiB, so every full
// frame closed the socket before protocol.Decode/stream.Ingest could run. The
// file stayed 0 bytes while the client kept reconnecting and resending the
// same first chunk.
func TestE2EUploadAcceptsMaxPayloadFrame(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-upload-max-payload")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	c, welcome := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome, s.session)
	fsInstID := c.fsInstanceID(ctx)

	maxPayload := s.limits.MaxPayload
	if maxPayload <= 0 {
		t.Fatalf("stack maxPayload = %d", maxPayload)
	}
	content := make([]byte, 2*maxPayload+137)
	for i := range content {
		content[i] = byte(i*29 + i/311 + 5)
	}
	sum := e2eSHA256Hex(content)

	upload, _ := c.requestOK(ctx, "fs.v1", "upload", fsInstID, map[string]any{
		"path": "max-payload.bin", "size": len(content), "sha256": sum, "overwrite": false,
	}, nil)
	uploadID := e2eString(t, upload["uploadId"])
	streamID, _ := e2eStreamDescriptor(t, upload, "data")

	var seq uint64
	for off := 0; off < len(content); off += maxPayload {
		end := off + maxPayload
		if end > len(content) {
			end = len(content)
		}
		part := content[off:end]
		seq++
		c.sendFrame(ctx, streamID, seq, protocol.ModeDelta, "fs.chunk", e2eSHA256Hex(part), part)
		expectUploadAck(t, ctx, c, streamID, seq)
	}
	seq++
	c.sendFrame(ctx, streamID, seq, protocol.ModeEnd, "fs.chunk", "", nil)
	expectUploadAck(t, ctx, c, streamID, seq)

	commit, _ := c.requestOK(ctx, "fs.v1", "uploadCommit", fsInstID, map[string]any{
		"uploadId": uploadID,
	}, nil)
	if got := e2eString(t, commit["path"]); got != "max-payload.bin" {
		t.Fatalf("uploadCommit path = %q", got)
	}
	if got := e2eInt(t, commit["size"]); got != int64(len(content)) {
		t.Fatalf("uploadCommit size = %d, want %d", got, len(content))
	}
	onDisk, err := os.ReadFile(filepath.Join(s.workspace, "max-payload.bin"))
	if err != nil {
		t.Fatalf("read committed upload: %v", err)
	}
	if !bytes.Equal(onDisk, content) {
		t.Fatalf("committed upload mismatch: got %d bytes, want %d", len(onDisk), len(content))
	}
	assertNoUploadTemps(t, s.workspace)
}

// TestE2EUploadReconnectAttachAndResume covers the two recovery paths a PWA
// upload takes across weak-network reconnects: first reattach the existing
// client->server stream with stream.attach and resend from the server's
// appliedSeq, then (after another loss) resume with fs.v1/upload + uploadId
// from the server's authoritative offset. The temp file must accumulate
// applied frames instead of being recreated at offset 0.
func TestE2EUploadReconnectAttachAndResume(t *testing.T) {
	s := newE2EStack(t)
	dev := s.pairDevice("e2e-upload-reconnect")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	c1, welcome1 := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome1, s.session)
	fsInstID := c1.fsInstanceID(ctx)

	maxPayload := s.limits.MaxPayload
	content := make([]byte, 2*maxPayload+777)
	for i := range content {
		content[i] = byte(i*37 + i/257 + 11)
	}
	sum := e2eSHA256Hex(content)
	const target = "reconnect.bin"

	upload, _ := c1.requestOK(ctx, "fs.v1", "upload", fsInstID, map[string]any{
		"path": target, "size": len(content), "sha256": sum, "overwrite": false,
	}, nil)
	uploadID := e2eString(t, upload["uploadId"])
	streamID1, _ := e2eStreamDescriptor(t, upload, "data")

	// Connection 1 applies exactly one full-size chunk and receives its ack.
	c1.sendFrame(ctx, streamID1, 1, protocol.ModeDelta, "fs.chunk", e2eSHA256Hex(content[:maxPayload]), content[:maxPayload])
	expectUploadAck(t, ctx, c1, streamID1, 1)
	if err := c1.ws.CloseNow(); err != nil {
		t.Fatalf("abruptly close first connection: %v", err)
	}

	// Connection 2 restores the existing stream (the connection-layer path)
	// instead of starting a new upload. fromSeq must be appliedSeq+1.
	c2, welcome2 := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome2, s.session)
	attach, _ := c2.requestOK(ctx, "platform.v1", "stream.attach", "", map[string]any{
		"streamId": streamID1, "cursor": 0,
	}, nil)
	if attached, ok := attach["attached"].(bool); !ok || !attached {
		t.Fatalf("stream.attach attached = %v, want true", attach["attached"])
	}
	if got := e2eInt(t, attach["fromSeq"]); got != 2 {
		t.Fatalf("stream.attach fromSeq = %d, want 2", got)
	}
	c2.sendFrame(ctx, streamID1, 2, protocol.ModeDelta, "fs.chunk", e2eSHA256Hex(content[maxPayload:2*maxPayload]), content[maxPayload:2*maxPayload])
	expectUploadAck(t, ctx, c2, streamID1, 2)
	if err := c2.ws.CloseNow(); err != nil {
		t.Fatalf("abruptly close second connection: %v", err)
	}

	// Connection 3 takes the resume path with uploadId (what the client does
	// after stream.attach reports the old stream expired/unavailable). The
	// server must return the two applied chunks as offset, not 0, and issue a
	// fresh stream for the remainder.
	c3, welcome3 := s.connect(ctx, dev)
	assertE2EWelcome(t, welcome3, s.session)
	resume, _ := c3.requestOK(ctx, "fs.v1", "upload", fsInstID, map[string]any{
		"path": target, "size": len(content), "sha256": sum, "overwrite": false, "uploadId": uploadID,
	}, nil)
	if got := e2eString(t, resume["uploadId"]); got != uploadID {
		t.Fatalf("resume uploadId = %q, want %q", got, uploadID)
	}
	if got := e2eInt(t, resume["offset"]); got != int64(2*maxPayload) {
		t.Fatalf("resume offset = %d, want %d", got, 2*maxPayload)
	}
	streamID2, _ := e2eStreamDescriptor(t, resume, "data")
	if streamID2 == streamID1 {
		t.Fatalf("resume reused stream %q", streamID1)
	}
	remaining := content[2*maxPayload:]
	c3.sendFrame(ctx, streamID2, 1, protocol.ModeDelta, "fs.chunk", e2eSHA256Hex(remaining), remaining)
	expectUploadAck(t, ctx, c3, streamID2, 1)
	c3.sendFrame(ctx, streamID2, 2, protocol.ModeEnd, "fs.chunk", "", nil)
	expectUploadAck(t, ctx, c3, streamID2, 2)

	commit, _ := c3.requestOK(ctx, "fs.v1", "uploadCommit", fsInstID, map[string]any{
		"uploadId": uploadID,
	}, nil)
	if got := e2eString(t, commit["path"]); got != target {
		t.Fatalf("uploadCommit path = %q", got)
	}
	if got := e2eInt(t, commit["size"]); got != int64(len(content)) {
		t.Fatalf("uploadCommit size = %d, want %d", got, len(content))
	}
	onDisk, err := os.ReadFile(filepath.Join(s.workspace, target))
	if err != nil {
		t.Fatalf("read committed upload: %v", err)
	}
	if !bytes.Equal(onDisk, content) {
		t.Fatalf("committed upload mismatch: got %d bytes, want %d", len(onDisk), len(content))
	}
	assertNoUploadTemps(t, s.workspace)
}

func expectUploadAck(t *testing.T, parent context.Context, c *e2eClient, streamID string, wantSeq uint64) {
	t.Helper()
	ackCtx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	h, payload, err := c.readFrameErr(ackCtx)
	if err != nil {
		t.Fatalf("waiting for upload ack seq %d on stream %s: %v", wantSeq, streamID, err)
	}
	if h.Kind != protocol.KindAck || h.StreamID != streamID || h.Seq != wantSeq {
		t.Fatalf("upload ack = kind=%s stream=%s seq=%d, want ack/%s/%d (payload=%d)",
			h.Kind, h.StreamID, h.Seq, streamID, wantSeq, len(payload))
	}
	if len(payload) != 0 {
		t.Fatalf("upload ack payload = %d bytes, want 0", len(payload))
	}
}

func assertNoUploadTemps(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read workspace root: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".platform-upload-") {
			t.Fatalf("upload temporary file left in workspace: %s", entry.Name())
		}
	}
}
