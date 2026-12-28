# 远程 Web 应用（Wave 3：DSH Web 首切片）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 3/3b 已实现（2026-12-20）；**Wave 4 A1 起 DSH 适配器迁移为受管内置插件，所有权/插件中心见 [webapps-plugin.md](webapps-plugin.md)**；本页保留 Wave 3/3b 协议/安全/attach 细节；`internal/webappproxy` 为既有 POC |
| 日期 | 2026-12-20 |
| 范围 | 首方内置 DSH Web 适配器、独立 app origin、`webapp.v1` 协议、bootstrap/cookie、回环网关、生命周期与安全边界 |
| 相关文档 | [客户端 Webapp View](../client/webapp-view.md)、[插件管理](../plugins/manager.md)、[Host API](plugins/host-api.md)、[客户端 Extension](../client/extensions.md)、[原生 Android 壳](../client/android-shell.md)、[隔离与沙箱](../security/sandbox.md)、[管理面](admin.md)、[部署](../../docs/deploy.md) |

本文冻结 **Wave 3 第一个可验证切片**：让平台内的 **DSH Web** 可用。它不是把任意 Web 应用嵌入 PWA，也不是公共插件市场；code-server、外部插件注册与原生 WebView 是后续阶段。

## 1. 第一切片的决定

| 决策 | 冻结值 |
|---|---|
| 首方应用 | **DSH Web**，`appId="dsh"`，`pluginId="dsh"`（内置适配器标签，不是 marketplace 插件） |
| 应用 origin | 独立 HTTPS origin：第二个 Tailscale Serve HTTPS 端口（例 `https://<node>.<tailnet>.ts.net:8443`）→ 本机网关 `127.0.0.1:8790`；与 PWA origin 不同源 |
| 网关 | platformd 内的回环 HTTP 网关，只监听 `webapps.listen`；不新增公网/LAN listener；浏览器只经应用 origin 到达 |
| 协议 | 平台保留 `webapp.v1`：`list` / `open` / `renew` / `close`；不走插件能力表，不新增 AdminService op |
| 角色 | 所有已认证配对设备（operator 与 admin）都可使用 DSH。operator 已有同 UID 的 `pty.exec` shell；DSH 也是受信任首方代码。未来 per-app 策略另立 |
| 认证交接 | PWA 只拿短时 bootstrap token（约 15 分钟）；网关服务端换取并持有 DSH cookie；浏览器只拿应用 origin 的 `platform_webapp` HttpOnly 会话 cookie |
| 进程 | 默认 launch 模式启动隔离 DSH（`DSH_HOME` 在 stateDir 下）；可选 attach 模式接入本机已运行的 DSH Web（共享其 `DSH_HOME`/sessions）以续接既有任务。DSH/attach 不可用则不宣告 `webapp.v1`；不自动重启/不自动换进程 |
| 不包含 | code-server、外部插件包注册、`webapp.runtime.v1`/`host.webapp.register`、原生 WebView/Keystore、公共市场、自动更新、截图/README 元数据 |

## 2. 为什么 P1 `web` Extension 不能承载 DSH

P1 `web` Extension 只能加载签名包内 `client/` 的静态文件，CSP 禁止网络，iframe 为不透明 sandbox origin；DSH 需要自己的 HTTP/WS、Cookie、localStorage、动态 bundle 和登录会话。二者不能复用：

- `web` Extension 仍是 P1 的静态 UI 模式（见 [client/extensions.md](../client/extensions.md)），保持不变；
- DSH 是完整远程 Web 应用，使用本页的受控网关；客户端新增 `webapp` renderer，不与 `extension` renderer 合并。

## 3. 拓扑与数据流

```text
PWA origin: https://<node>.<tailnet>.ts.net          (Tailscale Serve 443 → platformd 127.0.0.1:8787)
  │ WSS: hello/welcome, webapp.v1/list|open|renew|close
  ▼
Kernel ── WebApp service（平台核心服务）── webapp gateway 127.0.0.1:8790
                                            │
应用 origin: https://<node>.<tailnet>.ts.net:8443  (Tailscale Serve 8443 → 127.0.0.1:8790)
  │ iframe / HTTP / WebSocket（platform_webapp 会话 cookie）
  ▼
gateway ── 持有 DSH cookie，改写 Host/Origin，反向代理 HTTP + WebSocket
  ▼
DSH upstream: http://127.0.0.1:<ephemeral>（`dsh --profile web --no-open --host 127.0.0.1 --port 0`）
```

- PWA 的 `frame-src` 必须允许配置的 `webapps.origin`；PWA 的 `script-src`/`connect-src`/`default-src` 等其他静态 CSP 不放宽。
- 应用 origin 的响应带 `frame-ancestors <pwa.origin>`；bootstrap 页使用更严格的独立 CSP。
- 应用页面与 PWA 是不同 origin（同主机不同端口故为同站），但仍是**不同 origin**；DSH 无法读取 PWA 的 IndexedDB/localStorage/WSS token/设备密钥。DSH 自己的 cookie 只存在于应用 origin，且实际 DSH cookie 由网关服务端持有。

