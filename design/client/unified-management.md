# 统一服务器管理 HCI（AdminPanel + PluginCenter + 本地 console 对齐）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 6 S1 已实现（2026-12-21）：PWA 统一 ManagementCenter、单“管理”入口、八个分区、owner UI/操作；S1b 本地 console 导航对齐未实现 |
| 日期 | 2026-12-21 |
| 范围 | PWA 统一管理 overlay、Shell 入口/门控、AdminPanel 与 PluginCenter 合并、本机 console 导航/标签对齐、owner/受管两种模式的参数化 |
| 相关 | [插件中心](plugin-center.md)、[管理面](../server/admin.md)、[受管 webapp 插件](../server/webapps-plugin.md)、[多 app](../server/webapps-multiapp.md)、[Shell](shell.md)、[部署](../../docs/deploy.md)、[当前 HCI 调查](../../docs/impl/README.md) |

本文只做信息架构和交互契约，不改 AdminService 权限语义、不新增写操作、不改变 `platform.admin.v1` 的本地/远程边界。目标是消除当前“管理页 / 插件中心 / 本机 console / CLI”之间的导航割裂，同时保留必须的安全边界。

## 1. 问题

当前 PWA 有两个一级 overlay：

- `AdminPanel`：状态、实例、工作区、插件权限、设备只读；
- `PluginCenter`：已安装插件、市场、任务；
- 两者各自有打开按钮、刷新、关闭、轮询和错误区；插件能力/角色门控还会让入口直接消失。

服务器端还有：

- `platform setup`、`platform doctor`、`platform status`、`platform admin`、`platform devices`、`platform plugins`；
- 本机临时 `platform console`，它有另一套表单式导航和插件 UI；
- 本地 TOML 配置（仓库、`[admin] remote`、DSH/code-server）。

结果是同一个“服务器管理”心智模型被拆成多个表面：

1. 管理页看不到插件安装/更新；
2. 插件中心看不到工作区/设备/应用；
3. 本地 console 与 PWA 的 section 名称、顺序、动作不一致；
4. `platform.admin.v1` 不在 welcome 时按钮直接消失，用户不知道是角色、remote 开关还是版本问题；
5. operator 和 admin 的可见集合不同，但 UI 没有统一说明。

## 2. 统一 IA

新增一个 `ManagementCenter` overlay，默认打开 **概览**。顶层 section 固定为：

| 顺序 | section id | 标签 | 主要内容 | 数据来源（首片） |
|---:|---|---|---|---|
| 1 | `overview` | 概览 | 就绪状态、Session、能力徽标、插件/应用/设备计数、实例摘要、健康告警 | `status.get`、`instances.list`、`plugins.list` |
| 2 | `access` | 设备与访问 | 设备只读列表、角色/撤销/配对（仅本机/owner）、插件授权（pluginGrants） | `devices.list`、`pluginGrants.list`、本地 ops |
| 3 | `workspaces` | 工作区 | 工作区列表、label/scopes/enabled、root/默认/创建/删除（仅本机/owner） | `workspaces.list`、`workspaces.update`、本地 ops |
| 4 | `plugins` | 插件 | 子标签：**已安装 / 市场 / 任务**；受管内置 DSH/code-server 启停、外部插件安装更新回滚 | `plugins.list/available/operation/jobs` |
| 5 | `apps` | 应用 | DSH / code-server 等 Web 应用、插件健康、应用就绪、appId/origin 摘要（不显示 cookie/secret） | PWA：`webapp.v1/list` + `plugins.list`；本地 console：`status.get` + `plugins.list` |
| 6 | `tasks` | 任务 | 全局操作/任务（与插件 tab 的“任务”共用同一数据，不重复请求） | `jobs.list` |
| 7 | `diagnostics` | 诊断 | 状态快照、能力/插件健康、doctor 提示、复制诊断命令；不执行 shell | `status.get`、`plugins.list`、`webapp.v1/list`（可选） |
| 8 | `config` | 配置 | 仓库、`[admin] remote`、DSH/code-server 配置的只读/锁定说明；本机/owner 可编辑（后续切片） | 首片只读/锁定，不新增 AdminService op |

补充规则：

