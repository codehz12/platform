# Web 应用 A2：多 app / 多 origin 与 code-server 受管插件

| 项目 | 内容 |
|---|---|
| 状态 | Wave 5 A2 已实现（2026-12-20）； 设计冻结（2026-12-20）；**未实现** |
| 范围 | `webapp` 从单 app/单 origin 扩展为多 app、每 app 独立 origin/listen；受管内置 `platform-code-server`；code-server 的独立 origin/网关/认证/健康/进程生命周期 |
| 相关 | [webapps.md](webapps.md)、[webapps-plugin.md](webapps-plugin.md)、[code-server.md](code-server.md)、[webapp-view.md](../client/webapp-view.md)、[插件管理](../plugins/manager.md) |

本文是 A2 设计，不改变现有 DSH 协议与用户可见行为；现有 DSH `[webapps]`/`[dsh]` 配置和 `webapp.v1` wire contract 保持。A1 已把 DSH 迁为受管内置插件，A2 在同一轨道上增加 code-server，并把 DSH 的“单根 app 服务”推广为多 app。

## 1. 结论

1. **每个 app 独占一个 HTTPS origin（root `/`）和一个 loopback gateway listener**。A2 不做 path-based 多 app，不共享 DSH 的 origin，也不让插件选择任意公网 origin。
2. **一个 `webapp.Manager` 管理多个单 app gateway/service**：每个 app 一个 listener、一个 `platform_webapp` cookie 域、一个 app 注册（appId/pluginId/upstream）；Manager 聚合 `webapp.v1` 并路由 open/renew/close。这样复用 A1 已验证的单 origin bootstrap/session/proxy 实现，避免改坏 DSH。
3. **平台配置拥有 origin/listen 和 app↔plugin 归属**；插件只通过现有 `host.webapp.register` 注册 `{appId,name,upstreamUrl}`，不提供 origin/listen。平台拒绝未配置 appId 或错误插件。
4. **code-server 是第七个 release 二进制 `platform-code-server` 受管内置插件**：launch-only；code-server 本体仍是外部依赖（standalone；不随 release 分发）；插件启动/监管 code-server、等待健康、注册 loopback upstream；`RestartPolicy=never`，插件中心可启停；不自动重启。
5. **配置冻结**：DSH 继续使用 `[webapps] origin/listen` 作为 legacy DSH binding；code-server 使用独立 `[code-server]` 表。A2 不引入 `[webapps.apps.*]`；后续 A3 再统一。
6. **PWA 协议不变**：`webapp.v1` list/open/renew/close 字段不变；`webapp` Renderer 已按 appId 打开任意 app；只把 `httpapi.FrameSources` 从 DSH origin 扩展为所有已配置 app origins。
7. **code-server 必须 `--auth none --disable-proxy` 且只绑定 loopback**；平台网关是唯一入口，Service Worker 需要可信 Tailscale HTTPS 与 root `/` scope。password/attach 不做首切片。

## 2. 当前 A1 基线（本设计要改的地方）

- `internal/webapp.Service` 当前是 **一个 Service = 一个 origin/listen**，`Options` 只有 `PWAOrigin/Origin/Listen`；内部有 app registry（A1），但一个 Service 只绑定一个 gateway listener，`webapp.v1/list` 只有一个 app。
- `platformd` 当前只创建一个 `webapp.Service`（`cfg.WebAppsEnabled`），一个 `webappRegistrar`，一个 `WebApps` 注入 kernel；`httpapi.FrameSources` 只有一个 origin。
- `cmd/platform-dsh` 已通过 `WebAppHost` 注册 `dsh`；`hostapi.WebAppRegistrar` 当前把 `pluginID/app` 交给一个 Service。
- `internal/dshproxy` 是 DSH 插件自己的认证代理；平台网关不知道 DSH cookie（A1 的正确边界）。
- `webapp.Service` 的 bootstrap HTML 标题仍硬编码为 “DSH Web”（A2 要改成通用标题，避免第二 app 显示错误）。

