// Command platformd 是平台服务端进程：配置 → 状态目录锁 → 默认 Session →
// auth/instance/stream/pluginhost/hostapi/kernel/httpapi/adminrpc 装配 →
// 启动插件/HTTP/管理入口、等待信号、按顺序优雅关闭并释放状态目录锁。
//
// 真实装配顺序为：配置 → 状态目录锁 → 默认 Session 与 devices 一致性 →
// auth/instance/stream/pluginhost/hostapi/kernel/httpapi/adminrpc → 启动插件、
// HTTP/WS 与管理入口；收到信号后按顺序优雅关闭并释放状态目录锁。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"platform/internal/adminrpc"
	"platform/internal/auditlog"
	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/dshremote"
	"platform/internal/hostapi"
	"platform/internal/httpapi"
	"platform/internal/instance"
	"platform/internal/kernel"
	"platform/internal/pluginhost"
	"platform/internal/pluginsettings"
	"platform/internal/store"
	"platform/internal/stream"
	"platform/internal/traffic"
	"platform/internal/webapp"
	"platform/internal/webtask"
	"platform/internal/workspace"
)

// main 只负责进程边界：解析退出码、在 stderr 报告最终错误。
// 具体装配和生命周期在 run 中，便于测试与后续替换。
func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stderr); err != nil {
		slog.Error("platformd exited with error", "error", err)
		os.Exit(1)
	}
}

