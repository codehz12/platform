# DSH 作为插件中心的受管插件（Workstream B 设计提案）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 4 A1 已实现（2026-12-20）；**不覆盖** `design/server/webapps.md` 的 Wave 3/3b 现状，实施时由本文件取代其 DSH 专用 adapter/平台所有权部分 |
| 范围 | 把当前由 platformd 内置的首方 DSH Web 适配器迁为插件中心可管理的插件；保留现有 launch/attach 配置与行为 |
| 相关 | [webapps.md](webapps.md)、[admin.md](admin.md)、[plugins/manager.md](../plugins/manager.md)、[plugins/manifest.md](../plugins/manifest.md)、[plugins/host-api.md](plugins/host-api.md)、[client/plugin-center.md](../client/plugin-center.md)、[client/webapp-view.md](../client/webapp-view.md) |

> 现状：DSH 是 platformd 的内置首方 adapter，不在 `pluginmgr` 的 catalog 中，插件中心看不到；`[dsh]` 的 launch/attach 已可用。插件中心的“已安装”列表只有内置只读插件（pty/fs/hostterm）和外部插件（可安装/更新/启停/回滚/移除）；P1 的内置插件不能被 `plugins.enable/disable` 管理。本提案要解决这个“DSH 不是受管插件”的问题。

## 1. 结论与推荐

**推荐 A（受管内置插件，managed built-in）作为第一切片；B 作为后续外部包路径；C 只作为迁移期临时状态桥，不作为最终形态。**

第一切片（**A1**）交付：

1. `platform-dsh` 作为 release 内置插件进程，由 `pluginhost` 监管；插件 ID / 应用 ID 均为 `dsh`。
2. 插件实现内部能力 `webapp.runtime.v1`，通过新增 Host API `host.webapp.register/unregister` 向平台注册 Web 应用；DSH cookie/secret **只留在插件进程及其回环代理**，不经过 Host API、内核或浏览器。
3. 泛化 `internal/webapp`：由 DSH 专用服务变成“应用注册表 + `webapp.v1` + 平台网关”；网关仍负责平台 view/session 认证，DSH 认证由插件自己的回环代理完成。
4. `pluginmgr` 新增**受管内置插件**语义：DSH 出现在插件中心“已安装”里，可查看健康/状态、启用、禁用；**不可安装/更新/回滚/移除**（内置版本随平台发布）。
5. `[webapps]` / `[dsh]` 配置、`webapp.v1`、Tailscale 第二端口、PWA `webapp` Renderer 保持；launch/attach 两条路径保持在插件内部实现，attach 仍共享既有 DSH Web/会话。

**不在 A1**：外部签名 DSH 包装包、插件中心安装/更新/回滚/移除 DSH、DSH CLI 随包分发、code-server、任意多 Web 应用、每 app 权限、原生 WebView/dsh-Go、自动重启/自动重新 attach。

**A1 内部实施顺序**（各自可验证，不发布双运行时）：

1. 泛化 `internal/webapp` 注册表/网关；新增 Host API `webapp.register/unregister` 与插件 SDK 可选接口；用当前 platformd adapter 临时注册同一应用，证明网关/列表/会话不回退。
2. 拆出 `cmd/platform-dsh` 包装插件、插件回环认证代理；接入 `pluginhost`，去掉 platformd 直接启动 DSH 的路径。
3. 加入受管内置 catalog 状态、`pluginhost` 托管启停与 `pluginmgr`/插件中心 enable/disable；完成真实 launch/attach E2E 后移除临时桥。

**为什么不是 B 先做**：B 是完整插件生命周期，但 external plugin 只继承 `PATH`/`TZ` + manifest `runtime.env`，拿不到 `[dsh]` 的 command/home/attach/secret_file 配置；要保留现有 launch/attach 需要新增本地配置通道，且要发布/签名/配置第一方仓库、处理与内置 `dsh` 的 ID 冲突。先做 B 会把“插件化”与“分发/配置通道”两个风险绑在一起。

