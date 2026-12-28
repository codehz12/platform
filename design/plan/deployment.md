# 部署与运维（P0）

| 项目 | 内容 |
|---|---|
| 状态 | 初稿；已按主会话裁决（2026-12-18）对齐，见 [实现计划 README](README.md) |
| 日期 | 2026-12-18 |
| 范围 | P0 单用户 Ubuntu 部署：Tailscale HTTPS 入口、systemd、安装布局、配对、配置、升级/回滚/备份/诊断与部署验收 |
| 权威来源 | [顶层架构](../README.md)、[决策 0001](../decisions/0001-p0-baseline.md)、[决策 0002](../decisions/0002-pwa-tls-trust.md)、[网络](../security/network.md)、[服务端存储](../server/storage.md) |
| 依赖 | [服务端设计](../server/README.md)、[安全设计](../security/README.md)、[客户端 PWA](../client/pwa.md)、[协议默认值](../protocol/README.md) |

本页只写**怎么装、怎么跑、怎么运维和部署后怎么验**。协议字段、能力操作与完整测试矩阵不在本页。二进制名、端点、配置键与 CLI 管理通道已由主会话裁决（见 [实现计划 README](README.md)）；systemd 形态、安装目录与环境变量名等属于部署建议或实现期验证，文内分别标注。不修改其他设计文档。

## 1. 部署目标与拓扑

- **单用户、单 Session、单工作区**；Ubuntu 主机与用户即管理员信任根，P0 不做多用户/多租户部署。
- 唯一外部入口是 **Tailscale HTTPS**：Tailscale 为 `<node>.<tailnet>.ts.net` 取得受信任证书并终止 TLS，再把 HTTP/WSS 反代到只监听回环的平台服务。
- PWA 静态资源、配对/认证端点和 WSS **在浏览器看来同源**（同一个 `https://…ts.net`）；平台自己的设备密钥与 token 认证照常执行。
- P0 **不做**本地 CA、自签名证书例外、自有中继、公网端口转发或 Tailscale Funnel。

```text
Android PWA（tailnet 内）
  │ HTTPS + WSS，同源：https://<node>.<tailnet>.ts.net
  ▼
Tailscale Serve（TLS 终止 + 本机反代）
  │ 仅转发到回环
  ▼
平台服务 127.0.0.1:<port>
  ├─ PWA 静态资源
  ├─ POST /api/pair、/api/auth/challenge、/api/auth/token
  └─ WSS 会话协议（hello/welcome、请求、流）
```

**硬约束（启动/部署检查）**

- 平台只允许绑定 `127.0.0.1`；不得绑定 `0.0.0.0`、`::`、局域网 IP 或公网 IP。绑定失败或配置越界应明确报错退出，**不得退回公网监听，也不得退回明文 HTTP**。
- 不得使用自签名证书 + 浏览器例外、明文 WS、公开端口转发/UPnP/NAT-PMP/反向隧道；PWA 不做证书固定。
- 若目标环境无法使用 Tailscale HTTPS，应停下来重新评估入口方案，而不是临时改成本地 CA 或自签证书（见 [0002](../decisions/0002-pwa-tls-trust.md)）。
- Tailscale 只是传输/网络层；tailnet 身份、ACL 不代替平台配对与设备认证（见 [network.md](../security/network.md)）。
- Tailscale Serve 反代必须保留 `Host`、`Origin` 与 WebSocket Upgrade；服务端只校验配置的 PWA 源，不接受任意来源。
- **固定入口主机名**：设备私钥与 `deviceId` 存在该 HTTPS 源的 IndexedDB 中；`*.ts.net` 主机名（源）变化后旧密钥不可读，必须撤销旧设备并用新源重新配对。P0 部署期间不要切换到 IP、备用域名或其他入口。
- 主机防火墙保持默认拒绝入站；SSH/管理访问由主机自行保护。平台不提供远程 Linux 登录，也不提供远程设备管理网页。

## 2. 构建与产物、目录布局

