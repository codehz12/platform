# code-server 作为平台 Web 应用（Workstream D 设计/调研）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 5 A2 实现平台接入与 `platform-code-server`；Wave 7（2026-12-21）线上部署启用并真实加载验证（standalone 4.151.0 于 `$HOME/ubuntu_go`，8444 Serve，PWA workbench 成功） |
| 范围 | code-server 的平台接入方式、独立 origin/网关、认证/workspace 映射、首切片、测试与安全边界 |
| 相关 | [webapps.md](webapps.md)、[webapps-plugin.md](webapps-plugin.md)、[webapp-view.md](../client/webapp-view.md)、[recon](../../docs/recon/webapp-code-server-dsh.md)、[DSH attach 记录](../../docs/impl/README.md) |

> 观测级别：**Observed** = 本次在 workspace 内实际运行/抓包/读源码；**Source** = 读取安装包源码；**Docs** = 官方文档/既有侦察；**Expected** = 未验证的预期。POC 只在 `.cache/code-server-poc/` 运行，未安装到系统，未提交代码；POC 期间 `code-server --version`/启动曾在 `~/.config/code-server/config.yaml` 写入默认配置（非平台代码）。

## 1. 结论与推荐

**推荐方案：A + C 的组合——每个应用独立 HTTPS app origin，platformd 回环网关 + 平台 `platform_webapp` 会话，code-server 以 `--auth none` + `--disable-proxy` 只绑定 loopback 运行；首切片只做 launch，不做 attach。**

关键判断：

1. **不能把 code-server 放进 PWA 同源 iframe 或 DSH 的 origin/path。** code-server 依赖 root 级 Service Worker（`Service-Worker-Allowed: /`）、secure context、root 绝对路径和 root scope；路径前缀会带来 scope/相对路径/cookie 路径/绝对资源问题。必须用**独立 app origin，应用位于该 origin 根 `/`**，且该 origin 只放一个 code-server。
2. **不能直接暴露 code-server 的 loopback 端口。** 唯一网络入口是平台回环网关；code-server 的 `--auth none` 只有在“仅 loopback + 单平台网关 + `--disable-proxy`”下才可接受。
3. **首切片不复用 DSH 的单应用根网关假设。** 当前 `internal/webapp` 是 DSH 专用的单 app、单 origin（`AppIDDSH`/`Options.DSH`）。`webapps-plugin.md` A1 也只允许一个根应用。code-server 需要后续扩展为**多应用注册表 + 每应用独立 origin/listen**；在此之前不要发布 code-server。
4. **attach 不是 code-server 的第一优先。** DSH attach 能用 `.credentials.yaml` 的 browser-session 签名 secret 派生 cookie；code-server 没有这种“签名 secret/ mint API”。password 模式的 cookie 值本身就是 password 的 argon2 hash（Source 观察），没有独立签名密钥；attach 现有 password 实例需要平台掌握 password/hashed-password 并构造 cookie，属于凭据搬运，不建议首切片做。attach 现有 `--auth none` 的 loopback 实例虽可行，但无法保证对方的 `--disable-proxy` 和监听范围，也延后。
5. **首切片建议做受管内置插件 `platform-code-server`**（与 `webapps-plugin.md` 的 managed builtin 语义一致），由插件启动/监管 code-server 并通过 `webapp.runtime.v1` 注册其 loopback upstream。若 A1 尚未落地，不要用 platformd 内置 adapter 作为长期方案（会重复 DSH 的“不是插件中心一等公民”债务）；只能作为不发布的临时 POC。
6. **首切片只支持一个 workspace**（默认 workspace 或配置目录），一个 code-server 实例；多 workspace/每 workspace 独立实例/多根 `.code-workspace`、每设备权限、原生 WebView、扩展市场集成都留后续。
7. **认证首切片只用 `--auth none` + 平台网关**；password 认证和 attach password 实例后续再评估。**不**依赖 `--trusted-origins=*`，**不**使用 code-server 的 `/proxy`/`/absproxy`。
8. **首切片不承诺“低带宽”**：POC 首次 workbench 约 **8.6 MB**、进程树约 **1.1 GB RSS**；比 DSH Web 首开 5.4 MB/约 300 MB 更重。低带宽/移动端体验需要后续语义客户端或原生方案。

## 2. code-server 的可观测特性

### 2.1 版本、安装与 POC 形态

- 本机默认 `command -v code-server` 为空（未系统安装）。
- 本次在 workspace `.cache/code-server-poc/` 使用官方 standalone release（不安装系统）：
  - **code-server v4.151.0**，Code **1.151.0**，commit `65ea9ef6762a592e3cf1bf0d5ca810d8d86b86f4`；bundled Node **v24.22.3**。
  - tarball `code-server-4.151.0-linux-amd64.tar.gz`，213.5 MiB（223,948,752 bytes），SHA-256 `91df6a8166151ff511b353a9e6b55eb07ac510c72f22d1ec2b6283e97a3bdd1a`。
  - 官方 npm 包 `code-server@4.151.0` 也能安装到 workspace，但其 `lib/vscode` 原生依赖需要 postinstall/Node 24；仅用 npm 且 `--ignore-scripts` 会缺 `@microsoft/copilot-sdk`/`@vscode/spdlog`/`@vscode/sqlite3` 绑定。**生产应使用 standalone release（自带 Node 24）**。