**为什么不是 C 最终**：C 保持 platformd 所有权、只在 catalog 加只读/状态项，最快但 DSH 仍不是 `pluginhost` 进程，启停/失败/注册仍由 platformd 旁路管理；插件中心显示的是“伪插件状态”，后续仍要再做一次迁移。若 A1 风险需要冻结，可临时用 C 做只读状态展示，但不能作为本工作目标完成。

## 2. 可选方案对比

| | A. 受管内置插件（推荐） | B. 外部签名包装插件 | C. platformd 内置 adapter + 插件中心 facet |
|---|---|---|---|
| 进程所有权 | `pluginhost` 启动/停止 `platform-dsh`；wrapper 再管理 DSH | 同 A，但 wrapper 来自 plugin-store | platformd 直接管理 DSH |
| 插件中心 | 已安装：内置、受管；enable/disable/状态；不可安装/更新/移除 | 已安装：外部；enable/disable/update/rollback/remove | 只读或“配置控制”；非真实 pluginhost 状态 |
| 分发 | 随 release，无需仓库 | 需第一方签名仓库、包/版本/安装；DSH CLI 仍外部 | 随 release |
| 现有 `[dsh]` 配置 | platformd 把配置转成插件参数，天然保留 launch/attach | 外部 env 无法读取 `[dsh]`；需新增配置通道/本地文件约定 | 原样保留 |
| 失败隔离 | 插件进程与 DSH 可分别失败；pluginhost 状态/清理 | 同 A，且可回滚 wrapper 版本 | DSH 失败由 platformd 记录；插件中心不自洽 |
| 插件管理语义 | 需要新增“受管内置”小扩展；仍是内置只读包 | 复用现有 external catalog 全部操作 | 不需要改 pluginmgr，但不算一等插件 |
| 主要风险 | pluginhost managed builtin、Host API/代理重构、迁移 | 配置/凭据通道、仓库与 ID 冲突、包更新中断任务 | 外观/状态双轨，后续重做 |
| 结论 | **A1 第一切片** | 后续 B | 不采用；只可做临时桥 |

## 3. 第一切片契约（A1）

### 3.1 插件身份与能力

```text
pluginId:        dsh
plugin version:  0.2.0（与 DSH CLI 版本独立；由平台 release 固定）
capabilities:    ["webapp.runtime.v1"]       # 平台内部保留能力，不进入 welcome.capabilities
hostApi:         ["webapp.register", "webapp.unregister"]
managed-builtin: true
restart policy:  never                      # 保持 Wave 3 不自动重启；恢复靠 disable→enable 或重启 platformd
appId:           dsh
app display:     DSH
```

- `webapp.runtime.v1` 是**内部能力**：用于 pluginhost 能力归属、Host API 校验和 `webapp.runtime` 冲突检查；`kernel.capabilities()/welcome.capabilities` 必须过滤它。对客户端仍只宣告平台保留的 `webapp.v1`（条件见 §3.4）。
- `webapp.runtime.v1` 与 `webapp.v1` 是两层：前者是“插件向平台注册 Web 应用”的内部契约，后者是“客户端列出/打开/续期/关闭平台 Web 应用视图”的公共契约。
- DSH CLI 本身（`dsh` 可执行文件）仍是部署依赖，不随插件包分发；插件版本是 `platform-dsh` 的语义化版本。

### 3.2 Host API

新增到 `pkg/pluginkit` 的**可选** `WebAppHost`（不修改 `Host` 接口，旧插件/测试替身保持源码兼容）：

```go
type WebAppInfo struct {
    AppID       string
    Name        string
    UpstreamURL string // 插件自有的 loopback 认证代理，不是 DSH 源端口
}

type WebAppHost interface {
    WebAppRegister(ctx context.Context, app WebAppInfo) error
    WebAppUnregister(ctx context.Context, appID string) error
}
```

- `hostClient` 实现 `WebAppHost`，分别调用 `host.webapp.register` / `host.webapp.unregister`；插件通过 `host.(pluginkit.WebAppHost)` type-assert 使用。
- 方法 params/result（全 RPC 名，camelCase）：
  - `host.webapp.register`：`{"appId":"dsh","name":"DSH","upstreamUrl":"http://127.0.0.1:<port>"}` → `{"appId":"dsh"}`。
  - `host.webapp.unregister`：`{"appId":"dsh"}` → `{}`。