| 产物 | 内容 |
|---|---|
| 服务端内核 `platformd` | Go 单二进制：连接/认证端点、内核、流管理器、插件宿主、状态存储、静态 PWA 服务 |
| 首方插件 `platform-pty`、`platform-fs` | Go 二进制，由内核作为子进程启动和监管；**不是独立 systemd 服务**，不监听网络端口 |
| PWA 静态包 | TypeScript + xterm.js 构建产物：`index.html`、哈希化静态资源、web manifest；可选最小 Service Worker；由平台在 `/` 提供 |
| 管理 CLI `platform` | `pair`/`devices`/`status` 等管理命令；只在本机/SSH 使用 |

- 源码目录与二进制同名（建议已被采纳）：`cmd/platformd`、`cmd/platform`、`cmd/platform-pty`、`cmd/platform-fs`；发布产物放进同一个版本集。
- P0 **无容器、无第三方插件安装器/市场/热更新**；内核/插件/PWA 以**同一个发布版本集**一起替换，版本/内容哈希记录在发布目录的 `VERSION` 中。
- 两个插件随发布集内置、由内核按内置配置启动；不安装、不下载、不从网络取插件包（见 [plugins/package.md](../plugins/package.md)）。
- 建议目录布局（用户级为主；目录名可调，状态/运行目录必须符合 [server/storage.md](../server/storage.md)）：

```text
~/.config/platform/config.toml                     # 部署配置（建议 0600）
~/.local/lib/platform/releases/<version>/          # 发布集：bin/ + web/ + VERSION
~/.local/lib/platform/current -> releases/<version>
~/.local/bin/platform                              # 管理 CLI 符号链接
~/.local/state/platform/                           # <stateDir>，0700
├─ state.json                                      # 默认 Session 元数据
├─ devices.json                                    # 设备记录（含已撤销的 revokedAtMs）
└─ plugins/<pluginId>/                             # 插件临时目录，启动前清空
$XDG_RUNTIME_DIR/platform/                         # 运行目录，0700，不持久
├─ lock                                            # 单实例排他锁
├─ plugins/<pluginId>.sock                         # 插件本地 RPC，0600
└─ admin.sock                                      # CLI↔内核管理 RPC，0600、同 UID
```

- 系统级部署可改为 `/opt/platform/releases/<version>`、`/etc/platform/config.toml`、`/var/lib/platform`、`/run/platform`；语义和权限要求相同。日志**不落独立日志文件**，统一进 journald。
- `stateDir`、插件目录、socket 只允许服务用户访问；`state.json`/`devices.json` 原子写（见 [storage.md](../server/storage.md)）。工作区文件不复制，备份由用户负责。CLI 只经 `admin.sock` 管理，不直接读写状态文件。

## 3. 系统服务（systemd）

**建议采用用户级服务**：平台与工作区、PTY 以同一用户身份运行，最贴合 P0 单用户模型，无需 root，也避免“把终端 shell 跑成 root”。用 `loginctl enable-linger "$USER"` 让用户服务在未登录时也能保持运行（该命令在主机上执行，可能需要管理员授权）。系统级服务可选，但必须用专用非 root 用户，并单独处理工作区权限、CLI 访问和日志查看。

```ini
# 建议：~/.config/systemd/user/platform.service
[Unit]
Description=Platform P0 server

[Service]
Type=simple
ExecStart=%h/.local/lib/platform/current/bin/platformd --config=%h/.config/platform/config.toml
Restart=on-failure
RestartSec=3
# 资源兜底；数值按实测调整
LimitNOFILE=65536
TasksMax=1024
# 可选：EnvironmentFile=-%h/.config/platform/env

[Install]
WantedBy=default.target
```

