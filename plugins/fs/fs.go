// Package fs 实现 fs.v1 文件能力的首方插件。
//
// 依赖方向：本包只依赖 pkg/pluginkit 与标准库，不直接 import internal/*、
// pkg/protocol 或 pkg/rpc。文件访问全部经 os.Root 锚定工作区根；上传/下载
// 等大对象通过 host.stream.* 表达，临时文件使用保留前缀且不对外暴露。
package fs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"platform/pkg/pluginkit"
)

// fsInstance is one granted workspace's file instance. root and host path
// fields stay inside the server plugin; only id/label/workspace/scopes are
// returned to clients.
type fsInstance struct {
	instanceID  string
	workspaceID string
	label       string
	scopes      []string // effective fs scopes in effective order
	root        *os.Root
}

func (inst *fsInstance) hasScope(scope string) bool {
	for _, s := range inst.scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// plugin is the fs.v1 entry state; fields are protected by mu unless noted.
type plugin struct {
	host           pluginkit.Host
	sessionID      string
	workspaceAware bool

	// Legacy/first-instance aliases are kept for compatibility with tests and
	// older internal diagnostics; operations always resolve by req.InstanceID.
	root       *os.Root
	instanceID string

	instances     map[string]*fsInstance
	instanceOrder []*fsInstance

	mu              sync.Mutex // 保护映射与 upload 状态字段
	uploads         map[string]*uploadState
	uploadsByStream map[string]*uploadState
	downloads       map[string]*downloadTask

	now                 func() time.Time // 可注入时钟（测试）
	uploadTTL           time.Duration    // 上传状态/已提交 tombstone 的空闲保留期
	uploadSweepInterval time.Duration    // 后台过期上传清扫周期（0 = Init 按 TTL 推导）

	baseCtx    context.Context
	baseCancel context.CancelFunc

	dlWg         sync.WaitGroup // 下载 goroutine
	opsWg        sync.WaitGroup // 在途请求/Apply（保护 root 在使用者退出后才关闭）
	closed       bool
	shutdownDone chan struct{}
	shutdownErr  error
}

// 编译期确认 plugin 实现 pluginkit.Plugin 接口。
var _ pluginkit.Plugin = (*plugin)(nil)

func New() pluginkit.Plugin {
	return &plugin{
		instances:       make(map[string]*fsInstance),
		uploads:         make(map[string]*uploadState),
		uploadsByStream: make(map[string]*uploadState),
		downloads:       make(map[string]*downloadTask),
		now:             time.Now,
		uploadTTL:       time.Hour,
	}
}

func (*plugin) PluginID() string       { return pluginID }
func (*plugin) Version() string        { return pluginVersion }
func (*plugin) Capabilities() []string { return []string{pluginCapability} }

func filterFSScopes(scopes []string) []string {
	out := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	for _, scope := range scopes {
		switch scope {
		case "fs.read", "fs.write", "fs.delete":
			if !seen[scope] {
				seen[scope] = true
				out = append(out, scope)
			}
		}
	}
	return out
}

var allFSScopes = []string{"fs.read", "fs.write", "fs.delete"}

func closeInstances(instances []*fsInstance) {
	for _, inst := range instances {
		if inst != nil && inst.root != nil {
			_ = inst.root.Close()
		}
	}
}

// Init discovers workspaces through WorkspaceHost when available, opening one
// os.Root per granted workspace and registering one instance per root. A
// missing/inaccessible workspace root is skipped; zero granted roots is a
// healthy plugin with an empty instance list. Legacy hosts without the optional
// interface keep the P0 single-root SessionGet/InstanceRegister behavior.
func (p *plugin) Init(ctx context.Context, host pluginkit.Host) error {
	if host == nil {
		return errors.New("fs: host is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	already := p.host != nil
	p.mu.Unlock()
	if already {
		return errors.New("fs: plugin is already initialized")
	}

	var (
		instances      []*fsInstance
		workspaceAware bool
		sessionID      string
	)
	if wh, ok := host.(pluginkit.WorkspaceHost); ok {
		workspaceAware = true
		workspaces, err := wh.Workspaces(ctx)
		if err != nil {
			return fmt.Errorf("fs: workspace list failed: %w", err)
		}
		for _, info := range workspaces {
			scopes := filterFSScopes(info.Scopes)
			if len(scopes) == 0 {
				continue
			}
			root, err := os.OpenRoot(info.Root)
			if err != nil {
				// One unavailable workspace must not take down the others.
				continue
			}
			instanceID, idErr := randomID("fs-", 8)
			if idErr != nil {
				_ = root.Close()
				closeInstances(instances)
				return errors.New("fs: generate instance id failed")
			}
			if err := wh.InstanceRegisterInWorkspace(ctx, pluginCapability, instanceID, info.WorkspaceID); err != nil {
				_ = root.Close()
				closeInstances(instances)
				return fmt.Errorf("fs: register instance failed: %w", err)
			}
			instances = append(instances, &fsInstance{
				instanceID:  instanceID,
				workspaceID: info.WorkspaceID,
				label:       info.Label,
				scopes:      scopes,
				root:        root,
			})
		}
	} else {
		sid, workspaceRoot, err := host.SessionGet(ctx)
		if err != nil {
			return fmt.Errorf("fs: session get failed: %w", err)
		}
		if workspaceRoot == "" {
			return errors.New("fs: workspace root is empty")
		}
		root, err := os.OpenRoot(workspaceRoot)
		if err != nil {
			return fmt.Errorf("fs: workspace root is not an accessible directory: %s", osErrReason(err))
		}
		instanceID, idErr := randomID("fs-", 8)
		if idErr != nil {
			_ = root.Close()
			return errors.New("fs: generate instance id failed")
		}
		if err := host.InstanceRegister(ctx, pluginCapability, instanceID); err != nil {
			_ = root.Close()
			return fmt.Errorf("fs: register instance failed: %w", err)
		}
		sessionID = sid
		instances = append(instances, &fsInstance{
			instanceID: instanceID,
			label:      "workspace",
			scopes:     append([]string(nil), allFSScopes...),
			root:       root,
		})
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.host = host
	p.sessionID = sessionID
	p.workspaceAware = workspaceAware
	p.instances = make(map[string]*fsInstance, len(instances))
	p.instanceOrder = append([]*fsInstance(nil), instances...)
	for _, inst := range instances {
		p.instances[inst.instanceID] = inst
	}
	if len(instances) > 0 {
		p.instanceID = instances[0].instanceID
		p.root = instances[0].root
	} else {
		p.instanceID = ""
		p.root = nil
	}
	p.baseCtx = baseCtx
	p.baseCancel = baseCancel
	p.closed = false
	if p.uploads == nil {
		p.uploads = make(map[string]*uploadState)
	}
	if p.uploadsByStream == nil {
		p.uploadsByStream = make(map[string]*uploadState)
	}
	if p.downloads == nil {
		p.downloads = make(map[string]*downloadTask)
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.uploadTTL <= 0 {
		p.uploadTTL = time.Hour
	}
	if p.uploadSweepInterval <= 0 {
		interval := p.uploadTTL / 2
		if interval > time.Minute {
			interval = time.Minute
		}
		if interval < time.Second {
			interval = time.Second
		}
		p.uploadSweepInterval = interval
	}
	// 过期上传/临时文件不能只靠“下一次 upload/commit/cancel 请求”顺带清理：
	// 用户停止操作后也必须按 TTL 回收。goroutine 由 baseCancel 停止，并由
	// opsWg 纳入 Shutdown 的等待，避免与 root 关闭竞态。
	p.opsWg.Add(1)
	go p.runUploadSweeper(baseCtx, p.uploadSweepInterval)
	p.mu.Unlock()
	return nil
}

// runUploadSweeper 周期清理超过空闲保留期的上传状态与临时文件。
func (p *plugin) runUploadSweeper(ctx context.Context, interval time.Duration) {
	defer p.opsWg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.purgeExpired(p.now())
		}
	}
}

func (p *plugin) acquireOp() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.host == nil {
		return errInternal("fs: plugin is not available")
	}
	p.opsWg.Add(1)
	return nil
}

func (p *plugin) releaseOp() { p.opsWg.Done() }

func fsScopeForOp(op string) string {
	switch op {
	case "list", "stat", "read", "download":
		return "fs.read"
	case "write", "mkdir", "rename", "upload", "uploadCommit", "uploadCancel":
		return "fs.write"
	case "remove":
		return "fs.delete"
	default:
		return ""
	}
}

// HandleRequest dispatches fs.v1 operations by instance/workspace. The kernel
// validates workspaceId/instance ownership; this plugin enforces the effective
// per-workspace scope and never returns host roots.
func (p *plugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	if err := p.acquireOp(); err != nil {
		return pluginkit.Result{}, err
	}
	defer p.releaseOp()

	if req.Op == "instances" {
		p.mu.Lock()
		instances := append([]*fsInstance(nil), p.instanceOrder...)
		aware := p.workspaceAware
		p.mu.Unlock()
		return instancesResult(instances, aware), nil
	}
	p.mu.Lock()
	inst := p.instances[req.InstanceID]
	p.mu.Unlock()
	if req.InstanceID == "" || inst == nil {
		return pluginkit.Result{}, errInstanceNotFound()
	}
	if req.WorkspaceID != "" && inst.workspaceID != "" && req.WorkspaceID != inst.workspaceID {
		return pluginkit.Result{}, errPermission()
	}
	if scope := fsScopeForOp(req.Op); scope != "" && !inst.hasScope(scope) {
		return pluginkit.Result{}, errPermission()
	}
	switch req.Op {
	case "list":
		return p.handleList(inst, req.Params)
	case "stat":
		return p.handleStat(inst, req.Params)
	case "read":
		return p.handleRead(inst, req.Params)
	case "write":
		return p.handleWrite(inst, req.Params, req.Payload)
	case "mkdir":
		return p.handleMkdir(inst, req.Params)
	case "rename":
		return p.handleRename(inst, req.Params)
	case "remove":
		return p.handleRemove(inst, req.Params)
	case "download":
		return p.handleDownload(ctx, inst, req.Params)
	case "upload":
		return p.handleUpload(ctx, inst, req.Params)
	case "uploadCommit":
		return p.handleUploadCommit(inst, req.Params)
	case "uploadCancel":
		return p.handleUploadCancel(inst, req.Params)
	default:
		return pluginkit.Result{}, errUnsupported()
	}
}

func instancesResult(instances []*fsInstance, workspaceAware bool) pluginkit.Result {
	out := make([]map[string]any, 0, len(instances))
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		m := map[string]any{
			"instanceId": inst.instanceID,
			"label":      inst.label,
		}
		if workspaceAware {
			m["workspaceId"] = inst.workspaceID
			m["scopes"] = append([]string(nil), inst.scopes...)
		}
		out = append(out, m)
	}
	return pluginkit.Result{Result: map[string]any{"instances": out}}
}

// Shutdown stops the plugin, waits for in-flight operations/downloads, removes
// upload temporaries via each workspace's root, unregisters all instances and
// closes all roots. Idempotent and safe under concurrent calls.
func (p *plugin) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	if p.shutdownDone != nil {
		done := p.shutdownDone
		p.mu.Unlock()
		<-done
		p.mu.Lock()
		err := p.shutdownErr
		p.mu.Unlock()
		return err
	}
	if p.host == nil {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	done := make(chan struct{})
	p.shutdownDone = done
	baseCancel := p.baseCancel
	host := p.host
	instances := append([]*fsInstance(nil), p.instanceOrder...)
	p.mu.Unlock()

	if baseCancel != nil {
		baseCancel()
	}
	p.opsWg.Wait()
	p.dlWg.Wait()

	p.mu.Lock()
	uploads := make([]*uploadState, 0, len(p.uploads))
	for _, st := range p.uploads {
		uploads = append(uploads, st)
	}
	p.uploads = make(map[string]*uploadState)
	p.uploadsByStream = make(map[string]*uploadState)
	p.downloads = make(map[string]*downloadTask)
	p.mu.Unlock()

	for _, st := range uploads {
		st.opMu.Lock()
		p.mu.Lock()
		temp := st.tempRel
		st.tempRel = ""
		st.status = uploadStatusCanceled
		st.streamID = ""
		root := (*os.Root)(nil)
		if st.instance != nil {
			root = st.instance.root
		}
		p.mu.Unlock()
		st.opMu.Unlock()
		if temp != "" && root != nil {
			_ = root.Remove(rootName(temp))
		}
	}

	var closeErr error
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		if host != nil && inst.instanceID != "" {
			_ = host.InstanceUnregister(ctx, inst.instanceID)
		}
		if inst.root != nil {
			if err := inst.root.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	}

	p.mu.Lock()
	p.instances = make(map[string]*fsInstance)
	p.instanceOrder = nil
	p.shutdownErr = closeErr
	close(done)
	p.mu.Unlock()
	return closeErr
}
