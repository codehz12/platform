package fs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/pkg/pluginkit"
)

// fakeHost 是测试用 pluginkit.Host：内存记录流帧/实例注册，可注入失败、阻塞与时钟。
type fakeHost struct {
	mu            sync.Mutex
	sessionID     string
	workspaceRoot string
	sessionErr    error
	registerErr   error
	unregErr      error
	streamOpenErr error
	writeHook     func(ctx context.Context, req pluginkit.WriteRequest) error

	nextStream int
	streams    map[string]bool
	opens      []pluginkit.StreamSpec
	writes     map[string][]pluginkit.WriteRequest
	registers  []string
	unregs     []string
}

func newFakeHost(sessionID, root string) *fakeHost {
	return &fakeHost{
		sessionID:     sessionID,
		workspaceRoot: root,
		streams:       make(map[string]bool),
		writes:        make(map[string][]pluginkit.WriteRequest),
	}
}

func (h *fakeHost) SessionGet(ctx context.Context) (string, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessionErr != nil {
		return "", "", h.sessionErr
	}
	return h.sessionID, h.workspaceRoot, nil
}

func (h *fakeHost) InstanceRegister(ctx context.Context, capability, instanceID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.registers = append(h.registers, capability+"|"+instanceID)
	return h.registerErr
}

func (h *fakeHost) InstanceUnregister(ctx context.Context, instanceID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unregs = append(h.unregs, instanceID)
	return h.unregErr
}

func (h *fakeHost) StreamOpen(ctx context.Context, spec pluginkit.StreamSpec) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opens = append(h.opens, spec)
	if h.streamOpenErr != nil {
		return "", h.streamOpenErr
	}
	h.nextStream++
	id := fmt.Sprintf("st-%d", h.nextStream)
	h.streams[id] = true
	return id, nil
}

func cloneWriteRequest(req pluginkit.WriteRequest) pluginkit.WriteRequest {
	out := req
	if req.Payload != nil {
		out.Payload = append([]byte(nil), req.Payload...)
	}
	if req.Error != nil {
		e := *req.Error
		out.Error = &e
	}
	return out
}

func (h *fakeHost) StreamWrite(ctx context.Context, req pluginkit.WriteRequest) (uint64, error) {
	h.mu.Lock()
	hook := h.writeHook
	h.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return 0, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	seq := uint64(len(h.writes[req.StreamID]) + 1)
	h.writes[req.StreamID] = append(h.writes[req.StreamID], cloneWriteRequest(req))
	return seq, nil
}

func (h *fakeHost) setWriteHook(fn func(ctx context.Context, req pluginkit.WriteRequest) error) {
	h.mu.Lock()
	h.writeHook = fn
	h.mu.Unlock()
}

func (h *fakeHost) setStreamOpenErr(err error) {
	h.mu.Lock()
	h.streamOpenErr = err
	h.mu.Unlock()
}

func (h *fakeHost) writesFor(streamID string) []pluginkit.WriteRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	src := h.writes[streamID]
	out := make([]pluginkit.WriteRequest, len(src))
	for i, w := range src {
		out[i] = cloneWriteRequest(w)
	}
	return out
}

func (h *fakeHost) lastStreamID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return fmt.Sprintf("st-%d", h.nextStream)
}

func (h *fakeHost) openSpecs() []pluginkit.StreamSpec {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]pluginkit.StreamSpec(nil), h.opens...)
}

func (h *fakeHost) registerCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.registers...)
}

func (h *fakeHost) unregisterCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.unregs...)
}

type fakeClock struct {
	mu sync.Mutex
	ms int64
}

func newFakeClock() *fakeClock {
	return &fakeClock{ms: 1767225600000} // 2026-01-01T00:00:00Z
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.UnixMilli(c.ms)
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.ms += d.Milliseconds()
	c.mu.Unlock()
}

type testEnv struct {
	t         *testing.T
	base      string
	root      string
	canaryDir string
	host      *fakeHost
	p         *plugin
	clock     *fakeClock
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, nil)
}

