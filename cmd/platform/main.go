// Command platform 是平台管理员 CLI：只通过 <runtimeDir>/admin.sock 调用
// 运行中的内核，不直接读写 devices.json，也不提供远程管理 API。
//
// 子命令：pair、devices list [--include-revoked]、devices revoke <deviceId>、
// status（design/security/pairing.md、design/plan/server-implementation.md §4.8），
// 以及本机配置向导 setup 与只读诊断 doctor（不改变“无远程管理 API”的边界）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/skip2/go-qrcode"

	"platform/internal/adminrpc"
)

const usageText = `usage: platform [--runtime-dir DIR] <command>

commands:
  pair [--admin]
  devices list [--include-revoked]
  devices revoke <deviceId>
  devices role <deviceId> admin|operator
  status
  admin <op> [--params JSON]      local AdminService (design/server/admin.md)
  plugins <list|available|install|update|enable|disable|remove|rollback|operation>
                                 plugin manager convenience commands
  console [--plugins]            temporary 127.0.0.1 admin console (Ctrl+C to stop)
  setup [--config PATH] [--workspace DIR] [--port N] [--origin URL]
        [--force] [--non-interactive] [--start-service]
  doctor [--config PATH] [--json] [--strict]

runtime dir: --runtime-dir, $PLATFORM_RUNTIME_DIR, $XDG_RUNTIME_DIR/platform,
             or /run/platform (in that order of precedence).
setup/doctor use the host-local config (~/.config/platform/config.toml, or
PLATFORM_CONFIG/--config); setup is a local wizard and doctor is read-only.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "platform:", err)
		os.Exit(1)
	}
}

// run 解析全局 --runtime-dir 与子命令，并通过 adminrpc.Client 访问运行中的内核。
func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	return runWithInput(ctx, args, getenv, os.Stdin, out)
}

// runWithInput 与 run 相同，但允许测试注入 stdin（setup 交互输入）。
func runWithInput(ctx context.Context, args []string, getenv func(string) string, in io.Reader, out io.Writer) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	if out == nil {
		out = io.Discard
	}
	if in == nil {
		in = strings.NewReader("")
	}

	runtimeDir, rest, err := extractRuntimeDir(args)
	if err != nil {
		return err
	}
	if runtimeDir == "" {
		runtimeDir = defaultRuntimeDir(getenv)
	}
	if len(rest) == 0 {
		return errors.New(strings.TrimSpace(usageText))
	}
	switch rest[0] {
	case "help", "-h", "--help":
		fmt.Fprintln(out, usageText)
		return nil
	case "setup":
		return runSetup(ctx, rest[1:], getenv, in, out)
	case "doctor":
		return runDoctor(ctx, rest[1:], getenv, runtimeDir, out)
	}

	client := adminrpc.NewClient(filepath.Join(runtimeDir, "admin.sock"))
	defer func() { _ = client.Close() }()

	switch rest[0] {
	case "pair":
		return runPair(ctx, client, rest[1:], out)
	case "devices":
		return runDevices(ctx, client, rest[1:], out)
	case "status":
		if len(rest) != 1 {
			return errors.New("usage: platform status")
		}
		return runStatus(ctx, client, out)
	case "admin":
		return runAdminCommand(ctx, client, rest[1:], out)
	case "plugins":
		return runPlugins(ctx, client, rest[1:], out)
	case "console":
		return runConsole(ctx, runtimeDir, rest[1:], out)
	default:
		return fmt.Errorf("unknown command %q\n%s", rest[0], strings.TrimSpace(usageText))
	}
}

// extractRuntimeDir 从参数任意位置取出 --runtime-dir（支持 --runtime-dir=DIR），
// 返回该值及剩余子命令参数。
func extractRuntimeDir(args []string) (string, []string, error) {
	dir := ""
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--runtime-dir" || a == "-runtime-dir":
			if i+1 >= len(args) {
				return "", nil, errors.New("--runtime-dir requires a value")
			}
			i++
			dir = args[i]
			if dir == "" {
				return "", nil, errors.New("--runtime-dir requires a non-empty value")
			}
		case strings.HasPrefix(a, "--runtime-dir=") || strings.HasPrefix(a, "-runtime-dir="):
			_, value, _ := strings.Cut(a, "=")
			if value == "" {
				return "", nil, errors.New("--runtime-dir requires a non-empty value")
			}
			dir = value
		default:
			rest = append(rest, a)
		}
	}
	return dir, rest, nil
}

// defaultRuntimeDir 按优先级选择运行目录：PLATFORM_RUNTIME_DIR >
// $XDG_RUNTIME_DIR/platform > /run/platform。
func defaultRuntimeDir(getenv func(string) string) string {
	if dir := getenv("PLATFORM_RUNTIME_DIR"); dir != "" {
		return dir
	}
	if xdg := getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "platform")
	}
	return "/run/platform"
}

// runPair 生成一次性配对码并打印配对码、入口 URL 与终端二维码。
// 配对码/URL 只输出到管理员控制台；本命令不输出 token。默认目标角色是
// operator；仅本机 --admin 生成 admin 角色的配对码。
func runPair(ctx context.Context, client *adminrpc.Client, args []string, out io.Writer) error {
	admin := false
	for _, a := range args {
		switch a {
		case "--admin":
			admin = true
		default:
			return fmt.Errorf("unknown pair option %q", a)
		}
	}
	var res adminrpc.PairResult
	if admin {
		raw, err := client.AdminCall(ctx, "pair", map[string]any{"role": "admin"})
		if err != nil {
			return fmt.Errorf("pair: %w", err)
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return errors.New("pair: invalid admin response")
		}
	} else {
		var err error
		res, err = client.Pair(ctx)
		if err != nil {
			return fmt.Errorf("pair: %w", err)
		}
	}
	printPairingResult(out, res)
	return nil
}

// printPairingResult 只把配对码/入口 URL/过期时间与二维码写到管理员输出；
// 不写文件、不进入日志，也不输出 token。
func printPairingResult(out io.Writer, res adminrpc.PairResult) {
	fmt.Fprintf(out, "pairing code: %s\n", res.Code)
	if res.Role != "" {
		fmt.Fprintf(out, "role: %s\n", res.Role)
	}
	if res.URL != "" {
		fmt.Fprintf(out, "open: %s\n", res.URL)
	}
	if res.ExpiresAtMs > 0 {
		fmt.Fprintf(out, "expires at: %s\n", formatMillis(res.ExpiresAtMs))
	}
	if res.URL != "" {
		qr, err := qrcode.New(res.URL, qrcode.Medium)
		if err != nil {
			fmt.Fprintf(out, "QR code unavailable: %v\n", err)
			return
		}
		// 仅输出到管理员控制台（stdout）；不写日志。含配对码 URL 只在
		// fragment 中，不会被浏览器请求发送。
		fmt.Fprint(out, qr.ToSmallString(false))
	}
}

// runDevices 处理 devices list / devices revoke / devices role。
func runDevices(ctx context.Context, client *adminrpc.Client, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: platform devices list [--include-revoked] | revoke <deviceId> | role <deviceId> admin|operator")
	}
	switch args[0] {
	case "list":
		includeRevoked := false
		for _, a := range args[1:] {
			switch a {
			case "--include-revoked":
				includeRevoked = true
			default:
				return fmt.Errorf("unknown devices list option %q", a)
			}
		}
		devices, err := client.ListDevices(ctx, includeRevoked)
		if err != nil {
			return fmt.Errorf("devices list: %w", err)
		}
		writeDevices(out, devices)
		return nil
	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: platform devices revoke <deviceId>")
		}
		deviceID := args[1]
		if deviceID == "" || strings.HasPrefix(deviceID, "-") {
			return errors.New("usage: platform devices revoke <deviceId>")
		}
		if err := client.RevokeDevice(ctx, deviceID); err != nil {
			return fmt.Errorf("devices revoke: %w", err)
		}
		fmt.Fprintf(out, "revoked device %s\n", deviceID)
		return nil
	case "role":
		if len(args) != 3 {
			return errors.New("usage: platform devices role <deviceId> admin|operator")
		}
		deviceID, role := args[1], args[2]
		if deviceID == "" || strings.HasPrefix(deviceID, "-") || (role != "admin" && role != "operator") {
			return errors.New("usage: platform devices role <deviceId> admin|operator")
		}
		if _, err := client.AdminCall(ctx, "devices.role", map[string]any{"deviceId": deviceID, "role": role}); err != nil {
			return fmt.Errorf("devices role: %w", err)
		}
		fmt.Fprintf(out, "device %s role: %s\n", deviceID, role)
		return nil
	default:
		return fmt.Errorf("unknown devices subcommand %q", args[0])
	}
}

// runStatus 打印就绪状态、Session、能力与插件健康状态。
func runStatus(ctx context.Context, client *adminrpc.Client, out io.Writer) error {
	st, err := client.Status(ctx)
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	fmt.Fprintf(out, "ready: %t\n", st.Ready)
	if st.SessionID != "" {
		fmt.Fprintf(out, "session: %s\n", st.SessionID)
	}
	if len(st.Capabilities) == 0 {
		fmt.Fprintln(out, "capabilities: (none)")
	} else {
		fmt.Fprintf(out, "capabilities: %s\n", strings.Join(st.Capabilities, ", "))
	}
	if len(st.Plugins) == 0 {
		fmt.Fprintln(out, "plugins: (none)")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PLUGIN\tHEALTHY\tFAILED\tDISABLED\tRESTARTING\tCODE\tCAPABILITIES\tERROR")
	for _, p := range st.Plugins {
		caps := "-"
		if len(p.Capabilities) > 0 {
			caps = strings.Join(p.Capabilities, ",")
		}
		errText := p.Error
		if errText == "" {
			errText = "-"
		}
		code := p.Code
		if code == "" {
			code = "-"
		}
		fmt.Fprintf(tw, "%s\t%t\t%t\t%t\t%t\t%s\t%s\t%s\n",
			p.PluginID, p.Healthy, p.Failed, p.Disabled, p.Restarting, code, caps, errText)
	}
	return tw.Flush()
}

// writeDevices 以表格输出设备记录（含已撤销项时显示撤销时间）。
func writeDevices(out io.Writer, devices []adminrpc.DeviceInfo) {
	if len(devices) == 0 {
		fmt.Fprintln(out, "no devices")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVICE ID\tNAME\tROLE\tCREATED\tLAST SEEN\tREVOKED")
	for _, d := range devices {
		name := d.Name
		if name == "" {
			name = "-"
		}
		role := d.Role
		if role == "" {
			role = "operator"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			d.DeviceID,
			name,
			role,
			formatMaybeMillis(d.CreatedAtMs),
			formatMaybeMillis(d.LastSeenMs),
			formatMaybeMillis(d.RevokedAtMs),
		)
	}
	_ = tw.Flush()
}

func formatMaybeMillis(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return formatMillis(ms)
}

func formatMillis(ms int64) string {
	return time.UnixMilli(ms).Format(time.RFC3339)
}

// runAdminCommand invokes the local transport-neutral AdminService through
// admin.sock. The CLI remains a local root actor; remote platform.admin.v1
// policy (role/remote/local-only) is enforced by the same AdminCall.
func runAdminCommand(ctx context.Context, client *adminrpc.Client, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: platform admin <op> [--params JSON]")
	}
	op := args[0]
	var params any
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--params":
			if i+1 >= len(args) {
				return errors.New("--params requires a JSON value")
			}
			i++
			var v any
			if err := json.Unmarshal([]byte(args[i]), &v); err != nil {
				return errors.New("--params must be valid JSON")
			}
			params = v
		case strings.HasPrefix(args[i], "--params="):
			var v any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(args[i], "--params=")), &v); err != nil {
				return errors.New("--params must be valid JSON")
			}
			params = v
		default:
			return fmt.Errorf("unknown admin option %q", args[i])
		}
	}
	raw, err := client.AdminCall(ctx, op, params)
	if err != nil {
		return fmt.Errorf("admin %s: %w", op, err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return errors.New("admin: invalid response")
	}
	pretty.WriteByte('\n')
	_, _ = out.Write(pretty.Bytes())
	return nil
}