- **hostApi token**：新增短名 `webapp.register`、`webapp.unregister`、分组 `webapp`（展开为两者）及全名；加入 `hostAPIMethodsSet`。外部插件必须显式声明；受管内置 DSH 在 spec 中声明上述两项。未声明/未允许返回 `permission.denied`。
- 调用权限：`hostapi.Server` 先校验调用插件拥有 `webapp.runtime.v1` 能力（既有 `checkCapability`/capability resolver），再把插件身份（连接绑定的 `pluginID`）传给 `WebAppRegistrar`。`pluginID` 不接受 params 传入。
- `pluginhost` 定义可选 `WebAppHostAPI`（由 `hostapi.Server` 实现），内部结构使用 `pluginhost.WebAppRegistration`（避免 pluginhost 反向依赖 webapp）：

```go
type WebAppRegistration struct { AppID, Name, UpstreamURL string }
type WebAppHostAPI interface {
    WebAppRegister(pluginID string, reg WebAppRegistration) error
    WebAppUnregister(pluginID, appID string) error
    WebAppUnregisterPlugin(pluginID string) error // 清理钩子
}
```

- `pluginhost.pluginHandler` 两个方法：解析严格参数、校验该插件 `capabilities` 包含 `webapp.runtime.v1`、调用 `h.host.(WebAppHostAPI)`；失败映射为 `permission.denied` / `protocol.bad_frame` / `webapp.invalid_request` / `webapp.app_conflict` / `webapp.unsupported` / `unavailable`。
- **清理**：插件进程断开、被插件宿主停止、禁用、崩溃时，`pluginhost` 调用 `WebAppUnregisterPlugin(pluginID)`（幂等）；插件在 `Shutdown` 里显式 `WebAppUnregister` 是正常路径。这样不依赖插件优雅退出即可撤销 app/view。
- `hostapi.Server` 新增 `SetWebAppRegistrar(r WebAppRegistrar)`；`WebAppRegistrar` 由 platformd 用 `webapp.Service` 的小适配器实现（hostapi 不 import webapp）：

```go
type WebAppRegistrar interface {
    RegisterApp(pluginID string, reg pluginhost.WebAppRegistration) error
    UnregisterApp(pluginID, appID string) error
    UnregisterPlugin(pluginID string) error
}
```

- 错误/日志规则：不记录 `UpstreamURL` 的完整路径/查询（本设计无查询）；不记录 DSH secret/cookie；错误不回显秘路径。`UpstreamURL` 是本地 loopback 能力，不是用户秘密；仍不进入客户端 `webapp.v1`、admin 远程结果或日志的普通输出（plugin 状态只展示 appId/名称）。

### 3.3 Webapp 服务泛化

`internal/webapp` 从 DSH 专用变为“注册表 + view/session + 网关”：

- 移除 `Options.DSH`、`Upstream` 接口、DSH cookie jar、launch/attach 逻辑。新增：

```go
type AppRegistration struct {
    AppID, Name, PluginID string
    UpstreamURL string // 必须为 loopback http:// 且显式端口、无 path/query/userinfo
}

func (s *Service) RegisterApp(pluginID string, reg AppRegistration) error
func (s *Service) UnregisterApp(pluginID, appID string) error
func (s *Service) UnregisterPlugin(pluginID string) error
```

