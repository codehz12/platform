# 客户端插件中心（PWA，Wave 2）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 2 设计基线（2026-12-20）；尚未实现 |
| 日期 | 2026-12-20 |
| 范围 | PWA 一级插件中心 overlay、与 AdminPanel/本地 console/CLI 的分工、市场概览、角色与安全边界、测试与实施切片 |
| 相关文档 | [客户端总览](README.md)、[Shell/View Host](shell.md)、[服务端管理面](../server/admin.md)、[受信任插件商店](../plugins/marketplace.md)、[插件管理](../plugins/manager.md)、[隔离与沙箱](../security/sandbox.md)、[P1 骨架](../plan/p1-skeleton.md)、[部署](../../docs/deploy.md) |

本文定义 PWA 的专用**插件中心**。它是平台客户端的受控 overlay，不是布局 View，也不是服务端插件或插件管理器本身。插件中心只通过现有 `platform.admin.v1` 的 admin 操作工作；服务端权威仍是 `pluginmgr`/`AdminService`。本阶段不新增服务端 op、不改插件包/索引 schema、不提供公共插件市场。

## 1. 目标、非目标与阶段边界

### 1.1 目标

- 把插件管理从通用“管理”页中拆出，成为工具栏和首页都可直接进入的一级入口。
- 采用 admin + 远程管理能力门控：只有 `welcome.capabilities` 包含 `platform.admin.v1` 的连接才显示入口和打开插件中心。
- 提供 `已安装`、`插件市场`、`任务/健康` 三个任务区，覆盖已安装插件启停/移除/回滚、受信任仓库插件搜索/详情/安装/更新、异步操作进度。
- 复用现有 `platform.admin.v1` ops：`status.get`、`plugins.list`、`plugins.available`、`plugins.install`、`plugins.update`、`plugins.enable`、`plugins.disable`、`plugins.remove`、`plugins.rollback`、`plugins.operation`、`jobs.list`；不新增协议能力。
- 提供明确的重连提示和 trust/no-sandbox 提示，不把插件管理伪装成普通“应用商店安装”。
- 将通用 AdminPanel 恢复为服务器管理页（工作区、授权、设备、状态等），不再承载插件安装/更新/回滚主流程。

### 1.2 非目标（Wave 2 明确不做）

- operator 只读插件浏览/发现（需要单独的角色/协议设计；本阶段 operator 完全不显示入口）。
- 公共插件市场、社区提交/审核、评分/评论、支付、发布者独立签名。
- 自动更新、后台轮询升级、静默重启当前连接。
- 仓库 URL/公钥编辑、仓库管理 UI/CLI、`[[pluginRepos]]` 配置编辑；仓库信任根只允许本机配置/本机管理。
- README/图标/截图/分类等更丰富市场元数据；当前索引没有这些字段，UI 不得伪造。
- 将 DSH/code-server 或任意远程 Web 应用嵌入插件中心；它们属于 P2 `webapp.v1`/原生 WebView 方向，不是本页 overlay 的 View。
- 从插件中心直接调用 `plugin-store`、`pluginhost`、admin.sock 或文件系统；所有操作仍经 AdminService。
- 将插件管理器本身做成插件；插件中心是平台内置客户端组件。

### 1.3 与现有管理面的边界

| 表面 | 入口 | 传输/认证 | 管理范围 |
|---|---|---|---|
| **PWA 插件中心** | 工具栏“插件”/首页“插件” | 现有 WSS + `platform.admin.v1`；admin 设备 + `[admin] remote=true` | 插件列表/市场/安装更新/启停/回滚/移除/任务 |
| **PWA 管理（AdminPanel）** | 工具栏“管理” | 同一 WSS + `platform.admin.v1` | 状态（含只读插件计数）、实例、工作区、pluginGrants、设备只读；**不含插件安装/更新/回滚 UI** |
| **本机 console** | `platform console [--plugins]` | 临时回环 HTTP + 一次性 bootstrap token → admin.sock | 本机管理员：插件管理 + 既有工作区/授权/设备等；仅本机 |
| **本机 CLI** | `platform plugins ...` | `admin.sock`，本机 | 同一 AdminService 插件操作的脚本化入口 |
| **插件作者工具** | `platform-plugin`（开发者工具，不随发布集） | 本机文件系统 | 打包/签名/索引；不是运行时插件管理面 |