## 3. 平台模型

### 3.1 App binding（平台配置拥有）

```go
// internal/webapp（或 config → webapp 的转换后结构）
type AppBinding struct {
    AppID     string // dsh / code-server，稳定
    PluginID  string // 期望的注册插件 ID
    Origin    string // https://<node>:<port>，唯一，root 应用
    Listen    string // loopback host:port，唯一
    AppPath   string // A2 固定 "/"
}
```

- `AppID == PluginID` 适用于 A2 的两个首方 app（`dsh`、`code-server`）；模型本身允许不同，但注册时 `pluginID` 必须等于 binding 的 `PluginID`。
- 同一 appId 只能有一个 binding；同一 origin/listen 不能复用；`AppPath` 只允许 `/`，A2 不支持子路径。
- binding 来自平台地配置（见 §4），**不从插件参数读取**；插件不能指定公网 origin/listen。

### 3.2 Manager 与单 app Service

```go
type Options struct {
    PWAOrigin string
    Bindings  []AppBinding
    // 测试/时钟/日志同 A1
}

func NewManager(opts Options) (*Manager, error)
func (m *Manager) Start(ctx context.Context) error
func (m *Manager) Shutdown(ctx context.Context) error

// kernel.WebApps
func (m *Manager) Ready() bool
func (m *Manager) List(deviceID string) (any, error)
func (m *Manager) Open(deviceID, appID string) (any, error)
func (m *Manager) Renew(deviceID, viewID string) (any, error)
func (m *Manager) Close(deviceID, viewID string) (any, error)
func (m *Manager) RevokeDevice(deviceID string)

// hostapi.WebAppRegistrar
func (m *Manager) RegisterApp(pluginID string, reg pluginhost.WebAppRegistration) error
func (m *Manager) UnregisterApp(pluginID, appID string) error
func (m *Manager) UnregisterPlugin(pluginID string) error
```

- Manager 为每个 binding 持有一个单 app `appService`（A1 Service 的单 app 实例化；gateway bootstrap/session/proxy 逻辑复用）。**每个 app 一个 listener、一个 Origin、一个 `platform_webapp` cookie 域**。Manager 不把多个 origin 塞进一个 listener，也不按 Host 路由。
- `Start` 在 pluginhost 启动前绑定所有 configured listen；任一 listen 失败是 startup error（与 A1 gateway 一致）。没有注册 app 的 binding 仍保留 listener，但 `/`、bootstrap、session 都按“未注册 app”返回 404/401；插件 enable 后可无重启注册。
- `RegisterApp`：按 `appId` 找 binding；无 binding → `webapp.app_not_configured`；`pluginID` 不等于 binding.PluginID → `permission.denied`；app 已由不同插件/不同 binding 占用 → `webapp.app_conflict`。同 plugin 重复注册同 appId 幂等替换（新 upstream，旧 view/session 撤销）。
- `UnregisterApp`/`UnregisterPlugin`：撤销该 app 全部 view/bootstrap token/网关 session；listener 保持；不影响其他 app。`WebAppUnregisterPlugin` 仍由 pluginhost 在插件停止/崩溃/禁用时调用（A1 已有）。
- `List`：聚合所有**已注册** app，按 `AppID` 排序；未注册/不可用不返回（`apps: []`），不返回 origin/upstream/端口/路径。`Ready()` = 至少一个 app 已注册；`webapp.v1` 只在 Ready 时由 kernel 宣告。
- `Open`：路由到 app service；app 未注册/未知返回 `webapp.app_not_found`（已知但没有注册与未知同语义；A1 的 unavailable 行不复活）。成功时 `origin`/`audience` 取该 binding，`appPath="/"`，`bootstrapPath` 不变。
- `Renew/Close`：Manager 用 `viewID → appID` 路由（open 时记录，close/撤销时删除）；view 仍由各 app service 校验 device/view/TTL；未知 view 返回 `webapp.view_not_found`。viewID 全局唯一随机。`RevokeDevice` 遍历所有 service。
- 现有 A1 `Service` 的 `Options` 增加上限为“恰好一个 app binding”；A2 可保留 A1 的 registry 以兼容测试，但生产由 Manager 使用单 app 实例；不要求 Service 自身监听多 origin。
- bootstrap 页标题改为通用 “Web 应用”，不硬编码 DSH；PWA `frame-ancestors` 仍精确等于 PWA origin。`platform_webapp` cookie 名、HttpOnly/Secure/SameSite=Strict、12h、bootstrap 15m 不变，但每个 origin 各自独立 cookie。
- CSP 代理：保留 upstream CSP 的所有指令，**移除 upstream 的 frame-ancestors 并追加 `frame-ancestors <pwa.origin>`**；upstream 无 CSP 时设置仅该指令（A1 行为）。不替换 code-server 的 worker-src/connect-src 等。Set-Cookie 仍剥离，CORS 响应头仍剥离，Host/Origin/Sec-Fetch-Site 改写同 A1。

