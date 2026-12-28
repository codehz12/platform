package pty

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	creackpty "github.com/creack/pty"

	"platform/pkg/pluginkit"
)

func TestPTYIdentity(t *testing.T) {
	p := New()
	if p.PluginID() != "pty" {
		t.Fatalf("PluginID = %q", p.PluginID())
	}
	if p.Version() != pluginVersion {
		t.Fatalf("Version = %q", p.Version())
	}
	caps := p.Capabilities()
	if len(caps) != 1 || caps[0] != "pty.v1" {
		t.Fatalf("Capabilities = %#v", caps)
	}
}

func TestPTYInitErrors(t *testing.T) {
	t.Run("nil host", func(t *testing.T) {
		p := New().(*plugin)
		ptestRequireErrorCode(t, p.Init(context.Background(), nil), "internal")
	})

	t.Run("session error preserves code", func(t *testing.T) {
		root := t.TempDir()
		h := newPtestHost(root)
		h.setSessionErr(&pluginkit.Error{Code: "permission.denied", Message: "no session", Retryable: false})
		p := New().(*plugin)
		err := p.Init(context.Background(), h)
		ptestRequireErrorCode(t, err, "permission.denied")
	})

	t.Run("plain session error is sanitized", func(t *testing.T) {
		root := t.TempDir()
		h := newPtestHost(root)
		h.setSessionErr(errors.New("raw failure at " + root + " with stack"))
		p := New().(*plugin)
		err := p.Init(context.Background(), h)
		pe := ptestRequireErrorCode(t, err, "internal")
		if strings.Contains(pe.Message, root) || strings.Contains(pe.Message, "raw failure") {
			t.Fatalf("Init error leaked host error detail: %q", pe.Message)
		}
	})

	t.Run("empty session id", func(t *testing.T) {
		h := newPtestHost(t.TempDir())
		h.sessionID = ""
		p := New().(*plugin)
		ptestRequireErrorCode(t, p.Init(context.Background(), h), "internal")
	})

	t.Run("invalid workspace roots", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		cases := map[string]string{
			"empty":    "",
			"relative": "relative/root",
			"missing":  filepath.Join(dir, "missing"),
			"file":     file,
		}
		for name, root := range cases {
			t.Run(name, func(t *testing.T) {
				h := newPtestHost(root)
				p := New().(*plugin)
				pe := ptestRequireErrorCode(t, p.Init(context.Background(), h), "internal")
				if root != "" && strings.Contains(pe.Message, root) {
					t.Fatalf("Init error leaked workspace path: %q", pe.Message)
				}
			})
		}
	})

	t.Run("second init fails", func(t *testing.T) {
		p, h := newPtestPlugin(t)
		err := p.Init(context.Background(), h)
		ptestRequireErrorCode(t, err, "internal")
	})
}

func TestPTYShellSelectionAndEnv(t *testing.T) {
	t.Run("SHELL env wins", func(t *testing.T) {
		t.Setenv("SHELL", "/bin/sh")
		if got := shellPath(); got != "/bin/sh" {
			t.Fatalf("shellPath = %q", got)
		}
	})
	t.Run("fallback when SHELL empty", func(t *testing.T) {
		t.Setenv("SHELL", "")
		want := "/bin/sh"
		if info, err := os.Stat("/bin/bash"); err == nil && !info.IsDir() {
			want = "/bin/bash"
		}
		if got := shellPath(); got != want {
			t.Fatalf("shellPath = %q, want %q", got, want)
		}
	})
	t.Run("TERM forced and other env inherited", func(t *testing.T) {
		t.Setenv("TERM", "dumb")
		t.Setenv("PTY_TEST_MARKER", "kept")
		env := shellEnv()
		termCount := 0
		foundMarker := false
		for _, kv := range env {
			if strings.HasPrefix(kv, "TERM=") {
				termCount++
				if kv != "TERM=xterm-256color" {
					t.Fatalf("unexpected TERM entry %q", kv)
				}
			}
			if kv == "PTY_TEST_MARKER=kept" {
				foundMarker = true
			}
		}
		if termCount != 1 {
			t.Fatalf("TERM entries = %d, want 1", termCount)
		}
		if !foundMarker {
			t.Fatalf("inherited env marker missing")
		}
	})
}