- 注册校验：`pluginID` 非空且与 hostapi 校验一致；`appId` 匹配稳定 ID 语法（如 `^[a-z0-9][a-z0-9._-]{0,63}$`）；`name` 为有界纯文本；`upstreamUrl` 只允许 loopback HTTP、显式端口、无 path/query/fragment/userinfo；**A1 只允许一个根应用**（appPath 固定 `/`），第二次注册返回 `webapp.app_conflict`（多应用/独立 origin 留后续）。同 plugin 重复注册同一 appId 幂等替换（旧 view 撤销）；不同 plugin 占用同一 appId 返回 `webapp.app_conflict`。
- `Ready()` = 网关已绑定 **且** 至少一个已注册 app；`webapp.v1/list` 返回注册表中的 app（`state:"ready"`，`pluginId` 为真实插件 ID）；无 app 返回 `{"apps":[]}`。注册只在 DSH 实际就绪并通过插件代理后发生，因此不存在“注册了但未 ready”的条目。
- `Unregister*` 删除 app、撤销其所有 view/bootstrap token/网关 session（`platform_webapp` 401）；不保留 tombstone。`open` 未知/已卸载 app 返回 `webapp.app_not_found`；DSH/插件故障导致 app 卸载后，新连接不再有 `webapp.v1`，已有连接的 `list` 为空、`open` 报错、旧 iframe 被撤销，客户端显示不可用。网关在没有已注册 app 时对应用路径返回 404（不对未知 upstream 做代理），bootstrap/session 仍按平台路由的 401/404 规则处理。
- 网关：
  - 仍做平台 `platform_webapp` session/CSRF/Origin/bootstrap 认证，仍剥离浏览器 `Cookie`/`Authorization`/转发头，仍重写 Host/Origin/Sec-Fetch-Site 到注册的 upstream，仍剥离 upstream `Set-Cookie` 与 CORS 响应头。
  - **不再持有或注入 DSH cookie**；DSH cookie 由插件自己的回环认证代理注入。网关只认识“平台认证 + 通用 loopback upstream”。
  - `/__platform/bootstrap`、`/__platform/session`、CSP `frame-ancestors`、PWA 静态 `frame-src` 不变；A1 仍只有根应用，故路径映射不变。

### 3.4 Kernel / welcome / 现有客户端

- `kernel.capabilities()` 在聚合 `pluginhost.Capabilities()` 时过滤 `webapp.runtime.v1`；`webapp.v1` 仍由内核在 `webapp.Service.Ready()` 时附加（现有 `webappKernelDeps` 接口保留但泛化到 Service）。
- `webapp.v1` 的 `list/open/renew/close` 字段、权限（所有已认证配对设备）、view 单活动/TTL、bootstrap 流程不变；`list` 的数据源变为注册表。
- **行为差异**：旧实现即使 DSH 不可用也返回 `apps:[{appId:"dsh",state:"unavailable"}]`；A1 在无注册 app 时返回 `apps:[]`。PWA Renderer 已按“空列表/无匹配 app → 可见错误”实现；需要补一条客户端测试（无 app 时的错误显示），不再依赖不存在的 unavailable 行。
- `welcome` 仍是连接时快照：插件启用/禁用/崩溃后，已有连接不会自动刷新能力列表；网关会 401/撤销 view，客户端重连后重新获得/失去 `webapp.v1`。插件中心显示“需要重新连接/刷新视图”的既有提示。

### 3.5 `platform-dsh` 包装插件与认证代理

- 新增内置可执行 `cmd/platform-dsh`；release 增加第六个二进制 `bin/platform-dsh`（仍属首方 release，不是外部包）。它实现 `pluginkit.Plugin`，`PluginID()=="dsh"`、`Capabilities()==["webapp.runtime.v1"]`；通过 `pluginkit.Serve` 连接；`Init` 时 type-assert `pluginkit.WebAppHost`。
- 配置由 platformd 转成插件参数（不传 secret 内容）：
  - launch：`--mode=launch --command=<dsh command> --home=<DSH_HOME>`；
  - attach：`--mode=attach --attach=http://127.0.0.1:<port> --secret-file=<path>`。
  - `secret_file` 仅路径；插件按 §Wave 3b 现有规则读取 0600 credentials 的 `client-connection/browser-session` secret；平台不读取/不转发 cookie。command/home 在 attach 模式忽略。
- 插件启动流程：
  1. `platform-dsh` 进程完成 `pluginkit` 握手并进入 `Init`（**不阻塞握手**；DSH 启动可能 60s 级，不能被 pluginhost 握手超时误杀）。
  2. `Init` 后异步启动 `internal/dsh` adapter（launch 启动隔离 DSH；attach 校验/接入既有 DSH），随后启动**插件自有回环认证代理**（`internal/dshproxy`，127.0.0.1:0）。
  3. 代理就绪后调用 `WebAppHost.WebAppRegister({AppID:"dsh", Name:"DSH", UpstreamURL: proxyURL})`；`webapp.v1` 这才出现。
  4. 若 DSH 启动/attach 失败、健康检查失败、proxy 监听失败或注册失败：插件不注册；记录脱敏错误并退出（`pluginhost` 标记 failed，不自动重启）。插件健康（wrapper 存活）不等于 app ready；`webapp.v1` 的宣告以注册为准。
  5. `Done()` 监控：launch 的 DSH 退出或 attach 的既有 DSH 健康失败 → 插件撤销/由 pluginhost 清理注册并退出；不自动重启 DSH/wrapper。