### 3.3 能力与客户端

- `webapp.v1` 是平台保留 capability；`webapp.runtime.v1` 仍只用于插件/Host API，对客户端不宣告。
- `welcome.capabilities` 的连接时快照语义不变：插件 enable/disable/崩溃后新连接根据 `Manager.Ready()` 得到/失去 `webapp.v1`；已有连接不刷新；客户端按 A1 的“需要重新连接/刷新视图”处理。
- 客户端无需协议改动：`WebappClient.list/open/renew/close` 已按 appId；Shell chooser 已渲染多个 app；`webapp` Renderer 已按 `origin/bootstrapPath/appPath` 建 iframe。需要补：多 app chooser（DSH + code-server）行为和 code-server 空 app/不可用错误显示的单测/E2E；bootstrap 标题断言改为通用标题。
- `httpapi.FrameSources` 变为所有 configured app origins 列表（去重、每个精确 origin）。PWA CSP 只在 `frame-src` 增加这些 origins；`script-src`/`connect-src`/`default-src` 等不变。`webapps.origin`（DSH）与 `code-server.origin` 都必须 HTTPS、同 PWA hostname、不同端口、互不相同、与 PWA origin 不同。
- 应用 origin 与 PWA 不同 origin、同站不同端口；iframe sandbox 保持 A1 最小 `allow-scripts allow-same-origin allow-forms allow-downloads`（code-server SW 需要 allow-same-origin，但 origin 与 PWA 隔离）。code-server 不把 DSH/平台 cookie 拿到（网关剥离浏览器 Cookie/Authorization）。

## 4. 配置（冻结）

### 4.1 DSH（保持）

```toml
[webapps]
enabled = true
origin = "https://<node>.<tailnet>.ts.net:8443"   # DSH legacy binding
listen = "127.0.0.1:8790"                         # DSH gateway

[dsh]
enabled = true
# command/home 或 attach/secret_file，同上
```

`[webapps].origin/listen` 仍只代表 DSH binding，不作为通用 app 配置。A2 后 `[webapps].enabled` 是 Web 应用子系统总闸；`[dsh].enabled` 是 DSH 本地总闸。

### 4.2 code-server（新增）

```toml
[code-server]
enabled = false
origin = "https://<node>.<tailnet>.ts.net:8444"
listen = "127.0.0.1:8791"
command = "code-server"        # 默认 code-server；建议 standalone 绝对路径
workspace = ""                 # 空 = 平台默认 workspace root；否则已存在绝对目录
user_data_dir = ""             # 空 = <stateDir>/code-server/user-data
extensions_dir = ""            # 空 = <stateDir>/code-server/extensions
auth = "none"                  # A2 只允许 none；省略默认 none
```