## 4. 配置（exact names）

```toml
[webapps]
enabled = false
origin = "https://<node>.<tailnet>.ts.net:8443"
listen = "127.0.0.1:8790"

[dsh]
enabled = false
# launch 模式（默认）：启动隔离 DSH 实例
command = "dsh"
home = ""                 # 空 = <stateDir>/dsh

# 或 attach 模式（Wave 3b）：接入本机已运行的 DSH Web，共享既有 sessions/tasks
# attach = "http://127.0.0.1:3080"
# secret_file = "/home/<user>/.dsh/.credentials.yaml"
```

### 4.1 校验与默认值

- `webapps.enabled` 默认 `false`；`dsh.enabled` 默认 `false`。
- `webapps.enabled=true` 时：
  - `origin` 必填，必须为 `https://`，无 userinfo/path/query/fragment；首切片要求与 `pwa.origin` **同 hostname、不同端口**（例：PWA `:443`，应用 `:8443`）。第二个 Tailscale Serve 端口使用同一 Tailscale 证书；同站不同端口也使应用 origin 的 `SameSite=Strict` 会话 cookie 能在嵌入 iframe 中发送。若未来需要不同 hostname，必须重新评审证书、Cookie SameSite 与 Serve 配置。
  - `listen` 必填，必须是 loopback 的 `host:port`；不得是 `listen.addr:listen.port`；网关只绑定该回环地址，不接受 `0.0.0.0`/`::`/LAN 地址。
  - 首切片要求 `dsh.enabled=true`；`webapps.enabled=true` 且 `dsh.enabled=false` 时没有可用应用（实现期明确返回配置错误）。
  - 应用 origin 与 PWA origin 的 hostname 相同但端口不同；拒绝相同 origin（含默认端口规范化后）。
- `dsh.enabled=true` 时必须 `webapps.enabled=true`；`command` 默认为 `dsh`，可为绝对路径或裸命令名（由 `exec.LookPath` 解析），不得含 shell 元字符/相对路径（不以 `/` 时按 PATH，按裸文件名处理）；`home` 为空时由 platformd 解析为 `<stateDir>/dsh`，非空必须为绝对路径。`home` 不得指向或复制用户个人 `~/.dsh`；默认值与文档要求隔离。
- 配置校验只能检查静态字段；`dsh` 命令是否可执行、DSH 是否能启动是运行期状态。启动失败时 `platformd` 继续运行、DSH 标记 unavailable，不自动重启，也不对外宣告 `webapp.v1`。
- `attach` 非空时走 Wave 3b attach 模式：必须是 loopback `http://` origin，无 userinfo/path/query/fragment；`secret_file` 必填、绝对路径、指向该 DSH_HOME 的 `.credentials.yaml`（0600、regular file、同用户可读）。attach 模式忽略 `command`/`home`，不创建/停止 DSH 子进程；`secret_file` 只用于派生 `client-connection/browser-session` 的浏览器 cookie，不读取/不转发 API key，不写日志。只能本机 attach，不能远程 DSH。
- 修改 `enabled`/`origin`/`listen`/`command`/`home`/`attach`/`secret_file` 需重启 platformd；运行中不热更新。
- 部署层还需要把第二个 HTTPS 端口映射到网关（见 [docs/deploy.md](../../docs/deploy.md)）；平台不自行配置 Tailscale Serve，也不自行监听 TLS。

### 4.2 E2E 代理

E2E 使用两个 TLS 反代端口：PWA origin `https://localhost:18443` → platformd 主 HTTP 端口；应用 origin `https://localhost:18444` → platformd 网关端口（如 `127.0.0.1:8790`）。两者使用同一测试证书；应用 origin 的 `frame-src`/`frame-ancestors` 校验按配置执行。生产必须使用第二个 `tailscale serve --https=8443 ...` 映射（语法以本机 `tailscale serve --help` 为准）。

## 5. 内置 DSH 适配器与进程生命周期

### 5.1 启动与隔离

- platformd 在 `webapps.enabled && dsh.enabled` 时创建一个隔离 DSH 实例：
  - 创建/确保 `home`（默认 `<stateDir>/dsh`）为 0700，作为 `DSH_HOME`；设置最小环境变量（至少隔离的 `DSH_HOME`、必要的 `PATH`/`HOME`/`TZ`/`LANG`，不继承用户完整环境或凭据；不把 `~/.dsh`、个人 profile、`.credentials.yaml` 带入）。
  - 启动 `command --profile web --no-open --host 127.0.0.1 --port 0`；不传 `--tls-cert`，DSH upstream 只监听 loopback 明文 HTTP。
  - 从 stdout 捕获 `dsh web: http://127.0.0.1:<port>/?token=<token>`，提取 loopback port 与 launch token 到内存；**该行绝不写入日志**。其余 stdout/stderr 仅可经脱敏后记录（去掉 `token=` 等查询值）。
  - 以 loopback HTTP 与 DSH 完成一次 `GET /?token=<token>`（不跟随重定向），从 `Set-Cookie` 取得 DSH cookie 并保存到网关的服务端 cookie jar；token 不落盘、不写日志、不出现在任何协议响应中。
  - 健康判定：进程存活、已取得 upstream loopback port 与 DSH cookie、DSH 首页/健康探测不被拒绝。若启动或 token 交换失败，标记 unavailable。
