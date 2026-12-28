# 服务端管理控制面（AdminService）

| 项目 | 内容 |
|---|---|
| 状态 | P1 规范（与 [决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md) 配套） |
| 日期 | 2026-12-19 |
| 范围 | 本地 CLI/admin.sock、回环 Web console、远程 `platform.admin.v1`、设备角色、工作区/插件权限管理、监控与任务进度 |
| 相关文档 | [决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md)、[workspaces.md](workspaces.md)、[pairing.md](../security/pairing.md)、[permissions.md](../security/permissions.md)、[network.md](../security/network.md)、[protocol/README.md](../protocol/README.md)、[storage.md](storage.md)、[客户端插件中心](../client/plugin-center.md)、[受信任插件商店](../plugins/marketplace.md) |

本文规范 P1 管理面的**行为、权限边界与 API 形状**；插件包格式/签名/市场与终端视图设计不在本文。管理操作的传输可替换，但必须经过同一个 AdminService 与同一套策略检查，不能各自实现权限判断。

## 1. 管理面与信任根

| 面 | 传输 | 认证/边界 | 能力范围 |
|---|---|---|---|
| 本地 CLI + `admin.sock` | Unix socket `<runtimeDir>/admin.sock`，0600，同 UID，本地 RPC 帧 | 主机服务用户；始终存在，根管理面 | 全部本地管理操作（含仅本地项） |
| 本机回环 Web console | `platform console [--plugins]` 启动的临时 HTTP 监听：仅 `127.0.0.1:<临时端口>`，进程退出即关闭；`--plugins` 仅设置初始/聚焦插件 section | 一次性 token → 会话 cookie；经 `admin.sock` 调用 AdminService | 等价本地管理员（本机操作） |
| 远程 admin（Android/PWA/native） | 现有认证 WSS + TLS 上的保留 capability **`platform.admin.v1`** | 设备 ECDSA 认证 + 设备角色 `admin` + 配置 `[admin] remote = true`；默认关闭 | `platform.admin.v1` 允许的远程操作子集 |

- P0 的 `internal/adminrpc` 管理方法（pair/devices/status）继续保留并扩展；P1 抽出与传输无关的 **AdminService**（建议 `internal/adminapi` 或等价 `internal/control` 包，名称实现期定）。`adminrpc` 的 Backend、回环 console 和远程 `platform.admin.v1` 都必须调用该服务；策略（role、remote、local-only）集中在服务层，不只在 UI 或 adapter。
- 不新增持久的管理 HTTP 监听/端口；**不把 console 或 `/admin` 路由挂在 `platformd` 的 PWA 静态源/回环 8787/Tailscale Serve 路径下**。Tailscale Serve 继续只反代平台主入口；管理只走 admin.sock、`platform console` 的临时回环监听、以及同一 WSS 的 `platform.admin.v1`。
- 本机 admin.sock/CLI 与 `platform console` 的主机管理员权限是最终兜底；远程 admin 被关闭或没有 admin 设备时仍可管理。

## 2. 设备角色与授权

- `devices.json` 的 Device 记录新增 `role`：`operator`（默认）或 `admin`。文件缺失 role（P0 已配对设备）在加载时视为 `operator`；不自动提升旧设备。
- 配对码默认生成 `operator` 设备；仅本机可生成 `admin` 配对码：`platform pair --admin`（待用配对码在内存中携带目标角色，`POST /api/pair` 请求体不变，成功后按码记录角色）；或先配对为 operator，再在本地执行 `platform devices role <deviceId> admin|operator`。`platform devices list` 可展示 role。
- 配对码生成、设备角色变更、设备撤销保持仅本地（admin.sock/CLI 与本地 console）；`platform.admin.v1` 调用时返回 `admin.local_only`。设备重命名（`devices.rename`）不同：managed 模式下 `admin` 角色 + remote 开启可调用，owner 远程也可调用；其余远程管理对设备仍只读（不返回公钥/凭据）。
- token 仍不携带 role/权限位；每次 admin 请求从服务端 device 记录读取当前 role。角色降级/撤销立即影响之后的 admin 请求；撤销仍沿用现有 `auth.revoked`/4403 关闭活跃连接。P1 不要求自动关闭仅降级后的普通连接。
- `welcome.role` 可选（`operator|admin`）仅作为 UI 提示；`welcome.capabilities` 仅对 `admin` 且 `[admin] remote = true` 的连接包含 `platform.admin.v1`。客户端不得把 welcome 内容当作授权依据；服务端每次检查设备记录。

