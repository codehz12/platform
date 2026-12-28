package fs

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/pkg/pluginkit"
)

func (e *testEnv) startUpload(params map[string]any) (string, string, map[string]any) {
	e.t.Helper()
	res := e.ok("upload", params, nil)
	id, _ := res["uploadId"].(string)
	if !strings.HasPrefix(id, "up-") {
		e.t.Fatalf("uploadId = %q", id)
	}
	sid := streamIDFromResult(e.t, res)
	return id, sid, res
}

func (e *testEnv) downloadsLen() int {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	return len(e.p.downloads)
}

func TestDownloadStreamFrames(t *testing.T) {
	env := newTestEnv(t)
	data := bytesRepeat("0123456789ABCDEF", 100000)
	env.setupFile("big.bin", string(data))

	res := env.callOK("download", map[string]any{"path": "./big.bin"}, nil)
	if res.Result["path"] != "big.bin" || res.Result["size"] != int64(len(data)) {
		t.Fatalf("download result = %v", res.Result)
	}
	if _, ok := res.Result["mtimeMs"].(int64); !ok {
		t.Fatalf("download result missing mtimeMs: %v", res.Result)
	}
	streams := res.Result["streams"].(map[string]any)
	desc := streams["data"].(map[string]any)
	if desc["direction"] != "server->client" || desc["content"] != "fs.chunk" || desc["ack"] != "cumulative" {
		t.Fatalf("download descriptor = %v", desc)
	}
	sid := streamIDFromResult(t, res.Result)
	// open spec 校验
	specs := env.host.openSpecs()
	if len(specs) != 1 {
		t.Fatalf("open specs = %v", specs)
	}
	spec := specs[0]
	if spec.Capability != "fs.v1" || spec.InstanceID != env.p.instanceID || spec.Direction != "server->client" ||
		spec.Content != "fs.chunk" || spec.RetentionBytes != 1<<20 {
		t.Fatalf("stream open spec = %+v", spec)
	}

	// 100000 字节 / 32768 = 4 delta + 1 end
	ws := env.waitDownload(sid, 5)
	if len(ws) != 5 {
		t.Fatalf("frames = %d, want 5", len(ws))
	}
	var rebuilt []byte
	for i, w := range ws {
		if w.Content != "fs.chunk" {
			t.Fatalf("frame %d content = %q", i, w.Content)
		}
		if i == len(ws)-1 {
			if w.Mode != "end" || len(w.Payload) != 0 || w.Error != nil || w.Digest != "" {
				t.Fatalf("end frame = %+v", w)
			}
			continue
		}
		if w.Mode != "delta" {
			t.Fatalf("frame %d mode = %q", i, w.Mode)
		}
		if len(w.Payload) == 0 || len(w.Payload) > downloadChunkSize || len(w.Payload) > maxPayload {
			t.Fatalf("frame %d payload len = %d", i, len(w.Payload))
		}
		if w.Digest != sha256HexTest(w.Payload) {
			t.Fatalf("frame %d digest mismatch", i)
		}
		rebuilt = append(rebuilt, w.Payload...)
	}
	if !bytes.Equal(rebuilt, data) {
		t.Fatalf("rebuilt download = %d bytes, want %d", len(rebuilt), len(data))
	}
	env.waitFor("download task cleanup", func() bool { return env.downloadsLen() == 0 })
	env.assertNoTemps()
}

func TestDownloadOffset(t *testing.T) {
	env := newTestEnv(t)
	data := bytesRepeat("abcdefgh", 80000)
	env.setupFile("f.bin", string(data))
	// offset 续传
	res := env.ok("download", map[string]any{"path": "f.bin", "offset": float64(50000)}, nil)
	sid := streamIDFromResult(t, res)
	wantFrames := 2 // 30000 bytes -> 1 delta + end
	ws := env.waitDownload(sid, wantFrames)
	var got []byte
	for _, w := range ws[:len(ws)-1] {
		got = append(got, w.Payload...)
	}
	if !bytes.Equal(got, data[50000:]) {
		t.Fatalf("offset download mismatch: %d bytes", len(got))
	}
	// offset == size -> 只有 end 帧
	res = env.ok("download", map[string]any{"path": "f.bin", "offset": len(data)}, nil)
	sid = streamIDFromResult(t, res)
	ws = env.waitDownload(sid, 1)
	if len(ws) != 1 || ws[0].Mode != "end" {
		t.Fatalf("offset=size frames = %+v", ws)
	}
	// offset > size -> invalid_argument
	env.fail("download", map[string]any{"path": "f.bin", "offset": len(data) + 1}, nil, "fs.invalid_argument")
	env.fail("download", map[string]any{"path": "f.bin", "offset": -1}, nil, "fs.invalid_argument")
	env.fail("download", map[string]any{"path": "f.bin", "offset": 1.5}, nil, "fs.invalid_argument")
	env.fail("download", map[string]any{"path": "f.bin", "offset": "5"}, nil, "fs.invalid_argument")
}

