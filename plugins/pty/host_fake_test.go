package pty

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"platform/pkg/pluginkit"
)

type ptestWriteRecord struct {
	StreamID string
	Seq      uint64
	Mode     pluginkit.Mode
	Content  string
	Digest   string
	Error    *pluginkit.Error
	Payload  []byte
}

type ptestOpenRecord struct {
	StreamID string
	Spec     pluginkit.StreamSpec
}

// ptestHost 是线程安全的 pluginkit.Host 假实现：内存流表、记录调用顺序、
// 可注入 Session/注册/打开/写入错误，并支持写入阻塞（ctx 取消时返回）。
type ptestHost struct {
	mu      sync.Mutex
	changed chan struct{}

	sessionID     string
	workspaceRoot string
	sessionErr    error
	registerErr   error
	unregisterErr error
	openFn        func(pluginkit.StreamSpec) error
	writeFn       func(context.Context, pluginkit.WriteRequest) error

	nextStream  int
	seqs        map[string]uint64
	opens       []ptestOpenRecord
	writes      []ptestWriteRecord
	registers   []string
	unregisters []string
}

func newPtestHost(root string) *ptestHost {
	return &ptestHost{
		changed:       make(chan struct{}, 1),
		sessionID:     "s-1",
		workspaceRoot: root,
		seqs:          make(map[string]uint64),
	}
}

func (h *ptestHost) signal() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

func (h *ptestHost) SessionGet(ctx context.Context) (string, string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessionErr != nil {
		return "", "", h.sessionErr
	}
	return h.sessionID, h.workspaceRoot, nil
}

func (h *ptestHost) InstanceRegister(ctx context.Context, capability, instanceID string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	h.mu.Lock()
	err := h.registerErr
	if err == nil {
		h.registers = append(h.registers, instanceID)
	}
	h.mu.Unlock()
	h.signal()
	return err
}

func (h *ptestHost) InstanceUnregister(ctx context.Context, instanceID string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	h.mu.Lock()
	err := h.unregisterErr
	if err == nil {
		h.unregisters = append(h.unregisters, instanceID)
	}
	h.mu.Unlock()
	h.signal()
	return err
}

func (h *ptestHost) StreamOpen(ctx context.Context, spec pluginkit.StreamSpec) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	h.mu.Lock()
	openFn := h.openFn
	h.mu.Unlock()
	if openFn != nil {
		if err := openFn(spec); err != nil {
			return "", err
		}
	}
	h.mu.Lock()
	h.nextStream++
	id := fmt.Sprintf("st-%d", h.nextStream)
	h.opens = append(h.opens, ptestOpenRecord{StreamID: id, Spec: spec})
	h.mu.Unlock()
	h.signal()
	return id, nil
}

func (h *ptestHost) StreamWrite(ctx context.Context, req pluginkit.WriteRequest) (uint64, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	h.mu.Lock()
	writeFn := h.writeFn
	h.mu.Unlock()
	if writeFn != nil {
		if err := writeFn(ctx, req); err != nil {
			return 0, err
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	h.mu.Lock()
	h.seqs[req.StreamID]++
	seq := h.seqs[req.StreamID]
	h.writes = append(h.writes, ptestWriteRecord{
		StreamID: req.StreamID,
		Seq:      seq,
		Mode:     req.Mode,
		Content:  req.Content,
		Digest:   req.Digest,
		Error:    req.Error,
		Payload:  append([]byte(nil), req.Payload...),
	})
	h.mu.Unlock()
	h.signal()
	return seq, nil
}

func (h *ptestHost) setSessionErr(err error) {
	h.mu.Lock()
	h.sessionErr = err
	h.mu.Unlock()
	h.signal()
}

func (h *ptestHost) setRegisterErr(err error) {
	h.mu.Lock()
	h.registerErr = err
	h.mu.Unlock()
	h.signal()
}

func (h *ptestHost) setUnregisterErr(err error) {
	h.mu.Lock()
	h.unregisterErr = err
	h.mu.Unlock()
	h.signal()
}

func (h *ptestHost) setOpenFn(fn func(pluginkit.StreamSpec) error) {
	h.mu.Lock()
	h.openFn = fn
	h.mu.Unlock()
}

func (h *ptestHost) setWriteFn(fn func(context.Context, pluginkit.WriteRequest) error) {
	h.mu.Lock()
	h.writeFn = fn
	h.mu.Unlock()
}

// waitFor 等待 predicate 为真。predicate 在持有 h.mu 时调用，可直接读取字段。
func (h *ptestHost) waitFor(t *testing.T, timeout time.Duration, what string, predicate func(h *ptestHost) bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		h.mu.Lock()
		ok := predicate(h)
		h.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-h.changed:
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
	}
}

func (h *ptestHost) snapshotWrites() []ptestWriteRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ptestWriteRecord, len(h.writes))
	copy(out, h.writes)
	return out
}

func (h *ptestHost) snapshotOpens() []ptestOpenRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ptestOpenRecord, len(h.opens))
	copy(out, h.opens)
	return out
}

func (h *ptestHost) snapshotRegisters() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.registers...)
}

func (h *ptestHost) snapshotUnregisters() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.unregisters...)
}

func (h *ptestHost) unregisterCount(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, x := range h.unregisters {
		if x == id {
			n++
		}
	}
	return n
}

// ptestWaitWrite 等待一条满足条件的已成功写入记录。
func ptestWaitWrite(t *testing.T, h *ptestHost, timeout time.Duration, what string, pred func(ptestWriteRecord) bool) ptestWriteRecord {
	t.Helper()
	var found ptestWriteRecord
	h.waitFor(t, timeout, what, func(h *ptestHost) bool {
		for _, w := range h.writes {
			if pred(w) {
				found = w
				return true
			}
		}
		return false
	})
	return found
}

func ptestWaitEnd(t *testing.T, h *ptestHost, streamID string, timeout time.Duration) ptestWriteRecord {
	t.Helper()
	return ptestWaitWrite(t, h, timeout, "end frame on "+streamID, func(w ptestWriteRecord) bool {
		return w.StreamID == streamID && w.Mode == modeEnd
	})
}