- 不新增 `[webapps.apps.*]`；A2 冻结 `[code-server]` 为 code-server app 全量配置。未来 A3 可统一，但本次不做。
- `code-server.enabled=true` 要求 `webapps.enabled=true`，且 `webapps.enabled=true` 时至少一个 app（dsh/code-server）enabled。`dsh.enabled=false` 时 `[webapps]` 的 legacy DSH origin/listen 可省略（若提供仍校验）；`webapps.enabled=false` 时 dsh/code-server 都必须 false。
- `code-server.origin` 必填（enabled 时）：HTTPS、同 PWA hostname、不同端口、无 path/query/fragment/userinfo；不得等于 DSH/PWA origin；`listen` 必填（默认 8791），loopback、与主 listener/DSH/其他 app 不冲突。
- `command` 非空；绝对路径或裸 PATH 名；不含 shell 元字符/空白/相对路径；建议 standalone 绝对路径。code-server 本体不随 release 分发；缺失/版本不兼容时插件失败，app 不注册但不阻止 DSH/pty/fs。
- `workspace` 非空必须是现有绝对目录（A2 只支持目录，不支持 `.code-workspace` 文件）；空则 platformd 从 Workspace Registry 解析默认 workspace root，无可用默认目录时 code-server 启动失败。`user_data_dir`/`extensions_dir` 非空必须绝对；默认在 `<stateDir>/code-server/` 下；不得指向个人 `~/.local/share/code-server` 或 `~/.config/code-server`（隔离），创建/校验 0700；不改写用户个人配置。
- `auth` 只接受 `none`；无 `attach`/password/`trusted_origins` 配置。修改任何字段需重启 platformd。`platform setup` 保留新字段。
- `[code-server]` 不在 `platformd` 直接启动 code-server；platformd 只构建 binding、解析路径/参数并生成 `platform-code-server` 内置插件 spec。

### 4.3 binding 生成

- DSH binding：`AppID=dsh, PluginID=dsh, Origin=webapps.origin, Listen=webapps.listen, AppPath=/`，仅 `dsh.enabled && webapps.enabled` 时生成。
- code-server binding：`AppID=code-server, PluginID=code-server, Origin=code-server.origin, Listen=code-server.listen`，仅 `code-server.enabled && webapps.enabled` 时生成。
- `platformd` 把 bindings 传给 `webapp.NewManager`；`WebApps` 使用 Manager；`httpapi.FrameSources` 用所有 binding Origin；Host API 的 registrar 使用 Manager。`webapp.v1` 无任何 app 注册时不宣告。
- 发布集增加第七个二进制 `bin/platform-code-server`；release/install 校验 7 个 binaries；`platform-code-server` 版本随平台，code-server 自身版本独立（运行时校验 `/healthz`/version 失败则诊断，不猜）。

## 5. `platform-code-server` 受管内置插件

### 5.1 身份与生命周期

- `pluginId="code-server"`，`appId="code-server"`，`appName="code-server"`，版本 `0.1.0`（平台 release 固定）；capability `webapp.runtime.v1`；HostAPI `webapp.register/unregister`；`BuiltinInfo{Managed:true}`；pluginhost `RestartPolicy="never"`。
- 新增 `cmd/platform-code-server`：platformd 生成 spec：
  ```text
  platform-code-server --mode=launch --command=<abs/path> --workspace=<abs dir>
    --user-data-dir=<abs> --extensions-dir=<abs>
    --socket=<runtime>/plugins/code-server.sock --data-dir=<state>/plugins/code-server
  ```
  origin/listen 不在插件参数中；插件只注册 upstream URL。插件版本/能力/健康属于平台；code-server 二进制是外部依赖。