func TestDownloadErrors(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("f.bin", "hello")
	env.setupDir("dir")
	env.setupSymlink("f.bin", "link")
	env.setupSymlink("missing", "dang")
	env.setupSymlink(env.canaryDir+"/secret.txt", "out")
	env.setupSymlink("loop", "loop")
	if err := os.WriteFile(env.abs("fifo"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	os.Remove(env.abs("fifo"))
	if err := mkfifo(env.abs("fifo")); err != nil {
		t.Fatal(err)
	}
	// 符号链接跟随根内目标
	res := env.ok("download", map[string]any{"path": "link"}, nil)
	sid := streamIDFromResult(t, res)
	ws := env.waitDownload(sid, 2)
	if len(ws) != 2 || ws[0].Mode != "delta" || ws[1].Mode != "end" {
		t.Fatalf("small download frames = %+v", ws)
	}
	env.fail("download", map[string]any{"path": "dir"}, nil, "fs.is_dir")
	env.fail("download", map[string]any{"path": "missing"}, nil, "fs.not_found")
	env.fail("download", map[string]any{"path": "f.bin/sub"}, nil, "fs.not_dir")
	env.fail("download", map[string]any{"path": "fifo"}, nil, "fs.not_supported")
	env.fail("download", map[string]any{"path": "dang"}, nil, "fs.not_found")
	env.fail("download", map[string]any{"path": "out"}, nil, "fs.outside_root")
	env.fail("download", map[string]any{"path": "loop"}, nil, "fs.io")
	env.fail("download", map[string]any{"path": "/etc/hosts"}, nil, "fs.invalid_path")
	// StreamOpen 失败：返回错误且不启动下载任务
	env.host.setStreamOpenErr(&pluginkit.Error{Code: "internal", Message: "open failed", Retryable: false})
	env.fail("download", map[string]any{"path": "f.bin"}, nil, "internal")
	env.host.setStreamOpenErr(nil)
	if n := env.downloadsLen(); n != 0 {
		t.Fatalf("download tasks after open failure = %d", n)
	}
	env.assertCanaryIntact()
}

func TestDownloadWriteFailureStops(t *testing.T) {
	env := newTestEnv(t)
	data := bytesRepeat("x", 3*downloadChunkSize+10)
	env.setupFile("f.bin", string(data))
	var calls int
	var mu sync.Mutex
	env.host.setWriteHook(func(ctx context.Context, req pluginkit.WriteRequest) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n >= 2 {
			return &pluginkit.Error{Code: "stream.closed", Message: "closed", Retryable: false}
		}
		return nil
	})
	res := env.ok("download", map[string]any{"path": "f.bin"}, nil)
	sid := streamIDFromResult(t, res)
	env.waitFor("download first frame", func() bool { return len(env.host.writesFor(sid)) >= 1 })
	env.waitFor("download task cleanup after write failure", func() bool { return env.downloadsLen() == 0 })
	time.Sleep(20 * time.Millisecond)
	ws := env.host.writesFor(sid)
	if len(ws) != 1 || ws[0].Mode != "delta" {
		t.Fatalf("frames after write failure = %+v", ws)
	}
	mu.Lock()
	total := calls
	mu.Unlock()
	if total != 2 {
		t.Fatalf("write calls = %d, want 2 (failed immediately)", total)
	}
}

func TestDownloadShutdownCancels(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("f.bin", string(bytesRepeat("z", 4*downloadChunkSize)))
	entered := make(chan struct{}, 1)
	env.host.setWriteHook(func(ctx context.Context, req pluginkit.WriteRequest) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	res := env.ok("download", map[string]any{"path": "f.bin"}, nil)
	sid := streamIDFromResult(t, res)
	env.waitFor("download blocked in write", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	done := make(chan error, 1)
	go func() { done <- env.p.Shutdown(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Shutdown did not cancel download goroutine")
	}
	if n := env.downloadsLen(); n != 0 {
		t.Fatalf("downloads after Shutdown = %d", n)
	}
	if len(env.host.unregisterCalls()) != 1 {
		t.Fatalf("unregister calls = %v", env.host.unregisterCalls())
	}
	_ = sid
}

func TestUploadBasicCommitAndIdempotency(t *testing.T) {
	env := newTestEnv(t)
	env.setupDir("uploads")
	data := bytesRepeat("upload-data-", 150000)
	sum := sha256HexTest(data)
	id, sid, res := env.startUpload(map[string]any{
		"path": "./uploads/file.bin", "size": len(data), "sha256": sum, "overwrite": false,
	})
	if res["path"] != "uploads/file.bin" || res["offset"] != int64(0) || res["size"] != int64(len(data)) {
		t.Fatalf("upload start result = %v", res)
	}
	desc := res["streams"].(map[string]any)["data"].(map[string]any)
	if desc["direction"] != "client->server" || desc["content"] != "fs.chunk" || desc["ack"] != "cumulative" {
		t.Fatalf("upload descriptor = %v", desc)
	}
	specs := env.host.openSpecs()
	if len(specs) != 1 || specs[0].Direction != "client->server" || specs[0].Content != "fs.chunk" ||
		specs[0].Capability != "fs.v1" || specs[0].InstanceID != env.p.instanceID || specs[0].RetentionBytes != 1<<20 {
		t.Fatalf("upload open specs = %+v", specs)
	}
	// 临时文件存在、私有 0600、不在 list/stat 中可见。
	temps := env.tempFiles()
	if len(temps) != 1 {
		t.Fatalf("upload temps = %v, want 1", temps)
	}
	tempRel := temps[0]
	fi, err := os.Stat(env.abs(tempRel))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("upload temp mode = %o, want 0600", fi.Mode().Perm())
	}
	list := env.ok("list", map[string]any{"path": "uploads"}, nil)
	for _, e := range list["entries"].([]map[string]any) {
		if strings.HasPrefix(e["name"].(string), reservedPrefix) {
			t.Fatalf("upload temp visible in list: %v", e)
		}
	}
	env.fail("stat", map[string]any{"path": tempRel}, nil, "fs.invalid_path")
	env.fail("read", map[string]any{"path": tempRel}, nil, "fs.invalid_path")
	env.fail("remove", map[string]any{"path": tempRel}, nil, "fs.invalid_path")
	if env.exists("uploads/file.bin") {
		t.Fatalf("target created before commit")
	}
	// 分块发送（40KB chunks，带 digest），发送途中目标仍是旧/不存在。
	chunk := 40000
	for off := 0; off < len(data); off += chunk {
		end := off + chunk
		if end > len(data) {
			end = len(data)
		}
		part := data[off:end]
		err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{
			StreamID: sid, Mode: "delta", Content: "fs.chunk", Digest: sha256HexTest(part),
			Payload: append([]byte(nil), part...),
		})
		if err != nil {
			t.Fatalf("Apply at %d: %v", off, err)
		}
		if env.exists("uploads/file.bin") {
			t.Fatalf("target appeared before commit")
		}
		sfi, serr := os.Stat(env.abs(tempRel))
		if serr != nil || sfi.Size() != int64(end) {
			t.Fatalf("temp size after %d = %v, err %v", off, sfi, serr)
		}
	}
	if err := env.endUpload(sid); err != nil {
		t.Fatalf("end: %v", err)
	}
	// end 之后尚未提交。
	if env.exists("uploads/file.bin") {
		t.Fatalf("target created by end frame")
	}
	commitRes := env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if commitRes["path"] != "uploads/file.bin" || commitRes["size"] != int64(len(data)) {
		t.Fatalf("commit result = %v", commitRes)
	}
	mtimeMs, ok := commitRes["mtimeMs"].(int64)
	if !ok || mtimeMs == 0 {
		t.Fatalf("commit mtimeMs = %v", commitRes["mtimeMs"])
	}
	if env.read("uploads/file.bin") != string(data) {
		t.Fatalf("committed content mismatch")
	}
	env.assertNoTemps()
	if len(env.ok("list", map[string]any{"path": "uploads"}, nil)["entries"].([]map[string]any)) != 1 {
		t.Fatalf("committed file not listed once")
	}
	// 幂等重复提交：返回相同结果，不触碰已被外部修改的目标。
	commitRes2 := env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if commitRes2["path"] != commitRes["path"] || commitRes2["size"] != commitRes["size"] || commitRes2["mtimeMs"] != commitRes["mtimeMs"] {
		t.Fatalf("idempotent commit result = %v, want %v", commitRes2, commitRes)
	}
	if err := os.WriteFile(env.abs("uploads/file.bin"), []byte("changed-externally"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if env.read("uploads/file.bin") != "changed-externally" {
		t.Fatalf("idempotent commit overwrote external change")
	}
	env.fail("uploadCancel", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")
	env.fail("upload", map[string]any{"path": "uploads/file.bin", "size": len(data), "sha256": sum, "uploadId": id}, nil, "fs.upload_not_found")
	// 旧流提交后失效
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("x")}); err == nil {
		t.Fatalf("Apply after commit should fail")
	}
	env.assertNoTemps()
}

func TestUploadZeroSize(t *testing.T) {
	env := newTestEnv(t)
	// size=0 且带 sha256(空)
	emptySum := sha256HexTest(nil)
	id, sid, _ := env.startUpload(map[string]any{"path": "zero1.bin", "size": 0, "sha256": emptySum})
	if err := env.endUpload(sid); err != nil {
		t.Fatalf("end zero: %v", err)
	}
	res := env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if res["size"] != int64(0) || env.read("zero1.bin") != "" {
		t.Fatalf("zero commit = %v content=%q", res, env.read("zero1.bin"))
	}
	// size=0 不发 end 也可提交（offset == size）
	id2, _, _ := env.startUpload(map[string]any{"path": "zero2.bin", "size": 0})
	env.ok("uploadCommit", map[string]any{"uploadId": id2}, nil)
	if env.read("zero2.bin") != "" {
		t.Fatalf("zero2 content wrong")
	}
	env.assertNoTemps()
}

func TestUploadResume(t *testing.T) {
	env := newTestEnv(t)
	data := bytesRepeat("resume-", 100)
	sum := sha256HexTest(data)
	id, sid1, _ := env.startUpload(map[string]any{
		"path": "r.bin", "size": len(data), "sha256": sum, "overwrite": false,
	})
	// 发送 30 字节
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: sid1, Mode: "delta", Payload: data[:30], Digest: sha256HexTest(data[:30]),
	}); err != nil {
		t.Fatal(err)
	}
	// 参数不一致 -> upload_mismatch（且不破坏原上传）
	mismatches := []map[string]any{
		{"path": "other.bin", "size": len(data), "sha256": sum, "overwrite": false, "uploadId": id},
		{"path": "r.bin", "size": len(data) + 1, "sha256": sum, "overwrite": false, "uploadId": id},
		{"path": "r.bin", "size": len(data), "sha256": sha256HexTest([]byte("x")), "overwrite": false, "uploadId": id},
		{"path": "r.bin", "size": len(data), "overwrite": false, "uploadId": id},
		{"path": "r.bin", "size": len(data), "sha256": sum, "overwrite": true, "uploadId": id},
	}
	for _, p := range mismatches {
		env.fail("upload", p, nil, "fs.upload_mismatch")
	}
	// 未知/空 uploadId -> upload_not_found
	env.fail("upload", map[string]any{"path": "r.bin", "size": 1, "uploadId": "up-unknown"}, nil, "fs.upload_not_found")
	env.fail("upload", map[string]any{"path": "r.bin", "size": 1, "uploadId": ""}, nil, "fs.upload_not_found")
	// 恢复：新流，offset=30；旧流失效
	params := map[string]any{"path": "r.bin", "size": len(data), "sha256": sum, "overwrite": false, "uploadId": id}
	res := env.ok("upload", params, nil)
	sid2 := streamIDFromResult(t, res)
	if sid2 == sid1 {
		t.Fatalf("resume reused stream id %q", sid1)
	}
	if res["offset"] != int64(30) || res["path"] != "r.bin" || res["size"] != int64(len(data)) || res["uploadId"] != id {
		t.Fatalf("resume result = %v", res)
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid1, Mode: "delta", Payload: []byte("x")}); err == nil {
		t.Fatalf("old stream accepted after resume")
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: sid2, Mode: "delta", Payload: data[30:60], Digest: sha256HexTest(data[30:60]),
	}); err != nil {
		t.Fatal(err)
	}
	// 再恢复一次
	res2 := env.ok("upload", params, nil)
	sid3 := streamIDFromResult(t, res2)
	if sid3 == sid2 || res2["offset"] != int64(60) {
		t.Fatalf("second resume = %v (sid %q -> %q)", res2, sid2, sid3)
	}
	// 旧流、更旧流都失效
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: []byte("x")}); err == nil {
		t.Fatalf("sid2 accepted after second resume")
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid1, Mode: "delta", Payload: []byte("x")}); err == nil {
		t.Fatalf("sid1 accepted after second resume")
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: sid3, Mode: "delta", Payload: data[60:], Digest: sha256HexTest(data[60:]),
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid3); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if env.read("r.bin") != string(data) {
		t.Fatalf("resumed upload content mismatch")
	}
	// 取消后恢复 -> upload_not_found
	id2, sid, _ := env.startUpload(map[string]any{"path": "c.bin", "size": 1})
	env.ok("uploadCancel", map[string]any{"uploadId": id2}, nil)
	env.fail("upload", map[string]any{"path": "c.bin", "size": 1, "uploadId": id2}, nil, "fs.upload_not_found")
	_ = sid
	env.assertNoTemps()
}