- **应用** tab 首片不新增 AdminService op：PWA 复用已存在的 `webapp.v1/list`（需要 `webapp.v1` 能力）；本地 console 复用 `status.get`/`plugins.list` 显示 managed 插件与 `webapp.v1` 能力状态。若要求本地 console 也逐 app 显示就绪，S2 再增加**只读** `apps.list`（不增加写权限），首片不为此扩大服务端 API。
- **任务**顶层与插件 tab 的“任务”共享 `jobs.list` 结果；插件 tab 可按 pluginId 过滤，顶层显示全部。切换不重复请求。
- **文件传输**暂不加入顶层；未来若做独立收件箱/传输队列，可作为 `tasks` 或独立 `transfers` 入口，不改现有 IA 语义。
- 所有 section 不写入 `LocalLayoutStore`；overlay 不成为 View，也不写 URL/hash。深链由 Shell 内存 API `openManagement({ tab })` 提供；页面刷新后不恢复 overlay。
- 应用/插件/配置里的服务端字符串一律 `textContent`，不渲染 HTML；不显示 token、cookie、DSH secret、仓库私钥、hostRoot、任意宿主路径。

## 3. Shell 入口与门控

### 3.1 单入口

- 工具栏只保留一个 `[data-action="admin"]`（文本“管理”），首页保留一个 `[data-action="empty-admin"]`（文本“管理”）。
- 删除独立的 `[data-action="plugins"]` / `[data-action="empty-plugins"]` 入口；插件管理成为 `ManagementCenter` 的 `plugins` tab。
- 为兼容迁移，现有 E2E 需要从“点击插件按钮”改为“点击管理 → plugins tab”；不保留可见的双入口，避免继续分裂。
- 可选：首页概览卡片提供“插件”“应用”“诊断”快捷链接，但这些链接只打开同一个 `ManagementCenter` 并带 `tab`，不是独立 overlay。

### 3.2 访问描述符

Shell 不应在 UI 中散落判断 `platform.admin.v1`。由连接层/Shell 计算一个 `ManagementAccess`（实现可命名不同）：

```ts
type ManagementAccess = {
  visible: boolean
  enabled: boolean
  canMutate: boolean
  canEditLocalOnly: boolean
  reason?: 'admin-remote-disabled' | 'operator' | 'not-ready' | 'owner-readonly'
  capability: 'platform.admin.v1' | string // owner 模式可替换
}
```

- `platform.admin.v1` 存在：受管 admin 模式，`visible=true/enabled=true`，`canMutate=true`（服务端仍最终校验），`canEditLocalOnly=false`。
- 设备 role=admin 但 capability 不存在：`visible=true/enabled=false`，`reason='admin-remote-disabled'`。入口显示禁用态和原因（“远程管理未开启：请在服务器设置 `[admin] remote=true`”），不发起 AdminService 调用。
- 设备 role=operator 且 owner 模式未启用：`visible=false`，保持 operator PWA 简洁；不显示半残的管理入口。
- owner 模式（另一设计）：由 owner/管理 capability 或服务端下发的 management hint 决定；`canEditLocalOnly` 可为 true。UI 不硬编码“admin+remote”，只消费访问描述符。
- 连接未 ready：隐藏或禁用入口，不保留旧数据；`reason='not-ready'`。
- 服务端仍是最终权限权威：远程 `admin.local_only`、`admin.remote_disabled`、`permission.denied` 等错误必须显示原因，不能只靠前端隐藏。

当前连接状态没有稳定的 role 字段时，需要在 `welcome`/连接层增加只读的 role 或 management hint；这是 S1 的小前置条件，不改变 AdminService。

### 3.3 Overlay 语义

- `[data-role="management-overlay"]`，`role="dialog"`、`aria-modal="true"`、`aria-label="服务器管理"`；
- 标题区：标题、刷新当前 section、关闭；刷新只刷新当前 section 与共享 `status.get`，不刷新全部 tab；
- 关闭：Escape、关闭按钮；关闭后把焦点还给打开入口；
- 打开时聚焦标题或关闭按钮；Tab 焦点限制在 overlay 内（首片可用简单 focus trap；不可用时至少保证 Escape/焦点返回）；
- 不创建 Tab、不写 layout、不改变当前工作区选择、不自动重连；
- 连接断开/能力消失：立即关闭并丢弃数据，不保留旧管理页；重连后重新按当前 capability 打开入口；
- 打开后默认 `overview`；同一次 overlay 生命周期内记住上次 tab；不跨页面持久化。