- **启停**：`systemctl --user daemon-reload`、`enable --now platform.service`、`restart`、`stop`、`status`；系统级把 `--user` 去掉并改路径。安装/升级用**停服→替换→启动**，不在运行中覆盖二进制。
- **启动顺序**须与内核一致（[kernel.md](../server/kernel.md)）：加载配置并校验 `state.json`/`devices.json` → 首次启动时创建默认 Session → 启动插件宿主并等待握手 → 打开回环监听。服务单元只拉起内核，插件由内核启动；Tailscale 未就绪不阻止内核绑定回环，但远端入口不可用，日志需能看出。
- **关闭**：内核收到 SIGTERM 后停止接受新连接、通知/关闭连接、优雅关闭插件（超时后终止）并清理流/实例；systemd 以 cgroup 回收残留子进程。PTY、实例和流不跨重启保留，Session 元数据保留。
- **单实例**：启动时在运行目录获取排他锁；已有实例则明确报错退出。不得手工删除锁文件来“解决”重复启动，应先停掉旧进程/旧服务。`platformd` 保持前台，由 systemd 监管，不自行 daemonize。
- **配置/环境**：配置路径由 `--config`/`PLATFORM_CONFIG` 指定；环境变量可覆盖单项（见 §5）。配置和环境都不放 token、配对码等秘密（P0 认证材料只在内存）。`pwa.origin` 必须与实际 Tailscale 入口精确一致。
- **管理入口**：`platform pair`、`platform devices list/revoke`、`platform status` 经 `<runtimeDir>/admin.sock`（0600、同 UID、本地 RPC 帧）调用运行中的内核；服务未运行时 CLI 报错，不直接写 `devices.json`；不提供远程 admin API。
- **日志**：内核和插件写到标准错误，由 journald 收集/轮转；`journalctl --user -u platform.service -f` 查看（系统级 `journalctl -u platform.service`）。日志只记录控制平面事件/错误码，不记录 token、配对码、nonce、payload、终端输入、文件内容或完整 URL（见 [audit.md](../security/audit.md)）。
- **资源限制建议**：应用层协议/流上限是主防护，systemd 限制是兜底；`LimitNOFILE=65536`、`TasksMax=1024` 可先采用，必要时再设 `MemoryHigh`。P0 不使用容器，也不默认加 `ProtectSystem=strict`、`PrivateTmp`、`NoNewPrivileges` 等会限制工作区、PTY 或终端内 `sudo` 的加固项（见 [sandbox.md](../security/sandbox.md)）；具体上限由测试校准。

## 4. 首次启动与配对

1. **准备**：以目标用户安装发布集，创建并确认 `workspaceRoot`（必须已存在且该用户可读写），写配置中的 `pwa.origin`。工作区由用户自行创建；已有 Session 的 `workspaceRoot` 缺失时不得悄悄创建空目录替代（见 [session.md](../server/session.md)）。实现期提供可选的交互式 `platform setup` 向导来收集这些值、校验配置并在有用户 systemd 单元时引导启动；它不改变配置语义，也不自动启用 Tailscale Serve/linger。
2. **启动服务**：`systemctl --user enable --now platform.service`，确认日志中状态加载、插件握手成功、仅回环监听。
3. **配置 Tailscale HTTPS**：在 tailnet 管理端启用 MagicDNS 与 HTTPS，执行类似 `tailscale serve --bg http://127.0.0.1:<port>` 的命令（以本机 `tailscale serve --help` 的语法为准），用 `tailscale serve status` 核对反代目标；不手动把证书装进平台，平台不自行监听 TLS。
4. **生成配对码**：`platform pair` 经 `admin.sock` 请求运行中的内核。输出一次性配对码、入口 URL `https://<node>.<tailnet>.ts.net/#pair=<code>` 和终端二维码；默认 5 分钟有效，同一时刻只保留一个活动码，生成新码使旧码失效；服务端只存哈希于内存；含码 URL/二维码只显示在管理员控制台，不得进入日志/分析系统。P0 不生成服务端长期身份密钥，配对输出不含服务端公钥指纹。
5. **PWA 首次打开**：扫码/打开入口后，PWA 先读取 `#pair=<code>` 并用 `history.replaceState` 清除地址栏与历史，再生成设备密钥。浏览器在 WebCrypto 中生成**不可导出**的 ECDSA P-256 设备密钥（存 IndexedDB）；`POST /api/pair` 提交配对码、显示名与 JWK 公钥（不含私钥参数 `d`）；`POST /api/auth/challenge` 取 32 字节 nonce（2 分钟），对 `ASCII("platform-auth-v1")||0x00||nonceBytes` 做 ECDSA P-256/SHA-256 签名（WebCrypto P1363 共 64 字节，base64url 无填充）；`POST /api/auth/token` 换取 token（256 位、1 小时，仅内存）；最后在 WSS `hello` 中携带 `{deviceId, token}` 进入 `welcome`。
6. **设备管理**：`platform devices list` 默认只列活跃设备（可提供含已撤销项选项）；`platform devices revoke <deviceId>` 在记录中写入 `revokedAtMs`（保留记录，不立即删除）、清空该设备 token/挑战并关闭其活跃连接。撤销不可恢复，重新配对会得到新 `deviceId`；其他设备不受影响。
7. **重启与无头恢复**：服务重启后 token/挑战/配对码全部失效，但 `devices.json`（含撤销标记）保留，PWA 用设备私钥重新走挑战→签名→token，**无需重新配对**；已撤销设备不可再认证。若所有设备丢失、浏览器数据被清空或 Tailscale 源主机名变化：只能通过本机/SSH 以服务用户再次 `platform pair`，并先撤销旧设备；没有远程管理网页或“忘记密码解锁”。PWA 浏览器数据丢失视为新设备。