AdminPanel 与插件中心可以同时作为 PWA overlay 存在，但同一时刻只应由 Shell 打开一个；AdminPanel **不再加载** `plugins.list`/`plugins.available`/`jobs.list`，也不执行插件 mutating ops。AdminPanel 可以保留 `status.get` 返回的插件计数/健康摘要（只读提示“在插件中心管理”）。

## 2. 入口、Overlay 与 Shell 接线

### 2.1 入口与门控

- 工具栏按钮：`button[data-action="plugins"]`，文本“插件”；位于主/次工具栏分组中与“扩展”区分（扩展是已安装 Client Extension 的入口，插件中心是管理入口）。
- 首页快捷动作：`button[data-action="empty-plugins"]`，文本“插件”；与 `empty-extensions`（扩展）分开。
- 两个入口默认 `hidden`；只有 `connection.capabilities?.includes('platform.admin.v1') === true` 时显示。该判断与 AdminPanel 的“管理”入口相同，但不是管理页的一部分。
- 角色由服务端最终检查：非 admin 或 `[admin] remote=false` 时即使伪造前端调用，`platform.admin.v1` 也会拒绝；UI 门控只影响展示。
- `platform.admin.v1` 失效、连接非 ready、或设备角色/配置变化导致能力消失时：隐藏“插件”/首页动作，并关闭已打开的插件中心；不保留旧插件数据。
- 入口可见性由 Shell 统一的 admin 能力同步逻辑驱动；插件中心不能通过本地布局/URL 直接打开。

### 2.2 工作区/传输与 overlay 语义

- 插件中心是**全屏 overlay**，由 `document.body` 或 Shell 根文档挂载；不创建 Tab、不写 `LocalLayoutStore`、不绑定 `viewId`、不持久化打开状态。
- 每次打开以当前连接重新读取数据；关闭即停止轮询/计时器并移除 DOM。重新打开默认回到“已安装”或上次会话选中的 tab（应明确：默认已安装；tab 选择只在本次 overlay 生命周期保留）。
- API 轮廓（实现命名可调整，但职责固定）：

  ```ts
  interface PluginCenterOptions {
    client: AdminClient
    document: Document
    onClose?: () => void
    pollIntervalMs?: number
  }
  class PluginCenter {
    open(): void
    close(): void
    get isOpen(): boolean
    dispose(): void
  }
  ```

- Shell 懒创建单例 `PluginCenter`，传入当前连接的 `capabilities.admin` 与 Shell 根 `Document`；`openPluginCenter` 回调由 Shell 的 UI handler 触发；卸载 Shell、连接断开/丢失 admin 能力时调用 `close()`/`dispose()`。
- 新增可选 UI port/handler（旧测试 fake 可省略）：

  - `ShellUiHandlers.openPluginCenter?(): void`
  - `ShellUiPort.setPluginManagementAvailable?(available: boolean): void`

- 通用 AdminPanel 同样保留 `openAdmin` 与 `setAdminAvailable`；两者由同一 admin 能力同步，但打开不同 overlay。不将插件中心做成 layout View 或 Renderer。

## 3. 信息架构与精确交互

所有渲染必须使用 DOM API/`textContent`；禁止把服务端字段或插件名称/描述/错误/README 类文本作为 HTML 插入。不得加载外部字体/脚本/图片；沿用 PWA CSP。公共市场占位不渲染任何服务端数据。

### 3.1 顶层