## 3. 配置与远程开关

- 新配置键 `[admin] remote = false`（默认 false）。P1 在启动时读取；修改后重启服务生效。开关为 false 时：
  - 不向任何设备暴露 `platform.admin.v1`；
  - 本机 CLI/admin.sock/`platform console` 仍完整可用；
  - admin 设备直接发 `platform.admin.v1` 请求返回 `admin.remote_disabled`；operator 设备返回 `permission.denied`。
- 开关为 true 时仍要求 `admin` 角色；operator 调用一律 `permission.denied`。
- 该配置不改变监听地址/HTTPS 入口；不引入独立远程管理端口。远程 admin 与普通会话共用同一 WSS、Origin 校验与 TLS 信任（Tailscale HTTPS）。

## 4. 操作集合与本地/远程权限

以下操作名是 `platform.admin.v1` 的 `op`，本地 AdminService 使用同一语义（本地 RPC 方法可按现有 adminrpc 命名映射）。所有操作使用统一 request/result 信封；`params` 变更为 JSON；不接受二进制 payload。

| op | 本地 | 远程 `platform.admin.v1` | 说明 |
|---|---|---|---|
| `status.get` | 是 | 是 | 就绪、Session、registry revision、工作区/实例/插件/设备计数与健康；远程不含 `hostRoot` |
| `instances.list` | 是 | 是 | 通用实例元数据；可按 `workspaceId` 过滤；不含 cwd/路径/终端内容 |
| `workspaces.list` | 是 | 是 | 工作区完整列表；本地可含 `hostRoot`，远程不含 |
| `workspaces.update` | 是 | 是（仅 `label`/`scopes`/`enabled`） | 本地可改 label/scope/enabled/root（root 按 workspaces.md §5 约束并处理实例）；远程带 `root` 字段返回 `admin.local_only`；根路径只能本地 |
| `workspaces.create` | 是 | **否** | 新增工作区/根路径仅本地 |
| `workspaces.remove` | 是 | **否** | 删除 registry 项（不删除用户文件）仅本地；需无活跃实例或 `force` |
| `workspaces.setDefault` | 是 | **否** | 默认工作区仅本地 |
| `pluginGrants.list` | 是 | 是 | 插件 × 工作区 × scope 的 grant 与有效交集 |
| `pluginGrants.set` | 是 | 是 | 设置插件对某工作区的 scopes；不得超过工作区 scopes |
| `plugins.list` | 是 | 是 | 插件健康/版本/能力/来源；不返回包内秘密 |
| `plugins.install` / `plugins.update` / `plugins.remove` | 是 | 是（委托插件管理器） | 包校验/签名/权限审批/仓库由插件管理器设计；本接口返回 `operationId`；仓库签名/信任根管理仅本地 |
| `plugins.available` / `plugins.enable` / `plugins.disable` / `plugins.rollback` / `plugins.operation` | 是 | 是（委托插件管理器） | P1f 补充：实时获取并验证本地配置仓库的签名索引摘要、启停/回滚已安装版本、轮询异步操作；不返回包内容/URL/凭据 |
| `jobs.get` / `jobs.list` | 是 | 是 | 插件管理任务的进度/结果；不含下载的包内容/秘密 |
| `audit.list` | 是 | 是（managed 需 admin+remote；owner 远程也可） | 只读返回最近管理操作审计事件（§8.1）；不产生新审计事件；不含 `hostRoot`/文件名/秘密 |
| `devices.list` | 是 | 是 | 只读设备摘要（ID、名称、role、effectiveRole、accessMode、online、时间、撤销标记），不含公钥/token；`online` 按当前活跃 WSS 连接绑定的 deviceId 计算，未认证连接不计入，本地/远程/owner 同源 |
| `pair` / 配对码生成 | 是 | **否** | 配对码仅本地生成；远程返回 `admin.local_only` |
| `devices.role` | 是 | **否** | 角色变更仅本地；远程返回 `admin.local_only` |
| `devices.rename` | 是 | 是（managed: admin+remote；owner 远程也可） | `{deviceId,name}` → `{}`；name 复用 `auth.validateDeviceName`（UTF-8，≤64 runes，空串清除显示名）；持久化 `devices.json`；未知设备 `auth.failed`、非法名 `auth.invalid_request`、写失败 `unavailable`；不改变 role/token/lastSeen/revoked，已撤销设备也允许；审计记录操作者与目标 deviceId，不记录名称/凭据 |
| `devices.revoke` | 是 | **否** | P1 撤销仅本地（后续可单独评估远程撤销）；远程返回 `admin.local_only` |
| 仓库签名/信任根管理 | 是 | **否** | 属插件管理器设计，但始终仅本地 |