**配对/认证端点（已冻结；语义见 [pairing.md](../security/pairing.md)、[transport.md](../security/transport.md)）**

- `GET /`：同源提供 PWA 静态资源；`WSS /ws`：会话协议。token 不进 URL、日志或页面标题。
- `POST /api/pair`：`{code, name, publicKey}` → `{deviceId}`（一次性、限速、验证 `Origin`、响应 `no-store`）。
- `POST /api/auth/challenge`：`{deviceId}` → `{nonce, expiresAtMs}`（挑战暂定 2 分钟，仅内存）。
- `POST /api/auth/token`：`{deviceId, nonce, signature}` → `{token, expiresAtMs}`（token 暂定 1 小时，仅内存）。
- `WSS /ws`：`hello` 携带 `auth: {deviceId, token}`，成功后返回 `welcome`；`welcome` 前的失败用 WebSocket Close code + 错误码 reason（如 4401 `auth.failed`、4403 `auth.revoked`、4408 `auth.expired`、4429 `auth.rate_limited`、1008 `permission.denied`，完整表见 [协议 §3](../protocol/README.md)）。
- 三个认证端点均为 JSON、`Cache-Control: no-store`、校验 `Origin`；非 2xx 响应体统一为 `{"error":{"code":...,"message":...,"retryable":false,"details":{}}}`。限速以配对码哈希、`deviceId`、全局计数为主，不信任未经校验的转发头；配对码只允许出现在入口 URL 的 fragment `#pair=`。

## 5. 配置项清单（TOML，已与 server-implementation 对齐）

| 配置键 | 默认/建议值 | 说明 |
|---|---|---|
| `listen.addr` | `127.0.0.1` | 只允许回环；非回环值启动失败，不提供公网回退 |
| `listen.port` | `8787`（建议值） | 必须与 Tailscale Serve 目标一致；端口冲突时换端口并同步更新反代 |
| Tailscale Serve 目标 | `http://127.0.0.1:<listen.port>` | 属于部署层 Tailscale 配置，不在平台配置文件内；不指向非回环地址 |
| `pwa.origin` | 无默认，必填 | `https://<node>.<tailnet>.ts.net`，用于 Origin 校验与配对 URL；不得带多余路径/尾斜杠 |
| `web.dir` | `<release>/web` | PWA 静态资源根；由平台服务同源提供 |
| `state.dir` | 用户级 `~/.local/state/platform`；系统级 `/var/lib/platform` | 状态目录；权限 0700，单实例锁覆盖同一目录 |
| `runtime.dir` | 用户级 `$XDG_RUNTIME_DIR/platform`；系统级 `/run/platform` | 插件 socket、锁与管理 socket；不持久 |
| `workspaceRoot` | 首次启动必填；必须已存在 | 仅用于首次创建默认 Session 并写入；之后以 `state.json` 为准，配置或 `state.json` 与现有工作区不一致应报错；P0 不支持运行中更换 |
| `log.level` | `info` | 日志级别；即使 debug 也不得输出 payload/凭据 |
| 插件启动命令/能力映射 | 随发布集内置 | P0 不开放给用户改；内核按内置配置启动并校验握手 |

