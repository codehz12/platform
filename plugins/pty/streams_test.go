package pty

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	creackpty "github.com/creack/pty"

	"platform/pkg/pluginkit"
)

func TestPTYAttachOpensPairAndResetFirst(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)
	if att.cols != defaultCols || att.rows != defaultRows {
		t.Fatalf("attach size = %dx%d", att.cols, att.rows)
	}
	opens := h.snapshotOpens()
	if len(opens) != 2 {
		t.Fatalf("open count = %d, want 2", len(opens))
	}
	outSpec := opens[0].Spec
	inSpec := opens[1].Spec
	if outSpec.Capability != pluginCapability || outSpec.InstanceID != id ||
		outSpec.Direction != dirServerToClient || outSpec.Content != contentOutput ||
		outSpec.RetentionBytes != outputRetentionBytes {
		t.Fatalf("output stream spec = %#v", outSpec)
	}
	if inSpec.Capability != pluginCapability || inSpec.InstanceID != id ||
		inSpec.Direction != dirClientToServer || inSpec.Content != contentInput ||
		inSpec.RetentionBytes != 0 {
		t.Fatalf("input stream spec = %#v", inSpec)
	}
	writes := h.snapshotWrites()
	var outWrites []ptestWriteRecord
	for _, w := range writes {
		if w.StreamID == att.outID {
			outWrites = append(outWrites, w)
		}
	}
	if len(outWrites) == 0 {
		t.Fatalf("no reset write on output stream")
	}
	first := outWrites[0]
	if first.Mode != modeReset || first.Content != contentOutput || len(first.Payload) != 0 {
		t.Fatalf("first output frame = %#v, want reset with empty payload", first)
	}
	if att.outID == att.inID {
		t.Fatalf("output and input stream share id %q", att.outID)
	}
	// attach 不停止实例。
	inst := ptestGetInstance(p, id)
	p.mu.Lock()
	state := inst.state
	p.mu.Unlock()
	if state != stateRunning {
		t.Fatalf("state after attach = %v, want running", state)
	}
	list := ptestMustRequest(t, p, "list", "", nil)
	if n := len(list["instances"].([]map[string]any)); n != 1 {
		t.Fatalf("list length after attach = %d", n)
	}
}

func TestPTYAttachSizesAndErrors(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, map[string]any{"cols": 90, "rows": 20})
	if att.cols != 90 || att.rows != 20 {
		t.Fatalf("attach result = %dx%d", att.cols, att.rows)
	}
	inst := ptestGetInstance(p, id)
	rows, cols, err := creackpty.Getsize(inst.ptmx)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 20 || cols != 90 {
		t.Fatalf("PTY size = %d rows x %d cols", rows, cols)
	}
	// 只给 cols：rows 保持当前值。
	att2 := ptestMustAttach(t, p, id, map[string]any{"cols": 100})
	if att2.cols != 100 || att2.rows != 20 {
		t.Fatalf("partial attach result = %dx%d", att2.cols, att2.rows)
	}
	rows, cols, err = creackpty.Getsize(inst.ptmx)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 20 || cols != 100 {
		t.Fatalf("PTY size after partial attach = %d rows x %d cols", rows, cols)
	}

	opensBefore := len(h.snapshotOpens())
	badSizes := []map[string]any{
		{"cols": 0},
		{"rows": 1001},
		{"cols": "100"},
		{"cols": 80.5},
		{"rows": nil},
	}
	for i, params := range badSizes {
		_, err := ptestRequest(p, "attach", id, params)
		ptestRequireErrorCode(t, err, "pty.invalid_size")
		if got := len(h.snapshotOpens()); got != opensBefore {
			t.Fatalf("invalid attach %d opened streams: %d -> %d", i, opensBefore, got)
		}
	}

	_, err = ptestRequest(p, "attach", "missing-instance", nil)
	ptestRequireErrorCode(t, err, "instance.not_found")
	if got := len(h.snapshotOpens()); got != opensBefore {
		t.Fatalf("attach to missing instance opened streams")
	}
}

