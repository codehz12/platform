// Package instance 实现能力实例注册表：只保存路由与清理所需的元数据。
//
// 实例元数据保存在内核内存中，不持久化；插件创建实例后、返回创建结果前
// 注册；实例结束后注销；插件崩溃/退出时由内核按插件整体注销。
package instance

import (
	"sort"
	"sync"

	"platform/pkg/protocol"
)

// InstanceMeta 是内核为路由和清理保存的实例元数据；领域状态由插件持有。
type InstanceMeta struct {
	InstanceID     string
	SessionID      string
	Capability     string
	PluginID       string
	WorkspaceID    string
	RegisteredAtMs int64
}

// InstanceRegistry 是实例注册表。插件创建实例后、返回创建结果前注册；
// 实例结束后注销；插件崩溃/退出时内核注销其全部实例。
type InstanceRegistry interface {
	Register(pluginID string, meta InstanceMeta) error
	Unregister(pluginID, instanceID string) error
	Lookup(sessionID, capability, instanceID string) (InstanceMeta, error)
	DropPlugin(pluginID string) []InstanceMeta
}

// Manager 是 InstanceRegistry 的默认实现，并发安全。
//
// 索引是 pluginID → instanceID → InstanceMeta（实例 ID 只要求在同一插件内
// 唯一）。Lookup 没有 pluginID 参数：按 sessionId + capability + instanceId
// 在所有插件中查找；若出现多条匹配（能力本应单提供者，正常不会发生）则
// 按未找到处理，避免错误路由。
type Manager struct {
	mu       sync.RWMutex
	byPlugin map[string]map[string]InstanceMeta
}

// NewManager 构造实例注册表管理器。
func NewManager() *Manager {
	return &Manager{byPlugin: make(map[string]map[string]InstanceMeta)}
}

// 编译期确认 Manager 满足 InstanceRegistry 契约。
var _ InstanceRegistry = (*Manager)(nil)

func instanceNotFound() error {
	return protocol.NewError("instance.not_found", "instance: instance is not registered for this session/capability", false)
}

// Register 登记一个实例。
//
// 校验：pluginID 与 meta 的各个字段非空（缺失字段为 protocol.bad_frame）；
// meta.PluginID 必须等于调用方 pluginID（否则 permission.denied）；同一插件
// 的 instanceID 已存在时返回 instance.exists。不同插件可以各自使用相同的
// instanceID（唯一性只在插件内）。
func (m *Manager) Register(pluginID string, meta InstanceMeta) error {
	switch {
	case pluginID == "":
		return protocol.NewError("protocol.bad_frame", "instance: pluginId is required", false)
	case meta.InstanceID == "":
		return protocol.NewError("protocol.bad_frame", "instance: instanceId is required", false)
	case meta.SessionID == "":
		return protocol.NewError("protocol.bad_frame", "instance: sessionId is required", false)
	case meta.Capability == "":
		return protocol.NewError("protocol.bad_frame", "instance: capability is required", false)
	case meta.PluginID == "":
		return protocol.NewError("protocol.bad_frame", "instance: pluginId in metadata is required", false)
	}
	if meta.PluginID != pluginID {
		return protocol.NewError("permission.denied", "instance: metadata pluginId does not match the calling plugin", false)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byPlugin == nil {
		m.byPlugin = make(map[string]map[string]InstanceMeta)
	}
	instances, ok := m.byPlugin[pluginID]
	if !ok {
		instances = make(map[string]InstanceMeta)
		m.byPlugin[pluginID] = instances
	}
	if _, exists := instances[meta.InstanceID]; exists {
		return protocol.NewError("instance.exists", "instance: instanceId is already registered for this plugin", false)
	}
	instances[meta.InstanceID] = meta
	return nil
}

// Unregister 注销一个实例。未知实例、instanceID 属于其它插件或 pluginID
// 为空都返回 instance.not_found；成功后删除记录，空插件索引一并清理。
func (m *Manager) Unregister(pluginID, instanceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	instances := m.byPlugin[pluginID]
	if instances == nil {
		return instanceNotFound()
	}
	if _, ok := instances[instanceID]; !ok {
		return instanceNotFound()
	}
	delete(instances, instanceID)
	if len(instances) == 0 {
		delete(m.byPlugin, pluginID)
	}
	return nil
}

// Lookup 按 Session、能力和实例 ID 查找实例元数据并校验归属。
//
// 返回的 meta 保证 SessionID/Capability 与参数一致、InstanceID 与参数一致；
// 实例不存在、属于其它 Session/能力、或匹配不唯一都返回 instance.not_found。
// 插件归属由 meta.PluginID 携带，调用方（内核）再与能力提供者比对。
func (m *Manager) Lookup(sessionID, capability, instanceID string) (InstanceMeta, error) {
	if sessionID == "" || capability == "" || instanceID == "" {
		return InstanceMeta{}, instanceNotFound()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var (
		found    InstanceMeta
		matchCnt int
	)
	for pluginID, instances := range m.byPlugin {
		meta, ok := instances[instanceID]
		if !ok {
			continue
		}
		if meta.SessionID != sessionID || meta.Capability != capability {
			continue
		}
		// 正常情况下 meta.PluginID 与索引键一致；防御性再校验一次。
		if meta.PluginID != pluginID {
			continue
		}
		found = meta
		matchCnt++
		if matchCnt > 1 {
			return InstanceMeta{}, instanceNotFound()
		}
	}
	if matchCnt != 1 {
		return InstanceMeta{}, instanceNotFound()
	}
	return found, nil
}

// List returns a stable snapshot of all registered instance metadata, sorted
// by pluginID then instanceID. It is used by the admin plane; no business
// payload (cwd/paths/terminal content) is ever stored here.
func (m *Manager) List() []InstanceMeta {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]InstanceMeta, 0)
	for pluginID, instances := range m.byPlugin {
		for instanceID, meta := range instances {
			_ = pluginID
			_ = instanceID
			out = append(out, meta)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PluginID != out[j].PluginID {
			return out[i].PluginID < out[j].PluginID
		}
		return out[i].InstanceID < out[j].InstanceID
	})
	return out
}

// DropPlugin 移除某插件的全部实例并返回被移除的元数据（按 InstanceID 稳定
// 排序）。没有实例时返回 nil；其它插件的记录不受影响。
func (m *Manager) DropPlugin(pluginID string) []InstanceMeta {
	m.mu.Lock()
	defer m.mu.Unlock()
	instances, ok := m.byPlugin[pluginID]
	if !ok || len(instances) == 0 {
		delete(m.byPlugin, pluginID)
		return nil
	}
	removed := make([]InstanceMeta, 0, len(instances))
	for _, meta := range instances {
		removed = append(removed, meta)
	}
	sort.Slice(removed, func(i, j int) bool {
		if removed[i].InstanceID != removed[j].InstanceID {
			return removed[i].InstanceID < removed[j].InstanceID
		}
		if removed[i].SessionID != removed[j].SessionID {
			return removed[i].SessionID < removed[j].SessionID
		}
		return removed[i].Capability < removed[j].Capability
	})
	delete(m.byPlugin, pluginID)
	return removed
}