- **配置来源优先级（已裁决）**：内置默认 < 配置文件 < 环境变量 < 单次 CLI 参数；`PLATFORM_CONFIG` 指定 TOML 配置文件。环境变量名属部署建议（实现期验证）：`PLATFORM_STATE_DIR`、`PLATFORM_RUNTIME_DIR`、`PLATFORM_WORKSPACE_ROOT`、`PLATFORM_LISTEN_ADDR`、`PLATFORM_LISTEN_PORT`、`PLATFORM_PWA_ORIGIN`、`PLATFORM_LOG_LEVEL`。
- 配置校验须在启动早期完成；无效/缺失 `pwa.origin`、非回环监听、不可用的状态/运行目录、缺失的 `workspaceRoot` 都应报明确错误。
- **协议/安全默认值继承自现有设计，不另行随意改数值**：`limits` 五字段 `maxHeader` 64 KiB、`maxPayload` 64 KiB、`streamWindow` 256 KiB、`heartbeatIntervalMs` 30000、`heartbeatTimeoutMs` 10000（[协议 §3/§9](../protocol/README.md)）；内联阈值 64 KiB；每条输出流保留 1 MiB（P0 默认每实例一个视图，约等于 1 MiB/实例；多视图各流独立保留），无连接流保留暂定 5 分钟（[streams.md](../server/streams.md)）；控制请求软超时 30 秒；配对码 5 分钟、挑战 2 分钟、token 1 小时；插件控制请求软超时 30 秒。调整这些值须同步协议/能力/安全设计与测试，不能只改部署配置。

## 6. 升级、回滚、备份、恢复与诊断

**升级与回滚（P0 简单流程）**

1. 备份 `state.json`、`devices.json` 和配置，记录当前版本；保持工作区不变。
2. 停止服务，放入新的发布目录，切换 `current` 符号链接（内核、插件、PWA 一起切换），启动服务。
3. 观察日志：状态加载、两个插件握手/能力注册、回环监听、认证端点正常。插件握手失败时服务仍可启动但对应能力不可用并明确报错（见 [server/plugins/README.md](../server/plugins/README.md)）。
4. 升级会终止所有 PTY、实例、流并清空内存 token/挑战；Session ID、工作区与设备记录保留。客户端需重新认证并重建终端/文件视图，这是预期行为。
5. 回滚：停服，把 `current` 切回上一版本并启动；保持状态文件格式兼容（P0 `schemaVersion: 1`）。若新版本改过持久格式而无法回滚，必须从升级前备份恢复并明确告知用户。
6. PWA 静态资源建议按内容哈希命名，`index.html`/Service Worker 等入口用 `no-cache` 或短缓存；Service Worker（若有）只缓存静态资源，不缓存 API/认证响应/业务数据。升级后已打开的旧页面可能仍跑旧 JS；P0 内协议版本兼容时可继续使用，刷新后取得新资源。P0 不支持在线热升级。

**备份与恢复**

| 数据 | 是否需备份 | 说明 |
|---|---|---|
| `<stateDir>/state.json` | 必须 | 保存 `sessionId` 与 `workspaceRoot`；缺失且 `devices.json` 存在、或文件损坏/不一致时拒绝启动 |
| `<stateDir>/devices.json` | 必须（除非接受重新配对） | 保存设备公钥与 `revokedAtMs`；丢失/损坏会导致无法认证，且与 `state.json` 不一致时拒绝启动 |
| 配置文件 | 建议 | 用于恢复 `pwa.origin`、目录、端口等 |
| 工作区文件 | 用户自行负责 | 平台不复制、不自动备份、不做云同步 |
| `plugins/`、运行目录、日志、token/挑战/流、PWA 静态包 | 不需要 | 临时状态/可重建；token 只存在内存 |