- POC 使用独立目录（0700）：
  - `--user-data-dir .cache/code-server-poc/standalone-user-data`
  - `--extensions-dir .cache/code-server-poc/standalone-extensions`
  - workspace：`.cache/code-server-poc/ws`
  - `--config` 隔离配置文件；没有复用 `~/.config/code-server` 的实际密码配置。
- 启动命令（Observed）：

```sh
code-server \
  --bind-addr 127.0.0.1:18448 \
  --auth none \
  --disable-telemetry \
  --disable-update-check \
  --disable-proxy \
  --user-data-dir <isolated-user-data> \
  --extensions-dir <isolated-extensions> \
  <workspace>
```

- 官方 standalone 启动后进程树包含：主 server、extensionHost、fileWatcher、agentHost、Copilot runtime 等子进程；只杀主 PID 可能遗留 fileWatcher（POC 清理时观察到残留）。平台停止必须按进程组/树清理并验证无残留。

### 2.2 CLI flags（standalone 4.151.0 `--help` 观测）

与平台相关的 flags：

- `--bind-addr HOST:PORT`、`--socket`、`--socket-fd`；默认 `127.0.0.1:8080`。
- `--auth password|none`；首切片只用 `none`。
- `--password` / `--hashed-password`：只能从配置文件或 `$PASSWORD`/`$HASHED_PASSWORD` 提供，不能作为命令行明文参数。
- `--cert`/`--cert-key`：可用现有 TLS；不用于平台首切片（平台网关终止 TLS，upstream 只 loopback HTTP）。
- `--disable-telemetry`、`--disable-update-check`。
- `--user-data-dir`、`--extensions-dir`、`--config`。
- `--abs-proxy-base-path`（路径前缀代理）；**首切片不用**，因为应用位于独立 origin 根。
- `--proxy-domain`、`/proxy/:port`、`/absproxy/:port`；**使用 `--disable-proxy` 禁用**。
- `--trusted-origins`（Origin fence 额外可信 origin，支持 wildcard）；不依赖它，**不得使用 `*`**。
- `--cookie-suffix`、`--cookie-max-age-seconds`（仅 password 模式有意义）。
- `--disable-file-downloads`、`--disable-file-uploads`、`--disable-file-cache`、`--disable-workspace-trust`、`--disable-getting-started-override`。
- `--enable-remote-storage`（浏览器工作台存储放到服务端；未实测，后续可评估多端连续性）。
- `--idle-timeout-seconds`（必须 >60；默认未设置，不自动因 idle 退出）；`--reconnection-grace-time` 默认 10800 秒（3 小时）。
- `--enable-proposed-api`、`--vscode-option`、扩展安装/卸载 flags。

### 2.3 健康检查、认证和 Origin Fence（Observed + Source）

- **`GET /healthz` 不需要认证**；HTTP 200，返回：
  - 初始/无前端心跳时 `{"status":"expired","lastHeartbeat":0}`
  - 浏览器/工作台心跳后 `{"status":"alive","lastHeartbeat":...}`
  - **不能只以 HTTP 200 判断 ready，必须解析 `status=="alive"`**（POC 首次启动立即看到 expired）。
- `--auth none`（Observed）：
  - `GET /` 返回 `302` 到 `./?folder=<workspace>`，随后加载 workbench。
  - `/login`、`/logout` 重定向到 `/`；不走密码 cookie。
  - 没有 code-server session cookie；平台只需要自己的 `platform_webapp` 会话。
- `--auth password`（Source 观察，未运行登录 POC）：
  - 密码必须从 config/`$PASSWORD`/`$HASHED_PASSWORD` 提供；不能命令行明文。
  - 支持 `argon2`（默认 hash）与 legacy SHA256/`hashed-password`；cookie 名为 `code-server-session`（可加 `--cookie-suffix`），cookie 值就是 password 的 argon2 hash（或 legacy hash），属性 `HttpOnly`、`SameSite=Lax`、`Secure` 仅在监听器 TLS 时设置，`Path` 由登录页的 href/base 决定。
  - 登录有 rate limiter；没有发现类似 DSH 的 browser-session 签名 secret 或 mint API。因此 attach 现有 password 实例需要 password/hash 文件或用户凭据，不能像 DSH attach 一样只读一个签名 secret。
- Origin Fence（Source）：
  - 非安全请求/WS 的 `Origin` 若缺失直接放行；存在时要求 `Origin.host == Host`，除非在 `--trusted-origins`。
  - 平台网关现有的 “验证浏览器 app origin → 重写 upstream Host/Origin/Sec-Fetch-Site” 模式同样适用；网关到 code-server 时 Host/Origin 都是 `http://127.0.0.1:<port>`，应通过。不要用 `*`。
- CSP（Observed，认证后的 workbench 响应）：
  - 返回类似：
    `default-src 'self'; img-src 'self' https: data: blob:; media-src 'self'; script-src 'self' 'unsafe-eval' blob: 'nonce-...' ...; child-src 'self'; frame-src 'self' https://*.vscode-cdn.net data:; worker-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss: https:; font-src 'self' blob:; manifest-src 'self';`
  - **没有 `frame-ancestors`**。平台可以保留该 CSP，并由网关追加/合并 `frame-ancestors <pwa.origin>`（不能把整个 CSP 替换成只含 frame-ancestors；需要明确的 CSP 合并策略，写入实现验收）。
  - `worker-src 'self' blob:` 支持 Service Worker/worker；PWA 父页的 `frame-src` 必须包含 code-server 的 app origin。