- 首切片只启动一个 DSH 实例；所有平台 View/设备共享同一个 DSH upstream 与 DSH 会话。DSH 自己是单 owner 模型，平台不把 DSH 的会话拆成多用户。

### 5.2 崩溃、停止与重启

- DSH 退出、启动失败或健康探测失败：标记 `dsh` unavailable；立即撤销所有 `webapp.v1` view/bootstrap token 与网关会话；关闭相关 WebSocket/HTTP 上游连接；新 `open` 返回 `webapp.unavailable`。既有连接收到 `list` 的 `state:"unavailable"`（若仍宣告）或渲染错误；客户端显示可见错误并移除/停用旧 iframe，不静默重连旧页面。
- 首切片**不自动重启 DSH**（避免静默换进程导致旧会话/token 指向新进程；也便于诊断）。恢复方式：修复原因后重启 platformd。
- platformd 关闭：先关闭网关（拒绝新请求、撤销会话）再向 DSH 发送 SIGTERM，超时后终止进程组；清理网关会话与 token。DSH HOME 可保留（隔离状态），但平台不保证其业务状态恢复。
- stop/crash 不杀无关进程；不得写入/读取用户个人 `~/.dsh`；DSH 的 stdout/stderr 日志不得含 launch token。

### 5.3 Attach 模式（Wave 3b：续接既有 DSH Web 的 sessions/tasks）

- **动机**：DSH 的 sessions/tasks 存在其 `DSH_HOME` 的 session store 中。launch 模式使用 `<stateDir>/dsh` 隔离 home，只能看到新实例的任务；它与桌面已有 `dsh web`（`~/.dsh`）不共享任务。要“平板续上服务器已有任务”，必须接入同一个 DSH 实例，而不是再起一个隔离实例。
- **做法**：`[dsh] attach="http://127.0.0.1:3080"` + `secret_file="<existing DSH_HOME>/.credentials.yaml"`。adapter 从 0600 的 credentials 文件只提取 `client-connection/browser-session` 的 32 字节 HMAC secret，按 DSH `BrowserAuth` v1 格式派生 authority-bound cookie（`dsh-auth-<sha256(authority)>`，payload `version/authority/issuedAt/expiresAt`（毫秒），HMAC-SHA256，12h；到期前自动重签）；网关持有该 cookie 并注入 upstream，不发给浏览器。cookie 只在内存，secret 不在日志/响应/协议中。
- **验证/健康**：启动先 `GET /`（带派生 cookie，200；401 表示 secret/authority 不匹配）+ `GET /manifest.webmanifest`（200）；运行期每 5s 做 loopback 健康检查（manifest + 带派生 cookie 的 `/`，不经 tailnet）；连续 3 次失败时标记 unavailable（source `Ready=false`），**不关闭 Done、不撤销已有 view/session**，继续轮询；恢复时重新检查 `/`，若 401/403 重新读取 `SecretFile` 并重签 cookie，成功后 ready=true。Done 仅在 Stop 时关闭（初始 attach 失败不再终止：Wave 7.1 起插件保持存活并每 5s 重试，直到 DSH 可达后注册 app）；attach 不杀已有进程。
- **语义**：共享同一个 DSH Web/DSH_HOME/所有 sessions/tasks/工作区/插件配置；桌面与平板是同一 DSH server 的两个浏览器会话。DSH 支持多浏览器 cookie session；平台仍每设备/应用一个活动 platform view。`webapp.v1` 不暴露 upstream URL/端口、DSH_HOME、secret、cookie。
- **限制**：只支持本机 loopback DSH Web；要求既有 DSH 在运行且端口/凭据文件正确；运行中短暂故障会自动恢复（含 secret 轮换后的重签）；初始 attach 尚未就绪时插件会保持存活并按 5s 重试，桌面 DSH 启动后自动注册（无需重启 platformd）；端口/secret 文件路径改变仍需重启；DSH 升级改变 cookie/凭据格式需重新验证（本实现按 0.2.1-rc.2 `client-connection/browser-session` 验证）；attach 读取个人 `.credentials.yaml` 的 browser-session 记录（文件本身已有该用户 API credentials；平台同 UID 本可访问，但配置/日志仍按秘密处理）；仅受信任本机部署。**不是 dsh-Go/DSH Remote**；若未来接 DSH Remote/dsh-Go 协议，可再评估原生语义客户端。
- **与 Bash 的区别**：这是 DSH session store 的归属/连接问题，影响所有 DSH agent tasks，不是 Bash 专属；平台 `pty.v1` 的交互 Bash 是否可续接则另取决于 tmux/screen hostterm。DSH tasks 本身在 DSH server 上运行，attach 只是让平板接到同一个 server。