- **DSH 认证代理**（`internal/dshproxy`）：
  - 仅监听 `127.0.0.1:0`；持有 launch token 换来的/attach 派生的 DSH cookie，按当前 Wave 3 的 Host/Origin/Sec-Fetch-Site 规则转发到 DSH loopback；HTTP/WebSocket；注入 DSH cookie、剥离 DSH `Set-Cookie`/CORS；不记录 token/cookie/secret。
  - 只接受来自本机 loopback 的请求；A1 不增加额外 proxy 鉴权 token（DSH 本身也只监听 loopback，信任边界不变）；不暴露给浏览器/客户端。
  - 平台网关→插件代理→DSH 两跳均 loopback；平台网关仍负责浏览器侧认证，代理不做平台认证。
- 关闭/禁用：
  - **attach**：先 unregister app、停止代理；**不停止/不重启既有 DSH 进程**；外部 DSH 的任务/桌面会话继续。平台 view 撤销，已有 iframe 401。
  - **launch**：先 unregister app、停止代理，再停止 wrapper 拥有的 DSH 进程组（SIGTERM→SIGKILL）；DSH_HOME 与其中 sessions 保留，但正在运行的任务/工具调用会中断；重新 enable 会启动新的 DSH 进程，历史会话按 DSH 自身恢复语义重新可见。插件中心/CLI 在禁用前必须展示这条影响说明。
  - 插件进程被 `SIGKILL`/崩溃：DSH launch 子进程必须有 `Pdeathsig`/同一受管进程组清理，不能遗留孤儿；attach 模式不触碰既有 DSH。E2E 必须断言 launch disable/crash 后无 DSH 子进程残留，attach disable 后既有 DSH 仍存活。

### 3.6 受管内置插件（pluginmgr / pluginhost / 插件中心）

**受管内置插件**是 P1 内置插件的一个窄扩展：随 release 提供、版本只读，但允许通过既有 `plugins.enable/disable` 启停。仅 `dsh` 标记 `managed`；pty/fs/hostterm 保持原有只读内置语义。

#### 状态存储

- 新增 `<stateDir>/plugin-store/builtin-state.json`（0600，原子写）：

```json
{"schemaVersion":1,"builtins":{"dsh":{"enabled":true}}}
```

- 由 `pluginmgr` 拥有；`schemaVersion!=1`、损坏/不可读 fail closed（启动失败并提示修复）；未知 builtin ID 可忽略并告警；缺失文件视为 managed builtin 默认 enabled=true。状态与包 catalog 分离，不改变 `catalog.json` schema 或 builtin 只读规则。`[dsh] enabled` 门控为 false 时不删除 state；本机重新启用配置后沿用持久化状态。
- 与 `[dsh] enabled` 的分工：
  - `[dsh] enabled=false` 是**本机部署门控**：DSH 内置插件不注册到 pluginmgr/pluginhost、插件中心无 DSH 行；需本机改配置并重启（现有 `webapps.enabled=true` 要求 `dsh.enabled=true` 的校验保持）。
  - `[dsh] enabled=true` 时 DSH 作为 managed builtin 注册；`builtin-state.json`（默认 true）随后可通过插件中心/CLI/远程 admin 启停。配置里的 mode/command/home/attach/secret_file 仍是 DSH 运行配置，不因插件中心启停而改写。

#### pluginmgr