func TestUploadSizeMismatchAndRetry(t *testing.T) {
	env := newTestEnv(t)
	data := []byte("0123456789")
	id, sid, _ := env.startUpload(map[string]any{"path": "s.bin", "size": len(data)})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: data[:4]}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid); err != nil {
		t.Fatal(err)
	}
	fe := env.fail("uploadCommit", map[string]any{"uploadId": id}, nil, "fs.size_mismatch")
	if !fe.Retryable {
		t.Fatalf("size_mismatch should be retryable: %+v", fe)
	}
	if env.exists("s.bin") {
		t.Fatalf("size_mismatch still created target")
	}
	if len(env.tempFiles()) != 1 {
		t.Fatalf("size_mismatch did not preserve temp: %v", env.tempFiles())
	}
	// 恢复、补齐、再提交
	res := env.ok("upload", map[string]any{"path": "s.bin", "size": len(data), "uploadId": id}, nil)
	sid2 := streamIDFromResult(t, res)
	if res["offset"] != int64(4) {
		t.Fatalf("offset after size_mismatch resume = %v", res["offset"])
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: data[4:]}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid2); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if env.read("s.bin") != string(data) {
		t.Fatalf("retried upload mismatch: %q", env.read("s.bin"))
	}
	// active 状态（未发 end）但 offset < size 也可提交失败并恢复。
	id2, sid3, _ := env.startUpload(map[string]any{"path": "s2.bin", "size": 4})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid3, Mode: "delta", Payload: []byte("ab")}); err != nil {
		t.Fatal(err)
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id2}, nil, "fs.size_mismatch")
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid3, Mode: "delta", Payload: []byte("cd")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid3); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id2}, nil)
	if env.read("s2.bin") != "abcd" {
		t.Fatalf("s2 content = %q", env.read("s2.bin"))
	}
	env.assertNoTemps()
}