## 6. `webapp.v1` 平台协议

`webapp.v1` 是**平台保留 capability**，不是插件能力，不出现在插件管理 catalog。只在 `webapps.enabled && dsh.enabled && dsh ready` 时由 `welcome.capabilities` 宣告（所有已认证配对设备，operator 与 admin 均可用）。`welcome` 是连接时快照；DSH 运行中崩溃后既有连接即使仍保留 capability，也必须通过 `list`/`open` 得到 unavailable，不得继续声称 ready。

### 6.1 `webapp.v1/list`

params：无。result：

```json
{"apps":[{"appId":"dsh","name":"DSH","pluginId":"dsh","state":"ready"}]}
```

- 首切片只有 `appId="dsh"`，`name` 可由实现固定为 `"DSH"`，`pluginId="dsh"`（内置标签），`workspaceId` 省略而非 `null`（DSH 不按 workspace 隔离）。
- `state` 为 `ready` 或 `unavailable`；只有 ready 才能 `open`。不返回 upstream URL/端口、DSH_HOME、cookie、token 或宿主路径。

### 6.2 `webapp.v1/open`

params：`{"appId":"dsh"}`。result：

```json
{
  "viewId":"wa-view-<opaque>",
  "appId":"dsh",
  "origin":"https://<node>.<tailnet>.ts.net:8443",
  "bootstrapPath":"/__platform/bootstrap",
  "appPath":"/",
  "audience":"https://<node>.<tailnet>.ts.net:8443",
  "token":"<short-lived-bootstrap-token>",
  "expiresAtMs":1797761100000
}
```

- `viewId` 由服务端随机生成，不来自客户端；绑定 `deviceId` 与 `appId`。首切片每个设备/应用只保留一个活动 view：新的 `open` 撤销该设备/应用旧的 view、bootstrap token 与网关会话（旧 iframe 随后 401/不可用）。
- `origin` 是配置的 `webapps.origin`；`bootstrapPath` 固定 `/__platform/bootstrap`；`appPath` 固定 `/`；`audience` 等于 `origin`。客户端不得自行拼接、接受用户传入 URL 或改写 origin。
- `token` 是一次性、短时（约 15 分钟）、绑定 view/app/audience/device 的 bootstrap token；只走 WSS 响应和内存，之后仅通过 bootstrap iframe 的 `postMessage` 与同源 `POST /__platform/session` body 传递；**不进入 URL/query/fragment/本地布局/日志**。
- `workspaceId` 字段首切片省略。DSH 以服务端用户权限运行，`webapp.v1` 不提供 workspace 文件范围隔离。
- 错误：`webapp.app_not_found`、`webapp.unavailable`、`webapp.invalid_request`；非 admin/非配对按现有认证错误处理（本切片所有已配对角色均可）。

### 6.3 `webapp.v1/renew`

params：`{"viewId":"wa-view-..."}`。result 同 `open`（相同 `viewId`/origin/appPath，新的 token 与 `expiresAtMs`）。

- 仅原 device 可续期；旧 token 立即失效；`renew` 不延长 12h 会话绝对上限，不创建新会话。view 已关闭/被替换/服务端重启 → `webapp.view_not_found`；DSH unavailable → `webapp.unavailable`。

### 6.4 `webapp.v1/close`

params：`{"viewId":"wa-view-..."}`。result：`{"closed":true}`。

- 由原 device 调用；撤销该 view 的 bootstrap token、服务端 view 记录与网关会话（若该会话只属于此 view），并从网关 cookie 映射中移除。幂等：已关闭/未知的 view 也返回 `{"closed":true}`，不向调用方泄露是否存在；跨设备 close 不撤销他人 view（返回 `{"closed":true}` 或 `webapp.view_not_found`，实现期统一为不泄露的幂等结果）。

### 6.5 错误与失效

| 情况 | 结果 |
|---|---|
| `appId` 非 `dsh`/未知 | `webapp.app_not_found`（不返回内部信息） |
| DSH disabled/未启动/崩溃 | `webapp.unavailable`（retryable=true）；`list` state=`unavailable` |
| 参数缺失/类型错误 | `webapp.invalid_request` |
| renew/close 的 view 过期/已关闭/非本设备 | `webapp.view_not_found`（close 可幂等 `closed:true`） |
| bootstrap token 过期/重放/不匹配 | 网关 HTTP 401；不泄露 token 是否存在于别处 |
| 会话过期/被撤销/DSH 重启 | 网关 401；客户端需重新 `open`/`renew` |
| 设备撤销/连接失效 | 现有设备撤销/认证流程拒绝请求并清理 view/session |
| 平台重启 | 所有 view/token/session 失效（进程内状态）；客户端重新 `open` |

## 7. 网关、bootstrap 与会话

### 7.1 应用 origin 路由

网关只监听 `webapps.listen`，只接受配置的 `webapps.origin` 的浏览器请求（Origin/Host 校验）；不监听其他接口。