- 备份建议在**停服**状态下复制状态目录，或做一致的原子快照；恢复时停服，恢复文件并保持目录/文件属主与服务用户一致、`state.dir` 为 `0700`，再启动。备份内容不含私钥，但含设备公钥与工作区路径，仍按用户数据对待。
- **恢复访问**：主机重装后重装同一发布集，恢复 `state.json`+`devices.json`+工作区即可；设备无需重新配对（token 会重新申请）。实例/PTY/流不恢复，由客户端重建。

**常见失败排查**

| 现象 | 检查 | 处理 |
|---|---|---|
| Tailscale 未起/证书入口不可用（浏览器打不开或证书警告） | `tailscale status`、`tailscale serve status`；管理端 MagicDNS/HTTPS 是否启用；服务是否监听回环；反代目标端口是否一致 | 修复 Tailscale/入口；不改成明文、自签或公网监听 |
| 服务起不来：端口占用 | `ss -ltnp` 查看端口；服务日志 | 换回环端口并同步更新 Serve 目标；不要放宽监听地址 |
| 服务起不来：已有实例/锁冲突 | 日志是否报告 instance/lock；是否有手动启动的 `platformd` | 停掉旧服务/旧进程后再启动；不要直接删锁 |
| 启动报状态/设备文件错误 | 日志中的 JSON/schemaVersion、文件缺失/不一致错误 | 拒绝启动并保留现场；停服后从备份恢复，或按显式恢复流程处理；P0 不自动重置设备，不要直接删除 `devices.json` 绕过 |
| CLI 报服务未运行/无法连接 | 服务是否 active；`<runtimeDir>/admin.sock` 是否存在、属主与权限是否为 `0600`、是否同 UID | 先启动服务；用同一服务用户运行 CLI；CLI 不直接写 `devices.json` |
| 插件握手失败/能力不可用 | 日志中的 pluginId、期望/实际版本、socket 权限 | 核对发布集完整性、可执行权限、运行目录属主/权限（socket `0600`）；通过回滚修复，不静默降级 |
| token 过期/认证失败 | Close code 是 `4408 auth.expired`（token 过期/服务重启）、`4401 auth.failed` 还是 `4403 auth.revoked`；设备是否被撤销 | `4408` 用设备密钥刷新 token 后重试一次；`4403` 停止重试并重新配对；不要手工伪造 token |
| PWA 加载但连接被拒（Origin） | `pwa.origin` 是否与浏览器地址完全一致；是否通过别的域名/IP/HTTP 访问；反代是否保留 `Origin` | 使用唯一的 `https://<node>.<tailnet>.ts.net` 源；修正配置后重启 |
| Tailscale 源主机名变化/页面丢失设备凭据 | 浏览器当前源与 `pwa.origin` 是否一致；IndexedDB 设备密钥是否仍可读 | 源变化会使旧密钥/`deviceId` 不可用：恢复固定主机名，撤销旧设备并用新源重新配对；不要用 IP 或备用域名继续使用旧设备状态 |
| `workspaceRoot` 不存在/配置不一致 | 服务日志；目录权限；`state.json` 中的路径 | 创建/恢复目录并使配置与已有 Session 一致；P0 固定工作区根，不支持运行中更换 |

- **诊断入口**：`platform status`（经 `admin.sock`，就绪/Session/插件与能力健康）、主机本地只读 `platform doctor`（config/web/目录/unit/admin socket/插件/Tailscale DNS 与 Serve 检查，可实现期扩展）、`systemctl --user status`、`journalctl --user -u platform.service --since "10 min ago"`、`ss -ltn`、`tailscale serve status`；Tailscale 自身日志查 `journalctl -u tailscaled`（可能需要 sudo）。额外远程健康/计数端点不属于 P0，留待后续评估。

## 7. 部署 Smoke Test（与测试计划衔接）

本页只列“装完能用”的运维验收；完整功能、并发、恢复与安全测试矩阵以已落盘的 [test-plan.md](test-plan.md) 为准，本页不复制其内容。以下七项编号与 test-plan §10 对齐。