## 4. 组件与数据流

### 4.1 推荐实现顺序

1. 新建 `client/src/management/management-center.ts`（overlay、tabs、共享状态、focus/错误/重连提示）；
2. 将现有 `AdminPanel` 的渲染方法抽成 `admin-sections`（状态/实例/工作区/grants/设备），将 `PluginCenter` 抽成 `plugin-sections`（已安装/市场/任务），保留现有选择器和纯文本渲染逻辑；
3. Shell 只懒创建 `ManagementCenter`；删除/废弃 `adminPanel`、`pluginCenter` 两个单例入口；保留旧类作为内部组件或兼容 wrapper，不保留双 overlay；
4. 更新 E2E 选择器，验证旧 AdminPanel/PluginCenter 功能全部在 tabs 内；
5. S1b 再对齐本地 console 的 section 标签/顺序（见 §5）；S2 评估 owner 模式和只读 `apps.list`。

### 4.2 数据加载与去重

- 打开 overlay：只请求 `status.get`（共享）+ 当前默认 tab 数据；**不要**同时拉取 AdminPanel 的五份和 PluginCenter 的四份数据。
- 每个 tab 首次激活时懒加载并缓存；刷新当前 tab 只重取该 tab 数据和 `status.get`；失败项单独显示错误，不影响其他已加载 tab。
- `jobs.list` 在 `tasks` 与插件 tab 之间共享缓存；插件操作成功后刷新插件列表、status 和 jobs，不自动刷新全部管理数据。
- 插件操作轮询只在插件/任务 tab 活跃时进行；关闭 overlay、切换 tab 或卸载时停止轮询/定时器。
- 不重复调用 `status.get`、`plugins.list`、`webapp.v1/list`；同一数据有单一来源。
- 所有异步回调必须检查 overlay generation/closed 状态，关闭后不得写 DOM。

### 4.3 首片数据能力

| 数据 | 首片来源 | 备注 |
|---|---|---|
| 状态/实例 | `status.get`、`instances.list` | 远程投影不含 hostRoot |
| 工作区/设备/grants | `workspaces.list`、`devices.list`、`pluginGrants.list` | 远程只读或允许的更新 |
| 插件/市场/任务 | `plugins.*`、`jobs.list` | 复用 PluginCenter 逻辑 |
| 应用 | PWA `webapp.v1/list`；本地 `status.get`+`plugins.list` | 首片不新增 AdminService op |
| 诊断 | 上述只读快照 + 复制 `platform doctor` 命令 | 不在浏览器执行 doctor/shell |
| 配置 | 只读/锁定提示；本地 console/owner 后续表单 | 首片不返回仓库/密钥内容 |

## 5. 本地 console 对齐

本地 console 继续是**本机 break-glass 完整 GUI**，不因 PWA 统一而失去本地 root 能力；但标签和顺序与 PWA 一致：

| 统一 section | 本地 console 现有/新增 | 说明 |
|---|---|---|
| 概览 | 由 `status-section` 扩展/重命名 | 状态、实例、插件计数 |
| 设备与访问 | `devices-section` + `grants-section` | 本机配对/角色/撤销/授权 |
| 工作区 | `workspaces-section` | 本机可创建/删除/root/default |
| 插件 | `plugins-section` | 已安装/市场/任务；保留现有 `#plugins-section`、`#plugin-market-*` 等选择器 |
| 应用 | 新增只读 section（可先复用状态/插件投影） | 逐 app 就绪在 S2 与只读 `apps.list` 对齐 |
| 任务 | 新增/复用 jobs 区域 | 与插件任务同源 |
| 诊断 | 新增只读 section | 显示状态快照与 `platform doctor` 命令提示；不新增执行接口 |
| 配置 | 新增本机表单（S2） | 仓库 URL/公钥、`[admin] remote`、DSH/code-server 配置；不把秘密回显到 DOM |

