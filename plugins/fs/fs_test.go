package fs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"platform/pkg/pluginkit"
)

func TestInitRegistersInstanceAndShutdown(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ws")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	host := newFakeHost("sess-1", root)
	pl := New().(*plugin)
	ctx := context.Background()
	if err := pl.Init(ctx, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	regs := host.registerCalls()
	if len(regs) != 1 {
		t.Fatalf("register calls = %v, want 1", regs)
	}
	if !strings.HasPrefix(regs[0], "fs.v1|fs-") {
		t.Fatalf("register call = %q", regs[0])
	}
	if !strings.HasPrefix(pl.instanceID, "fs-") || len(pl.instanceID) < 8 {
		t.Fatalf("instanceID = %q", pl.instanceID)
	}
	// 身份保持不变
	if pl.PluginID() != "fs" || pl.Version() != pluginVersion || len(pl.Capabilities()) != 1 || pl.Capabilities()[0] != "fs.v1" {
		t.Fatalf("plugin identity changed")
	}
	res, err := pl.HandleRequest(ctx, pluginkit.Request{Op: "instances"})
	if err != nil {
		t.Fatalf("instances: %v", err)
	}
	insts, ok := res.Result["instances"].([]map[string]any)
	if !ok || len(insts) != 1 {
		t.Fatalf("instances result = %#v", res.Result)
	}
	if insts[0]["instanceId"] != pl.instanceID || insts[0]["label"] != "workspace" {
		t.Fatalf("instance descriptor = %#v", insts[0])
	}
	// 错误的/缺失实例
	_, err = pl.HandleRequest(ctx, pluginkit.Request{Op: "list", InstanceID: "fs-wrong", Params: map[string]any{"path": ""}})
	if fe := asFSError(t, err); fe.Code != "instance.not_found" {
		t.Fatalf("wrong instance code = %q", fe.Code)
	}
	_, err = pl.HandleRequest(ctx, pluginkit.Request{Op: "list", InstanceID: "", Params: map[string]any{"path": ""}})
	if fe := asFSError(t, err); fe.Code != "instance.not_found" {
		t.Fatalf("empty instance code = %q", fe.Code)
	}
	// 未知 op
	_, err = pl.HandleRequest(ctx, pluginkit.Request{Op: "no-such-op", InstanceID: pl.instanceID})
	if fe := asFSError(t, err); fe.Code != "protocol.unsupported" {
		t.Fatalf("unknown op code = %q", fe.Code)
	}
	// 未知 op + 错误实例 -> instance.not_found
	_, err = pl.HandleRequest(ctx, pluginkit.Request{Op: "no-such-op", InstanceID: "bad"})
	if fe := asFSError(t, err); fe.Code != "instance.not_found" {
		t.Fatalf("wrong instance priority code = %q", fe.Code)
	}
	// 第二次 Init 拒绝
	if err := pl.Init(ctx, host); err == nil {
		t.Fatalf("second Init should fail")
	}
	// Shutdown 注销实例并关闭；重复调用幂等
	if err := pl.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	unregs := host.unregisterCalls()
	if len(unregs) != 1 || unregs[0] != pl.instanceID {
		t.Fatalf("unregister calls = %v", unregs)
	}
	if err := pl.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if got := len(host.unregisterCalls()); got != 1 {
		t.Fatalf("second Shutdown unregistered again: %d", got)
	}
	// Shutdown 后拒绝请求
	if _, err := pl.HandleRequest(ctx, pluginkit.Request{Op: "instances"}); err == nil {
		t.Fatalf("request after Shutdown should fail")
	}
}

func TestInitFailures(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// 根目录不存在：错误明确且不泄露宿主绝对路径，不注册实例。
	missing := filepath.Join(base, "does-not-exist")
	host := newFakeHost("s1", missing)
	pl := New().(*plugin)
	err := pl.Init(ctx, host)
	if err == nil {
		t.Fatalf("Init with missing root should fail")
	}
	if strings.Contains(err.Error(), base) {
		t.Fatalf("Init error leaks host path: %v", err)
	}
	if len(host.registerCalls()) != 0 {
		t.Fatalf("registered despite OpenRoot failure: %v", host.registerCalls())
	}
	if pl.root != nil {
		t.Fatalf("root should not be saved on failure")
	}

	// SessionGet 失败。
	root := filepath.Join(base, "ws")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	host2 := newFakeHost("s1", root)
	host2.sessionErr = errors.New("session unavailable")
	pl2 := New().(*plugin)
	if err := pl2.Init(ctx, host2); err == nil {
		t.Fatalf("Init with session error should fail")
	}

	// InstanceRegister 失败：关闭 root 并返回错误，不留下已初始化状态。
	host3 := newFakeHost("s1", root)
	regErr := errors.New("register failed")
	host3.registerErr = regErr
	pl3 := New().(*plugin)
	err = pl3.Init(ctx, host3)
	if err == nil || !errors.Is(err, regErr) {
		t.Fatalf("Init register error = %v, want wrapped %v", err, regErr)
	}
	if pl3.root != nil || pl3.host != nil {
		t.Fatalf("failed Init left state initialized")
	}
}

func TestInstanceAndUnknownOp(t *testing.T) {
	env := newTestEnv(t)
	res, err := env.doAs("", "instances", nil, nil)
	if err != nil {
		t.Fatalf("instances without instanceId: %v", err)
	}
	if _, ok := res.Result["instances"]; !ok {
		t.Fatalf("instances result = %v", res.Result)
	}
	_, err = env.doAs("fs-nope", "stat", map[string]any{"path": ""}, nil)
	if fe := asFSError(t, err); fe.Code != "instance.not_found" {
		t.Fatalf("code = %q", fe.Code)
	}
	_, err = env.doAs("", "stat", map[string]any{"path": ""}, nil)
	if fe := asFSError(t, err); fe.Code != "instance.not_found" {
		t.Fatalf("empty instance code = %q", fe.Code)
	}
	_, err = env.do("no-such-op", nil, nil)
	if fe := asFSError(t, err); fe.Code != "protocol.unsupported" {
		t.Fatalf("unknown op code = %q", fe.Code)
	}
}

func TestPathNormalizationAndValidation(t *testing.T) {
	env := newTestEnv(t)

	// 根："" / "." / "./" 都规范化为 ""。
	for _, p := range []string{"", ".", "./"} {
		res := env.ok("list", map[string]any{"path": p}, nil)
		if res["path"] != "" {
			t.Fatalf("list(%q).path = %v, want empty", p, res["path"])
		}
		st := env.ok("stat", map[string]any{"path": p}, nil)
		if st["path"] != "" || st["kind"] != "dir" {
			t.Fatalf("stat(%q) = %v", p, st)
		}
	}
	// 合法规范化。
	env.ok("mkdir", map[string]any{"path": "a"}, nil)
	env.ok("mkdir", map[string]any{"path": "a/b"}, nil)
	env.ok("mkdir", map[string]any{"path": "a/./b//c"}, nil)
	if !env.exists("a/b/c") {
		t.Fatalf("normalized mkdir did not create a/b/c")
	}
	st := env.ok("stat", map[string]any{"path": "a/./b//c/"}, nil)
	if st["path"] != "a/b/c" || st["kind"] != "dir" {
		t.Fatalf("stat normalized = %v", st)
	}
	env.setupFile("a/b/target.txt", "x")
	env.ok("write", map[string]any{"path": "a/b/../b/./other.txt"}, []byte("ok"))
	if env.read("a/b/other.txt") != "ok" {
		t.Fatalf("normalized write path mismatch")
	}

	// 非法路径。
	for _, p := range []any{"/abs/path", "a\x00b", "\xff\xfe", ".platform-upload-x", "a/.platform-upload-y/b", 123, nil, true} {
		env.fail("stat", map[string]any{"path": p}, nil, "fs.invalid_path")
	}
	env.fail("stat", map[string]any{"path": "../outside"}, nil, "fs.outside_root")
	env.fail("stat", map[string]any{"path": ".."}, nil, "fs.outside_root")
	env.fail("stat", map[string]any{"path": "a/../../outside"}, nil, "fs.outside_root")
	env.fail("mkdir", map[string]any{"path": "/abs"}, nil, "fs.invalid_path")
	env.fail("mkdir", map[string]any{"path": "\xff"}, nil, "fs.invalid_path")
	env.fail("mkdir", map[string]any{"path": "../x"}, nil, "fs.outside_root")
	env.fail("list", map[string]any{}, nil, "fs.invalid_path")
	env.fail("stat", map[string]any{}, nil, "fs.invalid_path")

	// 隐藏名、中文、空格。
	env.ok("mkdir", map[string]any{"path": ".hidden"}, nil)
	env.ok("mkdir", map[string]any{"path": "中文 目录"}, nil)
	env.ok("write", map[string]any{"path": ".hidden/file name.txt"}, []byte("内容"))
	if env.read(".hidden/file name.txt") != "内容" {
		t.Fatalf("hidden/space write mismatch")
	}
	rd := env.callOK("read", map[string]any{"path": ".hidden/file name.txt"}, nil)
	if string(rd.Payload) != "内容" {
		t.Fatalf("read hidden = %q", rd.Payload)
	}
	if !env.exists("中文 目录") {
		t.Fatalf("chinese dir not created")
	}
}

func TestRootProtection(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("f.txt", "content")
	for _, p := range []string{"", "."} {
		env.fail("remove", map[string]any{"path": p}, nil, "fs.invalid_path")
		env.fail("remove", map[string]any{"path": p, "recursive": true}, nil, "fs.invalid_path")
		env.fail("rename", map[string]any{"from": p, "to": "x"}, nil, "fs.invalid_path")
		env.fail("rename", map[string]any{"from": "f.txt", "to": p}, nil, "fs.invalid_path")
		env.fail("mkdir", map[string]any{"path": p}, nil, "fs.exists")
		env.fail("write", map[string]any{"path": p}, []byte("x"), "fs.is_dir")
		env.fail("read", map[string]any{"path": p}, nil, "fs.is_dir")
		env.fail("download", map[string]any{"path": p}, nil, "fs.is_dir")
		env.fail("upload", map[string]any{"path": p, "size": 1}, nil, "fs.is_dir")
		// list/stat 根允许。
		env.ok("list", map[string]any{"path": p}, nil)
		if st := env.ok("stat", map[string]any{"path": p}, nil); st["kind"] != "dir" {
			t.Fatalf("stat root = %v", st)
		}
	}
	if env.read("f.txt") != "content" {
		t.Fatalf("root protection test modified files")
	}
}

func TestListEntriesSortingAndKinds(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("b.txt", "hey")
	env.setupFile("a.txt", "x")
	env.setupFile(".hidden", "hh")
	env.setupDir("dir")
	env.setupDir("empty")
	env.setupSymlink("b.txt", "link")
	if err := syscall.Mkfifo(env.abs("pipe"), 0600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	env.setupDir("sub")
	env.setupFile("sub/2.txt", "22")
	env.setupFile("sub/10.txt", "10")
	env.setupFile("sub/1.txt", "1")
	// 手工制造的保留前缀文件不应出现在列表。
	env.setupFile(reservedPrefix+"manual.tmp", "secret-temp")
	defer os.Remove(env.abs(reservedPrefix + "manual.tmp"))

	res := env.ok("list", map[string]any{"path": ""}, nil)
	if res["path"] != "" {
		t.Fatalf("list path = %v", res["path"])
	}
	if v, ok := res["nextCursor"]; !ok || v != nil {
		t.Fatalf("nextCursor = %v (present=%v), want nil", v, ok)
	}
	entries, ok := res["entries"].([]map[string]any)
	if !ok {
		t.Fatalf("entries type = %T", res["entries"])
	}
	wantNames := []string{".hidden", "a.txt", "b.txt", "dir", "empty", "link", "pipe", "sub"}
	if len(entries) != len(wantNames) {
		t.Fatalf("entries = %v, want %v", entries, wantNames)
	}
	for i, name := range wantNames {
		if entries[i]["name"] != name {
			t.Fatalf("entry[%d] name = %v, want %q (order %v)", i, entries[i]["name"], name, entries)
		}
	}
	byName := map[string]map[string]any{}
	for _, e := range entries {
		byName[e["name"].(string)] = e
	}
	if e := byName["b.txt"]; e["kind"] != "file" || e["size"] != int64(3) {
		t.Fatalf("b.txt entry = %v", e)
	}
	if _, hasSize := byName["dir"]["size"]; hasSize || byName["dir"]["kind"] != "dir" {
		t.Fatalf("dir entry = %v", byName["dir"])
	}
	if byName["link"]["kind"] != "symlink" {
		t.Fatalf("link entry = %v", byName["link"])
	}
	if byName["pipe"]["kind"] != "other" {
		t.Fatalf("pipe entry = %v", byName["pipe"])
	}
	if _, hasSize := byName["pipe"]["size"]; hasSize {
		t.Fatalf("other entry has size: %v", byName["pipe"])
	}
	for _, e := range entries {
		if _, ok := e["mtimeMs"].(int64); !ok {
			t.Fatalf("entry missing mtimeMs: %v", e)
		}
	}

	// 子目录按 UTF-8 字节序："1.txt" < "10.txt" < "2.txt"。
	sub := env.ok("list", map[string]any{"path": "sub"}, nil)
	subEntries := sub["entries"].([]map[string]any)
	wantSub := []string{"1.txt", "10.txt", "2.txt"}
	for i, name := range wantSub {
		if subEntries[i]["name"] != name {
			t.Fatalf("sub order = %v", subEntries)
		}
	}

	// 中文/空格名按字节序。
	env.ok("mkdir", map[string]any{"path": "中文"}, nil)
	env.ok("mkdir", map[string]any{"path": "a b"}, nil)
	rootEntries := env.ok("list", map[string]any{"path": ""}, nil)["entries"].([]map[string]any)
	var names []string
	for _, e := range rootEntries {
		names = append(names, e["name"].(string))
	}
	for i := 1; i < len(names); i++ {
		if !(names[i-1] < names[i]) {
			t.Fatalf("names not sorted: %v", names)
		}
	}
}

func TestListPaginationAndCursors(t *testing.T) {
	env := newTestEnv(t)
	env.setupDir("sub")
	names := []string{"a", "b", "c", "d", "e"}
	for _, n := range names {
		env.setupFile("sub/"+n, n)
	}
	var got []string
	cursor := ""
	pages := 0
	for {
		params := map[string]any{"path": "sub", "limit": float64(2)}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res := env.ok("list", params, nil)
		for _, e := range res["entries"].([]map[string]any) {
			got = append(got, e["name"].(string))
		}
		pages++
		nc := res["nextCursor"]
		if nc == nil {
			break
		}
		var ok bool
		cursor, ok = nc.(string)
		if !ok || cursor == "" {
			t.Fatalf("bad nextCursor: %#v", nc)
		}
		if pages > 5 {
			t.Fatalf("too many pages")
		}
	}
	if strings.Join(got, ",") != "a,b,c,d,e" {
		t.Fatalf("paged names = %v", got)
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}
	// limit=1 逐页
	res := env.ok("list", map[string]any{"path": "sub", "limit": int64(1)}, nil)
	if len(res["entries"].([]map[string]any)) != 1 {
		t.Fatalf("limit 1 entries")
	}
	// json.Number 与 float 均可
	env.ok("list", map[string]any{"path": "sub", "limit": json.Number("2")}, nil)
	env.ok("list", map[string]any{"path": "sub", "limit": int64(1000)}, nil)

	// 非法 limit
	for _, v := range []any{0, -1, 1001, 1.5, "2", true} {
		env.fail("list", map[string]any{"path": "sub", "limit": v}, nil, "fs.invalid_argument")
	}
	// 游标非法/不属于此路径/错误绑定
	env.fail("list", map[string]any{"path": "sub", "cursor": "not-base64!!"}, nil, "fs.invalid_cursor")
	env.fail("list", map[string]any{"path": "sub", "cursor": 123}, nil, "fs.invalid_cursor")
	first := env.ok("list", map[string]any{"path": "sub", "limit": 2}, nil)
	cur := first["nextCursor"].(string)
	env.fail("list", map[string]any{"path": "", "cursor": cur}, nil, "fs.invalid_cursor")
	wrongInst := encodeListCursor("fs-other", "sub", "a")
	env.fail("list", map[string]any{"path": "sub", "cursor": wrongInst}, nil, "fs.invalid_cursor")
	tampered := cur[:len(cur)-1] + "A"
	if tampered == cur {
		tampered = cur[:len(cur)-1] + "B"
	}
	env.fail("list", map[string]any{"path": "sub", "cursor": tampered}, nil, "fs.invalid_cursor")

	// 翻页期间目录变化：游标仍按名称工作（非快照）。
	first = env.ok("list", map[string]any{"path": "sub", "limit": 2}, nil)
	cur = first["nextCursor"].(string)
	os.Remove(env.abs("sub/b"))
	env.setupFile("sub/bb", "bb")
	res2 := env.ok("list", map[string]any{"path": "sub", "limit": 10, "cursor": cur}, nil)
	got2 := []string{}
	for _, e := range res2["entries"].([]map[string]any) {
		got2 = append(got2, e["name"].(string))
	}
	if strings.Join(got2, ",") != "bb,c,d,e" {
		t.Fatalf("post-mutation page = %v", got2)
	}

	// 类型/目录错误
	env.setupFile("file.txt", "x")
	env.fail("list", map[string]any{"path": "file.txt"}, nil, "fs.not_dir")
	env.fail("list", map[string]any{"path": "missing"}, nil, "fs.not_found")
	env.fail("list", map[string]any{"path": "file.txt/sub"}, nil, "fs.not_dir")
	env.setupSymlink("sub", "dirlink")
	env.fail("list", map[string]any{"path": "dirlink"}, nil, "fs.not_dir")
	env.fail("list", map[string]any{"path": "dirlink/a"}, nil, "fs.not_dir") // 父链接在根内解析，a 是文件
}

func TestListSymlinkSemantics(t *testing.T) {
	env := newTestEnv(t)
	env.setupDir("real/inner")
	env.setupFile("real/inner/file.txt", "x")
	env.setupSymlink("real", "alias")
	// 父目录中的符号链接在根内解析：最终分量 inner 不是链接。
	res := env.ok("list", map[string]any{"path": "alias/inner"}, nil)
	if res["path"] != "alias/inner" {
		t.Fatalf("list via dir symlink path = %v", res["path"])
	}
	entries := res["entries"].([]map[string]any)
	if len(entries) != 1 || entries[0]["name"] != "file.txt" {
		t.Fatalf("list via dir symlink entries = %v", entries)
	}
	// 最终分量是符号链接：不跟随 -> not_dir（包括指向目录的链接）。
	env.fail("list", map[string]any{"path": "alias"}, nil, "fs.not_dir")
	env.setupSymlink("..", "up")
	env.fail("list", map[string]any{"path": "up"}, nil, "fs.not_dir")
	// 父目录中的符号链接跑出根 -> outside_root。
	env.setupSymlink(env.canaryDir, "esc")
	env.fail("list", map[string]any{"path": "esc"}, nil, "fs.not_dir") // 最终链接不跟随
	env.fail("list", map[string]any{"path": "esc/x"}, nil, "fs.outside_root")
	env.assertCanaryIntact()
}

func TestStatSymlinksAndTypes(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("f.txt", "hello")
	env.setupDir("d")
	if err := syscall.Mkfifo(env.abs("p"), 0600); err != nil {
		t.Fatal(err)
	}
	env.setupSymlink("f.txt", "lf")
	env.setupSymlink("d", "ld")
	env.setupSymlink("p", "lp")
	env.setupSymlink("missing-target", "dang")
	env.setupSymlink(env.canaryDir+"/secret.txt", "abs-out")
	env.setupSymlink("../../canary/secret.txt", "rel-out")
	env.setupSymlink("loop", "loop")
	env.setupSymlink("real", "alias")
	env.setupDir("real")
	env.setupFile("real/x", "x")

	st := env.ok("stat", map[string]any{"path": "f.txt"}, nil)
	if st["kind"] != "file" || st["size"] != int64(5) || st["path"] != "f.txt" {
		t.Fatalf("stat file = %v", st)
	}
	if _, ok := st["mtimeMs"].(int64); !ok {
		t.Fatalf("stat missing mtimeMs: %v", st)
	}
	if st := env.ok("stat", map[string]any{"path": "d"}, nil); st["kind"] != "dir" {
		t.Fatalf("stat dir = %v", st)
	} else if _, has := st["size"]; has {
		t.Fatalf("stat dir has size: %v", st)
	}
	if st := env.ok("stat", map[string]any{"path": "p"}, nil); st["kind"] != "other" {
		t.Fatalf("stat fifo = %v", st)
	} else if _, has := st["size"]; has {
		t.Fatalf("stat other has size: %v", st)
	}
	if st := env.ok("stat", map[string]any{"path": "lf"}, nil); st["kind"] != "file" || st["size"] != int64(5) {
		t.Fatalf("stat symlink file = %v", st)
	}
	if st := env.ok("stat", map[string]any{"path": "ld"}, nil); st["kind"] != "dir" {
		t.Fatalf("stat symlink dir = %v", st)
	}
	if st := env.ok("stat", map[string]any{"path": "lp"}, nil); st["kind"] != "other" {
		t.Fatalf("stat symlink fifo = %v", st)
	}
	if st := env.ok("stat", map[string]any{"path": "alias/x"}, nil); st["kind"] != "file" {
		t.Fatalf("stat through dir symlink = %v", st)
	}
	env.fail("stat", map[string]any{"path": "dang"}, nil, "fs.not_found")
	env.fail("stat", map[string]any{"path": "abs-out"}, nil, "fs.outside_root")
	env.fail("stat", map[string]any{"path": "rel-out"}, nil, "fs.outside_root")
	env.fail("stat", map[string]any{"path": "loop"}, nil, "fs.io")
	env.fail("stat", map[string]any{"path": "missing"}, nil, "fs.not_found")
	env.fail("stat", map[string]any{"path": "f.txt/sub"}, nil, "fs.not_dir")
	env.assertCanaryIntact()
}

func TestReadOperations(t *testing.T) {
	env := newTestEnv(t)
	data := bytesRepeat("0123456789", 1000)
	env.setupFile("data.bin", string(data))
	env.setupDir("dir")
	if err := syscall.Mkfifo(env.abs("pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	env.setupSymlink("data.bin", "link")
	env.setupSymlink("missing", "dang")
	env.setupSymlink(env.canaryDir+"/secret.txt", "out")
	env.setupSymlink("loop", "loop")

	res := env.callOK("read", map[string]any{"path": "data.bin"}, nil)
	if string(res.Payload) != string(data) {
		t.Fatalf("read full payload mismatch (%d vs %d)", len(res.Payload), len(data))
	}
	if res.Result["path"] != "data.bin" || res.Result["size"] != int64(len(data)) || res.Result["offset"] != int64(0) {
		t.Fatalf("read result = %v", res.Result)
	}
	if _, ok := res.Result["mtimeMs"].(int64); !ok {
		t.Fatalf("read result missing mtimeMs: %v", res.Result)
	}
	res = env.callOK("read", map[string]any{"path": "data.bin", "offset": 100, "limit": 50}, nil)
	if !bytes.Equal(res.Payload, data[100:150]) || res.Result["offset"] != int64(100) {
		t.Fatalf("read slice mismatch: %v len=%d", res.Result, len(res.Payload))
	}
	res = env.callOK("read", map[string]any{"path": "data.bin", "offset": 1000}, nil)
	if len(res.Payload) != 0 || res.Result["offset"] != int64(1000) {
		t.Fatalf("read at EOF: %v len=%d", res.Result, len(res.Payload))
	}
	res = env.callOK("read", map[string]any{"path": "data.bin", "offset": 99999}, nil)
	if len(res.Payload) != 0 || res.Result["offset"] != int64(99999) {
		t.Fatalf("read past EOF: %v len=%d", res.Result, len(res.Payload))
	}
	res = env.callOK("read", map[string]any{"path": "data.bin", "limit": 0}, nil)
	if len(res.Payload) != 0 {
		t.Fatalf("read limit 0 returned %d bytes", len(res.Payload))
	}
	res = env.callOK("read", map[string]any{"path": "link", "offset": float64(2), "limit": json.Number("3")}, nil)
	if string(res.Payload) != "234" {
		t.Fatalf("read via symlink = %q", res.Payload)
	}
	// 大文件：limit 上限截断到 maxPayload。
	big := bytesRepeat("abcdefghij", 70000)
	env.setupFile("big.bin", string(big))
	res = env.callOK("read", map[string]any{"path": "big.bin", "limit": 100000}, nil)
	if len(res.Payload) != maxPayload || !bytes.Equal(res.Payload, big[:maxPayload]) {
		t.Fatalf("read clamp len = %d, want %d", len(res.Payload), maxPayload)
	}
	res = env.callOK("read", map[string]any{"path": "big.bin"}, nil)
	if len(res.Payload) != maxPayload {
		t.Fatalf("read default len = %d", len(res.Payload))
	}

	for _, params := range []map[string]any{
		{"path": "data.bin", "offset": -1},
		{"path": "data.bin", "limit": -1},
		{"path": "data.bin", "offset": 1.5},
		{"path": "data.bin", "limit": "5"},
	} {
		env.fail("read", params, nil, "fs.invalid_argument")
	}
	env.fail("read", map[string]any{"path": "dir"}, nil, "fs.is_dir")
	env.fail("read", map[string]any{"path": "missing"}, nil, "fs.not_found")
	env.fail("read", map[string]any{"path": "data.bin/sub"}, nil, "fs.not_dir")
	env.fail("read", map[string]any{"path": "pipe"}, nil, "fs.not_supported")
	env.fail("read", map[string]any{"path": "dang"}, nil, "fs.not_found")
	env.fail("read", map[string]any{"path": "out"}, nil, "fs.outside_root")
	env.fail("read", map[string]any{"path": "loop"}, nil, "fs.io")
	env.fail("read", map[string]any{"path": "../x"}, nil, "fs.outside_root")
	env.fail("read", map[string]any{"path": "/etc/passwd"}, nil, "fs.invalid_path")
	env.fail("read", map[string]any{"path": 42}, nil, "fs.invalid_path")
	env.assertCanaryIntact()
}

func TestWriteOperations(t *testing.T) {
	env := newTestEnv(t)
	env.setupDir("dir")
	if err := syscall.Mkfifo(env.abs("pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	env.setupFile("old.txt", "old-content")
	env.setupFile("target.txt", "target-old")
	env.setupSymlink("target.txt", "link")
	env.setupSymlink("newtarget.txt", "dangling")
	env.setupSymlink(env.canaryDir+"/secret.txt", "escape")
	env.setupSymlink("/etc/hosts", "abs-escape")
	env.setupSymlink("loop", "loop")
	env.setupDir("real")
	env.setupSymlink("real", "alias")

	res := env.ok("write", map[string]any{"path": "./notes.txt"}, []byte("hello"))
	if res["path"] != "notes.txt" || res["size"] != int64(5) {
		t.Fatalf("write result = %v", res)
	}
	if _, ok := res["mtimeMs"].(int64); !ok {
		t.Fatalf("write result missing mtimeMs: %v", res)
	}
	if env.read("notes.txt") != "hello" {
		t.Fatalf("write content mismatch")
	}
	env.assertNoTemps()
	// 默认覆盖
	env.ok("write", map[string]any{"path": "notes.txt"}, []byte("bye"))
	if env.read("notes.txt") != "bye" {
		t.Fatalf("default overwrite failed")
	}
	// overwrite=false
	env.fail("write", map[string]any{"path": "notes.txt", "overwrite": false}, []byte("nope"), "fs.exists")
	if env.read("notes.txt") != "bye" {
		t.Fatalf("overwrite=false modified target")
	}
	env.ok("write", map[string]any{"path": "fresh.txt", "overwrite": false}, []byte("fresh"))
	if env.read("fresh.txt") != "fresh" {
		t.Fatalf("overwrite=false new file failed")
	}
	env.fail("write", map[string]any{"path": "fresh.txt", "overwrite": "yes"}, []byte("x"), "fs.invalid_argument")

	// 目录/父目录错误
	env.fail("write", map[string]any{"path": "dir"}, []byte("x"), "fs.is_dir")
	env.fail("write", map[string]any{"path": "missing/f.txt"}, []byte("x"), "fs.not_found")
	env.fail("write", map[string]any{"path": "old.txt/sub"}, []byte("x"), "fs.not_dir")
	env.fail("write", map[string]any{"path": "pipe"}, []byte("x"), "fs.not_supported")

	// 符号链接：跟随根内目标，不替换链接本身。
	env.ok("write", map[string]any{"path": "link"}, []byte("new-content"))
	if fi, err := os.Lstat(env.abs("link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("write replaced symlink itself: %v %v", fi, err)
	}
	if env.read("target.txt") != "new-content" {
		t.Fatalf("write through symlink did not update target")
	}
	env.fail("write", map[string]any{"path": "link", "overwrite": false}, []byte("x"), "fs.exists")
	// 悬空根内符号链接：新建其目标，保留链接。
	env.ok("write", map[string]any{"path": "dangling"}, []byte("created"))
	if fi, err := os.Lstat(env.abs("dangling")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("write replaced dangling symlink")
	}
	if env.read("newtarget.txt") != "created" {
		t.Fatalf("write through dangling symlink did not create target")
	}
	// 越界符号链接 / 成环。
	env.fail("write", map[string]any{"path": "escape"}, []byte("evil"), "fs.outside_root")
	env.fail("write", map[string]any{"path": "abs-escape"}, []byte("evil"), "fs.outside_root")
	env.fail("write", map[string]any{"path": "loop"}, []byte("evil"), "fs.io")
	env.assertCanaryIntact()
	// 父目录符号链接在根内解析；越界拒绝。
	env.ok("write", map[string]any{"path": "alias/inside.txt"}, []byte("inside"))
	if env.read("real/inside.txt") != "inside" {
		t.Fatalf("write via dir symlink failed")
	}
	env.setupSymlink(env.canaryDir, "esc-dir")
	env.fail("write", map[string]any{"path": "esc-dir/secret.txt"}, []byte("evil"), "fs.outside_root")
	env.assertCanaryIntact()

	// 大 payload 拒绝且目标保持不变。
	env.setupFile("keep.txt", "keep")
	env.fail("write", map[string]any{"path": "keep.txt"}, bytesRepeat("x", maxPayload+1), "fs.too_large")
	if env.read("keep.txt") != "keep" {
		t.Fatalf("too_large write changed target")
	}
	env.ok("write", map[string]any{"path": "max.txt"}, bytesRepeat("y", maxPayload))
	if env.read("max.txt") != string(bytesRepeat("y", maxPayload)) {
		t.Fatalf("max payload write mismatch")
	}
	env.fail("write", map[string]any{"path": ".platform-upload-z"}, []byte("x"), "fs.invalid_path")
	env.assertNoTemps()
}

func TestMkdirAndRemove(t *testing.T) {
	env := newTestEnv(t)
	// mkdir
	env.ok("mkdir", map[string]any{"path": "newdir"}, nil)
	if st := env.ok("stat", map[string]any{"path": "newdir"}, nil); st["kind"] != "dir" {
		t.Fatalf("mkdir result stat = %v", st)
	}
	env.fail("mkdir", map[string]any{"path": "newdir"}, nil, "fs.exists")
	env.setupFile("file.txt", "x")
	env.fail("mkdir", map[string]any{"path": "file.txt"}, nil, "fs.exists")
	env.setupSymlink("nowhere", "dangling")
	env.fail("mkdir", map[string]any{"path": "dangling"}, nil, "fs.exists")
	env.fail("mkdir", map[string]any{"path": "missing/child"}, nil, "fs.not_found")
	env.fail("mkdir", map[string]any{"path": "file.txt/child"}, nil, "fs.not_dir")
	env.fail("mkdir", map[string]any{"path": "missing/child/deep"}, nil, "fs.not_found")
	if env.exists("missing") {
		t.Fatalf("mkdir created missing parent")
	}

	// remove
	env.setupFile("rmfile.txt", "x")
	env.ok("remove", map[string]any{"path": "rmfile.txt"}, nil)
	if env.exists("rmfile.txt") {
		t.Fatalf("file not removed")
	}
	env.ok("mkdir", map[string]any{"path": "emptydir"}, nil)
	env.ok("remove", map[string]any{"path": "emptydir"}, nil)
	if env.exists("emptydir") {
		t.Fatalf("empty dir not removed")
	}
	env.setupDir("full/nested")
	env.setupFile("full/nested/a.txt", "x")
	env.fail("remove", map[string]any{"path": "full"}, nil, "fs.not_empty")
	if !env.exists("full/nested/a.txt") {
		t.Fatalf("non-recursive remove deleted contents")
	}
	env.fail("remove", map[string]any{"path": "full", "recursive": "yes"}, nil, "fs.invalid_argument")
	env.ok("remove", map[string]any{"path": "full", "recursive": true}, nil)
	if env.exists("full") {
		t.Fatalf("recursive remove failed")
	}
	env.fail("remove", map[string]any{"path": "missing"}, nil, "fs.not_found")
	env.fail("remove", map[string]any{"path": "file.txt/child"}, nil, "fs.not_dir")
	env.fail("remove", map[string]any{"path": ".platform-upload-x"}, nil, "fs.invalid_path")
	env.setupSymlink("nowhere", "dang2")
	env.ok("remove", map[string]any{"path": "dang2"}, nil)
	if env.exists("dang2") {
		t.Fatalf("dangling symlink not removed")
	}
	// 递归删除目录时符号链接只删链接本身（含指向根外 canary 的链接）。
	env.setupDir("tree/real")
	env.setupFile("tree/real/a.txt", "x")
	env.setupSymlink(env.canaryDir, "tree/canary-link")
	env.setupSymlink("../../canary/secret.txt", "tree/rel-link")
	env.setupSymlink(env.canaryDir+"/secret.txt", "tree/file-link")
	env.ok("remove", map[string]any{"path": "tree", "recursive": true}, nil)
	if env.exists("tree") {
		t.Fatalf("tree not removed")
	}
	env.assertCanaryIntact()
	// 删除指向目录的符号链接（recursive=true）只删链接本身。
	env.setupDir("keepdir")
	env.setupSymlink("keepdir", "dirlink")
	env.ok("remove", map[string]any{"path": "dirlink", "recursive": true}, nil)
	if env.exists("dirlink") || !env.exists("keepdir") {
		t.Fatalf("remove dir symlink followed link")
	}
	// 特殊文件可以直接删除且不打开。
	if err := syscall.Mkfifo(env.abs("p"), 0600); err != nil {
		t.Fatal(err)
	}
	env.ok("remove", map[string]any{"path": "p"}, nil)
	if env.exists("p") {
		t.Fatalf("fifo not removed")
	}
	// 父目录中的符号链接跑出根。
	env.setupSymlink(env.canaryDir, "esc")
	env.fail("remove", map[string]any{"path": "esc/secret.txt"}, nil, "fs.outside_root")
	env.assertCanaryIntact()
}

func TestRenameOperations(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile("f.txt", "one")
	env.setupFile("g.txt", "two")
	env.setupDir("empty")
	env.setupDir("srcdir")
	env.setupFile("srcdir/inside.txt", "inside")
	env.setupDir("nonempty")
	env.setupFile("nonempty/child.txt", "child")
	env.setupSymlink("empty", "dlink")
	env.setupFile("target.txt", "target")
	env.setupSymlink("target.txt", "tsym")

	// 基本重命名
	env.ok("rename", map[string]any{"from": "f.txt", "to": "h.txt"}, nil)
	if env.exists("f.txt") || env.read("h.txt") != "one" {
		t.Fatalf("basic rename failed")
	}
	// overwrite=false 目标存在 -> exists，双方不变
	env.fail("rename", map[string]any{"from": "h.txt", "to": "g.txt"}, nil, "fs.exists")
	if env.read("h.txt") != "one" || env.read("g.txt") != "two" {
		t.Fatalf("failed rename modified files")
	}
	// overwrite=true 文件替换文件
	env.ok("rename", map[string]any{"from": "h.txt", "to": "g.txt", "overwrite": true}, nil)
	if env.exists("h.txt") || env.read("g.txt") != "one" {
		t.Fatalf("overwrite rename failed")
	}
	// overwrite=true 目录替换空目录
	env.ok("rename", map[string]any{"from": "srcdir", "to": "empty", "overwrite": true}, nil)
	if env.exists("srcdir") || env.read("empty/inside.txt") != "inside" {
		t.Fatalf("dir replace empty dir failed")
	}
	// 覆盖目录：非空 -> conflict；类型不匹配 -> conflict
	env.fail("rename", map[string]any{"from": "empty", "to": "nonempty", "overwrite": true}, nil, "fs.conflict")
	if !env.exists("empty/inside.txt") || !env.exists("nonempty/child.txt") {
		t.Fatalf("conflict rename mutated files")
	}
	env.fail("rename", map[string]any{"from": "g.txt", "to": "nonempty", "overwrite": true}, nil, "fs.conflict")
	env.fail("rename", map[string]any{"from": "nonempty", "to": "g.txt", "overwrite": true}, nil, "fs.conflict")
	if !env.exists("g.txt") || !env.exists("nonempty/child.txt") {
		t.Fatalf("type conflict rename mutated files")
	}
	// 文件覆盖符号链接：替换链接本身
	env.ok("rename", map[string]any{"from": "g.txt", "to": "tsym", "overwrite": true}, nil)
	if fi, err := os.Lstat(env.abs("tsym")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("file->symlink rename did not replace link itself: %v %v", fi, err)
	}
	if env.read("tsym") != "one" || env.read("target.txt") != "target" {
		t.Fatalf("file->symlink rename content wrong")
	}
	// 源是符号链接：移动链接本身，不跟随
	env.setupFile("s1.txt", "s1")
	env.setupSymlink("s1.txt", "slink")
	env.ok("rename", map[string]any{"from": "slink", "to": "movedlink"}, nil)
	if fi, err := os.Lstat(env.abs("movedlink")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("rename followed source symlink: %v %v", fi, err)
	}
	if env.read("movedlink") != "s1" || env.read("s1.txt") != "s1" {
		t.Fatalf("moved symlink target wrong")
	}
	// 悬空链接可移动
	env.setupSymlink("nowhere", "dang")
	env.ok("rename", map[string]any{"from": "dang", "to": "dang2"}, nil)
	if fi, _ := os.Lstat(env.abs("dang2")); fi == nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("dangling symlink not moved as link")
	}
	// 目标存在且 overwrite=false（符号链接也算存在）
	env.setupFile("src.txt", "src")
	env.setupSymlink("src.txt", "target-link")
	env.fail("rename", map[string]any{"from": "src.txt", "to": "target-link"}, nil, "fs.exists")
	// 同路径：overwrite=false -> exists；overwrite=true -> no-op 成功
	env.fail("rename", map[string]any{"from": "src.txt", "to": "src.txt"}, nil, "fs.exists")
	env.ok("rename", map[string]any{"from": "src.txt", "to": "src.txt", "overwrite": true}, nil)
	if env.read("src.txt") != "src" {
		t.Fatalf("same-path rename broke file")
	}
	// 源不存在 / 父目录错误
	env.fail("rename", map[string]any{"from": "missing", "to": "x"}, nil, "fs.not_found")
	env.fail("rename", map[string]any{"from": "src.txt/x", "to": "x"}, nil, "fs.not_dir")
	env.fail("rename", map[string]any{"from": "src.txt", "to": "missingdir/x"}, nil, "fs.not_found")
	env.fail("rename", map[string]any{"from": "src.txt", "to": "target.txt/x"}, nil, "fs.not_dir")
	env.fail("rename", map[string]any{"from": "src.txt", "to": ".platform-upload-x"}, nil, "fs.invalid_path")
	env.fail("rename", map[string]any{"from": "src.txt", "to": "x", "overwrite": 1}, nil, "fs.invalid_argument")
	// 父目录符号链接在根内解析
	env.setupDir("realdir")
	env.setupSymlink("realdir", "aliasdir")
	env.ok("rename", map[string]any{"from": "src.txt", "to": "aliasdir/moved.txt"}, nil)
	if env.read("realdir/moved.txt") != "src" {
		t.Fatalf("rename through dir symlink failed")
	}
	// 父目录中的符号链接跑出根
	env.setupSymlink(env.canaryDir, "outdir")
	env.fail("rename", map[string]any{"from": "realdir/moved.txt", "to": "outdir/evil.txt"}, nil, "fs.outside_root")
	// 最终分量是指向根外的链接：移动链接本身是允许的
	env.setupSymlink(env.canaryDir+"/secret.txt", "canlink")
	env.ok("rename", map[string]any{"from": "canlink", "to": "canlink2"}, nil)
	env.assertCanaryIntact()
}

func TestSpecialFilesRejectedForIO(t *testing.T) {
	env := newTestEnv(t)
	if err := syscall.Mkfifo(env.abs("fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	env.fail("read", map[string]any{"path": "fifo"}, nil, "fs.not_supported")
	env.fail("write", map[string]any{"path": "fifo"}, []byte("x"), "fs.not_supported")
	env.fail("download", map[string]any{"path": "fifo"}, nil, "fs.not_supported")
	env.fail("upload", map[string]any{"path": "fifo", "size": 1}, nil, "fs.not_supported")
	env.fail("stat", map[string]any{"path": "fifo/x"}, nil, "fs.not_dir")
	env.ok("stat", map[string]any{"path": "fifo"}, nil)
	env.ok("remove", map[string]any{"path": "fifo"}, nil)
}

func TestPermissionDeniedMapping(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; permission checks are bypassed")
	}
	env := newTestEnv(t)
	env.setupDir("locked")
	env.setupFile("locked/inside.txt", "secret")
	if err := os.Chmod(env.abs("locked"), 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(env.abs("locked"), 0755) })
	env.fail("list", map[string]any{"path": "locked"}, nil, "fs.permission_denied")
	env.fail("stat", map[string]any{"path": "locked/inside.txt"}, nil, "fs.permission_denied")
	env.fail("read", map[string]any{"path": "locked/inside.txt"}, nil, "fs.permission_denied")
	env.fail("write", map[string]any{"path": "locked/inside.txt"}, []byte("x"), "fs.permission_denied")
	env.fail("mkdir", map[string]any{"path": "locked/newdir"}, nil, "fs.permission_denied")
}

func TestReservedPrefixIsHiddenFromAPI(t *testing.T) {
	env := newTestEnv(t)
	env.setupFile(reservedPrefix+"exists.tmp", "hidden")
	defer os.Remove(env.abs(reservedPrefix + "exists.tmp"))
	list := env.ok("list", map[string]any{"path": ""}, nil)
	for _, e := range list["entries"].([]map[string]any) {
		if strings.HasPrefix(e["name"].(string), reservedPrefix) {
			t.Fatalf("reserved temp listed: %v", e)
		}
	}
	env.fail("stat", map[string]any{"path": reservedPrefix + "exists.tmp"}, nil, "fs.invalid_path")
	env.fail("read", map[string]any{"path": reservedPrefix + "exists.tmp"}, nil, "fs.invalid_path")
	env.fail("remove", map[string]any{"path": reservedPrefix + "exists.tmp"}, nil, "fs.invalid_path")
	if env.read(reservedPrefix+"exists.tmp") != "hidden" {
		t.Fatalf("reserved hidden fixture changed")
	}
	// 深层组件中的保留前缀同样拒绝
	env.setupDir("d")
	env.fail("write", map[string]any{"path": "d/" + reservedPrefix + "x"}, []byte("x"), "fs.invalid_path")
}

func TestUnixSocketSpecialFile(t *testing.T) {
	env := newTestEnv(t)
	sockPath := env.abs("sock")
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Skipf("cannot create unix socket: %v", err)
	}
	defer l.Close()
	list := env.ok("list", map[string]any{"path": ""}, nil)
	found := false
	for _, e := range list["entries"].([]map[string]any) {
		if e["name"] == "sock" {
			found = true
			if e["kind"] != "other" {
				t.Fatalf("socket entry = %v", e)
			}
			if _, has := e["size"]; has {
				t.Fatalf("socket entry has size: %v", e)
			}
		}
	}
	if !found {
		t.Fatalf("socket not listed: %v", list["entries"])
	}
	if st := env.ok("stat", map[string]any{"path": "sock"}, nil); st["kind"] != "other" {
		t.Fatalf("stat socket = %v", st)
	}
	env.fail("read", map[string]any{"path": "sock"}, nil, "fs.not_supported")
	env.fail("write", map[string]any{"path": "sock"}, []byte("x"), "fs.not_supported")
	env.fail("download", map[string]any{"path": "sock"}, nil, "fs.not_supported")
	env.fail("upload", map[string]any{"path": "sock", "size": 1}, nil, "fs.not_supported")
	env.ok("remove", map[string]any{"path": "sock"}, nil)
	if env.exists("sock") {
		t.Fatalf("socket entry not removed")
	}
}

func TestWriteAtomicityUnderConcurrentReads(t *testing.T) {
	env := newTestEnv(t)
	const size = 20000
	contentA := bytesRepeat("A", size)
	contentB := bytesRepeat("B", size)
	env.setupFile("atomic.dat", string(contentA))
	const writers = 20
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	// 并发读者：每次 read 必须看到完整的 A 或完整的 B，不能是半写混合。
	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 60; j++ {
				res, err := env.do("read", map[string]any{"path": "atomic.dat"}, nil)
				if err != nil {
					select {
					case errCh <- fmt.Errorf("reader %d: %w", id, err):
					default:
					}
					return
				}
				p := res.Payload
				if len(p) != size {
					select {
					case errCh <- fmt.Errorf("reader %d: short read %d", id, len(p)):
					default:
					}
					return
				}
				if !bytes.Equal(p, contentA) && !bytes.Equal(p, contentB) {
					select {
					case errCh <- fmt.Errorf("reader %d: observed torn write", id):
					default:
					}
					return
				}
			}
		}(r)
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data := contentA
			if i%2 == 1 {
				data = contentB
			}
			if _, err := env.do("write", map[string]any{"path": "atomic.dat"}, data); err != nil {
				select {
				case errCh <- fmt.Errorf("writer %d: %w", i, err):
				default:
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("atomicity error: %v", err)
	}
	final := env.read("atomic.dat")
	if final != string(contentA) && final != string(contentB) {
		t.Fatalf("final content is torn")
	}
	env.assertNoTemps()
}