- `BuiltinInfo` 增加 `Managed bool`（默认 false）、`HostAPI []string`；`ListedPlugin`/`AdminPluginInfo` 增加 `managed`（可选 JSON 字段，旧客户端忽略）。
- `List()`：managed builtin 的 `Enabled` 取 `builtin-state`；`Builtin=true`、`ActiveVersion=Version`、`Managed=true`；pty/fs/hostterm 仍 `Builtin=true, Managed=false, Enabled=true`。
- `plugins.install/update/remove/rollback` 对所有 builtin（含 managed）继续只读拒绝（`plugin.invalid_request`/只读语义）；`plugins.available` 不返回 builtin。
- `plugins.enable/disable`：
  - 非 managed builtin：拒绝只读（现状）。
  - managed builtin：允许；走现有异步 operation（返回 `operationId`，`op` 仍为 `enable`/`disable`，无 package/repo/version 切换），阶段仅 `reconcile`；调用新增 runtime 接口 `SetBuiltinEnabled(ctx, pluginID, enabled) error`。
  - 成功后写 `builtin-state.json`；失败保留旧状态并标记 operation failed；`enable` 遇到已启用但 failed 的 DSH 时允许一次手动重启尝试（disable→enable 也应可用）；`disable` 已禁用幂等成功。
  - 并发/operation 串行化沿用现有 pluginmgr 队列；不新增 AdminService op，不改插件中心协议。
- `Platformd` 在 `pluginmgr.Init` 之后、`pluginhost.Start` 之前，把 managed builtin 的初始 enabled 状态交给 pluginhost（如 `plugins.SetBuiltinEnabled(ctx,"dsh",state)` 且允许 pre-start 记录），确保停机时禁用的 DSH 不会在启动阶段拉起。

#### pluginhost

- `Spec` 增加 `Managed bool`、`RestartPolicy string`（空/`auto` 为默认；`never` 用于 DSH）；`config.PluginSpec` 增加 `Capabilities []string`（空时回退旧的单 `Capability`）、`HostAPI []string`、`Managed bool`、`RestartPolicy string`。DSH 由 platformd 构造为 managed、`RestartPolicy:"never"`、`Capabilities:["webapp.runtime.v1"]`、`HostAPI:["host.webapp.register","host.webapp.unregister"]`。
- `Manager` 新增 `SetBuiltinEnabled(ctx, pluginID string, enabled bool) error`：
  - 只允许 `Managed` builtin；pre-Start 记录期望状态；Start 时不启动 disabled 的 managed builtin；legacy builtin 行为不变。
  - Start 后：enable 启动该 spec 并等待握手/healthy（失败返回明确错误、状态 failed、不自动重试）；disable 停止该插件（保持 spec 在配置中）、清理其 app/实例/流，状态 disabled；不触碰其他插件。
- DSH 的 `RestartPolicy="never"`：进程崩溃/断开/ping 失败后不自动重启，状态 failed；legacy 内置仍按现有重试策略。恢复：插件中心/CLI disable→enable，或重启 platformd；平台不会静默换 DSH 进程。
- 插件 down/stop 清理：调用 `host` 的可选 `WebAppHostAPI.WebAppUnregisterPlugin(pluginID)`（在释放插件状态前，幂等）；确保 app 不残留、view 被撤销。
- 启动失败隔离：DSH wrapper 握手失败/启动失败不阻断其他 builtin/外部插件和服务启动（沿用现有“单个插件失败不阻断”）；`webapp.v1` 不宣告。
- 现有 `pluginhost` 的 handshake/重试/健康逻辑不因 DSH 改写；仅 managed/restart policy 分支。

#### 插件中心 / Admin

- 现有 AdminService 操作全部复用：`plugins.list` 返回 `managed`/`builtin`/`enabled`/health/state/capabilities；`plugins.enable/disable` 支持 managed builtin；`plugins.operation` 查询结果。**不新增 op，不改 `platform.admin.v1` 权限**。
- 插件中心 `Installed` 行：
  - `builtin && managed`：显示“内置 · 受管”徽标；展示 health/state/capabilities（含 `webapp.runtime.v1` 可读展示）；提供“启用/禁用”（按 enabled 状态），不显示安装/更新/回滚/移除；禁用前展示影响说明（attach：不停止桌面 DSH；launch：停止平台托管 DSH 进程且可能中断运行中任务）。
  - `builtin && !managed`：保持“内置（只读）”。
  - 外部插件：行为不变。