- `GET /__platform/bootstrap`：平台拥有的静态 bootstrap 页；严格 CSP（见 §7.2）；不代理到 DSH。
- `POST /__platform/session`：bootstrap 页提交 `{"token":"..."}`；验证/消费 bootstrap token，创建/替换该 device/app 的网关会话，设置 `platform_webapp` cookie；204，无 body。
- `GET/HEAD/POST/... /` 及其他路径：要求有效 `platform_webapp` 会话 cookie 后，代理到 DSH loopback upstream；`/api/remote.mux` 支持 WebSocket Upgrade。未认证返回 401（不跳转、不泄露 DSH 信息）。不对应用 origin 提供通用 CORS 或开放代理。
- 所有路径必须限制在配置的 app origin；不得作为任意 URL 的通用代理。bootstrap/session 路由为平台保留路径，不转发给 DSH。

### 7.2 Bootstrap 页与 postMessage

- 页面由平台提供，无外部资源、无 DSH/插件脚本，使用 nonce/严格 CSP；`frame-ancestors <pwa.origin>`（精确 origin，不含通配）；不包含设备密钥、平台 token、DSH cookie 或任何宿主路径。
- 加载后向父窗口发送 `{type:"platform.webapp.ready"}`（targetOrigin 必须为配置的 PWA origin）。只接受 `event.origin === <pwa origin>`、`event.source === window.parent` 的 `{type:"platform.webapp.token", token:string}`；校验长度/形状；向同源 `POST /__platform/session` 提交 token（body，不放进 URL）；成功后 `location.replace(appPath)`；失败显示通用“会话已过期，请重新打开”并清空 token 输入。
- PWA 创建 iframe 时只接受 `origin` 严格等于 `open` 响应；等待 ready 后以 `targetOrigin=<app origin>` 发送 token；校验 `event.source === iframe.contentWindow` 与 `event.origin === app origin`。不把 token 发给其他 frame/页面，不写日志。
- `platform.webapp.ready`/`platform.webapp.token` 是固定消息类型；任何其他 `postMessage` 忽略。PWA 不向 iframe 注入设备私钥/长期 token/WSS/连接对象。

### 7.3 Cookie 与会话

- 浏览器只收到应用 origin 的 `Set-Cookie: platform_webapp=<opaque-session>; Path=/; HttpOnly; Secure; SameSite=Strict; Max-Age=43200`（无 Domain；`Secure` 在浏览器经 HTTPS 始终成立）。
- 网关会话：服务端随机 opaque session id，绑定 deviceId/appId/viewId，TTL 约 12h（绝对上限；另设空闲上限同样约 12h）；bootstrap token 一次性（成功或过期即消费），TTL 约 15 分钟。平台重启、`close`、新的 `open` 替换、DSH crash/stop、设备撤销时撤销对应会话/token。
- DSH cookie 只保存在网关进程内的服务端 cookie jar，**不发送给浏览器**；从 DSH 响应捕获/更新（若 DSH 轮换 cookie），从上游响应的 `Set-Cookie` 中剥离，不转发给浏览器；客户端请求中的 `platform_webapp` 与任何浏览器 cookie 都不转发给 DSH（网关只注入 DSH jar 的 cookie）。browser 的 DSH 静态资源/Cookie 通过应用 origin 认证，不经 PWA origin。
- 关闭/过期后浏览器残留 cookie 无害；下次 bootstrap 覆盖。网关不设置 `Access-Control-Allow-Origin`；bootstrap 与 app 都在应用 origin，故无需 CORS。

### 7.4 代理与头部改写

- 认证通过后，网关到 DSH upstream：
  - 设置 `Host` 为 DSH 的 loopback `host:port`；
  - 对有 `Origin` 的请求（含 WebSocket/Upgrade）在网关先精确校验其为配置的 `webapps.origin`，再把上游 `Origin` 改写为 `http://127.0.0.1:<port>`；
  - 改写/设置为 `Sec-Fetch-Site: same-origin`（DSH 拒绝 cross-site）；移除浏览器传入的 `Forwarded`/`X-Forwarded-*`/`X-Real-IP` 等转发头；
  - 移除浏览器 `Cookie`/`Authorization`（平台会话只用于网关认证；不泄露给 DSH）；注入 DSH jar cookie；
  - 不支持 CONNECT/TRACE；不转发平台 `platform_webapp` cookie 或 PWA 设备 token。
- 上游响应：
  - `Set-Cookie` 由网关捕获进 jar 并从响应删除；不向浏览器泄露 DSH cookie；
  - 保留 DSH 自己的 CSP/安全头；不得删除/放宽 DSH CSP；网关可附加 `X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer` 和 `Content-Security-Policy: frame-ancestors <pwa.origin>`（仅当不覆盖上游 tighter 策略；DSH 观测无 CSP）；不套用 PWA 静态 CSP；
  - HTTP/WebSocket Upgrade、长连接、流式响应、压缩与内容长度按 `httputil.ReverseProxy` 处理，WebSocket 需验证实际 Upgrade（现有 POC 有测试）。