func TestUploadOversizeAndDigestFailures(t *testing.T) {
	env := newTestEnv(t)
	// 超出声明大小：整帧拒绝，不写超限数据，标记 failed，临时文件清理。
	id, sid, _ := env.startUpload(map[string]any{"path": "over.bin", "size": 4})
	err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("12345")})
	if fe := asFSError(t, err); fe.Code != "fs.size_mismatch" {
		t.Fatalf("oversize Apply code = %q", fe.Code)
	}
	if len(env.tempFiles()) != 0 {
		t.Fatalf("failed upload left temp: %v", env.tempFiles())
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id}, nil, "fs.size_mismatch")
	if env.exists("over.bin") {
		t.Fatalf("failed upload created target")
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("1")}); err == nil {
		t.Fatalf("failed stream still accepts frames")
	}
	env.ok("uploadCancel", map[string]any{"uploadId": id}, nil)
	env.fail("uploadCommit", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")

	// 帧 digest 不符：失败并清理临时文件；commit 返回记录的 hash_mismatch。
	id2, sid2, _ := env.startUpload(map[string]any{"path": "dig.bin", "size": 4})
	err = env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: []byte("abcd"), Digest: sha256HexTest([]byte("other"))})
	if fe := asFSError(t, err); fe.Code != "fs.hash_mismatch" {
		t.Fatalf("bad digest Apply code = %q", fe.Code)
	}
	if len(env.tempFiles()) != 0 {
		t.Fatalf("digest-failed upload left temp: %v", env.tempFiles())
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id2}, nil, "fs.hash_mismatch")
	if env.exists("dig.bin") {
		t.Fatalf("digest-failed upload created target")
	}
	env.ok("uploadCancel", map[string]any{"uploadId": id2}, nil)

	// 整文件 sha256 不符（提交时）：失败、删除临时文件、保留旧目标不变。
	env.setupFile("atomic.bin", "OLD")
	id3, sid3, _ := env.startUpload(map[string]any{
		"path": "atomic.bin", "size": 4, "sha256": sha256HexTest([]byte("xxxx")), "overwrite": true,
	})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid3, Mode: "delta", Payload: []byte("NEW!")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid3); err != nil {
		t.Fatal(err)
	}
	if env.read("atomic.bin") != "OLD" {
		t.Fatalf("target changed before commit")
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id3}, nil, "fs.hash_mismatch")
	if env.read("atomic.bin") != "OLD" {
		t.Fatalf("sha mismatch changed existing target")
	}
	if len(env.tempFiles()) != 0 {
		t.Fatalf("sha mismatch left temp: %v", env.tempFiles())
	}
	// 失败状态记录错误；重复提交仍返回错误并保留状态，可取消。
	env.fail("uploadCommit", map[string]any{"uploadId": id3}, nil, "fs.hash_mismatch")
	env.ok("uploadCancel", map[string]any{"uploadId": id3}, nil)
	env.fail("uploadCommit", map[string]any{"uploadId": id3}, nil, "fs.upload_not_found")

	// 临时文件被外部删除：写入失败 -> fs.io。
	id4, sid4, _ := env.startUpload(map[string]any{"path": "ext.bin", "size": 2})
	temps := env.tempFiles()
	if len(temps) != 1 {
		t.Fatalf("temps = %v", temps)
	}
	if err := os.Remove(env.abs(temps[0])); err != nil {
		t.Fatal(err)
	}
	err = env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid4, Mode: "delta", Payload: []byte("ab")})
	if fe := asFSError(t, err); fe.Code != "fs.io" {
		t.Fatalf("write failure Apply code = %q", fe.Code)
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id4}, nil, "fs.io")

	// end 帧必须空 payload；非法 mode 拒绝但不破坏可继续状态。
	id5, sid5, _ := env.startUpload(map[string]any{"path": "e.bin", "size": 2})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid5, Mode: "delta", Payload: []byte("ab")}); err != nil {
		t.Fatal(err)
	}
	err = env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid5, Mode: "end", Payload: []byte("x")})
	if fe := asFSError(t, err); fe.Code != "fs.invalid_argument" {
		t.Fatalf("nonempty end code = %q", fe.Code)
	}
	err = env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid5, Mode: "reset", Payload: nil})
	if fe := asFSError(t, err); fe.Code != "fs.invalid_argument" {
		t.Fatalf("bad mode code = %q", fe.Code)
	}
	if err := env.endUpload(sid5); err != nil {
		t.Fatalf("end after rejected frames: %v", err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id5}, nil)
	if env.read("e.bin") != "ab" {
		t.Fatalf("e.bin content = %q", env.read("e.bin"))
	}
	// 未知流 Apply
	err = env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: "st-unknown", Mode: "delta", Payload: []byte("x")})
	if fe := asFSError(t, err); fe.Code != "stream.not_found" {
		t.Fatalf("unknown stream code = %q", fe.Code)
	}
	env.assertNoTemps()
}