func TestPTYApplyInputValidationAndWrite(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	att := ptestMustAttach(t, p, id, nil)

	err := ptestApplyInput(p, "no-such-stream", []byte("x"))
	ptestRequireErrorCode(t, err, "stream.not_found")
	err = ptestApplyInput(p, att.outID, []byte("x"))
	ptestRequireErrorCode(t, err, "stream.not_found")
	err = p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: att.inID,
		Mode:     modeEnd,
		Content:  contentInput,
		Payload:  []byte("printf SHOULD-NOT-RUN\n"),
	})
	ptestRequireErrorCode(t, err, "protocol.bad_frame")
	if strings.Contains(string(ptestStreamOutput(h, att.outID)), "SHOULD-NOT-RUN") {
		t.Fatalf("end frame payload was written to PTY")
	}

	// 普通 delta 与空 mode 都按原始字节写入；服务端不解析。
	ptestMustApply(t, p, att.inID, "printf 'HELLO-%s\\n' PTY\n")
	ptestWaitOutputContains(t, h, att.outID, "HELLO-PTY", 5*time.Second)
	if err := p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: att.inID,
		Mode:     "",
		Content:  contentInput,
		Payload:  []byte("printf 'MODE-%s\\n' IGNORED\n"),
	}); err != nil {
		t.Fatalf("Apply with empty mode: %v", err)
	}
	ptestWaitOutputContains(t, h, att.outID, "MODE-IGNORED", 5*time.Second)
	if err := ptestApplyInput(p, att.inID, nil); err != nil {
		t.Fatalf("Apply empty payload: %v", err)
	}
}

func TestPTYResize(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	inst := ptestGetInstance(p, id)

	res := ptestMustRequest(t, p, "resize", id, map[string]any{"cols": 120, "rows": 40})
	if res["cols"] != 120 || res["rows"] != 40 {
		t.Fatalf("resize result = %#v", res)
	}
	p.mu.Lock()
	metaCols, metaRows := inst.cols, inst.rows
	p.mu.Unlock()
	if metaCols != 120 || metaRows != 40 {
		t.Fatalf("metadata = %dx%d", metaCols, metaRows)
	}
	rows, cols, err := creackpty.Getsize(inst.ptmx)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 40 || cols != 120 {
		t.Fatalf("PTY size = %d rows x %d cols", rows, cols)
	}
	// 幂等重复设置。
	res2 := ptestMustRequest(t, p, "resize", id, map[string]any{"cols": 120, "rows": 40})
	if res2["cols"] != 120 || res2["rows"] != 40 {
		t.Fatalf("repeat resize result = %#v", res2)
	}

	invalid := []map[string]any{
		nil,
		{"cols": 80},
		{"rows": 24},
		{"cols": 0, "rows": 24},
		{"cols": 80, "rows": 1001},
		{"cols": "80", "rows": 24},
		{"cols": 80.5, "rows": 24},
	}
	for i, params := range invalid {
		_, err := ptestRequest(p, "resize", id, params)
		ptestRequireErrorCode(t, err, "pty.invalid_size")
		if i == 0 {
			// 缺失参数不应改变现有尺寸。
			rows, cols, err = creackpty.Getsize(inst.ptmx)
			if err != nil {
				t.Fatal(err)
			}
			if rows != 40 || cols != 120 {
				t.Fatalf("invalid resize changed PTY size: %d x %d", rows, cols)
			}
		}
	}
	_, err = ptestRequest(p, "resize", "missing-instance", map[string]any{"cols": 80, "rows": 24})
	ptestRequireErrorCode(t, err, "instance.not_found")
	_ = h
}

func TestPTYMultiViewBroadcastAndMergedInput(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	// 两个 View 各自设置尺寸，最后 attach 的生效。
	v1 := ptestMustAttach(t, p, id, map[string]any{"cols": 90, "rows": 30})
	v2 := ptestMustAttach(t, p, id, map[string]any{"cols": 100, "rows": 40})
	if v1.outID == v2.outID || v1.inID == v2.inID {
		t.Fatalf("views share stream ids: %#v %#v", v1, v2)
	}
	inst := ptestGetInstance(p, id)
	p.mu.Lock()
	cols, rows := inst.cols, inst.rows
	p.mu.Unlock()
	if cols != 100 || rows != 40 {
		t.Fatalf("last attach size did not win: %dx%d", cols, rows)
	}

	// 两个输出流的第一帧都是 reset。
	for _, outID := range []string{v1.outID, v2.outID} {
		writes := h.snapshotWrites()
		var first *ptestWriteRecord
		for i := range writes {
			if writes[i].StreamID == outID {
				first = &writes[i]
				break
			}
		}
		if first == nil || first.Mode != modeReset || first.Content != contentOutput || len(first.Payload) != 0 {
			t.Fatalf("first frame on %s = %#v, want reset", outID, first)
		}
	}

	// 任一 View 的输入都合并写入同一 PTY，输出广播给两个 View。
	ptestMustApply(t, p, v1.inID, "printf 'FROM-%s\\n' V1\n")
	ptestWaitOutputContains(t, h, v1.outID, "FROM-V1", 5*time.Second)
	ptestWaitOutputContains(t, h, v2.outID, "FROM-V1", 5*time.Second)
	ptestMustApply(t, p, v2.inID, "printf 'FROM-%s\\n' V2\n")
	ptestWaitOutputContains(t, h, v1.outID, "FROM-V2", 5*time.Second)
	ptestWaitOutputContains(t, h, v2.outID, "FROM-V2", 5*time.Second)

	// stop 给两个输出流都发 end，且 end 是各自最后一帧。
	ptestMustRequest(t, p, "stop", id, nil)
	for _, outID := range []string{v1.outID, v2.outID} {
		end := ptestWaitEnd(t, h, outID, 5*time.Second)
		exit := ptestDecodeExit(t, end.Payload)
		if exit.Reason != "stopped" {
			t.Fatalf("end reason = %q", exit.Reason)
		}
		if end.Content != contentExit || end.Error != nil {
			t.Fatalf("unexpected end frame: %#v", end)
		}
		writes := h.snapshotWrites()
		last := ptestWriteRecord{}
		for _, w := range writes {
			if w.StreamID == outID {
				last = w
			}
		}
		if last.Mode != modeEnd {
			t.Fatalf("last frame on %s = %#v, want end", outID, last)
		}
	}
}