- 网关记录只允许脱敏访问日志（路径、状态、耗时；查询串去掉敏感值）；**绝不记录** token、cookie、Authorization、DSH launch token、bootstrap POST body 或 DSH 业务 payload；不记录上游 URL/HOME 绝对路径。错误响应不泄露这些值。

### 7.5 PWA CSP 与 frame 策略

- `httpapi` 静态 CSP 变为可配置：新增 `Options.FrameSources []string`（或等价的 `WebAppOrigin`），由 platformd 在 `webapps.enabled` 时填入精确 `webapps.origin`；生成的 PWA CSP 仅增加 `frame-src 'self' <app origin>`，**不改变** `script-src`/`connect-src`/`default-src` 等其他指令。未启用 webapps 时保持现有 CSP 字节兼容。配置值在拼入 CSP 前必须校验为 HTTPS origin（无路径/引号/分号/空格）。
- 应用 origin 的 bootstrap 页 CSP 至少：`default-src 'none'; script-src 'nonce-...'; style-src 'unsafe-inline'; frame-ancestors <pwa.origin>; base-uri 'none'; form-action 'none'; connect-src 'self'`（仅 session POST 同源）；不加载外部字体/图片/脚本。应用响应 `frame-ancestors` 精确 PWA origin。
- iframe 的 `sandbox`/`allow` 与 PWA `frame-src` 共同限制；不得把 PWA `frame-ancestors` 放宽成 `*`，不要给应用 origin 授予 PWA 的 `allow-same-origin`（这是两个不同 origin，应用自己的 origin 需要 `allow-same-origin` 以保留 DSH 的 Cookie/localStorage；PWA 源不受影响）。首切片 iframe sandbox 见客户端设计。

## 8. PWA 侧（摘要）

完整客户端契约见 [client/webapp-view.md](../client/webapp-view.md)。要点：

- 新增 `webapp.v1` capability client（list/open/renew/close）；capability 只由服务端 welcome 提供时启用，client 不把 `webapp.v1` 当作必须能力。
- 新 `RendererId` `webapp` / capability `webapp.v1`；布局只持久化 `binding.instanceId = appId`（稳定 appId），绝不存 origin、bootstrapPath、token、viewId 或 DSH HTML。
- 客户端入口“应用”（可标 DSH）列出 `list` 的 app；打开仅创建本地 View，不创建服务端能力实例；Renderer mount 时 `open`，完成 bootstrap handshake 后嵌入 iframe。
- 关闭 View 调 `webapp.v1/close`；连接断开/重连、DSH unavailable、token/session 过期时显示可见错误并停止/移除旧 iframe；重新连接后重新 `list`/`open`（或 `renew`），不继续使用旧 iframe 结果。
- iframe 来自 app origin，`sandbox` 需 `allow-scripts allow-same-origin`（应用自身 origin 必要）；不授予 PWA 同源权限、不开放 top-navigation/popups/任意协议。宿主不向 iframe 注入设备密钥/长期 token/原始 WSS；只发送一次性 bootstrap token。
- 入口和 iframe 仅在 `welcome.capabilities` 含 `webapp.v1` 时可用；不可用时隐藏入口，不误开跨 origin iframe。

## 9. 安全、角色与限制

- **同 UID、无 OS 沙箱**：DSH 与 platformd 同用户运行，能访问该用户可读写的文件、shell、网络和服务；`fs.v1`/`pty.v1` 的 workspace scopes 不约束 DSH 内部能力，`webapp.v1` 的会话/token 也不隔离 DSH 自身权限。安装/启用 DSH 等价于运行受信任的服务端代码。
- **首方 trusted only**：首切片不接收插件注册，不从市场安装 DSH；外部 `webapp.runtime.v1`/`host.webapp.register`、code-server、第三方应用留后续。公共/不可信应用在 OS 沙箱/独立 UID/挂载边界成熟前不开放。
- **角色**：所有已认证配对设备可 list/open/renew/close；operator 已拥有同用户 `pty.exec` shell，本切片不把 admin 权限强加于 DSH。提示/文档必须明确 DSH 访问范围不等于 workspace scopes；未来可按 app/角色限制或引入 per-app 授权。admin 可通过本机配置 `[webapps]/[dsh]` 完全关闭。
- **origin/网络**：网关只监听回环；应用 origin 只通过配置的第二 Tailscale Serve 端口；不得把网关端口暴露 LAN/公网，不得使用 Funnel/明文回退；PWA 与 DSH 不共享 origin；DSH cookie 只在服务端 jar；bootstrap token 只在内存/消息/请求 body。
- **DSH 数据**：不读取/复制个人 `~/.dsh` 的凭据/profile；隔离 home 默认在 stateDir；DSH 自身仍可能写入模型/会话数据到隔离 home，按用户数据处理。
- **移动/能力限制**：首切片不承诺 DSH 的移动端触摸/软键盘/剪贴板/文件上传下载/全屏/WASM 全部体验；需真实 E2E/手测。首切片不做截图/README 元数据、自动更新、多应用、多用户隔离。