- `[data-role="plugin-center-overlay"]`（`role="dialog"`、`aria-modal="true"`、`aria-label="插件中心"`）→ `.plugin-center`。
- 标题“插件中心”；关闭 `button[data-action="plugin-center-close"]`；刷新 `button[data-action="plugin-center-refresh"]`；Escape 关闭；打开时焦点落在关闭按钮/标题。
- 常驻信任提示 `.plugin-center-trust-banner`，至少包含：
  - “仅使用本机配置的受信任 curated 签名仓库”；
  - “P1 插件与 platformd 同 UID 运行，无 OS 沙箱；manifest 权限仅为声明，不等于系统限制”；
  - “公共插件市场未开放（需要 OS 沙箱/独立 UID）”。
- Tablist：`[data-role="plugin-center-tabs"]`，按钮 `[data-action="plugin-center-tab"][data-tab="installed"]`、`data-tab="marketplace"`、`data-tab="jobs"`；`aria-selected`；对应区 `data-role="plugin-center-installed"` / `plugin-center-marketplace` / `plugin-center-jobs`。切换 tab 不离开 overlay、不发新管理操作；可复用已加载数据，刷新按钮重新拉取。

### 3.2 已安装（Installed）

- 列表容器 `[data-role="plugin-center-installed-list"]`；空态 `[data-role="plugin-center-installed-empty"]`；错误 `[data-role="plugin-center-error"]`（`role="alert"`）。
- 每行 `.plugin-center-plugin-row[data-plugin-id]`；使用 `plugins.list` 返回字段：`pluginId`、`builtin`/`source`、`enabled`、`activeVersion`/`version`、`previousVersion`、`healthy`、`state`、`code`、`capabilities`、可选 `clientExtension`。
- 显示：插件 ID/名称（当前 `plugins.list` 无独立 name 时用 ID，不伪造 name）、来源（builtin/external/repo）、版本、能力、健康/状态、错误码（只做文本）。
- 内置插件（`builtin=true` 或 `source="builtin"`）：只读展示，无启用/禁用/移除/回滚/更新按钮；显示“内置（只读）”。
- 外部插件：
  - 启用状态按钮：`button[data-action="plugin-center-disable"][data-plugin-id]`（已启用）或 `[data-action="plugin-center-enable"][data-plugin-id]`（未启用，可带 `data-version`）；调用 `plugins.disable`/`plugins.enable`。
  - `previousVersion` 存在时显示 `button[data-action="plugin-center-rollback"][data-plugin-id][data-version="<previousVersion>"]`，文本“回滚到 <version>”。
  - 移除 `button[data-action="plugin-center-remove"][data-plugin-id]`。
  - 若市场数据里存在兼容且不同于 active 的版本：显示更新徽章 `.plugin-center-update-badge` 和 `button[data-action="plugin-center-update"][data-plugin-id][data-version][data-repo-id]`；按钮使用最高兼容版本，不自动更新。
- 行内“详情”`details[data-role="plugin-center-plugin-details"]`（可选但需保留精确 hook）显示 capabilities/hostApi/permissions/clientExtension/错误；不显示 hostRoot/宿主路径。
- 操作期间禁用该行相关按钮，避免重复点击；不要把操作按钮变成“成功”而没有真实返回。

### 3.3 插件市场（Marketplace / trusted repos）

- 这是 `plugins.available` 的**受信任仓库目录**，不是公共市场；标题/说明为“受信任插件仓库（本机配置）”。
- 控件：
  - 搜索 `input[data-role="plugin-center-market-search"]`（按 pluginId/name/summary 不区分大小写过滤，保留输入值跨刷新/操作）；
  - 仓库筛选 `select[data-role="plugin-center-market-repo"]`（选项来自当前 available 的 repoId；不要显示/编辑 URL/公钥）；
  - 计数 `[data-role="plugin-center-market-count"]`（“显示 N / M 个插件”）；
  - 列表 `[data-role="plugin-center-marketplace-list"]`；空态 `[data-role="plugin-center-market-empty"]`。
