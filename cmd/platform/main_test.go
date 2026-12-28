package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/internal/adminrpc"
)

// cliTestBackend 是真实 adminrpc.Server 的管理后端替身：只验证 CLI ↔ 真实
// adminrpc.Server/Client 的本地 Unix socket 链路与输出格式，不读写真实设备。
type cliTestBackend struct {
	mu sync.Mutex

	pair    adminrpc.PairResult
	devices []adminrpc.DeviceInfo
	status  adminrpc.Status

	adminCalls []adminCallRecord

	pairCalls    int
	statusCalls  int
	listCalls    int
	listIncludes []bool
	revokedIDs   []string
}

type adminCallRecord struct {
	actor  adminrpc.Actor
	op     string
	params string
}

// AdminCall makes the CLI fake a local AdminCaller; the real kernel implements
// the same optional interface and routes to the same AdminService.
func (b *cliTestBackend) AdminCall(_ context.Context, actor adminrpc.Actor, op string, params json.RawMessage) (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.adminCalls = append(b.adminCalls, adminCallRecord{actor: actor, op: op, params: string(params)})
	switch op {
	case "pair":
		return map[string]any{
			"code": "admin-pair-code", "url": "https://platform.example/#pair=admin-pair-code",
			"expiresAtMs": int64(1700000009000), "role": "admin",
		}, nil
	case "devices.role":
		return map[string]any{"deviceId": "dev-active", "role": "admin"}, nil
	case "workspaces.list":
		return map[string]any{"revision": uint64(3), "workspaces": []any{map[string]any{"workspaceId": "ws-legacy", "label": "Workspace", "state": "available"}}}, nil
	case "plugins.list":
		return map[string]any{"plugins": []any{map[string]any{"pluginId": "dev.example.foo", "source": "plugin-store", "activeVersion": "1.0.0"}}}, nil
	case "plugins.available":
		return map[string]any{"plugins": []any{map[string]any{"repoId": "curated", "pluginId": "dev.example.foo", "versions": []any{map[string]any{"version": "1.0.0"}}}}}, nil
	case "plugins.install", "plugins.update", "plugins.enable", "plugins.disable", "plugins.remove", "plugins.rollback":
		return map[string]any{"operationId": "op-1", "operation": map[string]any{"operationId": "op-1", "state": "running"}}, nil
	case "plugins.operation":
		return map[string]any{"operationId": "op-1", "operation": map[string]any{"operationId": "op-1", "state": "succeeded", "phase": "reconcile"}}, nil
	default:
		return map[string]any{}, nil
	}
}

func (b *cliTestBackend) Pair(context.Context) (adminrpc.PairResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pairCalls++
	return b.pair, nil
}