- `devices.rename` 的 JSON 参数只接受 `deviceId`（必填）与 `name`（可选字符串，空串合法；缺省按空串清除）；未知字段、非字符串 name 或 null 返回 `admin.invalid_request`，名称长度/UTF-8 由 auth 返回 `auth.invalid_request`。
- `devices.rename` 是唯一允许 managed 远程调用的设备变更操作；本地 `admin.call` 始终可调用。它不改变设备角色、token、LastSeenMs 或撤销状态，也不关闭活跃连接。
- `audit.list` 只接受可选参数 `limit`（JSON 整数，范围 1..200，缺省 50）；非整数、越界、`null`、未知字段或额外数据返回 `admin.invalid_request`。结果 `{events:[...]}` 按 `tsMs` 降序、同值按 `id` 降序（最新在前）；无审计日志时返回空数组。`audit.list` 是只读操作，自身不产生审计事件。

### 4.1 Wave 2 管理 UI 分工

- **PWA 插件中心**（[client/plugin-center.md](../client/plugin-center.md)）是插件管理的一级远程 UI：只调用 `platform.admin.v1` 的 `status.get`、`plugins.list`、`plugins.available`、`plugins.install`、`plugins.update`、`plugins.enable`、`plugins.disable`、`plugins.remove`、`plugins.rollback`、`plugins.operation`、`jobs.list`；不新增服务端 op，不调用本机专属操作。需要 admin 角色 + `[admin] remote=true` + 连接 `welcome.capabilities` 含 `platform.admin.v1`；operator 只读发现/插件开放延期。
- **PWA AdminPanel（“管理”）** 保留状态、实例、工作区、pluginGrants、设备只读；**不再承载插件安装/更新/启停/回滚/移除主流程**，也不再加载 `plugins.list`/`plugins.available`/`jobs.list` 或调用插件 mutating ops。状态里的插件计数/健康摘要可保留只读提示；插件管理入口是工具栏“插件”。
- **本机 console** 仍经 `admin.sock` 拥有本机管理员能力；Wave 2 扩展为完整插件管理，并支持 `platform console --plugins` 初始/聚焦插件 section（见 §6.1）。它不因 PWA 插件中心而失去本地 root 能力，也不与远程 UI 共享 token/会话。
- **CLI** 的 `platform plugins ...` 与以上 UI 使用同一 AdminService 插件操作；不实现第二套策略。
- 以上分工不改变 §7 的远程投影/权限判定：服务端每次请求仍检查设备角色、remote 开关和 `local_only`；UI 隐藏/显示只是提示。 