func TestUploadOverwriteAndValidation(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("exists.bin", "old")
	// overwrite=false 且目标存在：开始阶段 exists，且不创建流/临时文件。
	env.fail("upload", map[string]any{"path": "exists.bin", "size": 3}, nil, "fs.exists")
	if len(env.host.openSpecs()) != 0 {
		t.Fatalf("stream opened despite exists: %v", env.host.openSpecs())
	}
	if len(env.tempFiles()) != 0 {
		t.Fatalf("temp created despite exists: %v", env.tempFiles())
	}
	// overwrite=true 可替换
	id, sid, _ := env.startUpload(map[string]any{"path": "exists.bin", "size": 3, "overwrite": true})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid); err != nil {
		t.Fatal(err)
	}
	if env.read("exists.bin") != "old" {
		t.Fatalf("target changed before commit")
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if env.read("exists.bin") != "new" {
		t.Fatalf("overwrite upload content = %q", env.read("exists.bin"))
	}

	// 目标在上传开始后出现，overwrite=false：提交时 exists，状态保留可取消。
	env.setupDir("late")
	id2, sid2, _ := env.startUpload(map[string]any{"path": "late/race.bin", "size": 3})
	env.setupFile("late/race.bin", "pre")
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid2); err != nil {
		t.Fatal(err)
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id2}, nil, "fs.exists")
	if env.read("late/race.bin") != "pre" {
		t.Fatalf("exists failure modified target")
	}
	if len(env.tempFiles()) != 1 {
		t.Fatalf("exists failure removed temp: %v", env.tempFiles())
	}
	env.ok("uploadCancel", map[string]any{"uploadId": id2}, nil)
	env.fail("uploadCommit", map[string]any{"uploadId": id2}, nil, "fs.upload_not_found")

	// 目标变成目录：提交时 fs.is_dir，保留状态可取消。
	id3, sid3, _ := env.startUpload(map[string]any{"path": "late/dirpath", "size": 1})
	env.setupDir("late/dirpath")
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid3, Mode: "delta", Payload: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid3); err != nil {
		t.Fatal(err)
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id3}, nil, "fs.is_dir")
	env.ok("uploadCancel", map[string]any{"uploadId": id3}, nil)

	// 参数校验
	env.fail("upload", map[string]any{"path": "", "size": 1}, nil, "fs.is_dir")
	env.fail("upload", map[string]any{"path": "/abs", "size": 1}, nil, "fs.invalid_path")
	env.fail("upload", map[string]any{"path": "../x", "size": 1}, nil, "fs.outside_root")
	env.fail("upload", map[string]any{"path": reservedPrefix + "x", "size": 1}, nil, "fs.invalid_path")
	env.fail("upload", map[string]any{"path": "p.bin"}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": -1}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": 1.5}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": "1"}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": 1, "sha256": strings.ToUpper(sha256HexTest([]byte("x")))}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": 1, "sha256": "abc"}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": 1, "sha256": 123}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": 1, "overwrite": "yes"}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "p.bin", "size": 1, "uploadId": 5}, nil, "fs.invalid_argument")
	env.fail("upload", map[string]any{"path": "missingdir/f.bin", "size": 1}, nil, "fs.not_found")
	env.setupFile("plain.txt", "x")
	env.fail("upload", map[string]any{"path": "plain.txt/f.bin", "size": 1}, nil, "fs.not_dir")
	env.setupDir("adir")
	env.fail("upload", map[string]any{"path": "adir", "size": 1, "overwrite": true}, nil, "fs.is_dir")
	if err := mkfifo(env.abs("afifo")); err != nil {
		t.Fatal(err)
	}
	env.fail("upload", map[string]any{"path": "afifo", "size": 1, "overwrite": true}, nil, "fs.not_supported")
	// uploadCommit / uploadCancel 参数校验
	env.fail("uploadCommit", map[string]any{}, nil, "fs.invalid_argument")
	env.fail("uploadCommit", map[string]any{"uploadId": 1}, nil, "fs.invalid_argument")
	env.fail("uploadCommit", map[string]any{"uploadId": "up-unknown"}, nil, "fs.upload_not_found")
	env.fail("uploadCommit", map[string]any{"uploadId": ""}, nil, "fs.upload_not_found")
	env.fail("uploadCancel", map[string]any{}, nil, "fs.invalid_argument")
	env.fail("uploadCancel", map[string]any{"uploadId": "up-unknown"}, nil, "fs.upload_not_found")
	env.fail("uploadCancel", map[string]any{"uploadId": ""}, nil, "fs.upload_not_found")
	env.assertNoTemps()
}