- `Init` 立即返回（不能阻塞 pluginhost 握手）；后台启动 code-server、等待健康、注册 app。`Shutdown`/`Done`/启动失败：先 unregister app，再清理 code-server 进程组；`RestartPolicy=never`，不自动重启。插件中心显示受管状态/启停；`[code-server].enabled` 是本地总闸，`builtin-state.json` 是运行时启停状态（与 DSH 相同）。
- code-server 启动失败/退出/健康失败：插件退出，app 不注册；DSH/pty/fs 继续；激活后 DSH plugin center 状态不受影响。重新 enable 插件会重新 launch（新的进程/新会话）；不自动恢复旧进程。禁用 launch 停止 code-server 进程组；`user_data_dir`/`extensions_dir` 保留（设置/工作区状态可恢复，但运行中的 terminal/extension/agent 进程会结束）；A2 无 attach。

### 5.2 loopback 端口与启动参数

- 插件分配一个空闲 loopback 端口：`net.Listen("tcp","127.0.0.1:0")` 取端口后关闭，立即用该端口启动；端口冲突启动失败可重试 1 次（有 risk，但无需平台额外协议）。不把端口写入任何客户端/Admin 结果；插件注册的 upstream 是 `http://127.0.0.1:<port>`。
- 启动参数固定，不允许用户透传任意 flag：
  ```text
  code-server --bind-addr 127.0.0.1:<port>
    --auth none --disable-telemetry --disable-update-check --disable-proxy
    --user-data-dir <isolated> --extensions-dir <isolated>
    --config <isolated-empty-config> <workspace>
  ```
  不加 `--abs-proxy-base-path`、`--trusted-origins`、`--cert/--cert-key`、`--enable-proposed-api`；`--disable-workspace-trust` 暂不默认（保留受限模式提示）；不做 `/proxy`/`/absproxy`。最小 env：`HOME/PATH/TZ/LANG` + 必要隔离 `CODE_SERVER_CONFIG`（或 `--config`）；不继承 `PASSWORD`/`HASHED_PASSWORD`/GitHub/SSH agent/宿主 token。若隔离 config 路径存在用户个人 config 风险，使用 0700 state 下空 config 并显式 `--config`。
- 进程：独立进程组 `Setpgid:true` + `Pdeathsig=SIGTERM`；Stop 先 unregister/拒绝新请求，再对进程组 SIGTERM→SIGKILL，等待主进程/extensionHost/fileWatcher/agentHost/Copilot 子进程回收；E2E 断言无残留。只杀主 PID 不够。
- 健康：
  - **启动就绪**：轮询 `GET /healthz`（无认证）直到 HTTP 200 且 JSON 可解析；`status` 允许 `expired` 或 `alive`。**不能要求 `alive` 才能注册**：`expired` 是“尚无浏览器心跳”，而浏览器在 app 注册前无法通过网关访问 code-server，会形成死锁。启动时再验证 `/` 返回 302/200（`--auth none`）。
  - **注册后健康**：`GET /healthz` HTTP 200 且 JSON `status` ∈ {expired,alive} 视为服务存活；`alive` 表示已有 workbench 心跳，`expired` 表示当前无客户端（不是崩溃）；连续非 200/连接失败/畸形 JSON 或进程退出才标记失败，unregister app、撤销 view、插件退出。心跳/存活状态不写客户端。
  - 健康轮询 5s loopback；超时/退出不自动重启。启动超时 60s（慢机器可调实现常数，不改变行为）。
- 停止不依赖浏览器心跳；View 关闭只关闭平台 view/session，不停止 code-server（与 DSH 相同）。

## 6. 安全、CSP 与 Service Worker