func (b *cliTestBackend) ListDevices(_ context.Context, includeRevoked bool) ([]adminrpc.DeviceInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listCalls++
	b.listIncludes = append(b.listIncludes, includeRevoked)
	out := make([]adminrpc.DeviceInfo, 0, len(b.devices))
	for _, d := range b.devices {
		if !includeRevoked && d.RevokedAtMs != 0 {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func (b *cliTestBackend) RevokeDevice(_ context.Context, deviceID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revokedIDs = append(b.revokedIDs, deviceID)
	for i := range b.devices {
		if b.devices[i].DeviceID == deviceID && b.devices[i].RevokedAtMs == 0 {
			b.devices[i].RevokedAtMs = 1700000003000
		}
	}
	return nil
}

func (b *cliTestBackend) Status(context.Context) (adminrpc.Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.statusCalls++
	return b.status, nil
}

// startCLIAdminServer 在临时 0700 目录启动真实 adminrpc.Server（Unix socket），
// 返回 <runtimeDir>，并在测试结束时停止服务/清理 socket。
func startCLIAdminServer(t *testing.T, backend adminrpc.Backend) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod runtime dir: %v", err)
	}
	sock := filepath.Join(dir, "admin.sock")
	srv := adminrpc.NewServer(sock, backend)
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := srv.Close(); err != nil {
			t.Errorf("close admin server: %v", err)
		}
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("admin server Run: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("admin server did not stop")
		}
		if _, err := os.Lstat(sock); !os.IsNotExist(err) {
			t.Errorf("admin socket left behind after shutdown: %v", err)
		}
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		if info, err := os.Lstat(sock); err == nil {
			if info.Mode()&os.ModeSocket == 0 {
				t.Fatalf("admin path is not a Unix socket: %v", info.Mode())
			}
			if perm := info.Mode().Perm(); perm == 0o600 {
				break
			}
			// Listener creation and the subsequent chmod are two operations;
			// on slow/emulated hosts the test can observe the short window
			// between them. The runtime directory is 0700, so wait for the
			// security-relevant final mode instead of racing it.
			if time.Now().After(deadline) {
				t.Fatalf("admin socket permissions = %04o, want 0600", info.Mode().Perm())
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin socket %s did not appear", sock)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return dir
}

func emptyGetenv(string) string { return "" }

// TestPlatformCLIAdminChain 走真实 adminrpc Unix socket：status（含插件表）、
// pair（配对码/URL/终端二维码）、devices list/--include-revoked、devices revoke，
// 并验证 PLATFORM_RUNTIME_DIR 的默认 runtime dir 解析。
func TestPlatformCLIAdminChain(t *testing.T) {
	backend := &cliTestBackend{
		pair: adminrpc.PairResult{
			Code:        "pair-code-abc",
			URL:         "https://platform.example/#pair=pair-code-abc",
			ExpiresAtMs: 1700000009000,
		},
		devices: []adminrpc.DeviceInfo{
			{DeviceID: "dev-active", Name: "tablet", CreatedAtMs: 1700000000000, LastSeenMs: 1700000001000},
			{DeviceID: "dev-revoked", Name: "old-phone", CreatedAtMs: 1700000002000, RevokedAtMs: 1700000003000},
		},
		status: adminrpc.Status{
			Ready:        true,
			SessionID:    "s-1",
			Capabilities: []string{"pty.v1", "fs.v1"},
			Plugins: []adminrpc.PluginStatus{
				{PluginID: "pty", Healthy: true, Capabilities: []string{"pty.v1"}},
				{PluginID: "fs", Healthy: true, Capabilities: []string{"fs.v1"}},
			},
		},
	}
	runtimeDir := startCLIAdminServer(t, backend)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	runCLI := func(args ...string) (string, error) {
		t.Helper()
		full := append([]string{"--runtime-dir", runtimeDir}, args...)
		var out bytes.Buffer
		err := run(ctx, full, emptyGetenv, &out)
		return out.String(), err
	}

	// status：就绪、Session、能力与插件健康表。
	out, err := runCLI("status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, want := range []string{
		"ready: true\n",
		"session: s-1\n",
		"capabilities: pty.v1, fs.v1\n",
		"PLUGIN",
		"pty",
		"fs",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}

	// pair：code、含 fragment 的入口 URL、可读的终端二维码结构。失败信息
	// 只给检查项与输出长度，不把配对码/URL/二维码原文写进测试日志。
	out, err = runCLI("pair")
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	for _, check := range []struct {
		name string
		want string
	}{
		{"pairing code line", "pairing code: pair-code-abc\n"},
		{"open URL line", "open: https://platform.example/#pair=pair-code-abc\n"},
		{"expires line", "expires at: "},
	} {
		if !strings.Contains(out, check.want) {
			t.Fatalf("pair output missing %s (output length=%d)", check.name, len(out))
		}
	}
	// 二维码只断言“非空、位于 URL/时间行之后且包含半块字符结构”；不校验具体像素。
	qrStart := strings.Index(out, "expires at: ")
	if qrStart < 0 {
		t.Fatalf("pair output missing expires line (output length=%d)", len(out))
	}
	qrTail := out[qrStart:]
	if !strings.Contains(qrTail, "█") || strings.Count(qrTail, "\n") < 5 {
		t.Fatalf("pair output has no readable QR structure after metadata (tail length=%d)", len(qrTail))
	}
	if strings.Contains(out, "token") {
		t.Fatalf("pair output unexpectedly mentions token (output length=%d)", len(out))
	}

	// devices list：默认只列活跃设备。
	out, err = runCLI("devices", "list")
	if err != nil {
		t.Fatalf("devices list: %v", err)
	}
	if !strings.Contains(out, "DEVICE ID") || !strings.Contains(out, "dev-active") || !strings.Contains(out, "tablet") {
		t.Fatalf("devices list output missing active device:\n%s", out)
	}
	if strings.Contains(out, "dev-revoked") {
		t.Fatalf("devices list without --include-revoked included revoked device:\n%s", out)
	}

	// devices list --include-revoked：同时列出已撤销记录及其撤销时间。
	out, err = runCLI("devices", "list", "--include-revoked")
	if err != nil {
		t.Fatalf("devices list --include-revoked: %v", err)
	}
	if !strings.Contains(out, "dev-revoked") || !strings.Contains(out, "old-phone") {
		t.Fatalf("devices list --include-revoked missing revoked device:\n%s", out)
	}

	// devices revoke：经本地管理通道生效，随后默认列表不再出现该设备。
	out, err = runCLI("devices", "revoke", "dev-active")
	if err != nil {
		t.Fatalf("devices revoke: %v", err)
	}
	if !strings.Contains(out, "revoked device dev-active") {
		t.Fatalf("devices revoke output = %q", out)
	}
	out, err = runCLI("devices", "list")
	if err != nil {
		t.Fatalf("devices list after revoke: %v", err)
	}
	if strings.Contains(out, "dev-active") {
		t.Fatalf("devices list after revoke still contains dev-active:\n%s", out)
	}
	out, err = runCLI("devices", "list", "--include-revoked")
	if err != nil {
		t.Fatalf("devices list --include-revoked after revoke: %v", err)
	}
	if !strings.Contains(out, "dev-active") || !strings.Contains(out, "dev-revoked") {
		t.Fatalf("devices list --include-revoked after revoke missing a device:\n%s", out)
	}

	backend.mu.Lock()
	pairCalls := backend.pairCalls
	statusCalls := backend.statusCalls
	revokedIDs := append([]string(nil), backend.revokedIDs...)
	listIncludes := append([]bool(nil), backend.listIncludes...)
	backend.mu.Unlock()
	if pairCalls != 1 {
		t.Fatalf("backend Pair calls = %d, want 1", pairCalls)
	}
	if statusCalls != 1 {
		t.Fatalf("backend Status calls = %d, want 1", statusCalls)
	}
	if len(revokedIDs) != 1 || revokedIDs[0] != "dev-active" {
		t.Fatalf("backend revoked IDs = %v, want [dev-active]", revokedIDs)
	}
	if len(listIncludes) != 4 || listIncludes[0] || !listIncludes[1] || listIncludes[2] || !listIncludes[3] {
		t.Fatalf("backend devices.list includeRevoked history = %v, want [false true false true]", listIncludes)
	}

	// 不传 --runtime-dir 时从 PLATFORM_RUNTIME_DIR 解析默认目录。
	var envOut bytes.Buffer
	env := func(key string) string {
		if key == "PLATFORM_RUNTIME_DIR" {
			return runtimeDir
		}
		return ""
	}
	if err := run(ctx, []string{"status"}, env, &envOut); err != nil {
		t.Fatalf("status via PLATFORM_RUNTIME_DIR: %v", err)
	}
	if !strings.Contains(envOut.String(), "ready: true") {
		t.Fatalf("status via PLATFORM_RUNTIME_DIR output = %q", envOut.String())
	}
}

func TestPlatformCLIAdminCommandsAndRoles(t *testing.T) {
	backend := &cliTestBackend{}
	runtimeDir := startCLIAdminServer(t, backend)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCLI := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := run(ctx, append([]string{"--runtime-dir", runtimeDir}, args...), emptyGetenv, &out)
		return out.String(), err
	}

	out, err := runCLI("pair", "--admin")
	if err != nil {
		t.Fatalf("pair --admin: %v", err)
	}
	if !strings.Contains(out, "admin-pair-code") || !strings.Contains(out, "role: admin") {
		t.Fatalf("pair --admin output = %q", out)
	}
	out, err = runCLI("devices", "role", "dev-active", "admin")
	if err != nil {
		t.Fatalf("devices role: %v", err)
	}
	if !strings.Contains(out, "device dev-active role: admin") {
		t.Fatalf("devices role output = %q", out)
	}
	out, err = runCLI("admin", "workspaces.list", "--params", `{"pluginId":"fs"}`)
	if err != nil {
		t.Fatalf("admin workspaces.list: %v", err)
	}
	if !strings.Contains(out, "ws-legacy") || !strings.Contains(out, `"revision": 3`) {
		t.Fatalf("admin output = %q", out)
	}
	if _, err := runCLI("admin", "status.get", "--params", "not-json"); err == nil {
		t.Fatal("admin invalid params accepted")
	}

	backend.mu.Lock()
	calls := append([]adminCallRecord(nil), backend.adminCalls...)
	backend.mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("admin calls = %+v", calls)
	}
	if calls[0].op != "pair" || calls[1].op != "devices.role" || calls[2].op != "workspaces.list" {
		t.Fatalf("admin op order = %+v", calls)
	}
	for _, call := range calls {
		if call.actor.Remote || call.actor.Source != "local" {
			t.Fatalf("CLI actor = %+v, want local", call.actor)
		}
	}
	if calls[2].params != `{"pluginId":"fs"}` {
		t.Fatalf("admin params = %q", calls[2].params)
	}
}

// TestPlatformCLIAdminServiceUnavailable 验证服务未启动时 CLI 明确报错，不伪装成功。
func TestPlatformCLIAdminServiceUnavailable(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatalf("chmod runtime dir: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := run(ctx, []string{"--runtime-dir", runtimeDir, "status"}, emptyGetenv, &out)
	if err == nil {
		t.Fatalf("status without admin service succeeded; output=%q", out.String())
	}
	if !strings.Contains(err.Error(), "unavailable") || !strings.Contains(err.Error(), "admin service is not running") {
		t.Fatalf("error = %v, want unavailable/admin service is not running", err)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty on failed status", out.String())
	}
}

func TestPlatformCLIPluginConvenienceCommands(t *testing.T) {
	backend := &cliTestBackend{}
	runtimeDir := startCLIAdminServer(t, backend)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCLI := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := run(ctx, append([]string{"--runtime-dir", runtimeDir}, args...), emptyGetenv, &out)
		return out.String(), err
	}

	out, err := runCLI("plugins", "list")
	if err != nil || !strings.Contains(out, `"dev.example.foo"`) {
		t.Fatalf("plugins list = %q, %v", out, err)
	}
	out, err = runCLI("plugins", "available", "--repo", "curated")
	if err != nil || !strings.Contains(out, `"versions"`) {
		t.Fatalf("plugins available = %q, %v", out, err)
	}
	out, err = runCLI("plugins", "install", "dev.example.foo", "--repo", "curated", "--version", "1.0.0", "--wait")
	if err != nil || !strings.Contains(out, `"state": "succeeded"`) {
		t.Fatalf("plugins install --wait = %q, %v", out, err)
	}
	out, err = runCLI("plugins", "disable", "dev.example.foo")
	if err != nil || !strings.Contains(out, `"operationId": "op-1"`) {
		t.Fatalf("plugins disable = %q, %v", out, err)
	}
	if _, err := runCLI("plugins", "install", "dev.example.foo"); err == nil {
		t.Fatal("plugins install without repo/version accepted")
	}

	backend.mu.Lock()
	calls := append([]adminCallRecord(nil), backend.adminCalls...)
	backend.mu.Unlock()
	wantOps := []string{"plugins.list", "plugins.available", "plugins.install", "plugins.operation", "plugins.disable"}
	if len(calls) != len(wantOps) {
		t.Fatalf("plugin admin calls = %+v", calls)
	}
	for i, want := range wantOps {
		if calls[i].op != want {
			t.Fatalf("call %d op = %q, want %q", i, calls[i].op, want)
		}
	}
	if !strings.Contains(calls[2].params, `"enable"`) && !strings.Contains(calls[2].params, `"repoId"`) {
		t.Fatalf("install params = %q", calls[2].params)
	}
}

func TestPlatformCLIConsoleStartsLoopbackAndStops(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--runtime-dir", runtimeDir, "console"}, emptyGetenv, &out)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("console: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("console did not stop after context cancellation")
	}
	text := out.String()
	if !strings.Contains(text, "console URL: http://127.0.0.1:") || !strings.Contains(text, "#token=") {
		t.Fatalf("console output = %q", text)
	}
}