## 10. 待冻结/开放问题（实现前/实现中）

1. 第二个 Tailscale Serve HTTPS 端口的实际命令/Cert/防火墙约束；`tailscale serve --help` 在本机当前版本的精确语法。E2E 用第二个 TLS 反代验证。
2. DSH launch token 捕获行格式/范围（stdout/stderr、版本差异）；token→cookie 交换的 Set-Cookie 解析（多 cookie、轮换、过期）；Host/Origin/Sec-Fetch-Site 改写需用真实 DSH `/api`、`/api/remote.mux` 验证。
3. 会话模型：首切片一个设备/应用一个活动 view；多 View/多设备同一浏览器 cookie、关闭一个 view 对共享 cookie 的影响，以及会话绝对/空闲 TTL 的精确值。
4. DSH 崩溃/重启后 `webapp.v1` 在旧连接的 list/open 状态与是否重连；首切片不自动重启的 UX 提示。
5. operator 策略后续是否 per-app；目前全配对可用。
6. `httpapi` frame-src 配置与 bootstrap CSP 的精确指令/响应头组合；`frame-ancestors` 与上游 CSP 冲突策略。
7. DSH 自身 API 的 `Sec-Fetch-Site`/Origin 行为、WebSocket 子协议/心跳/背压、文件上传/下载、移动端 IME/全屏。
8. 原生 Android WebView 的可选宿主、CookieManager、Keystore；P2 另行设计。
9. 日志/审计对 DSH 访问的脱敏级别；不记录 token/cookie/body 的验证。

## 11. 实现契约

### 11.1 配置与校验

- `internal/config.Config` 增加：
  - `WebAppsEnabled bool`, `WebAppsOrigin string`, `WebAppsListen string`
  - `DSHEnabled bool`, `DSHCommand string`, `DSHHome string`
  - 对应 TOML `[webapps] enabled/origin/listen`、`[dsh] enabled/command/home`；未知键仍拒绝；默认值见 §4。
- `Validate()`（或独立 `validateWebApps`）执行 §4.1 的全部规则；`origin` 解析使用 `url.Parse` 并规范化 scheme/host/port；必须与 `pwa.origin` 同 host、不同 origin；`listen` 用 `net.SplitHostPort` 校验 loopback host/port；拒绝与主 listener 相同。
- `platform setup`/`doctor` 后续应能显示/检查 webapps/dsh 配置与 Tailscale Serve 第二端口（非本切片必需，但部署文档必须给出配置/命令）。

### 11.2 服务端包与接口（建议）

```text
internal/dsh/
  Adapter（进程监管）：Start/Stop/Ready/Status/UpstreamURL、launch token 内存捕获、cookie exchange（网关可拥有 jar）
internal/webapp/
  Service（webapp.v1）：List(deviceID)/Open(deviceID,appID)/Renew(deviceID,viewID)/Close(deviceID,viewID)、Ready/Origin
  Gateway（http.Handler）：bootstrap/session/代理/会话与 cookie jar
  SessionStore（view/bootstrap token/会话，进程内）
  TokenSource（可由 internal/webappproxy 的 HMAC/不透明实现演进）
```

- 依赖方向：`internal/webapp` 可依赖 `internal/dsh`；`kernel` 通过窄接口 `WebApps` 调用（避免依赖 HTTP/DSH 细节）；`httpapi` 不 import kernel。`internal/webappproxy` 仍为开发 POC；首切片可复用其 token/Origin/WS 测试经验，但不要求保持 POC API 不变。
- `internal/dsh` 的 `command/home` 解析、隔离 env、stdout token 捕获、cookie exchange、生命周期；`internal/webapp` 的 origin/配置、view/session/token、bootstrap 与 session 页面、代理/WS、cookie jar、日志脱敏。
- DSH 启动失败/崩溃由 `internal/webapp` 标记 unavailable，并撤销 session/token；不得 panic platformd（P0 内置能力不受影响）。

### 11.3 kernel / platformd / httpapi 接线

- `kernel.Deps` 增加可选 `WebApps` 接口（nil 保持 P0/P1 测试装配）。`welcome.capabilities` 在 `WebApps.Ready()` 时追加 `webapp.v1`（所有已认证配对设备；不是 admin 专用；不是插件能力）。`handleRequest` 在 capability=`webapp.v1` 时调用 WebApps 操作，不经过 `resolvePlugin`/pluginhost；未知 app/view 映射到 §6.5 错误。
- `platformd` 启动顺序：config 校验 → state/auth/session → 解析/创建 DSH（若 enabled）→ 启动 DSH（失败记录、unavailable）→ 创建 gateway/service 并绑定 `webapps.listen`（独立回环 `http.Server`，非主 httpapi）→ 创建 kernel（注入 WebApps）→ 主 HTTP 启动。DSH 启动失败不阻断内置插件/主 HTTP；`webapp.v1` 不宣告。关闭顺序：关闭 gateway（停止接受/撤销会话）→ 停止 DSH → 主 HTTP/kernel/插件。修改配置需重启。
- `httpapi.Options` 增加 `FrameSources []string`（或 `WebAppOrigin string`）；静态 CSP 由常量构建器生成，启用 webapps 时仅在 `frame-src` 加精确 app origin；其余指令不变。`httpapi.New` 对 source 做 origin 校验；未启用时不输出 frame-src 变化。主 `httpapi` 不代理应用路径；应用路径只在独立 gateway 端口。
- 设备身份：kernel 从已认证连接的 deviceID 传给 WebApps；WebApps 负责 view 的设备绑定；不信任客户端传入 deviceId/URL。`webapp.v1` 不调用 AdminService/pluginmgr/pluginhost，不写 plugin-store。