- **信任边界**：code-server 与 platformd 同 UID、无 OS 沙箱；terminal/extensionHost/agentHost/Copilot 可访问服务用户文件/网络；`fs`/`pty` workspace scopes 不约束 code-server。首切片只受信任本机部署启用；插件中心/文档必须显示此事实。
- `--auth none` 仅在“只绑定 loopback + 唯一平台网关 + `--disable-proxy`”下接受；不能把 code-server 端口暴露到 LAN/公网/Tailscale Serve；不要使用 `--trusted-origins=*`；host/origin 由网关改写为 loopback upstream。平台网关仍是浏览器唯一认证/入口，`platform_webapp` 是浏览器唯一 cookie；code-server 的 Set-Cookie 被剥离。A2 不做 password/attach；没有 DSH 等价的 mint secret。
- Service Worker：code-server 需要 secure context + root `/` scope；必须通过**可信 Tailscale HTTPS**访问独立 app origin；自签证书 + ignoreHTTPSErrors 不能验收 SW（POC 已验证失败）。独立 origin/root 保证 SW 不与 PWA/DSH 冲突；iframe 必须 `allow-same-origin`（但跨 origin 不共享 PWA 存储）。
- CSP：gateway 保留 code-server CSP（`worker-src`/`connect-src` 等），删除 upstream `frame-ancestors` 并追加 `frame-ancestors <pwa.origin>`；PWA `frame-src` 精确包含 DSH 与 code-server origins。不要用 `--trusted-origins=*` 或绕过 CSP。
- 资源：code-server POC 首开约 8.6MB/25 请求、约 1.1GB RSS；A2 不承诺低带宽/移动端 IDE 体验；移动端软键盘/IME/触控/扩展未验收。扩展 marketplace/许可/第三方条款另评；首切片不做 marketplace 集成，extensions 可执行代码。
- 配置/状态秘密：workspace/user_data/extensions 等宿主绝对路径不进 `webapp.v1`/远程 Admin 投影/日志普通输出；代码服务器自身日志可含路径，平台只记错误码/状态。不要把 code-server 密码/hash 写入配置（A2 不支持）。

## 7. 兼容性与迁移

- 现有 `[webapps]`/`[dsh]` 语义保持；DSH origin/listen、attach/launch、`webapp.v1`、PWA Renderer 不变。A1 的 DSH managed plugin/state 保持；`[dsh] enabled` 仍是本地总闸。
- 新配置默认关闭；`webapps.enabled=true` + `dsh.enabled=false` + `code-server.enabled=true` 合法（DSH binding 不生成）；`webapps.enabled=true` 且两者均 disabled 报配置错误；`webapps.enabled=false` 时 code-server/dsh 都必须 false。
- `webapps.origin/listen` 在 dsh disabled 时可省略；如提供仍做 origin/listen 合法性检查（不与 code-server/PWA 冲突）。`code-server.origin/listen` 在 disabled 时可省略/默认；enabled 时必填/默认 listen 8791。
- release：7 个二进制（`platformd`、`platform`、`platform-pty`、`platform-fs`、`platform-hostterm`、`platform-dsh`、`platform-code-server`）；code-server standalone 不随 release；`command` 必须指向用户/部署者的可执行文件。安装脚本校验 7 个 binaries；旧 release 无 code-server 插件时不接受 `[code-server]`（配置未知键 fail closed，需升级）。
- 状态：`builtin-state.json` 增加 `code-server` 项（默认 true），`[code-server].enabled=false` 时不注册受管插件并保留 state；与 DSH 同规则。插件中心“已安装”显示 code-server “内置·受管”，仅 enable/disable；无 install/update/rollback/remove。
- 未来 A3 可把 DSH/code-server 的 origin/listen 统一到 per-app 配置表；A2 不迁移旧键，不删除 `[webapps]` origin/listen。

## 8. 实现顺序与接口清单

**S1（A2 多 app 基础，先保证 DSH 不退化）**
- `internal/webapp` 新增 `AppBinding`/`Manager`，把 A1 Service 包成单 app service；Manager 聚合 list/open/renew/close、hostapi registrar、revoke；保留 A1 Service 测试/行为。
- `platformd` 从 config 生成 bindings、创建 Manager、注入 kernel/HostAPI、传 `FrameSources`；`webapp.v1` 与 DSH 插件照常工作；无 code-server 时行为与 A1 一致。
- `internal/config` 增加 `[code-server]` 字段/默认/校验/load/setup roundtrip；`httpapi` 接收多 origins；`design` 相关测试；`webapp` 的 bootstrap 通用标题/CSP 合并。
- 测试：fake app registrations 两个 origin/listener；多 origin cookie/view 隔离；register/unregister/plugin cleanup；list/open/renew/close 路由；empty list；FrameSources 多 origin；DSH A1 回归。

