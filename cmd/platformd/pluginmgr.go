package main

import (
	"context"
	"fmt"
	"sort"

	"platform/internal/config"
	"platform/internal/pluginhost"
	"platform/internal/pluginmgr"
)

// pluginManagerRuntime adapts the dynamic pluginhost Reconcile API to the
// pluginmgr runtime interface. pluginmgr owns catalog/package state and sends
// only the desired enabled external specs; builtins stay managed by pluginhost.
type pluginManagerRuntime struct {
	host *pluginhost.Manager
}

func (r pluginManagerRuntime) Reconcile(ctx context.Context, specs []pluginmgr.RuntimeSpec) error {
	if r.host == nil {
		return fmt.Errorf("pluginhost is not configured")
	}
	out := make([]pluginhost.Spec, 0, len(specs))
	for _, s := range specs {
		out = append(out, pluginhost.Spec{
			ID:           s.ID,
			Version:      s.Version,
			Command:      s.Command,
			Args:         append([]string(nil), s.Args...),
			Env:          cloneStringMap(s.Env),
			WorkDir:      s.WorkDir,
			Capabilities: append([]string(nil), s.Capabilities...),
			HostAPI:      append([]string(nil), s.HostAPI...),
			Builtin:      false,
			Source:       "plugin-store",
		})
	}
	return r.host.Reconcile(ctx, out)
}

func (r pluginManagerRuntime) SetBuiltinEnabled(ctx context.Context, pluginID string, enabled bool) error {
	if r.host == nil {
		return fmt.Errorf("pluginhost is not configured")
	}
	return r.host.SetBuiltinEnabled(ctx, pluginID, enabled)
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func pluginManagerBuiltins(cfg *config.Config) []pluginmgr.BuiltinInfo {
	ids := make([]string, 0, len(cfg.Plugins))
	for id := range cfg.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]pluginmgr.BuiltinInfo, 0, len(ids))
	for _, id := range ids {
		spec := cfg.Plugins[id]
		if spec.Capability == "" {
			continue
		}
		version := spec.Version
		if version == "" {
			version = "1.0.0"
		}
		caps := append([]string(nil), spec.Capabilities...)
		if len(caps) == 0 && spec.Capability != "" {
			caps = []string{spec.Capability}
		}
		out = append(out, pluginmgr.BuiltinInfo{
			ID: id, Version: version, Capabilities: caps,
			HostAPI: append([]string(nil), spec.HostAPI...), Managed: spec.Managed,
		})
	}
	return out
}

func pluginManagerRepos(cfg *config.Config) []pluginmgr.RepoConfig {
	out := make([]pluginmgr.RepoConfig, 0, len(cfg.PluginRepos))
	for _, repo := range cfg.PluginRepos {
		out = append(out, pluginmgr.RepoConfig{
			RepoID:     repo.RepoID,
			IndexURL:   repo.IndexURL,
			PublicKeys: append([]string(nil), repo.PublicKeys...),
		})
	}
	return out
}

func newPluginManager(cfg *config.Config, host *pluginhost.Manager) (*pluginmgr.Manager, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is nil")
	}
	pm, err := pluginmgr.New(pluginmgr.Options{
		StateDir: cfg.StateDir,
		Repos:    pluginManagerRepos(cfg),
		Builtins: pluginManagerBuiltins(cfg),
		Runtime:  pluginManagerRuntime{host: host},
	})
	if err != nil {
		return nil, err
	}
	return pm, nil
}