func TestPTYCreateValidation(t *testing.T) {
	p, h := newPtestPlugin(t)
	root := h.workspaceRoot
	if err := os.WriteFile(filepath.Join(root, "afile"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "dir"), filepath.Join(root, "inside-link")); err != nil {
		t.Fatal(err)
	}

	sizeCases := []struct {
		name   string
		params map[string]any
	}{
		{"cols zero", map[string]any{"cols": 0}},
		{"cols too large", map[string]any{"cols": 1001}},
		{"rows too large", map[string]any{"rows": 1001}},
		{"cols fractional float", map[string]any{"cols": 80.5}},
		{"cols fractional json.Number", map[string]any{"cols": json.Number("80.5")}},
		{"cols string", map[string]any{"cols": "80"}},
		{"rows bool", map[string]any{"rows": true}},
		{"cols nil", map[string]any{"cols": nil}},
	}
	for _, tc := range sizeCases {
		t.Run("size/"+tc.name, func(t *testing.T) {
			_, err := ptestRequest(p, "create", "", tc.params)
			ptestRequireErrorCode(t, err, "pty.invalid_size")
		})
	}

	cwdCases := []struct {
		name string
		cwd  any
	}{
		{"absolute", root},
		{"dotdot", ".."},
		{"escape via dotdot", "dir/../../outside"},
		{"missing", "no-such-dir"},
		{"file", "afile"},
		{"nul", "dir\x00x"},
		{"invalid utf8", string([]byte{0xff, 0xfe})},
		{"non string", 123},
		{"nil", nil},
		{"symlink escape", "escape"},
		{"symlink escape nested", "dir/../escape"},
	}
	for _, tc := range cwdCases {
		t.Run("cwd/"+tc.name, func(t *testing.T) {
			_, err := ptestRequest(p, "create", "", map[string]any{"cwd": tc.cwd})
			ptestRequireErrorCode(t, err, "pty.invalid_cwd")
			if pe := err.(*pluginkit.Error); strings.Contains(pe.Message, root) {
				t.Fatalf("invalid cwd error leaked root path: %q", pe.Message)
			}
		})
	}

	if got := h.snapshotRegisters(); len(got) != 0 {
		t.Fatalf("failed creates registered instances: %v", got)
	}
	if got := h.snapshotOpens(); len(got) != 0 {
		t.Fatalf("failed creates opened streams: %v", got)
	}
	p.mu.Lock()
	n := len(p.instances)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("failed creates left %d instances", n)
	}
}