- 远程 admin 可执行 `workspaces.update` 的 `label`/`scopes`/`enabled`；不能新增/删除工作区或改变 `root`/默认工作区；不能生成配对码、改角色或撤销设备。这是有意的爆炸半径限制：远程 admin 可配置已存在工作区的权限并一键安装/更新插件，但主机路径和最终设备控制留在本机。
- 远程 admin 的 `status.get` 与 `workspaces.list` 使用**远程投影**：删除 `hostRoot` 与 `legacy` 字段；`instances.list` 不含 cwd/路径；`pluginGrants` 经独立 `pluginGrants.list` 返回（只含 pluginId/workspaceId/scopes，无路径），不把插件 grant 的宿主路径/其他敏感配置塞进状态投影。需要完整本地投影时使用本机 CLI/console。
- 一次 `workspaces.update`/`pluginGrants.set`/插件操作必须按 [workspaces.md](workspaces.md) 的 revision/授权规则持久化；权限变更对新请求即时生效。未知/已禁用工作区、未知插件等分别返回 `admin.not_found`/`admin.invalid_request`。
- 任何管理操作都不得把 `hostRoot` 写入日志/审计/远程结果；工作区 label 等文本仅按纯文本展示。插件管理器接口的包来源/哈希可在管理状态中展示（具体由插件管理器定义），不展示签名私钥/仓库凭据。

## 5. 状态、监控与实例元数据

`status.get` 返回控制平面/资源快照（不是业务内容）：

```jsonc
// 本地完整投影；远程投影删除 hostRoot 字段
{
  "ready": true,
  "sessionId": "s-...",
  "revision": 4,
  "workspaces": [{
    "workspaceId": "ws-legacy", "label": "Workspace",
    "state": "available", "scopes": ["fs.read","fs.write","fs.delete","pty.exec"],
    "enabled": true, "default": true, "legacy": true,
    "hostRoot": "<workspace>",          // 仅本地投影
    "instances": {"total": 3, "byCapability": {"pty.v1": 2, "fs.v1": 1}}
  }],
  "instances": {"total": 3, "byCapability": {"pty.v1": 2, "fs.v1": 1}},
  "plugins": [{
    "pluginId": "pty", "version": "1.1.0", "healthy": true,
    "capabilities": ["pty.v1"], "state": "ready", "code": ""
  }],
  "devices": {"total": 2, "admin": 1, "revoked": 0, "activeConnections": 1},
  "jobs": {"running": 0}
}
```

- `instances.list` 只返回内核路由元数据：

```json
{"instances":[{"instanceId":"pty-...","capability":"pty.v1","pluginId":"pty",
 "workspaceId":"ws-legacy","registeredAtMs":1766000000000}]}
```

- 不得把 `cwd`、文件路径/文件名、文件内容、终端屏幕/输入输出、流 payload、token、配对码、私钥/口令加入 `status.get`/`instances.list`/`jobs.*` 或远程 admin 响应。`hostRoot` 只允许出现在本地管理投影的 workspace 条目；普通客户端 `platform.v1/workspaces.list` 永远没有它。
- 状态/监控为只读且可有界刷新（探测工作区目录会读 `stat`，不读取文件内容）。`workspace.state` 的探测规则见 [workspaces.md](workspaces.md) §5。插件 manager 的安装/更新任务以 `jobId` 暴露进度，不阻塞管理连接；进度/错误不包含包内容或凭据。
- P1 不引入新的监控数据库或事件总线；状态通过 `status.get`/`instances.list` 查询（UI 可轮询）。不记录业务 payload/终端输入输出。

## 6. 本机回环 Web console（`platform console`）