- `platform console` 的插件 section 随同一插件中心 UI 模型更新；admin+remote / 本机 admin 限制不变；operator 仍无入口。
- 启用/禁用后 `welcome` 不实时刷新；插件中心沿用“需要重新连接/刷新视图”提示。禁用后 PWA 新连接不再有 `webapp.v1`；已有 view 被撤销并由 Renderer 显示错误。

### 3.7 配置与迁移

- **不新增 TOML 字段**；现有：

```toml
[webapps]
enabled = true
origin = "https://<node>.<tailnet>.ts.net:8443"
listen = "127.0.0.1:8790"

[dsh]
enabled = true
# launch 或 attach，字段与 Wave 3/3b 完全相同
```

  `command/home` 在 launch 使用；`attach/secret_file` 在 attach 使用；`[dsh] enabled` 本地门控；managed 状态默认 true 并可由插件中心持久化切换。
- `platform setup` 保留现有字段；不需要管理 `builtin-state.json`（由 pluginmgr 写）。
- 迁移：
  - 升级后现有 launch/attach 配置继续生效；DSH 由 platformd 拥有变为 managed builtin 插件拥有，`webapp.v1`/app origin/PWA/attach 会话不变。
  - 若升级前 DSH 正在运行且当前为 attach：升级过程会停止旧 platformd 的 adapter/DSH 子进程；新插件重新 attach 既有 DSH，不杀外部 DSH；已有平台 view 因进程重启失效，需重开。
  - 若升级前为 launch：新插件启动新的隔离 DSH；`DSH_HOME` 保留，历史会话按 DSH 自身恢复；正在运行任务可能因旧平台停止而中断（与现重启 platformd 相同）。
  - 若旧发布同时有 platformd DSH 初始化代码：A1 完成后删除，不长期保留双启动；迁移阶段可临时用内部开关回退，发布版默认只运行插件路径。
  - 回滚到旧发布：旧 platformd 重新拥有 DSH；`builtin-state.json` 被旧版忽略（不改旧配置）；DSH 配置/凭据格式兼容即可。若用户已在插件中心禁用 DSH，回滚后旧 platformd 仍按 `[dsh] enabled` 启动——文档需说明 managed state 不随回滚保留。

### 3.8 安全边界

- DSH 插件与 DSH 子进程仍与 platformd 同 UID、无 OS 沙箱；Host API allowlist、能力归属、app 注册校验是真实施的控制，`permissions` 仍只是声明/展示；插件中心必须保留同 UID/无沙箱提示。
- DSH secret/cookie **不经过 Host API、kernel、admin API、客户端、日志**；只由插件进程读取/派生并由插件代理注入。Host API 只传 app 元数据和 loopback 代理 URL（无凭据）。
- 插件回环代理和 DSH upstream 都只监听 loopback；不新增 LAN/公网 listener；Tailscale 第二端口/`frame-ancestors`/平台会话规则不变。
- 插件注册仅允许拥有 `webapp.runtime.v1` 的受信任插件；A1 只有内置 DSH；外部插件启用此能力前需单独评审（同机 trusted、无沙箱）。一个根 app 是临时的爆炸半径限制。
- 禁用/更新/崩溃清理必须撤销平台 view/session，避免旧 iframe 保持可用；attach 模式不得杀既有 DSH；launch 模式必须清理自有子进程组/避免孤儿。

## 4. 测试与验收

