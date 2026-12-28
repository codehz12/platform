package pty

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"syscall"
	"testing"
	"time"

	"platform/pkg/pluginkit"
)

func newPtestPlugin(t *testing.T) (*plugin, *ptestHost) {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	root := t.TempDir()
	h := newPtestHost(root)
	p := New().(*plugin)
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

func ptestRequest(p *plugin, op, instanceID string, params map[string]any) (map[string]any, error) {
	res, err := p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID:  "s-1",
		Capability: pluginCapability,
		Op:         op,
		InstanceID: instanceID,
		Params:     params,
	})
	return res.Result, err
}

func ptestMustRequest(t *testing.T, p *plugin, op, instanceID string, params map[string]any) map[string]any {
	t.Helper()
	res, err := ptestRequest(p, op, instanceID, params)
	if err != nil {
		t.Fatalf("%s(%s): unexpected error: %v", op, instanceID, err)
	}
	return res
}

func ptestRequireErrorCode(t *testing.T, err error, code string) *pluginkit.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %q, got nil", code)
	}
	var pe *pluginkit.Error
	if !errors.As(err, &pe) {
		t.Fatalf("expected *pluginkit.Error with code %q, got %T: %v", code, err, err)
	}
	if pe.Code != code {
		t.Fatalf("expected error code %q, got %q (%s)", code, pe.Code, pe.Message)
	}
	return pe
}

func ptestMustCreate(t *testing.T, p *plugin, params map[string]any) (string, map[string]any) {
	t.Helper()
	res := ptestMustRequest(t, p, "create", "", params)
	id, _ := res["instanceId"].(string)
	if id == "" {
		t.Fatalf("create result missing instanceId: %#v", res)
	}
	return id, res
}

func ptestCreateInstance(t *testing.T, p *plugin, params map[string]any) string {
	t.Helper()
	id, _ := ptestMustCreate(t, p, params)
	return id
}

type ptestAttachInfo struct {
	cols, rows int
	outID      string
	inID       string
}

func ptestParseAttachResult(t *testing.T, res map[string]any) ptestAttachInfo {
	t.Helper()
	info := ptestAttachInfo{}
	info.cols, _ = res["cols"].(int)
	info.rows, _ = res["rows"].(int)
	streams, ok := res["streams"].(map[string]any)
	if !ok {
		t.Fatalf("attach result missing streams: %#v", res)
	}
	out, ok := streams["output"].(map[string]any)
	if !ok {
		t.Fatalf("attach result missing output stream: %#v", res)
	}
	in, ok := streams["input"].(map[string]any)
	if !ok {
		t.Fatalf("attach result missing input stream: %#v", res)
	}
	info.outID, _ = out["streamId"].(string)
	info.inID, _ = in["streamId"].(string)
	if info.outID == "" || info.inID == "" {
		t.Fatalf("attach result has empty stream ids: %#v", res)
	}
	if out["direction"] != string(dirServerToClient) || out["content"] != contentOutput || out["ack"] != ackCumulative {
		t.Fatalf("unexpected output descriptor: %#v", out)
	}
	if in["direction"] != string(dirClientToServer) || in["content"] != contentInput || in["ack"] != ackCumulative {
		t.Fatalf("unexpected input descriptor: %#v", in)
	}
	return info
}

func ptestMustAttach(t *testing.T, p *plugin, id string, params map[string]any) ptestAttachInfo {
	t.Helper()
	res := ptestMustRequest(t, p, "attach", id, params)
	return ptestParseAttachResult(t, res)
}

func ptestApplyInput(p *plugin, streamID string, payload []byte) error {
	return p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: streamID,
		Mode:     modeDelta,
		Content:  contentInput,
		Payload:  payload,
	})
}

func ptestMustApply(t *testing.T, p *plugin, streamID, payload string) {
	t.Helper()
	if err := ptestApplyInput(p, streamID, []byte(payload)); err != nil {
		t.Fatalf("Apply(%s): %v", streamID, err)
	}
}

func ptestDecodeExit(t *testing.T, payload []byte) ptyExitPayload {
	t.Helper()
	var p ptyExitPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatalf("decode pty.exit payload %q: %v", string(payload), err)
	}
	if p.Reason == "" {
		t.Fatalf("pty.exit payload missing reason: %q", string(payload))
	}
	return p
}

func ptestGetInstance(p *plugin, id string) *instance {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.instances[id]
}

func ptestWaitOutputContains(t *testing.T, h *ptestHost, streamID, substr string, timeout time.Duration) {
	t.Helper()
	needle := []byte(substr)
	h.waitFor(t, timeout, fmt.Sprintf("output %q on %s", substr, streamID), func(h *ptestHost) bool {
		var buf bytes.Buffer
		for _, w := range h.writes {
			if w.StreamID == streamID && w.Mode == modeDelta {
				buf.Write(w.Payload)
			}
		}
		return bytes.Contains(buf.Bytes(), needle)
	})
}

func ptestStreamOutput(h *ptestHost, streamID string) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	var buf bytes.Buffer
	for _, w := range h.writes {
		if w.StreamID == streamID && w.Mode == modeDelta {
			buf.Write(w.Payload)
		}
	}
	return buf.Bytes()
}

func ptestWaitNoProcess(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	if pid <= 0 {
		t.Fatalf("invalid pid %d", pid)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("timed out waiting for pid %d to exit (kill(0) err=%v)", pid, syscall.Kill(pid, 0))
		}
	}
}

func ptestWithVar[T any](t *testing.T, target *T, value T) {
	t.Helper()
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}
