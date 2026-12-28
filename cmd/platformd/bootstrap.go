package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"platform/internal/auth"
	"platform/internal/config"
	"platform/internal/session"
	"platform/internal/store"
	"platform/internal/workspace"
)

// bootstrapResult is the durable control-plane state needed before plugins,
// kernel and HTTP start. The state.json schema v1→v2 migration and the
// workspaces.json seed happen here while the store lock is held.
type bootstrapResult struct {
	sessions   *session.Manager
	sess       session.Session
	workspaces *workspace.Registry
}

func workspaceSeeds(seeds []config.WorkspaceSeed) []workspace.Seed {
	out := make([]workspace.Seed, 0, len(seeds))
	for _, s := range seeds {
		out = append(out, workspace.Seed{ID: s.WorkspaceID, Label: s.Label, Root: s.Root, Scopes: append([]string(nil), s.Scopes...)})
	}
	return out
}

func loadRegistryIfPresent(path string) (*workspace.Registry, bool, error) {
	reg, err := workspace.Load(path)
	if err == nil {
		return reg, true, nil
	}
	if errors.Is(err, workspace.ErrNotFound) {
		return nil, false, nil
	}
	return nil, false, err
}

// validateRegistryRootsForInit verifies that freshly seeded/migrated hosts
// exist before the registry is written. Existing registries treat missing
// roots as runtime state (ProbeState=missing) and are not rejected here.
func validateRegistryRootsForInit(reg *workspace.Registry) error {
	if reg == nil {
		return errors.New("workspace registry is nil")
	}
	for _, ws := range reg.Workspaces {
		if !ws.Enabled {
			continue
		}
		if state := workspace.ProbeState(ws.HostRoot); state != workspace.StateAvailable {
			return fmt.Errorf("workspace %q root is not available (state=%s)", ws.ID, state)
		}
	}
	return nil
}

func initDefaultDevices(st *store.Store) error {
	if err := st.SaveDevices([]auth.Device{}); err != nil {
		return fmt.Errorf("initialize devices: %w", err)
	}
	return nil
}