- `platform console` 是本机 CLI 启动的本地进程/一次性前端：绑定 `127.0.0.1:0` 取得临时端口，关闭即释放；**不向 `platformd` 增加持久管理监听/路由，也不得由 Tailscale Serve 反代或从其他主机访问**。
- 认证：进程生成至少 256 位随机一次性 bootstrap token，只保存在进程内存（hash/原文均可但不落盘、不写日志）；向用户输出 `http://127.0.0.1:<port>/#token=<token>`（fragment 不随请求发送，不进日志/Referer）。页面 JS 读取 fragment，向 console 的本地接口兑换为随机会话 cookie（`HttpOnly`、`SameSite=Strict`），随后清理 fragment；token 一次性失效。console 校验 `Host` 为目标回环地址/端口、`Origin`（若请求带）及 CSRF 令牌，不接受跨源 CORS，不加载第三方脚本/资源，使用严格 CSP。
- 调用路径：浏览器 → 临时回环 console 进程 → `admin.sock`（同 UID、0600）→ AdminService。console 拥有本机管理员能力，可执行 §4 的本地全部操作（包括根路径、角色、配对码等）；它不绕过 AdminService。
- 会话仅存在于该 console 进程；进程退出/超时/用户关闭后失效。console 不持久化 token/cookie，不在 stdout/日志打印 token 之外的秘密；不将 console URL 写入审计/日志。
- 同 UID 插件/本机进程仍可使用 admin.sock/读取本机状态；token/cookie 只防远程与浏览器 CSRF，不构成对同 UID 本地恶意代码的隔离。`platform console` 是可选 UI，CLI 始终可用。

### 6.1 Wave 2：本机插件管理（`platform console --plugins`）

- **同一实例、同一 listener、同一认证**：`platform console --plugins` 仍由 `localconsole.Start` 绑定 `127.0.0.1:0`，只生成一个一次性 bootstrap token（fragment）和一个临时回环 HTTP server；`--plugins` 仅让页面初始聚焦/滚动到插件 section，不新增端口、不启动第二个 listener、不改变 token/cookie/CSP/Origin/CSRF 规则。未知 flag 拒绝；无 flag 的 `platform console` 保持既有行为并仍包含插件 section。
- **后端路径不变**：页面所有插件操作复用 `POST /api/admin`（现有 CSRF/session cookie 校验）→ `admin.sock` → AdminService；不新增 `/api/plugins` 或直接读写 `plugin-store`/`pluginhost`。允许的插件 op 至少包括 `plugins.list`、`plugins.available`、`plugins.install`、`plugins.update`、`plugins.enable`、`plugins.disable`、`plugins.remove`、`plugins.rollback`、`plugins.operation`、`jobs.list`（`status.get` 既有）。
- **本机页面范围**：插件 section 提供已安装列表/内置只读、受信任仓库目录（搜索/仓库筛选/详情/安装/更新/启停/回滚/移除）、操作轮询、任务/健康，和与 PWA 插件中心相同的信任/no-sandbox/公共市场未开放提示；仍保留工作区、授权、设备/配对等本机 root 能力。公共市场只有禁用占位，不提供假动作。
- **本地专属边界**：console 是本机同 UID 管理员界面，**只能从本机 loopback 访问**；不得被 Tailscale Serve 反代，不暴露 LAN/公网。仓库 URL/公钥、`[[pluginRepos]]` 仍只能通过本机配置/本机管理员操作，console 不接收 URL/公钥输入；安装/更新不改变远程 admin 的权限规则。
- **HTML/安全契约**：所有服务器字符串用 `textContent`/DOM 写入；不引入外部资源、`eval` 或任意 shell；现有 CSP 继续。`--plugins` 不得把 console URL/token 写入日志之外的地方；bootstrap URL 由 CLI 打印一次。
- **DOM/JS 约定（供实现与测试）**：沿用现有 `#plugins-section`，扩展为已安装/市场/任务区；控件动作使用 `data-action="console-plugin-install|update|enable|disable|remove|rollback"`，公共市场禁用占位 `[data-role="console-plugin-public-market"]`，信任提示 `[data-role="console-plugin-trust"]`，操作状态 `[data-role="console-plugin-operation"]`，任务列表 `[data-role="console-plugin-jobs"]`；现有 `#load-plugins` 保留并扩展。所有动态文本使用 textContent/DOM，无 `innerHTML`/`eval`/外部 fetch；页面出站请求仍只有同源 `/api/admin`。
- **验收**：至少覆盖 `/api/admin` 的插件 op 转发/CSRF/一次 token/loopback/CSP；HTML 含插件控件与信任/公共市场提示；`platform console --plugins` 仅改变初始 section；无新增监听器/路由，无仓库 URL/公钥输入。浏览器级 E2E 可选，但不得以静态字符串测试替代真正的 op 转发测试。

