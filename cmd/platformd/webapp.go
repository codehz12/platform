package main

import (
	"context"
	"log/slog"
	"path/filepath"

	"platform/internal/codeserver"
	"platform/internal/config"
	"platform/internal/pluginhost"
	"platform/internal/webapp"
	"platform/internal/workspace"
)

// webappRegistrar adapts hostapi's plugin identity + metadata to the generic
// webapp registry. No credential or application cookie crosses this boundary.
type webappRegistrar struct {
	mgr *webapp.Manager
}

func (r webappRegistrar) RegisterApp(pluginID string, reg pluginhost.WebAppRegistration) error {
	if r.mgr == nil {
		return nil
	}
	return r.mgr.RegisterApp(pluginID, webapp.AppRegistration{
		AppID: reg.AppID, Name: reg.Name, PluginID: pluginID, UpstreamURL: reg.UpstreamURL,
	})
}

func (r webappRegistrar) UnregisterApp(pluginID, appID string) error {
	if r.mgr == nil {
		return nil
	}
	return r.mgr.UnregisterApp(pluginID, appID)
}

func (r webappRegistrar) UnregisterPlugin(pluginID string) error {
	if r.mgr == nil {
		return nil
	}
	r.mgr.UnregisterPlugin(pluginID)
	return nil
}

// webappKernelAdapter adapts the typed webapp.Service operations to the narrow
// kernel.WebApps interface (result as any), keeping HTTP/DSH details out of
// the kernel.
type webappKernelAdapter struct {
	mgr *webapp.Manager
}

func (a webappKernelAdapter) Ready() bool { return a.mgr != nil && a.mgr.Ready() }

func (a webappKernelAdapter) List(deviceID string) (any, error) {
	return a.mgr.List(deviceID)
}

func (a webappKernelAdapter) Open(deviceID, appID string) (any, error) {
	return a.mgr.Open(deviceID, appID)
}

func (a webappKernelAdapter) Renew(deviceID, viewID string) (any, error) {
	return a.mgr.Renew(deviceID, viewID)
}

func (a webappKernelAdapter) Close(deviceID, viewID string) (any, error) {
	return a.mgr.Close(deviceID, viewID)
}

func (a webappKernelAdapter) RevokeDevice(deviceID string) { a.mgr.RevokeDevice(deviceID) }

// buildWebappBindings derives platform-owned origin/listener bindings from
// [webapps] (DSH legacy) and [code-server] (A2). Plugins can only register an
// upstream inside a configured binding; they cannot choose origins/listeners.
func buildWebappBindings(cfg *config.Config) []webapp.AppBinding {
	if cfg == nil || !cfg.WebAppsEnabled {
		return nil
	}
	bindings := make([]webapp.AppBinding, 0, 2)
	if cfg.DSHEnabled {
		bindings = append(bindings, webapp.AppBinding{
			AppID: "dsh", PluginID: "dsh", Origin: cfg.WebAppsOrigin, Listen: cfg.WebAppsListen, AppPath: "/",
		})
	}
	if cfg.CodeServerEnabled {
		bindings = append(bindings, webapp.AppBinding{
			AppID: "code-server", PluginID: "code-server", Origin: cfg.CodeServerOrigin, Listen: cfg.CodeServerListen, AppPath: "/",
		})
	}
	return bindings
}

// configureCodeServerPlugin resolves code-server's default workspace from the
// Workspace Registry and its isolated data directories from state.dir before
// the builtin spec is handed to pluginhost. If no default workspace exists the
// workspace flag is left empty and the plugin fails closed without blocking
// DSH/pty/fs.
func configureCodeServerPlugin(cfg *config.Config, workspaces *workspace.Registry, logger *slog.Logger) {
	if cfg == nil || !cfg.CodeServerEnabled {
		return
	}
	spec, ok := cfg.Plugins["code-server"]
	if !ok {
		if logger != nil {
			logger.Warn("code-server plugin spec is missing; app will not start")
		}
		return
	}
	workspaceRoot := cfg.CodeServerWorkspace
	if workspaceRoot == "" && workspaces != nil {
		if ws, found := workspaces.WorkspaceByID(workspaces.DefaultWorkspaceID); found && ws.Enabled {
			workspaceRoot = ws.HostRoot
		}
	}
	if workspaceRoot == "" && logger != nil {
		logger.Warn("code-server has no configured workspace and no default workspace; the plugin will fail to start")
	}
	userDataDir := cfg.CodeServerUserDataDir
	if userDataDir == "" {
		userDataDir = filepath.Join(cfg.StateDir, "code-server", "user-data")
	}
	extensionsDir := cfg.CodeServerExtensionsDir
	if extensionsDir == "" {
		extensionsDir = filepath.Join(cfg.StateDir, "code-server", "extensions")
	}
	// Wave 16: copy the desktop profile safe subset into the isolated
	// code-server User directory (and optionally missing extensions) before
	// pluginhost starts the child. SyncProfile is itself a no-op when both
	// switches are false. A failure must never block platformd or code-server
	// startup: warn with aggregate counts and keep going.
	syncResult, syncErr := codeserver.SyncProfile(context.Background(), codeserver.SyncOptions{
		SyncProfile:      cfg.CodeServerSyncProfile,
		ProfileSource:    cfg.CodeServerProfileSource,
		SyncExtensions:   cfg.CodeServerSyncExtensions,
		ExtensionsSource: cfg.CodeServerExtensionsSource,
		UserDataDir:      userDataDir,
		ExtensionsDir:    extensionsDir,
		Logger:           logger,
	})
	if syncErr != nil && logger != nil {
		logger.Warn("code-server profile sync failed; continuing startup",
			"error", syncErr,
			"profileFilesCopied", syncResult.ProfileFilesCopied,
			"snippetFilesCopied", syncResult.SnippetFilesCopied,
			"extensionsCopied", syncResult.ExtensionsCopied,
			"extensionsSkipped", syncResult.ExtensionsSkipped,
			"extensionsFailed", syncResult.ExtensionsFailed)
	}
	args := []string{"--mode=launch", "--command=" + cfg.CodeServerCommand}
	if workspaceRoot != "" {
		args = append(args, "--workspace="+workspaceRoot)
	}
	args = append(args, "--user-data-dir="+userDataDir, "--extensions-dir="+extensionsDir)
	spec.Args = args
	cfg.Plugins["code-server"] = spec
}