func TestPTYOutputStreamErrorRemovedWithoutAffectingOthers(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	v1 := ptestMustAttach(t, p, id, nil)
	v2 := ptestMustAttach(t, p, id, nil)

	h.setWriteFn(func(ctx context.Context, req pluginkit.WriteRequest) error {
		if req.StreamID == v1.outID && req.Mode == modeDelta {
			return &pluginkit.Error{Code: "stream.closed", Message: "gone", Retryable: false}
		}
		return nil
	})
	ptestMustApply(t, p, v2.inID, "printf 'AFTER-%s\\n' ERROR\n")
	ptestWaitOutputContains(t, h, v2.outID, "AFTER-ERROR", 5*time.Second)

	// 失败的流被移除：reset 之后再无成功写入。
	h.waitFor(t, 5*time.Second, "failed stream removed", func(h *ptestHost) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		inst := p.instances[id]
		if inst == nil {
			return false
		}
		_, ok := inst.outputs[v1.outID]
		return !ok
	})
	for _, w := range h.snapshotWrites() {
		if w.StreamID == v1.outID && w.Mode != modeReset && bytes.Contains(w.Payload, []byte("AFTER-ERROR")) {
			t.Fatalf("failed stream received output after write error: %#v", w)
		}
	}

	// 新 attach 仍可注册并收到后续输出。
	h.setWriteFn(nil)
	v3 := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, v3.inID, "printf 'AFTER-%s\\n' ATTACH\n")
	ptestWaitOutputContains(t, h, v3.outID, "AFTER-ATTACH", 5*time.Second)
	ptestWaitOutputContains(t, h, v2.outID, "AFTER-ATTACH", 5*time.Second)
}

func TestPTYBlockedOutputStreamDoesNotBlockAttachRegistration(t *testing.T) {
	p, h := newPtestPlugin(t)
	id := ptestCreateInstance(t, p, nil)
	v1 := ptestMustAttach(t, p, id, nil)
	v2 := ptestMustAttach(t, p, id, nil)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	h.setWriteFn(func(ctx context.Context, req pluginkit.WriteRequest) error {
		if req.StreamID == v1.outID && req.Mode == modeDelta {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	ptestMustApply(t, p, v2.inID, "printf 'BLOCK-%s\\n' MARKER\n")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked output write")
	}

	// 输出泵阻塞在 v1 的写入上时不持有 plugin.mu；新 View 仍可完成 attach。
	done := make(chan ptestAttachInfo, 1)
	go func() {
		res, err := ptestRequest(p, "attach", id, nil)
		if err != nil {
			t.Errorf("attach while pump blocked: %v", err)
			done <- ptestAttachInfo{}
			return
		}
		done <- ptestParseAttachResult(t, res)
	}()
	select {
	case v3 := <-done:
		if v3.outID == "" {
			t.Fatal("attach failed while pump blocked")
		}
		if v3.outID == v1.outID || v3.outID == v2.outID {
			t.Fatalf("new attach reused stream id %q", v3.outID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("attach was blocked by slow output stream")
	}
	close(release)
	// 解除阻塞后停止实例，确保没有悬挂写入。
	ptestMustRequest(t, p, "stop", id, nil)
}