func TestPlatformCLIConsolePluginsFlag(t *testing.T) {
	runtimeDir := t.TempDir()
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--runtime-dir", runtimeDir, "console", "--plugins"}, emptyGetenv, &out)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("console --plugins: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("console --plugins did not stop after context cancellation")
	}
	text := out.String()
	if !strings.Contains(text, "#token=") || !strings.Contains(text, "&section=plugins") {
		t.Fatalf("console --plugins output missing section fragment: %q", text)
	}
	if !strings.Contains(text, "initial section: plugins") {
		t.Fatalf("console --plugins output missing initial section: %q", text)
	}
}

func TestPlatformCLIConsolePluginsFalseAndUnknownFlag(t *testing.T) {
	runtimeDir := t.TempDir()
	var out bytes.Buffer
	if err := run(context.Background(), []string{"--runtime-dir", runtimeDir, "console", "--bogus"}, emptyGetenv, &out); err == nil {
		t.Fatal("console accepted unknown flag")
	}
	if err := run(context.Background(), []string{"--runtime-dir", runtimeDir, "console", "extra"}, emptyGetenv, &out); err == nil {
		t.Fatal("console accepted positional argument")
	}
	// --plugins=false keeps the original bootstrap URL shape (no section).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--runtime-dir", runtimeDir, "console", "--plugins=false"}, emptyGetenv, &out)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("console --plugins=false: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("console --plugins=false did not stop")
	}
	if strings.Contains(out.String(), "section=plugins") {
		t.Fatalf("console --plugins=false unexpectedly added section: %q", out.String())
	}
}