### 11.4 客户端文件

```text
client/src/capabilities/webapp/     list/open/renew/close 类型校验客户端
client/src/renderers/webapp/        Renderer、iframe/bootstrap 握手、错误/重连/关闭
client/src/app/shell.ts             入口/打开 View/能力门控/清理
client/src/app/ui/shell-ui.ts       “应用/DSH”按钮与 chooser
client/src/renderers/{types,index}.ts、persistence/layout-schema.ts  webapp renderer/capability
```

- 客户端 `webapp.v1` 的操作只经现有 `Connection.request` 发 WSS；不 fetch 应用 origin 的 API（除 iframe 页面自身）；不存 token/Origin 在布局。
- `RendererId 'webapp'`、`RendererCapability 'webapp.v1'`、layout schema 接受；`binding.instanceId` = appId；不新增服务端实例 ID。
- Shell 入口仅在 welcome capabilities 含 `webapp.v1` 时显示；使用 `webapp.v1/list` 数据；打开 View 使用 `renderer:'webapp', capability:'webapp.v1', instanceId:appId`；`webapp.v1/close` 由 Renderer/Shell 关闭时调用。

### 11.5 测试与实施阶段

1. 配置/校验 + DSH adapter 单测（fake DSH 脚本：启动输出 launch URL/port/token、cookie exchange、退出/崩溃/超时、token 不落日志、隔离 env/HOME、command 解析）。
2. Gateway 单测/集成：bootstrap token 一次性/过期/绑定、session cookie 属性/TTL、bootstrap ready/token postMessage（可用浏览器或 DOM 模拟）、Origin/CSRF、DSH cookie jar 注入/剥离、Host/Origin/Sec-Fetch-Site 改写、HTTP/WebSocket、401/403/404/502、无 token/cookie 日志、frame-ancestors/bootstrap CSP、`httpapi` frame-src 仅新增 app origin。
3. Kernel/protocol：`webapp.v1` welcome 条件、list/open/renew/close 字段、全部配对角色、设备绑定、DSH unavailable/crash、重启失效、close 幂等；P0/P1 无 WebApps 时 welcome/行为不变。
4. PWA：capability 校验、Renderer bootstrap 握手/sandbox/Origin/错误/重连/close/无 token 持久化、layout、Shell entry/门控；不把 token 写 DOM/日志。
5. E2E：第二个 TLS 反代端口 + 真实 DSH（隔离 DSH_HOME）从管理员/operator PWA 点击“应用/DSH”→ iframe 认证→ DSH 页面可用；验证无 token 泄漏、关闭/重启/崩溃显示不可用、重连重新 open；PWA 既有 E2E 保持 12 项通过。
6. 发布/部署文档：`[webapps]/[dsh]` 配置、第二个 Tailscale Serve 映射、DSH command/PATH、隔离 HOME、默认关闭与安全边界。

### 11.6 明确不在首切片

- code-server（需另立 wrapper/认证/origin/移动端验证）；
- 外部插件包装注册 `webapp.runtime.v1` + `host.webapp.register`、marketplace 安装 DSH/code-server；
- 原生 Android WebView/Keystore、TWA 改动；
- 公共/第三方 Web 应用市场、per-app 权限策略、多用户隔离；
- 自动重启 DSH、多活动 DSH view/多用户 DSH 会话、DSH 语义 `chat.v1`；DSH 的高级设置/插件市场/profile UI 不暴露为平台协议。

## 12. 既有 POC 与后续泛化

- `internal/webappproxy` + `cmd/platform-webapp-poc` 仍是开发者 POC：HMAC view token、loopback-only proxy、Origin/WS/header/cookie 重写测试；**未接入 platformd**。首切片可在其 token/Origin/WS 经验上实现 `internal/webapp`，但不把 POC 的 `AllowedOrigin`/HTTP 测试默认当作生产配置。
- 后续泛化方向（不在本切片）：受信任插件通过 `webapp.runtime.v1` manifest + `host.webapp.register` 注册回环应用；每 app 独立 origin/端口/工作区；code-server wrapper；原生 WebView；公共市场需 OS 沙箱/独立 UID。
- 旧版通用设计（每 app 独立子域、wrapper 插件）保留为此后续方向，首切片以本页的 DSH/app-origin 决定为准。