- `/healthz` 在认证关闭/开启都公开；不要用 `/` 做未认证 liveness（password 模式返回登录页 200，`none` 模式返回 302）。

### 2.4 Service Worker、静态资源与 iframe（Observed）

- code-server 在 `/_static/out/browser/serviceWorker.js` 提供 Service Worker，并带 `Service-Worker-Allowed: /`；注册 scope 为 app origin 根 `/`。这要求：
  - 应用必须位于独立 origin 根路径，且该 origin 不承载第二个应用。
  - 浏览器必须通过**可信 HTTPS**访问；Service Worker 只允许 secure context。
- POC 浏览器测试：
  - 直接 `http://127.0.0.1:18448`（Chrome 认为 localhost/127.0.0.1 是 secure context）：workbench 加载；**Service Worker 状态 activated**，scope `http://127.0.0.1:18448/`。
  - 在 `http://127.0.0.1:18450/parent.html` 的跨 origin iframe 中，`sandbox="allow-scripts allow-same-origin allow-forms allow-downloads"`、iframe 指向 `http://127.0.0.1:18448/`：workbench 加载，**Service Worker 仍 activated**；web worker extension host iframe 也加载。
  - 通过自签 TLS 反代 `https://localhost:18449`：workbench 加载，但 Service Worker 注册因**证书错误**失败（`Playwright ignoreHTTPSErrors` 不覆盖 SW 的脚本抓取）。生产必须使用受信任的 Tailscale 证书；不能用“自签证书 + ignoreHTTPS”验收 SW。
- `Service Worker` 只用 `allow-same-origin` 才能注册；平台 iframe sandbox 需要保留 `allow-same-origin`，但 app origin 与 PWA 不同源，不会给 code-server 访问 PWA 的 IndexedDB/localStorage/设备密钥。`allow-same-origin` 的 sandbox 警告仍存在，安全边界依赖独立 origin + 网关。
- `/proxy/:port` 与 `/absproxy/:port`（Source/Observed）可绕过平台去代理任意 loopback 端口；**必须带 `--disable-proxy`**，网关也不应为平台 code-server 开放这两个路径（网关只转发到注册的 upstream，不转发到 code-server 自己代理的端口）。

### 2.5 首屏、资源与移动端（Observed，本地 headless Chromium）

| 指标 | POC 观测 |
|---|---|
| 版本 | code-server 4.151.0 / Code 1.151.0 / bundled Node 24.22.3 |
| 直接 localhost 首次 workbench | 约 1.16 s（`--auth none`、无缓存、默认内置扩展） |
| 请求/传输量（首次） | 约 **25 请求 / 8.59 MB**（`request.sizes()` 总计；含请求/响应头） |
| 基础资源条目 | 20 个 resource entries；默认扩展 host 启动 |
| 手机视口（412×915，isMobile/hasTouch） | workbench 加载，约 1.10 s；未测软键盘/IME/手势 |
| 进程树内存 | 合计约 **1.1 GB RSS**：主 server ~334 MB、extensionHost ~154+154 MB、agentHost ~170 MB、Copilot runtime ~83 MB、fileWatcher ~67 MB、launcher ~80 MB |
| 默认扩展/Agent | extension host、agent host、Copilot runtime 启动；extensions-dir 空也有内置扩展 |
| POC 自签 TLS 反代 | workbench 加载；SW 注册失败（证书不受信） |
| POC iframe（上述 sandbox） | workbench + SW activated |
| 与 DSH 对比 | DSH 首开 ~5.4 MB、~300 MB RSS；code-server 更重（~8.6 MB / ~1.1 GB） |

- 对比 DSH：DSH 的核心是 Web UI + 动态插件 bundle；code-server 是完整 VS Code server/workbench，进程树会启动 extension host/agent host/Copilot 等，内存和首屏都明显更高。官方 requirements 为至少 1 GB RAM / 2 CPU / WebSocket，与观测一致。
- 移动端：workbench 在手机视口能加载，但这是桌面 IDE UI；触控、软键盘/IME、右键/悬停菜单、拖拽、全屏、复制粘贴、终端输入需要真机测试。首切片不在手机端承诺“原生编辑器体验”。
- 首次加载 8.59 MB 与 DSH 的 5.4 MB 一样受低带宽影响；code-server 也依赖浏览器缓存，后续可以测缓存/预加载，但首开不是低带宽场景。

### 2.6 Extensions / 市场 / 许可观察

- `extensions-dir` 是平台隔离目录；启动时 extension host 会加载内置扩展并初始化扩展目录。
- code-server 允许安装 VS Code 扩展；扩展在 extension host（Node）中运行，拥有服务用户权限；扩展可执行代码、访问 workspace/宿主进程、网络。没有 OS 沙箱。
- code-server 本体 MIT；standalone 包含 `ThirdPartyNotices.txt` 与 VS Code/第三方内容；VS Code Marketplace 的使用/再分发条款、扩展许可证和 marketplace 可用性需单独审查。不要把“可安装扩展”理解为“所有扩展可在平台分发/自动安装”。
- 首切片不做扩展市场集成；只支持用户通过 code-server 自身 UI/CLI 安装（若启用），并在 UI/文档明确扩展执行代码的风险。`--disable-proxy` 与独立 `extensions-dir` 是基线；是否禁用扩展安装/市场留作部署策略。