- 每张卡片 `.plugin-center-market-card[data-plugin-id][data-repo-id]`：repo 徽章、pluginId/name/summary、各版本 serverApi/capabilities/hostApi/permissions、兼容性（`compatible=false` 时禁用安装/更新并显示诊断）、已安装版本/更新可用徽章、`clientExtension` mode（仅当前字段）。
- 详情 `details[data-role="plugin-center-plugin-details"]` 展示现有摘要字段（不要显示 package URL、sha/size 可作为文本；不得展示宿主路径）。
- 安装：
  - 未安装插件显示 `input.plugin-center-install-enable[type="checkbox"]`（默认勾选“安装后启用”）与 `button[data-action="plugin-center-install"][data-plugin-id][data-version][data-repo-id]`；
  - 调 `plugins.install({repoId,pluginId,version,enable})`；
  - 已安装且 activeVersion 不同版本显示 `button[data-action="plugin-center-update"]`（版本/仓库 data 属性同已安装行），调 `plugins.update({pluginId,version,repoId})`；
  - 绝不调用 `plugins.install` 覆盖内置 ID；绝不自动安装。
- 公共市场占位：`[data-role="plugin-center-public-market"]`，只读禁用样式/文本“公共插件市场未开放（需要 OS 沙箱/独立 UID）”；**不得有可点击按钮、输入框、假安装链接、伪造评分/下载量**。可以在市场 tab 底部作为提示，不参与搜索/计数，不发请求。
- 不允许仓库 URL/公钥输入、添加/删除仓库按钮、直接访问仓库 HTTP 的 fetch；数据只来自 `plugins.available`。
- 不要求/不实现 README、图标、截图、分类、更新日志、评分、自动更新；当前没有 schema，UI 不应显示空白假字段。

### 3.4 任务与健康（Jobs/health）

- 任务列表容器 `[data-role="plugin-center-jobs"]`；每行 `.plugin-center-job-row[data-operation-id][data-state]`，来自 `jobs.list`/`plugins.operation`；显示 op、pluginId、version、phase、created/started/finished 时间、errorCode/errorMessage（纯文本）。
- 操作状态区 `[data-role="plugin-center-operation"]` 带 `data-state`（`idle`/`queued`/`running`/`succeeded`/`failed`）；安装/更新等触发后实时更新；失败显示 `[data-role="plugin-center-error"]` 的 `code: message`。
- 健康摘要来自 `status.get`/`plugins.list`：运行中任务数、插件数、健康数；不展示 hostRoot/实例路径/终端内容。
- 刷新按钮同时重新请求 `status.get`、`plugins.list`、`plugins.available`、`jobs.list`；单项失败可独立显示错误，不阻塞其他区。

### 3.5 重连提示

- 成功完成任意 mutating 插件操作（`plugins.install/update/enable/disable/remove/rollback` 返回的 operation 到达 `succeeded`）后，显示：
  - `[data-role="plugin-center-reconnect-hint"]`，文本至少：“插件变更需重新连接/刷新后对当前 PWA 连接生效（welcome capabilities 是连接时的快照）。”；
  - 不自动断开/重连；不把旧连接的能力快照伪装成立即更新。
- 失败操作不显示该“成功”提示，仅显示错误。
- 当前 PWA 连接若已是新连接/刷新后，提示可在下次打开 overlay 时清除；实现不持久化到本地存储。插件中心打开期间重新连接时重新加载/清除状态按实现定义，但不得展示陈旧成功。

## 4. 数据流、操作与错误

### 4.1 打开/刷新

并行发起（独立的 Promise 处理，单项错误不吞掉其他成功数据）：

```text
status.get
plugins.list
plugins.available
jobs.list
```

- 不调用 `workspaces.*`、`pluginGrants.*`、`devices.*`、`pair`、`devices.role`、`devices.revoke` 或任何本地专属操作；这些仍属于 AdminPanel/local console。
- `plugins.available` 是实时验证索引摘要（无缓存）；任一仓库索引失败时按 AdminClient 错误显示，不在客户端拼接仓库 URL/公钥。
- 错误统一进入 `[data-role="plugin-center-error"]`；`admin.remote_disabled`、`permission.denied`、`plugin.*` 等按原 code 显示；不展示 hostRoot/token/包内容/URL 凭据。