// newTestEnvWith allows a test to tune unexported plugin options (for example
// a short upload TTL/sweep interval) before Init starts background workers.
func newTestEnvWith(t *testing.T, setup func(*plugin)) *testEnv {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(base, "canary")
	if err := os.Mkdir(canary, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canary, "secret.txt"), []byte("canary-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock()
	host := newFakeHost("sess-1", root)
	pl := New().(*plugin)
	pl.now = clock.now
	if setup != nil {
		setup(pl)
	}
	if err := pl.Init(context.Background(), host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	env := &testEnv{t: t, base: base, root: root, canaryDir: canary, host: host, p: pl, clock: clock}
	t.Cleanup(func() {
		_ = pl.Shutdown(context.Background())
	})
	return env
}

func (e *testEnv) doAs(instanceID, op string, params map[string]any, payload []byte) (pluginkit.Result, error) {
	return e.p.HandleRequest(context.Background(), pluginkit.Request{
		SessionID:  "sess-1",
		Capability: "fs.v1",
		Op:         op,
		InstanceID: instanceID,
		Params:     params,
		Payload:    payload,
	})
}

func (e *testEnv) do(op string, params map[string]any, payload []byte) (pluginkit.Result, error) {
	return e.doAs(e.p.instanceID, op, params, payload)
}

func (e *testEnv) callOK(op string, params map[string]any, payload []byte) pluginkit.Result {
	e.t.Helper()
	res, err := e.do(op, params, payload)
	if err != nil {
		e.t.Fatalf("%s(%v): unexpected error: %v", op, params, err)
	}
	raw, jerr := json.Marshal(res.Result)
	if jerr != nil {
		e.t.Fatalf("%s result not JSON encodable: %v", op, jerr)
	}
	// 规范化路径：结果/错误不得泄露宿主绝对路径。
	if strings.Contains(string(raw), e.base) {
		e.t.Fatalf("%s result leaks host absolute path: %s", op, raw)
	}
	return res
}

func (e *testEnv) ok(op string, params map[string]any, payload []byte) map[string]any {
	e.t.Helper()
	return e.callOK(op, params, payload).Result
}

func (e *testEnv) fail(op string, params map[string]any, payload []byte, wantCode string) *pluginkit.Error {
	e.t.Helper()
	res, err := e.do(op, params, payload)
	if err == nil {
		e.t.Fatalf("%s(%v): expected error %q, got result %v", op, params, wantCode, res.Result)
	}
	var fe *pluginkit.Error
	if !errors.As(err, &fe) {
		e.t.Fatalf("%s(%v): error is not *pluginkit.Error: %T %v", op, params, err, err)
	}
	if wantCode != "" && fe.Code != wantCode {
		e.t.Fatalf("%s(%v): error code = %q, want %q (message %q)", op, params, fe.Code, wantCode, fe.Message)
	}
	if strings.Contains(fe.Message, e.base) || strings.Contains(fe.Message, e.root) || strings.Contains(fe.Message, e.canaryDir) {
		e.t.Fatalf("%s error message leaks host absolute path: %q", op, fe.Message)
	}
	return fe
}

func (e *testEnv) abs(rel string) string {
	return filepath.Join(e.root, filepath.FromSlash(rel))
}

func (e *testEnv) setupFile(rel, content string) {
	e.t.Helper()
	path := e.abs(rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) setupDir(rel string) {
	e.t.Helper()
	if err := os.MkdirAll(e.abs(rel), 0755); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) setupSymlink(target, rel string) {
	e.t.Helper()
	path := e.abs(rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) read(rel string) string {
	e.t.Helper()
	b, err := os.ReadFile(e.abs(rel))
	if err != nil {
		e.t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func (e *testEnv) exists(rel string) bool {
	_, err := os.Lstat(e.abs(rel))
	return err == nil
}

func (e *testEnv) assertCanaryIntact() {
	e.t.Helper()
	if _, err := os.Stat(filepath.Join(e.canaryDir, "secret.txt")); err != nil {
		e.t.Fatalf("canary missing: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(e.canaryDir, "secret.txt"))
	if err != nil || string(b) != "canary-secret" {
		e.t.Fatalf("canary changed: %q %v", b, err)
	}
}

// tempFiles 列出工作区内所有保留前缀的临时文件/目录。
func (e *testEnv) tempFiles() []string {
	e.t.Helper()
	var out []string
	err := filepath.WalkDir(e.root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), reservedPrefix) {
			rel, _ := filepath.Rel(e.root, path)
			out = append(out, filepath.ToSlash(rel))
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *testEnv) assertNoTemps() {
	e.t.Helper()
	if temps := e.tempFiles(); len(temps) != 0 {
		e.t.Fatalf("leftover temp files: %v", temps)
	}
}

func (e *testEnv) waitFor(desc string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timeout waiting for %s", desc)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (e *testEnv) waitDownload(streamID string, wantFrames int) []pluginkit.WriteRequest {
	e.t.Helper()
	e.waitFor(fmt.Sprintf("download %s frames", streamID), func() bool {
		ws := e.host.writesFor(streamID)
		return len(ws) >= wantFrames && len(ws) > 0 && ws[len(ws)-1].Mode == pluginkit.Mode("end")
	})
	return e.host.writesFor(streamID)
}

// 小写 hex SHA-256 辅助。
func sha256HexTest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// makeUploadFrames 把 data 按 chunk 大小写入一个上传流并发送 end。
func (e *testEnv) applyUpload(streamID string, data []byte, chunk int, withDigest bool) error {
	for off := 0; off < len(data); off += chunk {
		end := off + chunk
		if end > len(data) {
			end = len(data)
		}
		part := data[off:end]
		digest := ""
		if withDigest {
			digest = sha256HexTest(part)
		}
		if err := e.p.Apply(context.Background(), pluginkit.ApplyFrame{
			StreamID: streamID,
			Mode:     pluginkit.Mode("delta"),
			Content:  "fs.chunk",
			Digest:   digest,
			Payload:  append([]byte(nil), part...),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (e *testEnv) endUpload(streamID string) error {
	return e.p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: streamID,
		Mode:     pluginkit.Mode("end"),
		Content:  "fs.chunk",
	})
}

func streamIDFromResult(t *testing.T, res map[string]any) string {
	t.Helper()
	streams, ok := res["streams"].(map[string]any)
	if !ok {
		t.Fatalf("result missing streams: %v", res)
	}
	data, ok := streams["data"].(map[string]any)
	if !ok {
		t.Fatalf("result missing streams.data: %v", streams)
	}
	id, _ := data["streamId"].(string)
	if id == "" {
		t.Fatalf("missing streamId: %v", data)
	}
	return id
}

func asFSError(t *testing.T, err error) *pluginkit.Error {
	t.Helper()
	var fe *pluginkit.Error
	if !errors.As(err, &fe) {
		t.Fatalf("error is not *pluginkit.Error: %T %v", err, err)
	}
	return fe
}

func bytesRepeat(pat string, n int) []byte {
	unit := []byte(pat)
	return bytes.Repeat(unit, (n+len(unit)-1)/len(unit))[:n]
}