## 3. 集成方案比较

| 方案 | 说明 | 优点 | 问题/风险 | 结论 |
|---|---|---|---|---|
| **A. 独立 app origin + 回环网关（推荐）** | 每个应用独立 hostname/端口，应用在 origin 根；网关持平台 session；code-server `--auth none` 只 loopback | 复用 DSH 网关/平台认证/bootstrap；SW scope 正确；no raw port | 需要多应用/每 app origin；`--auth none` 依赖 loopback + `--disable-proxy`；必须可信 HTTPS | **首切片采用 A（与 C 组合）** |
| **B. attach 现有 code-server** | 连接本机已有 code-server | 可复用已有 IDE/进程；类似 DSH attach | 没有 DSH 的签名 secret/mint API；password attach 要搬 password/hash；无法保证对方 `--disable-proxy`/loopback/auth none；既有实例可能暴露 `/proxy`；不解决 SW/HTTPS | 首切片不做；后续只考虑 `--auth none` + 明确 loopback + `--disable-proxy` 的受管 attach |
| **C. 反代 + `--auth none` + 平台 gate** | 平台代替 code-server 做网络认证 | 最简单；不需要 code-server 登录/密码 | 不是独立安全机制；必须 loopback、`--disable-proxy`、独立 origin；SW/HTTPS 要求仍在 | **作为 A 的认证实现**，不是单独替代 origin 的方案 |
| **D. 原生 WebView** | Android 原生壳用 WebView + 独立数据目录 | 可以独立 cookie/storage/SW 隔离；接近 App | 需原生壳/Keystore/导航白名单；仍是 code-server 重 UI；只在 Android；不属于 PWA 首切片 | 后续 P2/原生壳评估 |

### 3.1 为什么不是 path-based

- code-server 的 Service Worker 注册 scope 是 `/`，服务器用 `Service-Worker-Allowed: /` 允许根 scope；在 `/apps/code-server` 前缀下会与根 scope、绝对路径、相对重定向耦合。
- `--abs-proxy-base-path` 只覆盖一部分；code-server 的 `--proxy-domain`/`--trusted-origins`、cookie Path、workbench 的绝对 URL、扩展 webview worker 等都需要联合验证。
- 同源/共享 origin 还会带来 cookie/Service Worker/localStorage 冲突，code-server 的 SW 可能拦截平台路径；反过来平台 CSP/资源也会干扰。
- **结论：每个 code-server 实例独占一个 origin 根路径；不使用 DSH 的 `:8443` 或 PWA 的 `:443`；不把 DSH 和 code-server 放在同一 origin 的不同路径。**

### 3.2 每应用独立 origin 与多应用注册表

当前 `internal/webapp`（Wave 3/3b）：

- `Options` 只有 `DSH Upstream`、单 `PWAOrigin`/`Origin`/`Listen`，`List()` 固定返回 `AppIDDSH`；`Open()` 固定接受 `dsh`；一个网关 listener 根应用。
- `webapps-plugin.md` A1 把 DSH 迁为 managed builtin，但仍只允许一个根 app；code-server 不在 A1。

code-server 需要的下一个泛化（建议命名为 A2）：

- `webapp.Service` 成为真正的应用注册表：`AppID`、`Name`、`PluginID`、`Origin`、`Listen`、`UpstreamURL`、`State`；每个 app 有独立网关 listener/origin，或一个共享 listener 按 Host/app 路由；**首切片推荐每 app 一个 listener**，因为 SW scope/端口/cookie/配置都简单，Tailscale Serve 也按端口映射。
- `webapp.v1` 协议字段不变；`list` 返回多个 app；`open {appId}` 返回该 app 的 `origin/bootstrapPath/appPath`；`renew/close` 按 view。PWA `webapp` Renderer 已按 appId 工作，不需要协议改动。
- `host.webapp.register/unregister`（A1 已设计）增加 `origin`/`listen` 或由 platformd 在配置中绑定 app 的 origin；上游 URL 仍是 loopback。插件不能任意选公网 origin；origin/listen 只来自本机配置/平台分配（或严格 loopback/TLS 来源），不能让插件参数直接造出任意 origin。
- `httpapi` `FrameSources` 从单个 app origin 变为所有已配置 app origin 列表；PWA CSP `frame-src` 必须精确列出每个 app origin；不改变 `script-src`/`connect-src`。
- `webapp.v1/list` 在无 app 时返回 `[]`；客户端 chooser 已能显示多 app（当前 DSH 单 app UI 是渲染限制，不是协议限制）；需要客户端 E2E 覆盖“多 app 选择/只开 code-server”。
- 迁移：保留 `[webapps] origin/listen` 作为 DSH legacy 配置；code-server 先使用自己的 `[code-server] origin/listen`。最终应把每个 app 的 origin/listen 统一进 per-app config（与 `webapps-plugin.md` 协调），不要长期保留两套语义。

### 3.3 配置提案（首切片）