### 4.2 变更操作与轮询

| 用户动作 | 调用 | 完成后 |
|---|---|---|
| 安装 | `plugins.install({repoId,pluginId,version,enable})` | 轮询 `plugins.operation` 到终态；刷新 plugins/status/jobs；成功显示重连提示 |
| 更新 | `plugins.update({pluginId,version,repoId})` | 同上 |
| 启用/禁用 | `plugins.enable({pluginId,version?})` / `plugins.disable({pluginId})` | 同上 |
| 回滚 | `plugins.rollback({pluginId,version})` | 同上 |
| 移除 | `plugins.remove({pluginId})` | 同上 |
| 手动刷新 | 重新读取 set | 清/保留当前 tab、搜索结果按实现；不改变仓库配置 |
| 查看 operation/job | `plugins.operation({operationId})` / `jobs.list` | 只读；不重放 mutating 请求 |

- 操作轮询间隔默认 250ms（可注入用于测试）；超时/失败显示明确错误，不宣称成功；关闭 overlay 时取消定时器，过期响应不得更新已关闭 DOM。
- `AdminClient` 仍是 API 封装；插件中心不自行拼 admin 帧或访问 WSS。
- 成功 mutating 后连接能力不会自动刷新；仅显示重连提示，不自动重连/重启 platformd。

### 4.3 错误与兼容

- 服务端返回的 `plugin.operation_in_progress`、`plugin.*`、`admin.*`、`permission.denied` 直接变成可见错误；客户端错误 `client.protocol_error` 也可见。
- 未知/不支持的 clientExtension mode 仍只显示文本，不启用；不把禁止的 `webview`/`native` 当成按钮。
- 内置插件只读，安装/更新/移除请求不应由 UI 发出；即使服务端拒绝，UI 也不伪造成功。
- 没有 offline 插件目录缓存；连接不可用时显示连接错误，不显示旧目录为可安装。

## 5. 角色、安全与状态归属

- **只有 admin + remote**：`platform.admin.v1` 需要设备 role=admin 且本机 `[admin] remote=true`；`welcome.capabilities` 仅是该连接的快照。operator 不显示入口/不打开，operator 只读插件发现延期到未来新协议。
- **服务端权威**：插件中心从不直接调用 plugin-store/pluginhost/admin.sock；不新增 ops；所有变异经 AdminService → pluginmgr 串行操作。UI 的 role 门控不是授权。
- **受信任边界**：插件中心显示仓库来自本地配置的 curated signed repos，不提供 URL/公钥输入；公共市场只有禁用占位；无自动更新。
- **沙箱诚实性**：banner 与安装确认提示必须明确同 UID、无 OS 沙箱、permissions 仅声明；不得基于 `manifest.permissions` 声称已隔离。
- **敏感数据**：不呈现 hostRoot、宿主绝对路径、token、配对码、私钥、包 URL/下载凭据、终端内容；错误文本按服务端安全错误渲染。
- **DOM/CSP**：全部 `textContent`/DOM 构建；无 `innerHTML`、无 `eval`、无内联事件、无外部资源；沿用 PWA CSP，只在本 overlay 内追加静态 CSS。
- **生命周期**：能力丢失/断开时关闭并清 timer；`dispose` 后不可重开；Shell 卸载清理单例；overlay 不持久化。
- **与 local console 分离**：PWA 插件中心是远程 admin 视图；本机 console 是回环 root 管理视图；两者不共享 token/会话/监听器；PWA 不得打开 localhost console URL，console 也不得被 Tailscale Serve 代理。

## 6. 本机 console 与 CLI 的关系（摘要）

完整 console 契约见 [服务端管理面](../server/admin.md) §6.1；本节只固定与 PWA 的分工：