**单元/组件**
- `webapp`：泛化注册/冲突/单根 app/loopback URL 校验；空列表；open 未知 app；unregister/插件 down 撤销 view；网关不再注入 DSH cookie、仍剥平台凭据与 upstream Set-Cookie；HTTP/WS；bootstrap/session/CSP 回归。
- `pluginkit`/`hostapi`/`pluginhost`：`WebAppHost`/`HostAPI` 可选接口兼容；`webapp.register/unregister` token 规范化与 allowlist、能力校验、pluginID 绑定；register/unregister params/errors；插件 down/disable 自动 `UnregisterPlugin`；`SetBuiltinEnabled` pre-start/start/stop/失败/幂等；DSH `RestartPolicy=never` 不自动重启。
- `pluginmgr`：managed builtin 默认/持久化/损坏 fail closed；`List` 的 `managed/enabled`；enable/disable 异步 operation、失败保留旧状态；install/update/remove/rollback 拒绝所有 builtin；与外部插件的 capability 冲突。
- `platform-dsh`：launch/attach 参数解析；DSH 未就绪不注册、就绪后注册；DSH 失败退出不自动重启；attach 禁用不杀外部 DSH；launch 禁用/崩溃清理子进程组；代理注入 DSH cookie/剥离 Set-Cookie/WS；Host API 调用不携带 cookie/secret；日志脱敏。
- 客户端：空 app 列表错误；插件中心 managed builtin 行/启停/禁用警告/无 update/remove；admin 权限门控；`AdminPluginInfo.managed` 映射；原有 webapp Renderer 回归。
- 配置：现有 launch/attach TOML 不变；`dsh.enabled=false` 无 DSH catalog；setup 保留。

**E2E（真实 DSH、真实 platformd/pluginhost）**
1. 插件中心 admin 看到 DSH（内置·受管、enabled/healthy）；operator 无入口。
2. attach 模式：接入既有 DSH，平板看到已有 sessions/tasks；插件中心禁用 → 平台 view 撤销/`应用`消失（重连后），**既有 DSH 进程仍存活**；重新启用 → 重新 attach 并可见。
3. launch 模式：禁用会停止平台托管 DSH 子进程（无孤儿），sessions 保留在 home；启用重新启动并可重新打开；不自动重启失败插件。
4. 崩溃/启动失败：DSH 退出/wrapper 退出 → plugin failed/no auto，app 撤销，`webapp.v1` 不再对新连接宣告，其他能力（pty/fs）不受影响。
5. 安全：平台/插件日志、Host API/HTTP/admin 响应无 token/cookie/secret；插件代理只 loopback；Tailscale 第二端口/PWA CSP 回归。
6. 现有 13 项 E2E 与 505 客户端测试、Go 全量/race、ARM64 VM 回归保持；新增/更新的 E2E 不影响旧 launch/attach 行为。

## 5. 非目标与开放风险

**非目标（A1）**：外部 DSH 包装包安装/更新/回滚/移除；插件市场 DSH；公共市场；code-server；任意多 Web 应用/独立 app origin/per-app 权限；插件包内 DSH CLI；原生 WebView/dsh-Go/Remote 协议；自动重启/自动重新 attach；DSH 多用户/多 workspace；OS 沙箱/独立 UID；插件间 RPC；不新增 `platform.admin.v1`/`webapp.v1` op。

**开放风险（实施前需确认/测试）**
1. **受管内置扩展**是对 P1 “builtin 只读”的模型变更；需确认产品/设计接受 `managed builtin` + `builtin-state.json`，否则 A1 不成立，需退回 B（外部包+配置通道）或临时 C。
2. `pluginhost` 的 managed builtin 启停、`RestartPolicy=never` 与现有 supervisor/reload/外部 Reconcile 的交互需严格测试；禁止自动重启不能误伤 pty/fs/hostterm。
3. Host API `webapp.register` 是新的受信任插件特权面；A1 只给内置 DSH；外部插件开放需再评审；loopback 代理无额外鉴权的信任边界需在安全文档说明。
4. 单根 app 限制会在将来多 Web 应用时重构为 per-app origin/path；`webapp.v1/list` 空列表语义变化需客户端/测试同步。
5. DSH attach/launch 子进程组、Pdeathsig、pluginhost 禁用/崩溃清理、插件中心禁用警告必须实测；不能遗留 DSH 孤儿或误杀既有 DSH。
6. DSH 0.2.1-rc.2 的 `.credentials.yaml`/cookie 格式若升级变化，attach/wrapper 需重验；插件版本与 DSH CLI 版本独立，需记录兼容矩阵。
7. 插件中心 health 可能表示 wrapper 存活而 DSH/app 尚在启动；首切片 `webapp.v1` 只以 app 注册为准，是否需要把 app readiness 映射回插件状态留待观察（不新增协议）。
8. 回滚旧发布会回到 platformd-owned DSH，managed disabled 状态不保留；文档需明确。
