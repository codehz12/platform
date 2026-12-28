package kernel

import (
	"encoding/json"
	"errors"

	"platform/internal/pluginsettings"
)

// PluginSettings is the Wave 17 allowlisted plugin-settings store contract.
// platformd wires the stateDir-backed implementation; tests may substitute a
// fake. Nil in Deps makes all pluginSettings.* admin ops unavailable.
type PluginSettings interface {
	Get() pluginsettings.Settings
	Update(pluginsettings.Settings) (pluginsettings.Settings, error)
	Reset() (pluginsettings.Settings, error)
}

type adminPluginSettingsHostterm struct {
	Enabled *bool     `json:"enabled"`
	Sources *[]string `json:"sources"`
}

type adminPluginSettingsCodeServer struct {
	Workspace        *string `json:"workspace"`
	SyncProfile      *bool   `json:"syncProfile"`
	ProfileSource    *string `json:"profileSource"`
	SyncExtensions   *bool   `json:"syncExtensions"`
	ExtensionsSource *string `json:"extensionsSource"`
}

type adminPluginSettingsPatch struct {
	Hostterm   *adminPluginSettingsHostterm   `json:"hostterm"`
	CodeServer *adminPluginSettingsCodeServer `json:"codeServer"`
}

type adminPluginSettingsUpdateParams struct {
	Settings *adminPluginSettingsPatch `json:"settings"`
}

func pluginSettingsResult(settings pluginsettings.Settings) map[string]any {
	sources := append([]string{}, settings.Hostterm.Sources...)
	return map[string]any{
		"settings": map[string]any{
			"hostterm": map[string]any{
				"enabled": settings.Hostterm.Enabled,
				"sources": sources,
			},
			"codeServer": map[string]any{
				"workspace":        settings.CodeServer.Workspace,
				"syncProfile":      settings.CodeServer.SyncProfile,
				"syncExtensions":   settings.CodeServer.SyncExtensions,
				"profileSource":    settings.CodeServer.ProfileSource,
				"extensionsSource": settings.CodeServer.ExtensionsSource,
			},
		},
		"restartRequired": true,
	}
}

func decodePluginSettingsUpdate(params json.RawMessage) (pluginsettings.Settings, error) {
	var p adminPluginSettingsUpdateParams
	if err := decodeAdminParams(params, &p); err != nil {
		return pluginsettings.Settings{}, err
	}
	if p.Settings == nil || p.Settings.Hostterm == nil || p.Settings.CodeServer == nil {
		return pluginsettings.Settings{}, adminErr("admin.invalid_request", "invalid plugin settings params")
	}
	h, c := p.Settings.Hostterm, p.Settings.CodeServer
	if h.Enabled == nil || h.Sources == nil ||
		c.Workspace == nil || c.SyncProfile == nil || c.ProfileSource == nil ||
		c.SyncExtensions == nil || c.ExtensionsSource == nil {
		return pluginsettings.Settings{}, adminErr("admin.invalid_request", "all plugin settings fields are required")
	}
	return pluginsettings.Settings{
		Hostterm: pluginsettings.HosttermSettings{
			Enabled: *h.Enabled,
			Sources: append([]string(nil), (*h.Sources)...),
		},
		CodeServer: pluginsettings.CodeServerSettings{
			Workspace:        *c.Workspace,
			SyncProfile:      *c.SyncProfile,
			SyncExtensions:   *c.SyncExtensions,
			ProfileSource:    *c.ProfileSource,
			ExtensionsSource: *c.ExtensionsSource,
		},
	}, nil
}

func (k *Kernel) adminPluginSettingsGet(params json.RawMessage) (map[string]any, error) {
	store := k.deps.PluginSettings
	if store == nil {
		return nil, adminErr("unavailable", "plugin settings are unavailable")
	}
	var p struct{}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	return pluginSettingsResult(store.Get()), nil
}

func (k *Kernel) adminPluginSettingsUpdate(params json.RawMessage) (map[string]any, error) {
	store := k.deps.PluginSettings
	if store == nil {
		return nil, adminErr("unavailable", "plugin settings are unavailable")
	}
	settings, err := decodePluginSettingsUpdate(params)
	if err != nil {
		return nil, err
	}
	updated, err := store.Update(settings)
	if err != nil {
		if errors.Is(err, pluginsettings.ErrInvalid) {
			return nil, adminErr("admin.invalid_request", "invalid plugin settings")
		}
		return nil, adminErr("unavailable", "plugin settings are unavailable")
	}
	return pluginSettingsResult(updated), nil
}

func (k *Kernel) adminPluginSettingsReset(params json.RawMessage) (map[string]any, error) {
	store := k.deps.PluginSettings
	if store == nil {
		return nil, adminErr("unavailable", "plugin settings are unavailable")
	}
	var p struct{}
	if err := decodeAdminParams(params, &p); err != nil {
		return nil, err
	}
	settings, err := store.Reset()
	if err != nil {
		return nil, adminErr("unavailable", "plugin settings are unavailable")
	}
	return pluginSettingsResult(settings), nil
}