// run 是 platformd 的组合根。
func run(ctx context.Context, args []string, getenv func(string) string, logOut io.Writer) (err error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if logOut == nil {
		logOut = io.Discard
	}

	configPath, err := parseConfigPath(args, getenv)
	if err != nil {
		return err
	}
	cfg, settingsStore, err := loadConfigWithPluginSettings(configPath, getenv)
	if err != nil {
		return err
	}
	logger, err := newLogger(cfg.LogLevel, logOut)
	if err != nil {
		return err
	}
	// 下层（kernel 等）使用 slog.Default；统一到配置的级别与输出。
	slog.SetDefault(logger)

	// 部署默认：配置未给 web.dir 时，从发布集推导 <release>/web（或同目录
	// web/）。找不到就保持为空，由 httpapi 返回明确的 503 并在下面记录诊断；
	// 这里不猜测其他路径，也不放宽任何监听/来源校验。
	if cfg.WebDir == "" {
		if exe, exeErr := os.Executable(); exeErr != nil {
			logger.Warn("web.dir is empty and the executable path is unavailable; PWA static files will be unavailable", "error", exeErr)
		} else if dir, ok := defaultWebDir(exe); ok {
			cfg.WebDir = dir
			logger.Info("using release web directory for static PWA files", "webDir", dir)
		} else {
			logger.Warn("web.dir is empty and no readable release web directory was found next to the executable; PWA static files will be unavailable (set web.dir to enable them)")
		}
	}

	// 取消/信号：收到 SIGINT/SIGTERM 或父 context 取消时进入关闭流程。
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 1. 状态目录：单实例排他锁。关闭顺序的最后释放（defer 后进先出）。
	st := store.New(cfg.StateDir, cfg.RuntimeDir)
	if err := st.Lock(); err != nil {
		return fmt.Errorf("lock state directory: %w", err)
	}
	defer func() {
		// 关闭顺序的最后一步：释放状态目录锁，再关闭 store。
		if uerr := st.Unlock(); uerr != nil {
			if err == nil {
				err = fmt.Errorf("release state lock: %w", uerr)
			} else {
				logger.Warn("release state lock failed after earlier error", "error", uerr)
			}
		}
		if cerr := st.Close(); cerr != nil {
			if err == nil {
				err = fmt.Errorf("close store: %w", cerr)
			} else {
				logger.Warn("close store failed after earlier error", "error", cerr)
			}
		}
	}()

	// 2–3. 状态目录锁下完成 P0→P1 state v2 迁移、workspace registry 种子/
	// 加载、默认 Session 与 devices 一致性检查（bootstrap.go）。任何损坏、
	// 未知版本或不一致组合都拒绝启动并保留现场。
	boot, err := bootstrapState(ctx, cfg, st, logger)
	if err != nil {
		return fmt.Errorf("bootstrap state: %w", err)
	}
	sessions, sess, workspaces := boot.sessions, boot.sess, boot.workspaces
	logger.Info("default session ready", "sessionId", sess.ID)

	// 4. 认证、实例、流、插件宿主与 Host API。
	authManager := auth.NewManager(st, nil)
	if err := authManager.Init(ctx); err != nil {
		return fmt.Errorf("load devices: %w", err)
	}
	instances := instance.NewManager()
	streams := stream.NewManager(stream.Options{
		WindowBytes:       cfg.Limits.StreamWindow,
		RetentionBytes:    cfg.Limits.RetainBytes,
		NoAttachRetention: cfg.Limits.NoAttachRetention,
		MaxStreams:        cfg.Limits.MaxStreams,
		MaxTotalBytes:     int64(cfg.Limits.MaxStreamBytes),
		ProtocolLimits:    cfg.ProtocolLimits(),
	})
	// hostapi 依赖 session/stream/instance；pluginhost 的 HostAPI 接口由它实现。
	hostAPI := hostapi.NewServer(sessions, streams, instances)
	hostAPI.SetWorkspaces(workspaces)
	// code-server's workspace defaults to the Workspace Registry default root;
	// its data/extensions dirs default under the platform state dir. Resolve
	// those paths into the managed builtin spec before pluginhost starts.
	configureCodeServerPlugin(cfg, workspaces, logger)

	// 内置插件的能力归属：插件只能为自身声明的 capability 注册实例/打开流。
	pluginCapabilities := make(map[string]string, len(cfg.Plugins))
	for pluginID, spec := range cfg.Plugins {
		if spec.Capability != "" {
			pluginCapabilities[pluginID] = spec.Capability
		}
	}
	hostAPI.SetCapabilities(pluginCapabilities)
	plugins := pluginhost.NewManager(cfg, hostAPI, logger)
	// P1f dynamic capability ownership (builtin + external multi-cap plugins).
	hostAPI.SetCapabilityResolver(plugins.Provides)
	// 数据面接线：client→server 应用器与流关闭通知都指向插件宿主。
	streams.SetApplier(plugins)
	// 如需为插件准备数据目录，使用 store.PreparePluginDir（每次启动清空）。
	// 插件崩溃/不可用时由 kernel 清理实例与流。
	if preparer, ok := any(plugins).(interface {
		SetDataDirPreparer(func(pluginID string) (string, error))
	}); ok {
		preparer.SetDataDirPreparer(st.PreparePluginDir)
	}

	// Traffic counters count HTTP/WS payload bytes at platformd's loopback
	// listeners (post-Tailscale, no TLS overhead) and never inspect payloads.
	trafficRegistry := traffic.NewRegistry()
	go trafficRegistry.Run(ctx, logger, traffic.DefaultInterval)

	// 4b. Wave 4 A2 multi-app Web gateway. Each configured app binding has its
	// own origin/listener; plugins (DSH, code-server) register their loopback
	// auth proxy asynchronously through host.webapp.register. Listeners bind
	// before pluginhost starts; webapp.v1 ships only after an app registers.
	var webappMgr *webapp.Manager
	var dshRemote *dshremote.Service
	webappBindings := buildWebappBindings(cfg)
	webappCleaned := false
	cleanupWebapp := func() {
		if webappCleaned {
			return
		}
		webappCleaned = true
		cctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(cfg))
		defer cancel()
		if dshRemote != nil {
			dshRemote.Close()
			dshRemote = nil
		}
		if webappMgr != nil {
			_ = webappMgr.Shutdown(cctx)
		}
	}
	defer cleanupWebapp()
	if cfg.WebAppsEnabled {
		mgr, werr := webapp.NewManager(webapp.ManagerOptions{
			PWAOrigin: cfg.PWAOrigin,
			Bindings:  webappBindings,
			Logger:    logger,
			WrapListener: func(appID string, ln net.Listener) net.Listener {
				return trafficRegistry.WrapListener("webapp_"+appID, ln)
			},
		})
		if werr != nil {
			cleanupWebapp()
			return fmt.Errorf("init webapp manager: %w", werr)
		}
		webappMgr = mgr
		if serr := mgr.Start(ctx); serr != nil {
			cleanupWebapp()
			return fmt.Errorf("start webapp gateway: %w", serr)
		}
		hostAPI.SetWebAppRegistrar(webappRegistrar{mgr: mgr})
		dshRemote = dshremote.NewService(dshremote.ServiceOptions{
			Resolve: func(appID string) (string, string, bool) {
				return mgr.LookupApp(appID)
			},
			Observe: mgr.SetAppObserver,
			Logger:  logger,
		})
	}

	// Wave 12 audit log: bounded JSONL persistence for mutating management
	// operations, opened fail-closed alongside the other state files. It is
	// closed after kernel shutdown so no admin call can append after close.
	auditLog, aerr := auditlog.Open(filepath.Join(cfg.StateDir, "audit.jsonl"), auditlog.Options{Logger: logger})
	if aerr != nil {
		return fmt.Errorf("open audit log: %w", aerr)
	}
	auditClosed := false
	closeAudit := func() error {
		if auditClosed {
			return nil
		}
		auditClosed = true
		return auditLog.Close()
	}
	defer func() {
		if auditClosed {
			return
		}
		if cerr := closeAudit(); cerr != nil {
			logger.Warn("close audit log after startup failure failed", "error", cerr)
		}
	}()

	// Wave 9 core webtask service: probe/download directly, with background
	// jobs writing through workspace os.Root. It is independent of plugins.
	// Wave 12 persists job metadata under <stateDir>/webtask/jobs.json; a
	// malformed or unreadable jobs file fails startup closed.
	webTaskSvc, werr := webtask.New(webtask.Options{
		Workspaces: workspaces,
		Logger:     logger,
		JobsPath:   filepath.Join(cfg.StateDir, "webtask", "jobs.json"),
	})
	if werr != nil {
		return fmt.Errorf("init webtask service: %w", werr)
	}
	webTaskShutdownDone := false
	shutdownWebTask := func(shutdownCtx context.Context) error {
		if webTaskShutdownDone {
			return nil
		}
		webTaskShutdownDone = true
		return webTaskSvc.Shutdown(shutdownCtx)
	}
	// Startup failures before the explicit shutdown path must still cancel
	// webtask jobs and wait for their temporary-file cleanup.
	defer func() {
		if webTaskShutdownDone {
			return
		}
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(cfg))
		defer cancel()
		if serr := shutdownWebTask(sctx); serr != nil {
			logger.Warn("webtask cleanup after startup failure reported errors", "error", serr)
		}
	}()

	// 5. 内核同时作为 httpapi.Core 与 adminrpc.Backend。
	k := kernel.New(kernel.Deps{
		Cfg:        cfg,
		Session:    sessions,
		Auth:       authManager,
		Audit:      auditLog,
		Instances:  instances,
		Streams:    streams,
		Plugins:    plugins,
		Workspaces: workspaces,
		WebApps:    webappKernelDeps(webappMgr),
		DSHRemote:  dshremoteKernelDeps(dshRemote),
		WebTask:    webTaskSvc,
		// Wave 17: owner/local plugin settings overlay. Nil when no usable
		// state dir exists; config validation fails startup in that case.
		PluginSettings: pluginSettingsKernelDeps(settingsStore),
	})

	if hooksSetter, ok := any(plugins).(interface {
		SetHooks(pluginhost.Hooks)
	}); ok {
		hooksSetter.SetHooks(pluginhost.Hooks{OnPluginDown: k.HandlePluginDown})
	}
	// Runtime workspace mutations (AdminService) publish the new registry
	// snapshot to HostAPI and reload fs/pty when permission/root state changes.
	// Reload failures are reported to the admin caller as warnings; the affected
	// plugin is left in the normal supervised state, never silently using old
	// roots/scopes.
	restarter, _ := any(plugins).(interface {
		RestartPlugin(context.Context, string) error
	})
	k.SetWorkspaceChangeHook(func(reg *workspace.Registry, reload bool) kernel.WorkspaceChangeResult {
		if hostAPI != nil {
			hostAPI.SetWorkspaces(reg)
		}
		result := kernel.WorkspaceChangeResult{}
		if !reload {
			return result
		}
		if restarter == nil {
			result.Warnings = append(result.Warnings, "plugin reload is unavailable; restart the service to apply workspace changes to plugins")
			return result
		}
		for _, pluginID := range []string{"fs", "pty"} {
			rctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			err := restarter.RestartPlugin(rctx, pluginID)
			cancel()
			if err != nil {
				result.Warnings = append(result.Warnings, "plugin "+pluginID+" reload failed; restart may be required")
				continue
			}
			result.Reloaded = append(result.Reloaded, pluginID)
		}
		return result
	})
	if notifier, ok := any(plugins).(stream.Notifier); ok {
		streams.SetNotifier(notifier)
	}

	// P1f plugin manager: load/validate <stateDir>/plugin-store before serving;
	// corrupt/missing active packages fail startup closed. Enabled external
	// plugins are reconciled after the builtin plugin host starts.
	pluginManager, err := newPluginManager(cfg, plugins)
	if err != nil {
		return fmt.Errorf("init plugin manager: %w", err)
	}
	if err := pluginManager.Init(ctx); err != nil {
		return fmt.Errorf("load plugin store: %w", err)
	}
	k.SetPluginManager(pluginManager)

	// 6. 客户端 HTTP/WS 入口与管理 socket 服务。
	var frameSources []string
	if cfg.WebAppsEnabled {
		for _, b := range webappBindings {
			frameSources = append(frameSources, b.Origin)
		}
	}
	httpAPI := httpapi.New(httpapi.Options{
		PWAOrigin:          cfg.PWAOrigin,
		StaticDir:          cfg.WebDir,
		Auth:               authManager,
		Core:               k,
		ExtensionResources: pluginManager,
		FrameSources:       frameSources,
	})
	adminSocket := filepath.Join(cfg.RuntimeDir, "admin.sock")
	adminSrv := adminrpc.NewServer(adminSocket, k)

	// 从这里开始若中途失败，需要用 kernel.Shutdown 把可能已启动的插件、
	// 流与连接收尾（PluginHost.Start 可能在启动部分插件后失败）。
	shutdownDone := false
	defer func() {
		if shutdownDone {
			return
		}
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(cfg))
		defer cancel()
		if serr := k.Shutdown(sctx); serr != nil {
			logger.Warn("kernel cleanup after startup failure reported errors", "error", serr)
		}
	}()

	// 6. 启动插件宿主（等待握手的真实逻辑在 pluginhost 内）。
	//
	// 注意：设计约定单个内置插件握手/版本不符时应禁用该插件而服务端继续
	// 启动；这一点由 PluginHost.Start 的语义承担。若 Start 返回错误，这里
	// 视为装配级失败并按关闭顺序收尾。
	// Managed builtin state (plugin-store/builtin-state.json) is authoritative
	// for builtins that allow plugin-center enable/disable. Apply it before
	// Start so a persisted disabled DSH is not launched. Missing state means
	// the managed default (enabled).
	for id, enabled := range pluginManager.ManagedBuiltinStates() {
		if err := plugins.SetBuiltinEnabled(ctx, id, enabled); err != nil {
			logger.Warn("managed builtin state could not be applied", "pluginId", id, "enabled", enabled, "error", err)
		}
	}
	if err := plugins.Start(ctx); err != nil {
		return fmt.Errorf("start plugin host: %w", err)
	}
	if specs := pluginManager.SpecsForEnabled(); len(specs) > 0 {
		// External startup failure must not block builtin capabilities; the
		// catalog remains enabled and admin status/list shows the failed state.
		if rerr := (pluginManagerRuntime{host: plugins}).Reconcile(ctx, specs); rerr != nil {
			logger.Warn("external plugins failed to start; built-in capabilities remain available", "error", rerr)
		}
	}

	// 7. 打开只监听回环地址的 HTTP/WS 入口。
	addr := net.JoinHostPort(cfg.ListenAddr, strconv.Itoa(cfg.ListenPort))
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           httpAPI.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	ln = trafficRegistry.WrapListener("api", ln)
	httpErr := make(chan error, 1)
	go func() {
		httpErr <- httpSrv.Serve(ln)
	}()
	logger.Info("http endpoint listening", "addr", ln.Addr().String())

	// 8. 启动管理 socket（本地 0600，同 UID；不提供远程管理 API）。
	adminErr := make(chan error, 1)
	go func() {
		adminErr <- adminSrv.Run(ctx)
	}()

	// 9. 等待信号或任一服务退出。
	var runErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown requested")
	case serr := <-httpErr:
		if serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			runErr = fmt.Errorf("http server: %w", serr)
		}
	case aerr := <-adminErr:
		if aerr != nil {
			runErr = fmt.Errorf("admin server: %w", aerr)
		}
	}

	// 10. 关闭顺序：
	//   停止接受新连接并关闭 HTTP 入口 → 停止管理 socket →
	//   关闭活跃连接 / 停止插件宿主 / 清理流与实例 → 释放状态目录锁（defer）。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(cfg))
	defer cancel()

	var shutdownErr error
	// Wave 4 close order: stop semantic DSH probes/clients, then close the
	// app-origin gateways/revoke sessions, before kernel/plugins and the main
	// HTTP entry cleanup.
	if dshRemote != nil {
		dshRemote.Close()
		dshRemote = nil
	}
	if webappMgr != nil {
		if cerr := webappMgr.Shutdown(shutdownCtx); cerr != nil {
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("webapp gateway shutdown: %w", cerr))
		}
	}
	webappCleaned = true
	if cerr := httpSrv.Close(); cerr != nil && !errors.Is(cerr, http.ErrServerClosed) {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("close http server: %w", cerr))
	}
	if cerr := adminSrv.Close(); cerr != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("close admin server: %w", cerr))
	}
	// Stop plugin manager operations before the plugin host; Close cancels
	// in-flight downloads/reconciles without auto-replaying them.
	if cerr := pluginManager.Close(shutdownCtx); cerr != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("plugin manager shutdown: %w", cerr))
	}
	// k.Shutdown 关闭活跃 WebSocket 连接、停止插件宿主、释放实例与流。
	if cerr := k.Shutdown(shutdownCtx); cerr != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("kernel shutdown: %w", cerr))
	}
	// Cancel any webtask download jobs and wait for temp cleanup. Kernel
	// shutdown above closes client connections, so no new job can start.
	if werr := shutdownWebTask(shutdownCtx); werr != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("webtask shutdown: %w", werr))
	}
	if cerr := closeAudit(); cerr != nil {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("close audit log: %w", cerr))
	}
	shutdownDone = true

	if runErr != nil {
		return errors.Join(runErr, shutdownErr)
	}
	return shutdownErr
}