| 编号/验收项 | 操作与判据 |
|---|---|
| SMOKE-01 安装/服务 | 服务 active；`platform status` 经 `admin.sock` 可读；`ss -ltn` 只出现 `127.0.0.1:<port>`，无 `0.0.0.0`/`::`；日志显示两个插件握手成功 |
| SMOKE-02 HTTPS 入口 | tailnet 内 Android 浏览器打开 `https://<node>.<tailnet>.ts.net`，证书受信任、无例外提示；`tailscale serve status` 目标正确；静态资源、认证端点与 `/ws` 同源；非 tailnet/公网不可达 |
| SMOKE-03 配对 | `platform pair` 输出一次性码、`#pair=` 入口 URL 与二维码；PWA 读取后清除 fragment，含码 URL 不落日志；5 分钟内仅可配对一次，重复使用/过期/未知码被拒；`devices list` 出现设备 |
| SMOKE-04 认证恢复 | 重启服务后 PWA 用设备密钥自动恢复 token、不重新配对；撤销设备后记录含 `revokedAtMs`、活跃连接关闭且后续以 `auth.revoked` 被拒 |
| SMOKE-05 终端 | 打开两个终端实例分别执行命令，互不影响；断网重连后窗口内输出恢复、超出窗口收到 reset；重启服务后旧终端明确失效并可新建 |
| SMOKE-06 文件 | 浏览、上传、下载正常且内容校验一致；访问工作区根之外的路径被拒；关闭文件 View 不停止文件实例 |
| SMOKE-07 暴露检查 | 主机不存在平台的公网/局域网监听，不提供明文 HTTP 回退，也不使用自签名证书例外 |

测试计划另追加 SMOKE-08（错误 Origin/无效 token 被拒）与 SMOKE-09（无遥测/无意外出站、日志脱敏扫描），部署验收时按其判据执行。

## 8. 裁决对齐、交接与实现期验证