## 7. 远程 `platform.admin.v1`

- 预留 capability，内核直接交给 AdminService；不经过插件、不出现在普通插件能力表。请求/结果使用协议信封（同一条 WSS、TLS、Origin、Session 绑定）；`params` 为 JSON；不接受二进制 payload。`welcome.capabilities` 仅对 `admin` 角色且 `[admin] remote=true` 的连接列出该 capability；`welcome.role` 为可选提示。Wave 2 的 PWA 插件中心是主要插件管理 UI，仍只使用 §4 的既有 ops；`welcome.capabilities` 是连接快照，安装/启用等变更后插件中心只能提示重连/刷新，不假设当前连接立即出现新能力。
- 每个请求重新检查：连接已认证、设备仍存在且未撤销、当前设备 role == `admin`、`admin.remote=true`；然后按 §4 的表检查是否 `local_only`。判错顺序：未认证由握手处理；operator/已撤销按认证/`permission.denied`；admin 但 remote 关闭 → `admin.remote_disabled`；admin 调本地专属操作 → `admin.local_only`；未知 op → `protocol.unsupported`；畸形/无效应 → `admin.invalid_request`（信封格式错误仍 `protocol.bad_frame`）。
- 远程结果按 §4/§5 远程投影；`hostRoot`/完整本地路径、设备凭据、配对码与仓库信任根永不下发。远程管理不更改认证端点、Origin 白名单或监听；没有 `/admin` HTTP 路径。
- 远程管理操作与本地一样进入 AdminService 审计（见 §8）；角色变更/撤销对后续请求立即生效。远程管理员设备被撤销后，现有连接由既有撤销流程以 4403 关闭。

## 8. 错误码、并发与审计

| 情况 | 错误 |
|---|---|
| 设备不是 admin / 未认证策略拒绝 | `permission.denied` |
| admin 设备但 `[admin] remote=false` | `admin.remote_disabled` |
| 远程调用本地专属 op/字段（含 `workspaces.update` 的 `root`） | `admin.local_only` |
| 参数校验失败/业务规则无效（scope 越界、无效 role、无默认工作区等） | `admin.invalid_request` |
| 目标工作区/插件/任务/设备不存在 | `admin.not_found` |
| 重复 ID/根、移除有活跃实例的工作区未给 `force`、冲突更新 | `admin.conflict` |
| 正在执行冲突的管理任务/资源忙 | `busy` |
| 未知 `op` | `protocol.unsupported` |
| 信封/JSON 格式错误、带不允许的 payload | `protocol.bad_frame` |
| 插件管理器/后台暂不可用或内部异常 | `unavailable` / `internal` |

- 本地管理操作和远程管理操作按操作/资源串行化必要部分（例如 registry 写入、安装/更新任务单飞），冲突返回 `busy`/`admin.conflict`；不得以并发部分写入破坏 `workspaces.json`/`devices.json`/权限一致性。长任务返回 `jobId` 并可在稍后查询；不因请求超时而自动重放非幂等管理操作（安装/更新由插件管理器按幂等键/实际状态对账）。
- 审计/控制日志记录：管理操作来源（本机 CLI/local console/remote 设备 ID）、方法、目标工作区/插件/任务 ID、结果码与时间；被策略拒绝的管理变更尝试也按同样字段记录（`ok=false,code=<协议错误码>`）。不记录 token、cookie、配对码、私钥/口令、`hostRoot`、文件内容/路径、终端输入输出、payload 或包内容。日志轮转/存储由系统服务负责；审计规则与 [audit.md](../security/audit.md) 的 P0 约束一致。

### 8.1 管理审计时间线（Wave 12；Wave 13 增补策略拒绝尝试）

