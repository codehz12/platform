// Package pluginsettings persists the small allowlisted subset of plugin
// configuration that an owner/local administrator may edit from the PWA.
//
// The disable/secret/host configuration remains in config.toml; this package
// only overlays the safe fields listed in Settings onto a copy of the loaded
// config. It never edits config.toml, logs values or writes them to audit.
package pluginsettings

import (
	"errors"

	"platform/internal/config"
)

var (
	// ErrInvalid means the requested settings or overlay file are malformed or
	// fail merged-config validation. Callers map it to admin.invalid_request.
	ErrInvalid = errors.New("plugin settings: invalid settings")
	// ErrUnavailable means the overlay could not be read or persisted for an
	// I/O or filesystem-safety reason. Callers map it to admin.unavailable.
	ErrUnavailable = errors.New("plugin settings: unavailable")
)

// Settings is the effective, allowlisted plugin-settings object returned by
// the admin API and stored in the stateDir overlay. It contains no secrets,
// commands, listeners, repository trust roots or arbitrary paths.
type Settings struct {
	Hostterm   HosttermSettings   `json:"hostterm"`
	CodeServer CodeServerSettings `json:"codeServer"`
}

// HosttermSettings is the allowlisted hostterm subset.
type HosttermSettings struct {
	Enabled bool     `json:"enabled"`
	Sources []string `json:"sources"`
}

// CodeServerSettings is the allowlisted code-server subset.
type CodeServerSettings struct {
	Workspace        string `json:"workspace"`
	SyncProfile      bool   `json:"syncProfile"`
	SyncExtensions   bool   `json:"syncExtensions"`
	ProfileSource    string `json:"profileSource"`
	ExtensionsSource string `json:"extensionsSource"`
}

func settingsFromConfig(cfg *config.Config) Settings {
	if cfg == nil {
		return Settings{}
	}
	return Settings{
		Hostterm: HosttermSettings{
			Enabled: cfg.HosttermEnabled,
			Sources: append([]string(nil), cfg.HosttermSources...),
		},
		CodeServer: CodeServerSettings{
			Workspace:        cfg.CodeServerWorkspace,
			SyncProfile:      cfg.CodeServerSyncProfile,
			ProfileSource:    cfg.CodeServerProfileSource,
			SyncExtensions:   cfg.CodeServerSyncExtensions,
			ExtensionsSource: cfg.CodeServerExtensionsSource,
		},
	}
}

func applySettings(cfg *config.Config, s Settings) {
	if cfg == nil {
		return
	}
	cfg.HosttermEnabled = s.Hostterm.Enabled
	cfg.HosttermSources = append([]string(nil), s.Hostterm.Sources...)
	cfg.CodeServerWorkspace = s.CodeServer.Workspace
	cfg.CodeServerSyncProfile = s.CodeServer.SyncProfile
	cfg.CodeServerProfileSource = s.CodeServer.ProfileSource
	cfg.CodeServerSyncExtensions = s.CodeServer.SyncExtensions
	cfg.CodeServerExtensionsSource = s.CodeServer.ExtensionsSource
}

func cloneSettings(s Settings) Settings {
	s.Hostterm.Sources = append([]string(nil), s.Hostterm.Sources...)
	return s
}