**S2（code-server 插件）**
- `cmd/platform-code-server`（launch、分配端口、隔离 env/args、health、进程组/Pdeathsig、注册/注销、managed builtin）；`internal/code-server`（可选内部 adapter，或插件内实现）；没有 dshproxy 等价物。
- platformd 生成第 7 内置 spec 与 args（解析 workspace/user_data/extensions）；release/install 7 binaries；managed state/catalog/plugins list/plugin center/console 显示 code-server 受管；`[code-server].enabled` 本地总闸。
- 测试：fake code-server（health expired→alive、启动失败、进程退出、子进程清理、注册/注销、`--auth none`/`--disable-proxy` 参数断言）；config/FrameSources/manager；plugin center enable/disable；E2E 用真实或 fake code-server 打开 iframe；真实 standalone 仅开发/可选环境，不写入 release。

**S3（验收/文档）**
- 真实平台 E2E：DSH + code-server 同时存在、PWA chooser 两个 app、分别打开 iframe；DSH attach 既有任务不退化；code-server SW 通过可信 Tailscale HTTPS 激活；关闭/禁用 code-server 只撤销其 view、DSH 继续；重启/孤儿检查；CSP `frame-src` 两个 origins、frame-ancestors 合并；Traffic/RSS 记录（8.6MB/1.1GB）。
- 文档：`design/server/code-server.md` 落到实现、README/deploy（第三 Tailscale Serve 端口 8444→8791、release 7 binaries、插件中心受管、code-server 外部依赖/安全边界）、platformd/plugin-center docs。

### 明确不在 A2
- code-server password/attach、多 workspace/每 workspace 实例、每设备 workspace scopes、扩展 marketplace/自动安装、原生 Android WebView/Keystore、外部插件包注册、DSH Remote/PWA 语义视图（C 另行）。
- 不把 code-server 作为 platformd 直接内置 service；不做 path-based/shared-origin；不在 release 分发 code-server binary；不做 DSH 以外 app 的自动重启。
- 不改 `webapp.v1` 字段、不新增 AdminService/远程操作、不新增公开监听。

## 9. 风险与开放项

1. **健康 `expired/alive`**：启动前无浏览器心跳，等待 `alive` 会死锁；本文冻结启动接受 `expired/alive`、注册后 `expired` 视为无客户端不视为崩溃。若产品要求“只有 alive 才算 ready”，必须另设服务端心跳/预注册机制，不能直接等待。
2. code-server 版本/路径/外部依赖与 `/healthz` 语义随版本变化；需锁 4.151.0 实测，启动失败应给明确诊断（不猜版本）。
3. 端口预分配存在竞争；重试一次；若出现端口频繁冲突，后续改为平台预绑定 listener/socket 方案。
4. CSP 合并在不同 code-server 版本可能新增指令；平台需保留未知指令并只重写 frame-ancestors；测试覆盖。
5. 1.1GB RSS/8.6MB 首开对低带宽/平板是明显门槛；A2 只保证可用性和隔离，不承诺原生 IDE 体验；后续可评估 `--enable-remote-storage`/code-server 自身优化或语义客户端。
6. 插件中心健康（wrapper 进程）不等于 app 已注册/可用；A1 已知，A2 保持并让 UI 显示 app 状态（可选只读指导）；不改变 admin 协议。
7. 额外 Tailscale Serve 端口（8444→8791）需用户配置；证书/HTTPS 由 Tailscale 提供；不暴露 raw port。
8. code-server 扩展/终端同 UID 无沙箱，安全边界与 DSH 相同；需要明确产品/用户确认。