- 本地 console 保留现有 ID（`status-section`、`workspaces-section`、`grants-section`、`devices-section`、`plugins-section`），新增 `apps-section`、`tasks-section`、`diagnostics-section`、`config-section`；可用顶部 tab/anchor 导航，避免只靠长页面滚动。
- 本地 console 的“本机专属”动作在 PWA 中显示为锁定/禁用，并标注“仅本机”或“owner 可编辑”；不是简单隐藏整个 section。
- `platform console --plugins` 保留为初始/聚焦插件 tab 的别名；后续可加 `--section`，但首片不改变现有启动参数语义。
- PWA 与本地 console 不共享运行时代码；至少共享本文的 section id/标签/顺序契约，并在两侧测试中固定。后续可抽共享 JSON/TS/Go 常量，首片不做跨语言生成。

## 6. 门控矩阵

| 模式 | 入口 | 概览/诊断/应用 | 插件 | 设备/工作区/授权 | 配置 |
|---|---|---|---|---|---|
| 受管 admin+remote（`platform.admin.v1`） | 显示“管理” | 显示只读 | 安装/更新/启停/回滚/移除（外部）；DSH/code-server 仅启停 | 设备只读；工作区 label/scopes/enabled 可改；root/创建/删除/默认、配对/角色/撤销锁定“仅本机”；grants 可改 | 显示锁定说明，不读取仓库/密钥 |
| admin 但 remote=false | 显示禁用入口 + 原因；不调用 | 不打开/不请求 | 不可用 | 不可用 | 不可用 |
| operator 且无 owner 模式 | 隐藏；不调用 | 不显示 | 不显示 | 不显示 | 不显示 |
| owner 模式（另一设计） | 由 owner capability/hint 显示 | 显示 | 按 owner 权限；本地/owner 配置可编辑 | 可编辑若 `canEditLocalOnly` | 可编辑若 `canEditLocalOnly`；否则锁定 |
| 本机 console | 始终 | 显示 | 完整 | 完整本机权限 | 本机可编辑（S2） |

补充：

- operator 模式首片不提供“只读管理浏览”；如未来提供，作为独立只读 capability/入口，不与 admin 混用。
- admin remote=false 的禁用入口只显示原因和本机配置提示，不自动尝试连接/重试。
- 服务端 `admin.local_only`/`admin.remote_disabled`/`permission.denied` 仍是最终结果；UI 只展示已知原因。

## 7. 关键流程

1. **受管 admin 插件安装**：管理 → 插件 → 市场 → 搜索/选版本 → 确认安装 → `plugins.install` → 轮询任务 → 刷新已安装/任务 → 显示“插件变更需重新连接/刷新后对当前 PWA 连接生效”；不自动重连。
2. **受管 DSH/code-server 启停**：管理 → 插件/应用 → 查看 managed/health/app 状态 → 确认影响（launch 停止自有 DSH；attach 不停止既有 DSH；code-server 停止其进程）→ enable/disable → 刷新；失败显示 code/原因，不留下假状态。
3. **设备撤销**：本机 console/owner → 设备与访问 → 选择设备 → 确认（明确会关闭其连接）→ 执行；受管 admin 看到锁定说明。不可无确认执行。
4. **工作区 root/默认**：本机 console/owner → 工作区 → 显示当前 root/默认/活跃实例 → 确认并处理 force/实例影响；受管 admin 仅能改 label/scopes/enabled，root 控件锁定并标注仅本机。
5. **插件授权**：设备与访问 → 插件授权 → 选择插件/工作区/scopes → 保存；受管 admin 可改已有授权，不能越过工作区 scopes。
6. **仓库/配置**：本机 console/owner → 配置 → 查看信任根/仓库/`[admin] remote`/DSH/code-server；修改前确认、备份/校验；不把仓库私钥或 token 回显；受管 admin 仅见锁定说明。S1 不新增远端配置 API。
7. **诊断**：管理 → 诊断 → 查看 status/能力/插件健康；复制 `platform doctor` 命令到本机执行；不在浏览器内执行 shell。
8. **能力丢失/断线**：overlay 立即关闭或显示不可用，不保留旧数据；重连后按当前 capability 重新决定入口。
9. **本机 console 断线/失败**：各 section 单独显示错误，不丢其他 section；console 退出即销毁 token/会话。