// loadConfigWithPluginSettings implements the Wave 17 startup order:
// config.Load → open/apply the stateDir overlay → cfg.Validate. The overlay
// path is derived only from an absolute state.dir; if state.dir is empty or
// relative, Validate reports it and no file outside a valid state dir is read.
func loadConfigWithPluginSettings(configPath string, getenv func(string) string) (*config.Config, *pluginsettings.Store, error) {
	cfg, err := config.Load(configPath, getenv)
	if err != nil {
		return nil, nil, fmt.Errorf("load config: %w", err)
	}
	var settingsStore *pluginsettings.Store
	if cfg.StateDir != "" && filepath.IsAbs(cfg.StateDir) {
		settingsStore, err = pluginsettings.Open(filepath.Join(cfg.StateDir, "plugin-settings.json"), cfg)
		if err != nil {
			return nil, nil, fmt.Errorf("load plugin settings: %w", err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("validate config: %w", err)
	}
	return cfg, settingsStore, nil
}

// pluginSettingsKernelDeps keeps a nil store out of the kernel interface so
// the admin ops report unavailable instead of a typed-nil store.
func pluginSettingsKernelDeps(store *pluginsettings.Store) kernel.PluginSettings {
	if store == nil {
		return nil
	}
	return store
}

// parseConfigPath 解析 --config，并在未指定时读取 PLATFORM_CONFIG。
// 优先级：单次 CLI 参数 > 环境变量 > 配置加载器默认值（传空路径）。
func parseConfigPath(args []string, getenv func(string) string) (string, error) {
	fs := flag.NewFlagSet("platformd", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configFlag := fs.String("config", "", "path to the TOML config file (default: $PLATFORM_CONFIG)")
	if err := fs.Parse(args); err != nil {
		return "", fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() != 0 {
		return "", fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	path := *configFlag
	if path == "" {
		path = getenv("PLATFORM_CONFIG")
	}
	return path, nil
}

// newLogger 按 log.level 构造结构化日志器；不在此处记录凭据/payload。
func newLogger(levelName string, out io.Writer) (*slog.Logger, error) {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelName)) {
	case "", "info":
		level = slog.LevelInfo
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return nil, fmt.Errorf("invalid log.level %q", levelName)
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})), nil
}

// webappKernelDeps returns nil when no webapp service was started, preserving
// P0/P1 kernel behavior.
func webappKernelDeps(mgr *webapp.Manager) kernel.WebApps {
	if mgr == nil {
		return nil
	}
	return webappKernelAdapter{mgr: mgr}
}

// shutdownTimeout 为插件优雅退出等关闭步骤留出时间窗口。
func shutdownTimeout(cfg *config.Config) time.Duration {
	const floor = 10 * time.Second
	if cfg != nil && cfg.Timeouts.PluginShutdown > 0 {
		if d := cfg.Timeouts.PluginShutdown * 2; d > floor {
			return d
		}
	}
	return floor
}