func TestUploadSymlinkTargets(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("target.txt", "old")
	env.setupSymlink("target.txt", "link")
	// 通过符号链接上传：目标解析为 target.txt，链接本身保留。
	id, sid, _ := env.startUpload(map[string]any{"path": "link", "size": 3, "overwrite": true})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if fi, err := os.Lstat(env.abs("link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("upload replaced symlink itself: %v %v", fi, err)
	}
	if env.read("target.txt") != "new" {
		t.Fatalf("upload via symlink target content = %q", env.read("target.txt"))
	}

	// 悬空根内符号链接：新建目标并保留链接。
	env.setupSymlink("created.txt", "dang")
	id2, sid2, _ := env.startUpload(map[string]any{"path": "dang", "size": 3})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: []byte("abc")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid2); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id2}, nil)
	if fi, err := os.Lstat(env.abs("dang")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("upload replaced dangling symlink")
	}
	if env.read("created.txt") != "abc" {
		t.Fatalf("dangling symlink target = %q", env.read("created.txt"))
	}

	// 指向根外的符号链接：开始阶段 outside_root，canary 不变。
	env.setupSymlink(env.canaryDir+"/secret.txt", "out")
	env.fail("upload", map[string]any{"path": "out", "size": 1, "overwrite": true}, nil, "fs.outside_root")
	env.setupSymlink("../../canary/secret.txt", "relout")
	env.fail("upload", map[string]any{"path": "relout", "size": 1, "overwrite": true}, nil, "fs.outside_root")
	env.assertCanaryIntact()

	// 开始后目标符号链接改为指向根外：提交时重新解析并拒绝。
	env.setupSymlink("inner.txt", "swap")
	id3, sid3, _ := env.startUpload(map[string]any{"path": "swap", "size": 3, "overwrite": true})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid3, Mode: "delta", Payload: []byte("xyz")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid3); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(env.abs("swap")); err != nil {
		t.Fatal(err)
	}
	env.setupSymlink(env.canaryDir+"/secret.txt", "swap")
	env.fail("uploadCommit", map[string]any{"uploadId": id3}, nil, "fs.outside_root")
	if env.exists("inner.txt") {
		t.Fatalf("swap upload created inner.txt despite rejection")
	}
	env.assertCanaryIntact()
	env.ok("uploadCancel", map[string]any{"uploadId": id3}, nil)

	// 父目录符号链接在根内解析。
	env.setupDir("realdir")
	env.setupSymlink("realdir", "aliasdir")
	id4, sid4, _ := env.startUpload(map[string]any{"path": "aliasdir/via.txt", "size": 2})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid4, Mode: "delta", Payload: []byte("ok")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid4); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id4}, nil)
	if env.read("realdir/via.txt") != "ok" {
		t.Fatalf("upload via dir symlink = %q", env.read("realdir/via.txt"))
	}
	env.assertNoTemps()
}

