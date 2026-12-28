package rpc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// mustEncodeFrame 编码一帧，失败即终止测试。
func mustEncodeFrame(t *testing.T, msg Message, payload []byte, limits Limits) []byte {
	t.Helper()
	raw, err := EncodeMessage(msg, payload, limits)
	if err != nil {
		t.Fatalf("EncodeMessage(%q): %v", msg.Kind, err)
	}
	return raw
}

// rawFrame 手工拼装一帧：4 字节大端头长度 + header + payload。
func rawFrame(header, payload []byte) []byte {
	out := make([]byte, 4+len(header)+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(header)))
	copy(out[4:], header)
	copy(out[4+len(header):], payload)
	return out
}

// wantRPCError 断言 err 可被识别为 *Error 并返回它。
func wantRPCError(t *testing.T, err error) *Error {
	t.Helper()
	if err == nil {
		t.Fatal("error is nil, want *rpc.Error")
	}
	var re *Error
	if !errors.As(err, &re) || re == nil {
		t.Fatalf("error = %v (%T), want *rpc.Error", err, err)
	}
	return re
}

// wantNoRPCError 断言 err 非 nil 且不是（也不包装）*Error。
// 本地故障必须与远端 ok:false 的 *Error 区分开。
func wantNoRPCError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("error is nil, want a local (non-*rpc.Error) failure")
	}
	var re *Error
	if errors.As(err, &re) {
		t.Fatalf("error = %v (%T) matches *rpc.Error; local failures must not be *rpc.Error", err, err)
	}
}

// wantCode 断言 err 是 Code 为 code 的 *Error。
func wantCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	re := wantRPCError(t, err)
	if re.Code != code {
		t.Fatalf("error code = %q (message %q), want %q", re.Code, re.Message, code)
	}
	return re
}

// chunkedReader 每次最多返回 max 字节，模拟短读。
type chunkedReader struct {
	r   io.Reader
	max int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(p) > c.max {
		p = p[:c.max]
	}
	return c.r.Read(p)
}

// shortWriter 每次最多写入 chunk 字节但返回 nil error，模拟“短写但可继续”。
type shortWriter struct {
	buf bytes.Buffer
	max int
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.max {
		p = p[:w.max]
	}
	return w.buf.Write(p)
}

// failWriter 在累计写入 failAt 字节后返回 err（可能带短写）。
type failWriter struct {
	err     error
	failAt  int
	written int
}

func (w *failWriter) Write(p []byte) (int, error) {
	if w.written >= w.failAt {
		return 0, w.err
	}
	if w.written+len(p) > w.failAt {
		n := w.failAt - w.written
		w.written += n
		return n, w.err
	}
	w.written += len(p)
	return len(p), nil
}

// zeroWriter 始终返回 (0, nil)，违反 io.Writer 契约。
type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, nil }