在 A1/A2 落地时，建议保留现有 DSH 配置并新增：

```toml
[webapps]
enabled = true

# 现有 DSH 配置保持（Wave 3/3b）；原 [webapps] origin/listen 仍只代表 DSH，
# 直到多应用配置统一。
origin = "https://<node>.<tailnet>.ts.net:8443"
listen = "127.0.0.1:8790"

[code-server]
enabled = false
origin = "https://<node>.<tailnet>.ts.net:8444"
listen = "127.0.0.1:8791"
command = "code-server"             # 绝对路径或 PATH；建议绝对路径/standalone
user_data_dir = ""                  # 空 = <stateDir>/code-server/user-data
extensions_dir = ""                 # 空 = <stateDir>/code-server/extensions
workspace = ""                      # 空 = 平台默认 workspace root；否则绝对目录
auth = "none"                       # 首切片只支持 none
# attach = "http://127.0.0.1:8080"  # 后续；仅 auth=none + loopback + disable-proxy
```

- 表格是否最终使用 `[code-server]` 或 `[webapps.code-server]`，需与 A1/A2 的配置统一方案定稿；**硬约束**是：每 app 唯一 origin/listen、与 DSH/PWA 不同 origin、code-server 位于其 origin 根。
- 校验建议：
  - `code-server.enabled=true` 要求 `webapps.enabled=true`；与 DSH 的 `origin`/PWA `origin` 都不同；同 hostname、不同端口（同站不同源；Tailscale 同证书；`platform_webapp` SameSite=Strict 可发送）；没有路径/userinfo/query/fragment。
  - `listen` 为 loopback `host:port`，与主 listener、DSH listener、其他 app listener 不冲突。
  - `command` 非空，绝对路径或裸 PATH 名；不含 shell 元字符；首切片 standalone 目录/自带 Node 24 推荐用绝对路径。
  - `workspace` 非空时必须是现有绝对目录（或现有 `.code-workspace` 文件，后续）；默认使用平台默认 workspace root；不能为空且无工作区时启动失败/unavailable。
  - `user_data_dir`/`extensions_dir` 为空用 stateDir 下默认；非空必须绝对路径；创建为 0700；不要与既有 `~/.local/share/code-server` 混用。
  - `auth` 首切片只允许 `none`；`attach` 未来只允许 loopback `http://`，且要求既有实例 `--auth none`、`--disable-proxy`（平台无法验证时文档要求，运行期探测/拒绝）。
  - 配置只接受文档键；`platform setup` 保留新字段；修改需重启 platformd。
  - 不接受的额外运行配置由 adapter 固定 flags；不把任意用户参数透传给 code-server。
- 资源/生命周期：code-server 首切片默认不自动重启；启动失败/健康失败则 unregister app，不宣告该 app；DSH 可继续可用。恢复靠重启 plugin/平台。 
- `--healthz` 必须等 `status=="alive"`；启动时超时/失败清理进程组。 
- `--idle-timeout-seconds` 首切片不设置（默认不会因 idle 退出）；`--reconnection-grace-time` 维持默认 3h；不要因为平台关闭 View 就杀 code-server（与 DSH 一样：View 关闭只关闭平台 view/session；app 生命周期由平台/插件决定）。

## 4. 进程/适配器设计（首切片）

### 4.1 插件 vs 内置 adapter

- 推荐 **受管内置插件 `platform-code-server`**（与 `webapps-plugin.md` A1 的 managed builtin 模型一致）：
  - `pluginId:"code-server"`、`appId:"code-server"`，能力 `webapp.runtime.v1`；
  - `Init` 后启动/监管 code-server（launch）并通过 `host.webapp.register` 注册 loopback upstream；`Shutdown`/`down` 时 unregister 并终止进程组；
  - 插件版本随平台发布；不可从市场安装/更新/回滚；插件中心可启用/禁用；`RestartPolicy:"never"`；
  - 插件失败不阻断 DSH/pty/fs。
- 若 A1 尚未落地，**不要**把 code-server 长期做 platformd 内置 adapter；最多做内部 POC 开关，且明确不是发布形态。原因是 DSH 已经证明：内置 adapter 不在插件中心、生命周期旁路、后续需要迁移；code-server 更应直接复用 A1 的 managed builtin 轨道。
- 插件内部不需要额外的认证代理（`--auth none` 无 cookie），只需一个 loopback upstream URL；平台网关负责浏览器认证。若未来需要 password/attach 或外部插件，可在插件内加 loopback auth proxy（参考 DSH 插件代理），但首切片不做。

### 4.2 Launch 细节

1. 选择/分配一个 loopback 空闲端口；不要用 `--port 0`（code-server CLI 无像 DSH 那样的 launch URL 行，需确认端口；首切片建议平台预分配并处理竞争）。
2. 以隔离 env 启动：至少 `HOME`、`PATH`、`TZ`、`LANG`，不继承用户 `PASSWORD`/`HASHED_PASSWORD`/GitHub token/SSH agent/其他 secrets；`--auth none` 不需要密码。是否设置 `CODE_SERVER_CONFIG` 到隔离 config，避免读取个人 `~/.config/code-server/config.yaml`；建议设置并记录（POC 也使用隔离 `--config`）。
3. 运行 args 固定：
   `--bind-addr 127.0.0.1:<port> --auth none --disable-telemetry --disable-update-check --disable-proxy --user-data-dir <...> --extensions-dir <...> <workspace>`
   - 不加 `--abs-proxy-base-path`（独立 origin 根）。
   - 不加 `--trusted-origins`；网关重写 Host/Origin。
   - 不加 `--cert`/`--cert-key`（TLS 在平台/Tailscale）。
   - `--disable-workspace-trust` 首切片可选：不设时 POC 出现 Restricted Mode；启用会减少信任提示但降低安全层级，需产品决定；默认建议保留信任提示。