// bootstrapState migrates P0 state v1 (if present), seeds/loads the Workspace
// Registry and returns the v2 default Session. It never rewrites corrupt or
// inconsistent state and only performs the documented crash-safe prefixes.
func bootstrapState(ctx context.Context, cfg *config.Config, st *store.Store, logger *slog.Logger) (*bootstrapResult, error) {
	if logger == nil {
		logger = slog.Default()
	}
	stateVersion, verErr := st.StateVersion()
	stateMissing := errors.Is(verErr, session.ErrStateNotFound)
	if verErr != nil && !stateMissing {
		return nil, fmt.Errorf("read state version: %w", verErr)
	}

	devices, devErr := st.LoadDevices()
	devicesMissing := errors.Is(devErr, auth.ErrDevicesNotFound)
	if devErr != nil && !devicesMissing {
		return nil, fmt.Errorf("load devices: %w", devErr)
	}

	if cfg.StateDir == "" {
		return nil, errors.New("workspace registry: state.dir is empty")
	}
	regPath := filepath.Join(cfg.StateDir, "workspaces.json")
	now := time.Now().UTC()

	switch {
	case stateMissing:
		// A missing state.json is either a first P1 startup, a resumable
		// prefix of the initial write order registry→devices→state, or an
		// inconsistent P0 directory. Non-empty devices without state are never
		// a valid prefix.
		if !devicesMissing && len(devices) > 0 {
			return nil, errors.New("state directory inconsistent: devices exist while state.json is missing")
		}
		reg, exists, loadErr := loadRegistryIfPresent(regPath)
		if loadErr != nil {
			return nil, fmt.Errorf("load workspace registry: %w", loadErr)
		}
		if !exists {
			// P0 devices without state (even empty from P0?) only the
			// documented state+devices pair is valid; a crash-resumable
			// prefix with registry created is handled below.
			if !devicesMissing {
				return nil, errors.New("state directory inconsistent: devices.json exists while state.json and workspaces.json are missing")
			}
			// Fresh P1 start: [[workspaces]] seeds take precedence over the
			// legacy workspaceRoot; when every seed is absent, workspaceRoot
			// becomes ws-legacy.
			seeds := workspaceSeeds(cfg.Workspaces)
			legacyRoot := ""
			if len(seeds) == 0 {
				legacyRoot = cfg.WorkspaceRoot
			}
			seedReg, seedErr := workspace.NewLegacyRegistry(legacyRoot, "Workspace", seeds, now.UnixMilli())
			if seedErr != nil {
				return nil, fmt.Errorf("seed workspace registry: %w", seedErr)
			}
			if rootErr := validateRegistryRootsForInit(seedReg); rootErr != nil {
				return nil, rootErr
			}
			if saveErr := workspace.Save(regPath, seedReg); saveErr != nil {
				return nil, fmt.Errorf("write workspace registry: %w", saveErr)
			}
			reg = seedReg
		}
		if devicesMissing {
			if saveErr := initDefaultDevices(st); saveErr != nil {
				return nil, saveErr
			}
		}
		sessions := session.NewManager(st)
		sess, sessErr := sessions.LoadOrCreate(ctx)
		if sessErr != nil {
			return nil, sessErr
		}
		return &bootstrapResult{sessions: sessions, sess: sess, workspaces: reg}, nil

	case stateVersion == 1:
		if devicesMissing {
			return nil, errors.New("state directory inconsistent: state.json v1 exists while devices.json is missing")
		}
		v1, loadV1Err := st.LoadStateV1()
		if loadV1Err != nil {
			return nil, loadV1Err
		}
		reg, exists, loadErr := loadRegistryIfPresent(regPath)
		if loadErr != nil {
			return nil, fmt.Errorf("load workspace registry: %w", loadErr)
		}
		if exists {
			// Crash after registry write but before state v2: the registry is
			// authoritative, but ws-legacy must still point at the P0 root.
			legacy, ok := reg.WorkspaceByID(workspace.LegacyWorkspaceID)
			if !ok || legacy.HostRoot != filepath.Clean(v1.Session.WorkspaceRoot) {
				return nil, errors.New("state v1 workspaceRoot does not match workspaces.json ws-legacy; refusing to migrate")
			}
		} else {
			if cfg.WorkspaceRoot != "" && filepath.Clean(cfg.WorkspaceRoot) != filepath.Clean(v1.Session.WorkspaceRoot) {
				return nil, errors.New("configured workspaceRoot does not match state v1 workspaceRoot")
			}
			seeds := workspaceSeeds(cfg.Workspaces)
			seedReg, seedErr := workspace.NewLegacyRegistry(v1.Session.WorkspaceRoot, "Workspace", seeds, now.UnixMilli())
			if seedErr != nil {
				return nil, fmt.Errorf("seed workspace registry: %w", seedErr)
			}
			if rootErr := validateRegistryRootsForInit(seedReg); rootErr != nil {
				return nil, rootErr
			}
			if saveErr := workspace.Save(regPath, seedReg); saveErr != nil {
				return nil, fmt.Errorf("write workspace registry: %w", saveErr)
			}
			reg = seedReg
		}
		backupPath, backupErr := st.BackupStateV1(now)
		if backupErr != nil {
			return nil, fmt.Errorf("backup state v1: %w", backupErr)
		}
		logger.Info("state v1 backed up before migration", "backup", backupPath)
		v2 := session.StateFile{
			SchemaVersion: session.SchemaVersion,
			Session: session.Session{
				ID:            v1.Session.ID,
				CreatedAtMs:   v1.Session.CreatedAtMs,
				SchemaVersion: session.SchemaVersion,
			},
		}
		if saveErr := st.SaveState(v2); saveErr != nil {
			return nil, fmt.Errorf("write state v2: %w", saveErr)
		}
		sessions := session.NewManager(st)
		sess, sessErr := sessions.LoadOrCreate(ctx)
		if sessErr != nil {
			return nil, sessErr
		}
		return &bootstrapResult{sessions: sessions, sess: sess, workspaces: reg}, nil

	case stateVersion == 2:
		if devicesMissing {
			return nil, errors.New("state directory inconsistent: state.json v2 exists while devices.json is missing")
		}
		reg, exists, loadErr := loadRegistryIfPresent(regPath)
		if loadErr != nil {
			return nil, fmt.Errorf("load workspace registry: %w", loadErr)
		}
		if !exists {
			return nil, errors.New("state directory inconsistent: state.json v2 exists while workspaces.json is missing")
		}
		sessions := session.NewManager(st)
		sess, sessErr := sessions.LoadOrCreate(ctx)
		if sessErr != nil {
			return nil, sessErr
		}
		return &bootstrapResult{sessions: sessions, sess: sess, workspaces: reg}, nil

	default:
		return nil, fmt.Errorf("unsupported state schemaVersion %d (want 1 or 2)", stateVersion)
	}
}