func TestUploadTTLAndTombstones(t *testing.T) {
	env := newTestEnv(t)
	data := []byte("ttl-data")
	// 活动帧刷新 lastActivity：开始 -> 59m -> 帧 -> 59m -> end/commit 仍在保留期。
	id, sid, _ := env.startUpload(map[string]any{"path": "ttl.bin", "size": len(data)})
	env.clock.advance(59 * time.Minute)
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: data[:4]}); err != nil {
		t.Fatalf("Apply after 59m: %v", err)
	}
	env.clock.advance(59 * time.Minute)
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: data[4:]}); err != nil {
		t.Fatalf("Apply after another 59m: %v", err)
	}
	if err := env.endUpload(sid); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	if env.read("ttl.bin") != string(data) {
		t.Fatalf("ttl upload content = %q", env.read("ttl.bin"))
	}
	// 已提交 tombstone 保留 1h：59m 后仍幂等；再 1m 后过期失效。
	env.clock.advance(59 * time.Minute)
	env.ok("uploadCommit", map[string]any{"uploadId": id}, nil)
	env.clock.advance(time.Minute)
	env.fail("uploadCommit", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")
	env.fail("uploadCancel", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")

	// 未完成上传超过 1h：提交/恢复返回 upload_not_found，临时文件清理。
	id2, sid2, _ := env.startUpload(map[string]any{"path": "exp.bin", "size": 2})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: []byte("ab")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid2); err != nil {
		t.Fatal(err)
	}
	if len(env.tempFiles()) != 1 {
		t.Fatalf("expected temp before expiry: %v", env.tempFiles())
	}
	env.clock.advance(time.Hour)
	env.fail("uploadCommit", map[string]any{"uploadId": id2}, nil, "fs.upload_not_found")
	if len(env.tempFiles()) != 0 {
		t.Fatalf("expired upload left temp: %v", env.tempFiles())
	}
	env.fail("upload", map[string]any{"path": "exp.bin", "size": 2, "uploadId": id2}, nil, "fs.upload_not_found")
	env.fail("uploadCancel", map[string]any{"uploadId": id2}, nil, "fs.upload_not_found")
	if env.exists("exp.bin") {
		t.Fatalf("expired upload created target")
	}

	// 提交失败（size_mismatch）刷新活动时间。
	id3, sid3, _ := env.startUpload(map[string]any{"path": "retry.bin", "size": 4})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid3, Mode: "delta", Payload: []byte("ab")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid3); err != nil {
		t.Fatal(err)
	}
	env.clock.advance(59 * time.Minute)
	env.fail("uploadCommit", map[string]any{"uploadId": id3}, nil, "fs.size_mismatch")
	env.clock.advance(59 * time.Minute)
	res := env.ok("upload", map[string]any{"path": "retry.bin", "size": 4, "uploadId": id3}, nil)
	sid4 := streamIDFromResult(t, res)
	if res["offset"] != int64(2) {
		t.Fatalf("offset after commit failure resume = %v", res["offset"])
	}
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid4, Mode: "delta", Payload: []byte("cd")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid4); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id3}, nil)
	if env.read("retry.bin") != "abcd" {
		t.Fatalf("retry bin = %q", env.read("retry.bin"))
	}

	// 过期后旧流 Apply 也拒绝并清理。
	id4, sid5, _ := env.startUpload(map[string]any{"path": "exp2.bin", "size": 1})
	env.clock.advance(time.Hour)
	err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid5, Mode: "delta", Payload: []byte("x")})
	if err == nil {
		t.Fatalf("Apply after expiry should fail")
	}
	if env.exists("exp2.bin") {
		t.Fatalf("expired stream created target")
	}
	_ = id4
	env.assertNoTemps()
}

func TestUploadCancelAndShutdownCleanup(t *testing.T) {
	env := newTestEnv(t)
	// cancel：删除临时文件/状态，重复取消 not_found。
	id, sid, _ := env.startUpload(map[string]any{"path": "c.bin", "size": 3})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("ab")}); err != nil {
		t.Fatal(err)
	}
	if len(env.tempFiles()) != 1 {
		t.Fatalf("temp before cancel = %v", env.tempFiles())
	}
	env.ok("uploadCancel", map[string]any{"uploadId": id}, nil)
	env.assertNoTemps()
	env.fail("uploadCancel", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")
	env.fail("uploadCommit", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")
	env.fail("upload", map[string]any{"path": "c.bin", "size": 3, "uploadId": id}, nil, "fs.upload_not_found")
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid, Mode: "delta", Payload: []byte("c")}); err == nil {
		t.Fatalf("cancelled stream accepted frame")
	}

	// 已提交 -> 取消返回 upload_not_found；再次开始上传后 Shutdown 清理活动临时文件，已提交文件保留。
	id2, sid2, _ := env.startUpload(map[string]any{"path": "keep.bin", "size": 2})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{StreamID: sid2, Mode: "delta", Payload: []byte("ok")}); err != nil {
		t.Fatal(err)
	}
	if err := env.endUpload(sid2); err != nil {
		t.Fatal(err)
	}
	env.ok("uploadCommit", map[string]any{"uploadId": id2}, nil)
	env.fail("uploadCancel", map[string]any{"uploadId": id2}, nil, "fs.upload_not_found")
	_, _, _ = env.startUpload(map[string]any{"path": "active.bin", "size": 2})
	if len(env.tempFiles()) != 1 {
		t.Fatalf("active temp before shutdown = %v", env.tempFiles())
	}
	if err := env.p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	env.assertNoTemps()
	if env.read("keep.bin") != "ok" {
		t.Fatalf("committed file lost on Shutdown")
	}
	if env.exists("active.bin") {
		t.Fatalf("uncommitted upload created target")
	}
	env.p.mu.Lock()
	uploads := len(env.p.uploads)
	streams := len(env.p.uploadsByStream)
	env.p.mu.Unlock()
	if uploads != 0 || streams != 0 {
		t.Fatalf("upload state after Shutdown: uploads=%d streams=%d", uploads, streams)
	}
	// Shutdown 后请求被拒绝
	res, err := env.p.HandleRequest(context.Background(), pluginkit.Request{Op: "instances"})
	if err == nil {
		t.Fatalf("request after Shutdown returned result %v", res.Result)
	}
}