4. 等待 `/healthz` 返回 `status=="alive"`，并验证 `/` 返回 workbench（`--auth none`）；记录启动耗时（POC 约 1.1s 到 workbench，但 server 首次心跳需要几秒）。
5. 注册 app 后 `webapp.v1` 才宣告；注册参数只含 appId/name/upstream loopback；不暴露 workspace 绝对路径、端口、配置路径到远程 `webapp.v1`/admin 投影。
6. 运行期健康检查：`/healthz` 5s/10s 级；连续失败或进程退出 → unregister app、撤销所有平台 view/session、关闭 upstream WS；**不杀/不重启 code-server？** 若进程退出则清理进程组；若健康失败但进程仍在，按启动策略决定是否停止（建议标记不可用并停止，避免僵死）。 
7. Stop：先 unregister/拒绝新请求，再向**进程组** SIGTERM→SIGKILL；extension host/fileWatcher/agentHost/Copilot 子进程必须回收；等待并检查无残留。不得留下孤儿（POC 观察到杀主进程后 fileWatcher 残留，必须在实现/测试中覆盖）。
8. 不自动重启首切片；重启由插件 enable 或 platformd 重启。 

### 4.3 Workspace / 会话映射

- `--user-data-dir`：code-server/VS Code 用户状态（设置、最近打开、UI、扩展状态）；平台隔离目录，跨重启保留；不存平台 layout/token。
- `--extensions-dir`：扩展安装目录；与用户个人 `~/.local/share/code-server` 隔离；扩展仍可访问宿主/网络。
- `workspace`：首切片一个目录（或 `.code-workspace`），默认平台默认 workspace root；平台所有已配对设备共享这一个 IDE 服务器/状态。多 workspace 映射、每 workspace 独立 code-server、每设备 scopes 留后续。
- 任务连续性：code-server 的 open files/workspace 状态、扩展配置、terminal 历史（VS Code 的恢复）依赖 user-data-dir；**运行中的 terminal/extension/agent 进程在平台/code-server 重启时会结束**，不像 DSH attach 那样共享已有 agent tasks。首切片不声称“DSH 式任务续接”；若需要保留运行中的 code-server 进程，需后续 attach（见 §5）并接受其认证/安全限制。

## 5. Attach 现有 code-server 的评估

- **没有 DSH 等价的签名 cookie 机制**：
  - Source 观察：password cookie 名 `code-server-session`；值=password 的 argon2 hash（或 legacy hash）；没有独立 signing secret；`authenticated` 直接比较 cookie 值/argon2。
  - 登录接口有 rate limiter；没有发现可安全读取的“browser-session signing secret”；`--auth none` 无 cookie。
- 可行但只作为后续的 attach 形态：
  1. 既有 code-server 以 loopback + `--auth none` + `--disable-proxy` 运行：平台直接代理，无认证；需验证端口/监听范围，且任何同 UID 进程可访问；平台无法保证对方未暴露 `/proxy`。
  2. 既有 password 实例：平台需要读取 password/hashed-password（配置文件/env）并构造/注入 `code-server-session` cookie；这是搬运凭据、依赖 code-server 实现细节，且登录/CSRF、cookie Path、rate limiter 需处理。**不推荐首切片**。
- 若未来做 attach，建议：
  - 仅支持 `--auth none` + 明确 loopback + `--disable-proxy` 的实例；
  - 不给 password 实例提供“凭据读取”接口，除非用户明确配置 password/hashed-password 并接受其风险；
  - 平台仍只通过网关暴露，不暴露 code-server 端口；
  - 明确 code-server 进程归用户所有，平台不杀；DSH attach 的 `secret_file` 模式不可复制。
- 由于 code-server 的工作区/IDE 状态主要在 `--user-data-dir`，**launch 模式使用持久隔离 user-data-dir 已能保留打开状态/设置**；需要保留正在运行的 terminal/extension/agent 进程时才需要 attach。

## 6. PWA / Webapp 协议与客户端

- 无需新增 `webapp.v1` op 或改变字段；需要泛化服务端 list/open 多 app 与每 app origin：
  - `list` 返回 `dsh` 与 `code-server`（仅 ready 的 app；不可用 app 处理与 A2 设计一致）。
  - `open {appId:"code-server"}` 返回其自己的 `origin`（例如 `https://host:8444`）、`bootstrapPath`/`appPath`（根 `/`）、`audience`、短时 token。
  - PWA Renderer 的 appId/instanceId、layout 只存 `code-server`；不存 origin/token/viewId；现有 chooser/多 app UI 需要显示名称/状态。