## 8. 错误、重连与可访问性

- 错误统一显示 `code: message`（纯文本），区分 `permission.denied`、`admin.remote_disabled`、`admin.local_only`、`admin.invalid_request`、`unavailable`、`client.protocol_error`。
- 插件 mutating 操作成功后在管理 overlay 显示持久重连提示；失败不显示成功提示；重连由用户显式操作。
- 空态/加载态/错误态按 section 独立；一个 section 失败不阻止其他 section 已加载数据。
- Overlay：dialog 语义、aria-label、Escape、焦点返回、tablist/aria-selected、禁用项 aria-disabled 和可见原因；禁用原因不能只放在 title。
- 所有文本使用 textContent；不把服务端返回的标题/错误/描述插入 innerHTML。
- 不在 DOM/URL/日志中放 token、cookie、DSH secret、仓库私钥、hostRoot；不显示下载包内容。

## 9. 测试与验收

**客户端单元**：

- `ManagementCenter` 默认 overview、tab 切换、懒加载/缓存、刷新当前 tab、关闭/重开清理；
- 打开时不并发请求全部 admin 数据；tab 切换不重复 `status.get`/`plugins.list`/`jobs.list`；
- `ManagementAccess` 矩阵：managed admin、admin remote off、operator、owner readonly、owner editable、not-ready；
- 插件/DSH/code-server 操作只在正确 tab 调用正确 AdminClient 方法；轮询只在活跃时；
- 设备撤销/工作区 root/禁用 managed 插件必须确认；取消不调用；
- 不渲染 HTML、不泄露秘密/路径；
- focus trap/焦点返回/Escape/aria-selected/disabled reason。

**E2E**：

- 现有 admin/plugin-center 测试迁移到“管理 → plugins/access/...”；管理页不再有插件安装按钮；插件中心不再独立 overlay；
- 受管 admin：安装/更新/启停/回滚外部插件、managed DSH/code-server 启停、重连提示；
- admin remote=false：禁用管理入口与原因，无 AdminService 请求；
- operator：无管理入口；
- owner 模式（若 S2 落地）：所有配对设备可见，按 `canEditLocalOnly` 显示/锁定；
- 本地 console：section 标签/顺序与 PWA 一致，现有 `#plugins-section` 等测试保持；
- 无新 AdminService op（除非 S2 明确引入只读 apps.list）；现有 14 项 E2E 不回退。

**首片验收**：PWA 只有“管理”一个入口；管理页包含概览/设备与访问/工作区/插件/应用/任务/诊断/配置；AdminPanel 与 PluginCenter 旧入口/旧 overlay 不再同时存在；现有 AdminService 操作全部可达且无重复调用；admin remote off 的原因可见；本机 console 标签与 PWA 对齐（可先保留旧 ID）。

## 10. 非目标与开放风险

- 不重写 AdminService；不新增写操作；不改变远程权限（owner 模式另行设计）。
- 不做原生壳、文件传输实现、公共市场、共享多用户、仓库信任根远程编辑（S2 评估）。
- 开放风险：当前连接没有 role 字段，需要补只读 role/management hint；`webapp.v1/list` 不能覆盖本地 console 的逐 app 就绪，S2 可能需要只读 `apps.list`；本地 console 与 PWA 双实现仍可能漂移，需 section 常量/测试；焦点 trap 和移动端 overlay 高度需要真机验证；旧 E2E 选择器迁移会带来测试改动。

**推荐首片（S1）**：先只做客户端统一 `ManagementCenter`（概览/设备与访问/工作区/插件/应用/任务/诊断/配置锁定），复用现有 AdminPanel/PluginCenter 渲染和 AdminClient，不新增服务端 op；同时把 Shell 入口收敛为一个“管理”，补 `ManagementAccess`（含 admin remote off 原因），更新 E2E。随后 S1b 对齐本机 console 标签/导航；S2 再处理 owner 模式、只读 `apps.list`、配置表单和仓库信任根远程编辑。