- **`platform console [--plugins]`**：在 Ubuntu 本机（可由 bash 启动）启动临时 `127.0.0.1:0` 回环 console；一次性 token 在 fragment，兑换 HttpOnly 会话 cookie；`--plugins` 只改变初始/聚焦 section 为插件，不改变监听地址、认证、CSP 或后端；不新增 HTTP 路由，所有操作仍走现有 `/api/admin` → `admin.sock` → AdminService。
- 本机 console 是**本机管理员**，可管理插件并保留既有工作区/授权/设备/配对能力；不是插件、不是远程管理，也不能从 Tailscale/LAN 访问；配置中的仓库 URL/公钥仍只通过本机 config/管理员操作，不在 console UI 输入。
- **CLI `platform plugins ...`**：同一 AdminService 插件操作的脚本化入口（本机 admin.sock）；与 console/PLUGIN CENTER 共享语义与错误，不共享 UI。
- 三者操作映射一致；插件中心仅使用 `platform.admin.v1` 的远程允许子集，不调用 console/CLI 进程，也不读取 `admin.sock`。

## 7. 测试与验收

### 7.1 客户端单测（jsdom/TS）

- 门控：无 `platform.admin.v1` 时“插件”工具栏/首页按钮隐藏、`openPluginCenter` 不打开；能力出现时显示；能力丢失关闭 overlay/隐藏；operator（无该能力）完全无插件中心。
- 入口：工具栏 `[data-action="plugins"]` 与首页 `[data-action="empty-plugins"]` 均触发打开；插件中心不是 layout View，不写 LocalLayoutStore；Escape/关闭/卸载清理定时器与 DOM。
- 分区：tabs 切换；默认已安装；打开并行调用 set；单项失败仍渲染其他区。
- 已安装：外部插件启停/移除/回滚按钮；内置只读；更新徽章/按钮选最高兼容版本且不自动更新；previousVersion 回滚版本正确。
- 市场：搜索/仓库筛选/计数/空态；详情 text-only（恶意名称/摘要无 HTML）；兼容=false 禁用；安装 checkbox 默认 true 并传递 enable；公共市场占位无 action/输入/假数据。
- 操作：install/update/enable/disable/remove/rollback 调正确 AdminClient 方法/参数；轮询到 succeeded/failed；错误显示 code/message；busy 禁用；成功 mutating 显示重连提示，失败不显示；不自动重连。
- 安全：所有服务端字符串按 textContent；无 innerHTML/eval/外部 fetch；不调用 workspaces/pluginGrants/devices/pair/role/revoke；无 hostRoot/URL 输入。
- 迁移：删除/改写 AdminPanel 的插件 section 测试；AdminPanel 不再调用 `plugins.*`/`jobs.list`；旧 `[data-action="admin-plugin-*"]` 不再存在于管理页；新增 PluginCenter 等价覆盖。

### 7.2 local console / CLI

- Go route tests：`/api/admin` 接受 `plugins.list`、`plugins.available`、`plugins.install`、`plugins.update`、`plugins.enable`、`plugins.disable`、`plugins.remove`、`plugins.rollback`、`plugins.operation`、`jobs.list`，校验 CSRF/会话仍生效，并转发到 admin.sock 的 AdminService；原有鉴权/一次 token/loopback/CSP/Origin 测试保持。
- console HTML/API 契约：插件 section 有 list/available/install/update/.../operation/jobs 控件和信任/公共市场提示；不包含仓库 URL/公钥输入、任意 shell 执行或外部资源；`platform console --plugins` 设置初始插件 section（或明确 focus hook），不带该 flag 时行为不变；未知 flag 拒绝。
- CLI/启动测试：`platform console --plugins` 解析、错误参数、仍只有一个临时 listener；退出/取消关闭 server；`platform plugins` 既有命令回归。
- 如存在浏览器/JS 测试框架，补 console 插件操作的客户端脚本测试；至少用 Go 路由和 HTML 契约测试覆盖核心调用链，不把未运行的 UI 当作已验证。

### 7.3 E2E