- `httpapi.FrameSources` 改为所有 app origin 列表（DSH `:8443`、code-server `:8444`），PWA CSP 的 `frame-src` 精确放行；其他 CSP 指令不变。
- Bootstrap/iframe：
  - 平台 bootstrap 页仍在 app origin；code-server 的服务端路由 `/__platform/*` 不能与 code-server 冲突（当前应用根；代码服务没有平台保留路径；需在网关先处理平台路径）。
  - iframe sandbox 使用 DSH 相同的 `allow-scripts allow-same-origin allow-forms allow-downloads` 在 POC 中可用；如真实工作台需要弹窗/模态/剪贴板/全屏，按最小集合逐项加，不默认加 `allow-top-navigation`。
  - `allow-same-origin` 是 code-server Service Worker/存储/worker 所必需；app origin 独立，PWA 凭据仍在 PWA origin。
  - code-server CSP 没有 `frame-ancestors`；网关应保留其 CSP 并安全地追加 `frame-ancestors <pwa.origin>`（合并策略需测试，不可整段替换 code-server CSP）。PWA `frame-src` 精确允许 app origin；code-server 自身 CSP 的 `frame-src` 允许其 webview CDN/自身，不影响父页。
  - Service Worker scope `/`：应用必须根路径；若平台 app origin 同时承载另一个 app，SW 会冲突；首切片一 origin 一 app。
- 平台网关（复用 DSH 泛化后）：
  - 保留 `platform_webapp` cookie/bootstrap/session/CSRF/Origin；剥离浏览器 `Cookie`/`Authorization`/转发头；重写 Host/Origin/Sec-Fetch-Site 到 loopback upstream；剥离 upstream `Set-Cookie`/CORS（`auth none` 无 code-server cookie；password 未来另行处理）；HTTP+WebSocket。
  - 不注入 DSH cookie；不暴露 raw port；不代理 `/proxy/:port`/`/absproxy/:port`（由 `--disable-proxy` + 网关白名单/上游路径策略双重保障）。
  - `/healthz` 是 loopback 健康端点，不应暴露在 app origin 公开路由之外？它本身无认证；通过 app origin 会经平台会话；不过度暴露即可。平台健康检查直接 loopback。
- 现有 DSH 流程回归：DSH launch/attach、`webapp.v1`、bootstrap、iframe、PWA 入口全部保持。

## 7. 安全与许可边界

- code-server/VS Code 与 platformd **同 UID**，无 OS 沙箱；内置 terminal、task、extension host、Copilot/agent host 可访问服务用户可访问的文件/shell/网络。平台 `fs`/`pty` workspace scopes 对 code-server **不是强制隔离**；首切片一个 workspace 只是默认打开目录，用户仍可通过终端/扩展访问其他路径。
- 扩展可以执行任意 Node 代码；扩展市场/第三方扩展是供应链风险。只有受信任部署才启用 code-server；不要在公共/多用户主机开放。
- `--auth none` 只能用于 loopback；平台网关是唯一入口；必须 `--disable-proxy`；不得使用 `--trusted-origins *`；不得把 code-server 绑定到 `0.0.0.0`、Tailscale 接口、LAN 或公网；不得用 Funnel/明文回退。
- 平台 `platform_webapp` 会话是唯一浏览器凭据；code-server 页面不能拿到 PWA 的 IndexedDB/设备密钥/WSS token；独立 origin + iframe sandbox 是边界；禁止同源嵌入。
- 不允许 code-server 读取平台凭据；插件 launch 只给最小 env；不给 `PASSWORD`/`HASHED_PASSWORD`/GitHub token/SSH agent；`--auth none` 不需要这些。profile 的 `--config` 建议用隔离路径，避免读取个人 code-server 配置。
- `--disable-telemetry`、`--disable-update-check` 首切片默认；不把 code-server 的更新通道作为平台自动更新；手动升级需重验版本/flag/SW。
- 资源：每实例约 1.1 GB RSS、8.6 MB 首屏，必须作为“重应用”展示/监控；低带宽下首开不适合；不要在低内存主机默认启用。
- License：code-server MIT；standalone 的 Code/第三方 notices、VS Code Marketplace/扩展条款需在产品分发前审查；不集成/自动分发 Microsoft Marketplace 扩展。
- Service Worker 依赖可信 HTTPS；自签证书不会通过 SW 注册；生产使用 Tailscale 证书并做真实浏览器验收。

## 8. 测试与验收

### 8.1 单元/集成

- config：`[code-server]` 校验、默认目录、origin/listen 冲突、workspace 存在、`auth` 仅 none、attach 后续约束、setup roundtrip、未知键拒绝。
- adapter：固定 args（`--auth none --disable-proxy --disable-telemetry --disable-update-check --bind-addr loopback`、user-data/extensions/workspace）；不放密码/secret；`/healthz` 需 `status=="alive"`；启动超时/健康失败清理；进程组 Stop 无残留（extensionHost/fileWatcher/agentHost/Copilot）；不自动重启。
- webapp registry/gateway（A2）：多 app、每 app origin/listen、`list/open` 按 appId、`platform_webapp` session/CSRF/Origin/HTTP+WS、剥离/改写头、无 DSH cookie 注入、`/proxy` 不暴露；卸载 app 撤销 view。
- PWA：`frame-src` 包含 DSH+code-server 两个 app origin；`webapp` Renderer 打开 code-server app、错误/unavailable、关闭 close、重连；layout 只存 appId；不泄露 token/cookie。
- CSP：保留 code-server CSP 并追加 `frame-ancestors`；PWA 其他 CSP 回归。
- service worker：真实可信 HTTPS/cert（直接 localhost 仅开发验证）；无效/自签证书下应显式失败/提示，不当作成功。
- 安全：不会通过 app origin 访问 code-server `/proxy/:port`；未认证请求被平台网关 401；raw loopback 端口未暴露到 LAN；无 orphan；日志无凭据。