func TestConcurrentUploadsAndOperations(t *testing.T) {
	env := newTestEnv(t)
	env.setupDir("conc")
	for i := 0; i < 4; i++ {
		env.setupDir(fmt.Sprintf("conc/d%d", i))
	}
	const workers = 4
	var wg sync.WaitGroup
	errCh := make(chan error, workers+1)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := bytesRepeat(fmt.Sprintf("worker-%d-", i), 40000+i*1000)
			sum := sha256HexTest(data)
			params := map[string]any{
				"path": fmt.Sprintf("conc/d%d/file.bin", i), "size": len(data), "sha256": sum, "overwrite": false,
			}
			res, err := env.do("upload", params, nil)
			if err != nil {
				errCh <- fmt.Errorf("upload %d start: %w", i, err)
				return
			}
			id := res.Result["uploadId"].(string)
			sid := res.Result["streams"].(map[string]any)["data"].(map[string]any)["streamId"].(string)
			chunk := 17000
			for off := 0; off < len(data); off += chunk {
				end := off + chunk
				if end > len(data) {
					end = len(data)
				}
				part := data[off:end]
				if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{
					StreamID: sid, Mode: "delta", Content: "fs.chunk", Digest: sha256HexTest(part),
					Payload: append([]byte(nil), part...),
				}); err != nil {
					errCh <- fmt.Errorf("upload %d apply: %w", i, err)
					return
				}
			}
			if err := env.endUpload(sid); err != nil {
				errCh <- fmt.Errorf("upload %d end: %w", i, err)
				return
			}
			if _, err := env.do("list", map[string]any{"path": "conc"}, nil); err != nil {
				errCh <- fmt.Errorf("list during uploads: %w", err)
				return
			}
			if _, err := env.do("uploadCommit", map[string]any{"uploadId": id}, nil); err != nil {
				errCh <- fmt.Errorf("upload %d commit: %w", i, err)
				return
			}
			if env.read(fmt.Sprintf("conc/d%d/file.bin", i)) != string(data) {
				errCh <- fmt.Errorf("upload %d content mismatch", i)
			}
		}()
	}
	// 并发的其它文件操作。
	env.setupFile("conc/read.txt", "read-data")
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			if _, err := env.do("stat", map[string]any{"path": "conc/read.txt"}, nil); err != nil {
				errCh <- fmt.Errorf("concurrent stat: %w", err)
				return
			}
			if _, err := env.do("list", map[string]any{"path": "conc"}, nil); err != nil {
				errCh <- fmt.Errorf("concurrent list: %w", err)
				return
			}
			if _, err := env.do("read", map[string]any{"path": "conc/read.txt"}, nil); err != nil {
				errCh <- fmt.Errorf("concurrent read: %w", err)
				return
			}
			if _, err := env.do("write", map[string]any{"path": fmt.Sprintf("conc/tmp%d.txt", j%3)}, []byte("x")); err != nil {
				errCh <- fmt.Errorf("concurrent write: %w", err)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}
	env.assertNoTemps()
}

// 记录测试用 fifo 创建，避免直接依赖 syscall import 分散。
func mkfifo(path string) error {
	return syscallMkfifo(path, 0600)
}

func TestDownloadReadErrorSendsErrorEnd(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("closed.bin", "0123456789")
	// 打开一个普通文件后立即关闭，把它交给 runDownload 以触发读取错误路径。
	f, err := os.Open(env.abs("closed.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	sid, err := env.host.StreamOpen(context.Background(), pluginkit.StreamSpec{
		Capability: "fs.v1", InstanceID: env.p.instanceID, Direction: "server->client",
		Content: "fs.chunk", RetentionBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.p.dlWg.Add(1)
	go env.p.runDownload(context.Background(), sid, f, 0, 10)
	env.waitFor("read error end frame", func() bool {
		ws := env.host.writesFor(sid)
		return len(ws) > 0 && ws[len(ws)-1].Mode == pluginkit.Mode("end")
	})
	ws := env.host.writesFor(sid)
	if len(ws) != 1 {
		t.Fatalf("read error frames = %+v", ws)
	}
	w := ws[0]
	if w.Mode != "end" || len(w.Payload) != 0 || w.Content != "fs.chunk" {
		t.Fatalf("read error end frame = %+v", w)
	}
	if w.Error == nil || w.Error.Code != "fs.io" {
		t.Fatalf("read error end frame error = %+v", w.Error)
	}
	env.p.dlWg.Wait()
}

// TestUploadSweeperRemovesExpiredTempWithoutFurtherRequests verifies that an
// abandoned upload's temp file is reclaimed after the idle TTL even when the
// client never sends another fs request (the previous lazy purge only ran on
// upload/commit/cancel). No payload or filename is involved.
func TestUploadSweeperRemovesExpiredTempWithoutFurtherRequests(t *testing.T) {
	env := newTestEnvWith(t, func(pl *plugin) {
		pl.uploadTTL = time.Minute
		pl.uploadSweepInterval = 5 * time.Millisecond
	})
	id, sid, _ := env.startUpload(map[string]any{"path": "abandoned.bin", "size": 100})
	if err := env.p.Apply(context.Background(), pluginkit.ApplyFrame{
		StreamID: sid, Mode: "delta", Payload: []byte("partial"),
	}); err != nil {
		t.Fatal(err)
	}
	if len(env.tempFiles()) != 1 {
		t.Fatalf("expected one upload temp before expiry: %v", env.tempFiles())
	}
	// No further upload/commit/cancel requests: only the background sweeper may
	// observe the advanced clock and remove the abandoned state.
	env.clock.advance(2 * time.Minute)
	env.waitFor("background upload sweeper removes expired temp", func() bool {
		return len(env.tempFiles()) == 0
	})
	if env.exists("abandoned.bin") {
		t.Fatalf("expired upload created target")
	}
	env.fail("uploadCommit", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")
	env.fail("uploadCancel", map[string]any{"uploadId": id}, nil, "fs.upload_not_found")
	env.assertNoTemps()
}