- 管理员设备从 PWA 打开 **“插件”**（不是“管理”），搜索并安装/更新示例受信任仓库插件；轮询成功后出现重连提示；安装后插件列表可见。
- “管理”仍可打开，展示工作区/授权/设备；**不再有插件安装/更新/回滚 UI/API 调用**；工作区/设备既有流程回归。
- 普通 operator 设备看不到“插件”按钮/首页快速动作，也无法打开 Plugin Center；管理入口也无。
- 现有 E2E 的 admin 安装/扩展测试改为插件中心路径；不得继续用旧 AdminPanel 插件按钮断言。
- local console 若可做浏览器 E2E：从 bash 启动 `platform console --plugins`，通过一次性 URL 打开本机页面，完成插件列表/available/安装操作；至少 Go 路由测试优先。

## 8. 实施切片与文件归属建议（下一批 agents）

1. **Shell/UI 接线**（client）：`src/app/shell.ts`（sync availability、懒创建/关闭 PluginCenter、handler）、`src/app/ui/shell-ui.ts`（工具栏/首页按钮、port/handler）、`tests/unit/ui-shell.test.ts`/`shell.test.ts`。
2. **PluginCenter 组件**（client）：新增 `src/plugin-center/plugin-center.ts`、`plugin-center.css`、`index.ts`、`tests/unit/plugin-center.test.ts`；复用 `capabilities/admin` 的 `AdminClient`；搜索/详情/安装/轮询/任务/重连提示/公共占位。 
3. **AdminPanel 拆分**（client）：`src/admin/admin-panel.ts`、`admin.css`、`tests/unit/admin-panel.test.ts` 删除插件 section 与插件/任务调用；保留 status/instances/workspaces/grants/devices 和 `admin` 入口；迁移插件测试到 PluginCenter。
4. **本地 console**（server/CLI）：`internal/localconsole/ui.go`、`server.go`（如需初始 section hook）、`internal/localconsole/*_test.go`、`cmd/platform/console.go`、`cmd/platform/main.go`（`console --plugins` 解析与 usage）、`cmd/platform/main_test.go`；只复用 `/api/admin`，不新增 listener/route。
5. **E2E/docs**：`client/e2e/pwa.spec.ts` 插件中心/管理页拆分/operator；`docs/deploy.md`、README/handoff/实现记录；本页与 admin/marketplace/client/README/design README 同步。
6. **不在本切片**：服务端新 ops、Dsh/code-server/webapp 集成、公共市场、repo 管理 UI、operator 只读 Plugin Center、metadata schema、自动更新。

## 9. 未来开放项（不阻塞 Wave 2）

- operator 只读插件发现：需要新协议/策略（当前无 `platform.admin.v1` 只读角色子集，不能偷偷放开）。
- 插件事件/能力刷新：替代“重连提示”需要 `platform.v1` 或 admin 事件通道；Wave 2 仍依赖重连/刷新。
- 丰富市场元数据（README、图标、截图、分类、许可证、发布者）与索引 schema 演进；需要签名/兼容/安全评审，不在当前 schema 内。
- 仓库管理 UI/CLI、远程仓库信任变更（当前只允许本机 config）。
- 公共市场/社区提交/审核/撤销/防回滚：依赖 OS 沙箱/独立 UID/挂载授权。
- DSH/code-server：后续 P2 受控网关/WebView，不放入 Plugin Center overlay；可在未来作为插件/远程应用条目出现在插件中心，但需单独设计。


## 7. Wave 4 补充：受管内置插件

- DSH 迁移为 pluginhost 受管内置插件后，插件中心“已安装”显示 DSH 为“内置 · 受管”，可启用/禁用并查看健康/能力；无安装/更新/回滚/移除。禁用前展示影响：launch 模式会停止该插件自有的 DSH 子进程，attach 模式不停止既有 DSH。
- 受管状态持久化在 `<stateDir>/plugin-store/builtin-state.json`（0600，schema 1）；`[dsh] enabled=false` 是本地部署总闸，禁用时不注册受管插件；状态保留。`platform plugins list` 的 `managed: true` 反映该语义。
- 细节以 [server/webapps-plugin.md](../server/webapps-plugin.md) 为准。