| 项 | 状态/结论 | 交接与验证 |
|---|---|---|
| 命名与入口 | **已裁决**：`platformd`、`platform`、`platform-pty`、`platform-fs`；源码目录同名（`cmd/platformd`、`cmd/platform`、`cmd/platform-pty`、`cmd/platform-fs`）；入口为 `/`、`/ws`、`/api/pair`、`/api/auth/challenge`、`/api/auth/token` | 与 [server-implementation.md](server-implementation.md) 的包/二进制/HTTP 装配一致；安装说明中的 `ExecStart` 指向正确路径 |
| 配置与来源 | **已裁决**：TOML，键为 `listen.addr`、`listen.port`、`pwa.origin`、`web.dir`、`state.dir`、`runtime.dir`、`workspaceRoot`、`log.level`；优先级为内置默认 < 配置文件 < 环境变量 < 单次 CLI 参数 | 环境变量具体命名、默认端口 `8787`、安装目录是本页部署建议（实现期核对）；启动时必须校验回环地址与 `pwa.origin` |
| CLI 管理通道 | **已裁决**：CLI 经 `<runtimeDir>/admin.sock`（`0600`、同 UID、本地 RPC 帧）调用运行中的内核；命令采用 `pair`、`devices list`、`devices revoke`、`status`；服务未运行时 CLI 报错，不直接写 `devices.json`，无远程 admin API | CLI 开关与输出格式属实现期验证；撤销必须能关闭已认证连接，不能只改文件 |
| 服务端身份/指纹 | **已裁决**：P0 不生成服务端长期身份密钥，配对码/URL/二维码不含服务端公钥指纹；PWA 以 Tailscale HTTPS 受信任源确认服务端，原生 pinning 与身份指纹留后 | 与 [决策 0002](../decisions/0002-pwa-tls-trust.md) 一致；后续原生客户端阶段再引入 pinning，不在部署中加信任锚 |
| 设备撤销 | **已裁决**：保留 `devices.json` 记录并写 `revokedAtMs`（不立即删除）；清空 token/挑战、关闭活跃连接；`devices list` 默认列活跃项并支持含已撤销选项；重新配对生成新 `deviceId` | 实现以 [pairing.md](../security/pairing.md) 和主会话裁决为准；server-implementation 的撤销细节按此对齐 |
| 配对 URL/签名 | **已裁决**：入口用 fragment `#pair=<code>`，PWA 读取后立即 `history.replaceState` 清除，含码 URL 不写日志；签名使用 `platform-auth-v1` + `0x00` + nonce 的 ECDSA P-256/SHA-256，WebCrypto P1363（64 字节），base64url 无填充；公钥为 JWK | 实现期验证 Android Chrome WebCrypto 产生 P1363 签名及 IndexedDB 不可导出密钥行为；真机配对验收 |
| 状态/设备文件损坏与不一致 | **已裁决**：`state.json`/`devices.json` 损坏、丢失或互相不一致时拒绝启动并保留现场；从备份恢复或执行显式恢复流程；P0 不自动重置设备 | 实现期验证损坏检测、拒绝启动与备份恢复流程；不要用删除文件作为绕过手段 |
| 限速来源 | **已裁决**：限速以配对码哈希、`deviceId`、全局计数为主；不把未经验证的转发头或来源 IP（Tailscale Serve 后可能失真）当可信来源 | 实现期在 Tailscale 反代下验证限速、退避与锁定行为，日志只记结果/错误码 |
| `workspaceRoot` | **已裁决**：只在首次创建 Session 时写入；之后以 `state.json` 为准，配置/状态不一致报错；P0 不支持运行中更换 | 实现期验证首次创建与不一致拒绝；目录移动只能停服后按管理员恢复流程处理，不提供客户端入口 |
| Tailscale 源与反代 | **已裁决**：固定 `*.ts.net` 源；源变化会导致 IndexedDB 设备密钥不可用，必须撤销旧设备并重新配对；Serve 反代必须保留 `Host`/`Origin`/WebSocket Upgrade；不使用 Funnel | 实现期在真实 Android + Tailscale 环境验证证书、同源与 Origin 校验；命令语法随本机 Tailscale 版本核对 |
| systemd 形态 | **已裁决（2026-12-18）**：P0 采用用户级 systemd + `enable-linger`；系统级可选但须专用非 root 用户并处理工作区/CLI/日志访问 | 不把终端插件跑成 root；安装说明固定用户级方案；资源上限按测试调整 |
| PWA 资源与缓存 | **实现期验证**：静态资源哈希化、入口 `no-cache`/短缓存、Service Worker 只缓存静态资源；不缓存 API、凭据或业务数据 | 由 [client-implementation.md](client-implementation.md) 与安全实现确认版本更新/CSP 策略；本页给出部署要求 |
| 真机与性能/稳定性 | **实现期验证（不阻塞设计）**：CSP 与 xterm.js/同源 WSS 在 Android Chrome 的兼容、后台节流、8 小时稳定性、RDP 对照与资源/背压阈值 | 按 [test-plan.md](test-plan.md) 与 [实现计划 README](README.md) 的待验证项执行；部署 smoke 全部通过是 M4 前置 |
| 健康检查/诊断扩展 | **已实现（2026-12-18）**：主机本地只读 `platform doctor`（`[ok]/[warn]/[fail]`、`--json`、`--strict`）与 `platform setup` 配置向导；远程健康/计数端点仍不做，P0 先保证经 `admin.sock` 的 `platform status` | 不新增远程管理面；诊断不读取 devices 内容/不输出凭据；`setup` 不自动启用 Serve/linger |
| 测试计划衔接 | **已对齐**：`test-plan.md` 已落盘；本页 §7 的 SMOKE-01…07 与其 §10 一致，另由测试计划追加 SMOKE-08/09 | 完整测试矩阵以 [test-plan.md](test-plan.md) 为准，本页只维护部署基线 |

> 本页不实现任何代码，也不修改其他设计文档；实施中如发现与协议/服务端/安全设计冲突，按实现计划工作流在对应文档的“待确认/风险”中回报，由主会话统一决定。