func TestPTYCreateDefaultsAndNumbers(t *testing.T) {
	p, h := newPtestPlugin(t)
	id, res := ptestMustCreate(t, p, nil)
	if id == "" || !strings.HasPrefix(id, "pty-") {
		t.Fatalf("instanceId = %q", id)
	}
	if res["state"] != "running" || res["cwd"] != "" {
		t.Fatalf("create result = %#v", res)
	}
	if res["cols"] != defaultCols || res["rows"] != defaultRows {
		t.Fatalf("default size = %v x %v", res["cols"], res["rows"])
	}
	if created, ok := res["createdAtMs"].(int64); !ok || created <= 0 {
		t.Fatalf("createdAtMs = %#v", res["createdAtMs"])
	}
	if regs := h.snapshotRegisters(); len(regs) != 1 || regs[0] != id {
		t.Fatalf("registers = %v", regs)
	}
	if opens := h.snapshotOpens(); len(opens) != 0 {
		t.Fatalf("create opened streams: %#v", opens)
	}
	if err := os.Mkdir(filepath.Join(h.workspaceRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	id2, res2 := ptestMustCreate(t, p, map[string]any{
		"cols": json.Number("100"),
		"rows": float64(30),
		"cwd":  "sub/./",
	})
	if res2["cwd"] != "sub" || res2["cols"] != 100 || res2["rows"] != 30 {
		t.Fatalf("create result 2 = %#v", res2)
	}
	inst := ptestGetInstance(p, id2)
	if inst == nil {
		t.Fatalf("instance %s not found", id2)
	}
	rows, cols, err := creackpty.Getsize(inst.ptmx)
	if err != nil {
		t.Fatalf("Getsize: %v", err)
	}
	if rows != 30 || cols != 100 {
		t.Fatalf("PTY size = %d rows x %d cols, want 30 x 100", rows, cols)
	}
	// 同一毫秒内创建的实例按 id 排序；这里只确认 id 唯一。
	if id2 == id {
		t.Fatalf("duplicate instance ids: %s", id)
	}
}

func TestPTYCreateCwdAndShellEnvironment(t *testing.T) {
	p, h := newPtestPlugin(t)
	root := h.workspaceRoot
	if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	id, res := ptestMustCreate(t, p, map[string]any{"cwd": "link"})
	if res["cwd"] != "link" {
		t.Fatalf("cwd result = %v, want link", res["cwd"])
	}
	att := ptestMustAttach(t, p, id, nil)
	ptestMustApply(t, p, att.inID, "printf 'PTYENV:%s:%s\\n' \"$PWD\" \"$TERM\"\n")
	// 初始化时 root 已解析符号链接；shell 的 PWD 是解析后的绝对目录。
	evalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := "PTYENV:" + filepath.Join(evalRoot, "real") + ":xterm-256color"
	ptestWaitOutputContains(t, h, att.outID, want, 5*time.Second)
}

func TestPTYCreateLimit(t *testing.T) {
	ptestWithVar(t, &maxInstances, 2)
	p, h := newPtestPlugin(t)
	id1 := ptestCreateInstance(t, p, nil)
	id2 := ptestCreateInstance(t, p, nil)
	if _, err := ptestRequest(p, "create", "", nil); err == nil {
		t.Fatal("expected limit error")
	} else {
		ptestRequireErrorCode(t, err, "pty.limit_exceeded")
	}
	if got := h.snapshotRegisters(); len(got) != 2 {
		t.Fatalf("registers after limit error = %v", got)
	}
	// 停止一个后名额释放，可再次创建。
	ptestMustRequest(t, p, "stop", id1, nil)
	id3 := ptestCreateInstance(t, p, nil)
	if id3 == id1 || id3 == id2 {
		t.Fatalf("unexpected id reuse: %s", id3)
	}
	if got := h.snapshotRegisters(); len(got) != 3 {
		t.Fatalf("registers after new create = %v", got)
	}
}

func TestPTYCreateSpawnFailed(t *testing.T) {
	p, h := newPtestPlugin(t)
	badShell := filepath.Join(t.TempDir(), "missing-shell")
	t.Setenv("SHELL", badShell)
	_, err := ptestRequest(p, "create", "", nil)
	pe := ptestRequireErrorCode(t, err, "pty.spawn_failed")
	if !pe.Retryable {
		t.Fatalf("pty.spawn_failed should be retryable")
	}
	if strings.Contains(pe.Message, badShell) || strings.Contains(pe.Message, h.workspaceRoot) {
		t.Fatalf("spawn error leaked path: %q", pe.Message)
	}
	if got := h.snapshotRegisters(); len(got) != 0 {
		t.Fatalf("spawn failure registered instance: %v", got)
	}
	p.mu.Lock()
	n := len(p.instances)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("spawn failure left %d instances", n)
	}
}

func TestPTYListOrderingAndRunningOnly(t *testing.T) {
	p, h := newPtestPlugin(t)
	times := []int64{2000, 1000, 3000}
	idx := 0
	ptestWithVar(t, &clockNow, func() time.Time {
		ms := times[idx]
		idx++
		return time.UnixMilli(ms)
	})
	idA := ptestCreateInstance(t, p, nil)
	idB := ptestCreateInstance(t, p, nil)
	idC := ptestCreateInstance(t, p, nil)
	res := ptestMustRequest(t, p, "list", "", nil)
	instances, ok := res["instances"].([]map[string]any)
	if !ok {
		t.Fatalf("list result instances type = %T", res["instances"])
	}
	if len(instances) != 3 {
		t.Fatalf("list length = %d", len(instances))
	}
	gotOrder := []string{
		instances[0]["instanceId"].(string),
		instances[1]["instanceId"].(string),
		instances[2]["instanceId"].(string),
	}
	wantOrder := []string{idB, idA, idC}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("list order = %v, want %v", gotOrder, wantOrder)
		}
	}
	for _, inst := range instances {
		if inst["state"] != "running" {
			t.Fatalf("list includes non-running state: %#v", inst)
		}
	}
	// 停止后不再出现在 list，但仍保留宽限元数据。
	ptestMustRequest(t, p, "stop", idA, nil)
	res = ptestMustRequest(t, p, "list", "", nil)
	instances = res["instances"].([]map[string]any)
	if len(instances) != 2 {
		t.Fatalf("list length after stop = %d", len(instances))
	}
	if ptestGetInstance(p, idA) == nil {
		t.Fatalf("stopped instance metadata removed before grace expiry")
	}

	// 同一时间戳的实例按 instanceId 升序。
	ptestWithVar(t, &clockNow, func() time.Time { return time.UnixMilli(5000) })
	ids := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		ids = append(ids, ptestCreateInstance(t, p, nil))
	}
	sort.Strings(ids)
	res = ptestMustRequest(t, p, "list", "", nil)
	instances = res["instances"].([]map[string]any)
	var tied []string
	for _, inst := range instances {
		if inst["createdAtMs"].(int64) == 5000 {
			tied = append(tied, inst["instanceId"].(string))
		}
	}
	if len(tied) != 4 {
		t.Fatalf("tied instances = %v", tied)
	}
	for i := range ids {
		if tied[i] != ids[i] {
			t.Fatalf("tie order = %v, want %v", tied, ids)
		}
	}
	_ = h
}