### 8.2 真实浏览器/E2E

- 启动真实 standalone code-server（launch 模式）；通过平台 app origin 打开 code-server；workbench 可见；ite 文件树/打开文件/编辑保存/terminal websocket；Service Worker activated；iframe sandbox 与 CSP 生效。
- 关闭 View 调 `webapp.v1/close`；平台重启后 app 状态/工作区恢复；插件禁用后 app 消失且进程组清理；不遗留 fileWatcher/extensionHost。
- DSH 与 code-server 同时可用：两个 app origin、两个端口、PWA chooser、全局 frame-src 均正确；DSH attach 不受影响。
- 记录首次加载字节/请求、workbench 可交互时间、进程树 RSS、空闲 WS/HTTP；与 DSH 基线对比。
- 手机视口/触控/软键盘/IME/剪贴板/下载上传/后台恢复需真机手测；POC 只验证 headless 手机视口能加载 workbench，不代表可用的移动 IDE。

### 8.3 非目标（首切片）

- 不接外部 code-server 插件包/市场安装/更新/回滚；不做 password 登录/attach password 实例；不做多 workspace/多实例/每设备 scopes；不做扩展市场自动安装/分发；不做原生 WebView/Keystore（后续 P2）；不做远程主机 code-server（只 loopback attach 以后评估）；不做 DSH Remote/DSH 语义客户端；不做 OS 沙箱/独立 UID。

## 9. 实施顺序建议

1. **先完成 A1/A2 泛化**：`webapps-plugin.md` 的 registry/managed builtin；再扩展多 app + 每 app origin/listen；`webapp.v1` list/open 多应用；PWA `frame-src` 多 origin。不要在 DSH 单 origin/根应用限制存在时塞入 code-server。
2. **实现 `platform-code-server` 受管内置插件**（launch）：配置、隔离 dirs/workspace、固定 flags、`/healthz` alive、进程组生命周期、`host.webapp.register`；不接 password/attach。
3. **网关/客户端接线**：每 app listener/upstream、平台 session、Host/Origin rewrite、CSP 合并；PWA app chooser 显示 code-server；DSH 回归。
4. **真实 E2E + 性能测量**：启动真实 code-server，验证 workbench/SW/WS/iframe、关闭/禁用清理、无 orphan、内存/流量；补手机真机测试。
5. **后续评估**：`--auth none` attach、可选 password（需凭据策略）、`--enable-remote-storage`、多 workspace、原生 WebView（D）、扩展/市场策略；如需要低带宽/语义客户端，另立 DSH Remote/代码语义项目，不要用 Web UI 代理冒充。

## 10. 开放问题

1. 配置最终统一为 `[webapps.code-server]` 还是 `[code-server]`；需与 `webapps-plugin.md` 的 A1/A2 定稿对齐。
2. 平台工作区与 code-server 的映射：默认单 workspace 是否足够；是否需要生成 multi-root `.code-workspace`/per-workspace 实例；workspace 变更的重新加载策略。
3. code-server 的 extension host/agent host/Copilot 默认启动是否可关闭以降低 1.1GB RSS；`--disable-proxy` 是否会破坏用户预期的 port forwarding；是否允许用户在 code-server 内安装扩展。
4. iframe sandbox 的最小 `allow` 集合（弹窗、模态、剪贴板、下载、全屏）与真实移动端键盘/IME；是否最终改用原生 WebView（D）。
5. 是否值得支持 attach 现有 `--auth none`/password code-server；如何安全地验证 `--disable-proxy`/loopback；是否把凭据读取/注入纳入平台信任模型。
6. Service Worker 在多 app origin/平台 cookie 下的缓存/更新/清理语义；Tailscale Serve 多端口证书与浏览器 SW 的真实验收。
7. 低带宽/移动端：8.6 MB 首屏与 1.1GB 内存是否可接受；是否需要预加载/缓存/远程存储或原生语义客户端。

## 11. POC 附录（不作为生产代码）

- workspace 产物：`.cache/code-server-poc/`（standalone tarball 213.5 MiB、解压目录、npm 缓存尝试、POC 配置/数据），未提交；`.cache` 被忽略。
- POC 命令、版本、SHA-256、健康/根/iframe/SW 观测见 §2。POC 期间在 `~/.config/code-server/`、`~/.local/share/code-server/`、`~/.vscode-oss-shared/` 生成过默认配置/日志/共享存储副作用；本次已清理；平台实现应始终使用隔离 `--config`，不读取个人配置。
- 未做：真实 password 登录运行、受信任 HTTPS 下 Service Worker（自签失败，直接用 localhost/iframe localhost 验证）、扩展安装/市场、真实平板触控/IME、长时稳定性/网络抖动、真实平台网关链路（当前只验证 code-server 自身 + iframe/TLS 反代）。