- `internal/auditlog` 提供有界 JSONL 审计历史（默认最多 500 条/约 1 MiB，超出从旧记录开始滚动；重写用临时文件 + rename 原子替换）。文件为 `<stateDir>/audit.jsonl`，platformd 启动时打开（打开/读取失败按启动失败处理）、关闭时 `Close`（先内核/管理面停止，避免关闭后追加）。
- 事件字段固定包含 `id`（日志递增 uint64）、`tsMs`、`op`、`source`（`actor.Source` 原样，如 `local`/`remote`）、`deviceId`、`ok`、`code`；可选 `accessMode,effectiveRole,targetDeviceId,targetWorkspaceId,targetPluginId,targetJobId`（空则省略）。字段为标量类型，不包含嵌套对象或任意 params。
- 仅对 `adminMutatingOps` 的管理变更操作记录尝试（成功 `ok=true,code=""`；业务失败或策略拒绝 `ok=false,code=<协议错误码>`），与现有 `slog` 管理审计共用同一 defer：该 defer 在每次策略检查之前注册，因此 `permission.denied`、`admin.remote_disabled`、`admin.local_only` 等拒绝也会产生一条事件（同时保留对应 slog 审计 INFO 行），一次调用最多一条、不重复。未知 op、非变更 op 与只读 op（含 `audit.list`）不产生事件，也不写管理审计 slog 行。
- 远程 `platform.admin.v1` 的 role、远程开关与 local-only 策略统一交给 `AdminCall` 判定，与本地调用共用同一审计路径；策略拒绝时 target 仍从顶层 params 尽力提取。设备不存在/已撤销在进入 `AdminCall` 前的认证边界拒绝不产生事件。
- 目标字段只从顶层 params 的字符串 `deviceId`/`workspaceId`/`pluginId`/`jobId` 提取；名称、根路径、URL、令牌、路径和其余参数一律不记录（拒绝尝试同样只记录这些不透明标识）。事件不写 `hostRoot`/文件名/文件内容。
- 写入在管理操作返回前进行但失败只记录 warning、不影响操作结果；事件仍保留在内存时间线中，下一次成功追加或关闭时整体重写恢复文件。加载时跳过无法解析/缺必需字段的行并 warning（不输出原始行内容）。
- `audit.list` 读取同一份内存时间线（最新在前），权限按 §4 表执行；无 `Deps.Audit`（未配置/测试）时返回空 `events`。

## 9. 安全权衡与边界

- **默认关闭远程 admin**：`[admin] remote=false`；开启后 admin 设备获得工作区权限配置/插件安装更新能力。安装插件=服务用户代码执行；只授予信任设备，丢失时通过本机撤销。
- **本地专属操作**：配对、角色、工作区根路径/默认、设备撤销、仓库信任根必须本机；远程不能借 `platform.admin.v1` 改变主机路径或提权/配对。
- **本机 console**：临时回环端口 + 一次性 token + cookie/Origin/CSRF；无持久监听、不暴露 Serve；本机同 UID 恶意进程/插件仍可访问 admin.sock/本机数据，不能把 console 当沙箱。
- **无插件沙箱限制**：pluginGrants/workspace scopes 不是针对同 UID 恶意插件的安全边界；远程 admin 可安装插件的风险由角色/默认关闭/本机撤销/插件管理器审批共同控制，后续必须按 [sandbox.md](../security/sandbox.md) 加隔离。插件中心/console 的信任提示不得淡化“同 UID、无 OS 沙箱、权限声明仅展示”。
- **Wave 2 角色的延期项**：operator 的只读插件发现/浏览需要新的协议/策略设计，本阶段不通过放宽 `platform.admin.v1` 或前端隐藏来实现；operator 继续没有插件管理入口。公共市场仍后置。
- **P0 兼容**：P0 CLI `pair/devices/status` 语义保留；`devices.json` 增可选 role（旧记录读为 operator）；不改变设备认证/token 格式。native Android 客户端可复用 `platform.admin.v1` 与设备角色；证书固定/Keystore 属客户端后续设计。
