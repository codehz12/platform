# 配对与设备管理

| 项目 | 内容 |
|---|---|
| 状态 | P0 配对契约 + P1（2026-12-19）设备 role、local-only 管理项与受限远程管理 |
| 日期 | 2026-12-19 |
| 相关文档 | [transport.md](transport.md)、[permissions.md](permissions.md)、[admin.md](../server/admin.md)、[决策 0001 §7](../decisions/0001-p0-baseline.md)、[决策 0002](../decisions/0002-pwa-tls-trust.md)、[决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md) |

本文定义 P1 的设备配对、密钥、设备列表/角色/撤销与恢复访问。传输/令牌校验见 [transport.md](transport.md)，权限策略见 [permissions.md](permissions.md)，管理操作见 [admin.md](../server/admin.md)。

## 入口与职责

- **本机 admin.sock/CLI 始终是根管理入口**：生成配对码、列出设备、设置设备 role、撤销设备、查询状态；P1 另提供本地 `platform console`（临时回环端口，经 admin.sock 调用 AdminService，见 [admin.md](../server/admin.md)）。
- CLI/console 不直接读写 `devices.json`，而是经 `<runtimeDir>/admin.sock`（0600、同 UID、本地 RPC 帧）调用运行中的内核；服务端未运行时 CLI 报错。这样撤销可以关闭活跃连接，配对码/token 也留在内核内存中。
- P1 增加受限的 **远程管理**：设备为 `admin` 且配置 `[admin] remote=true` 时，可经同一认证 WSS 的保留 capability `platform.admin.v1` 读取状态/修改工作区权限/插件管理等；**不能生成配对码、改设备 role、撤销设备、改工作区根/默认或管理仓库信任根**（远程调用这些操作返回 `admin.local_only`，见 [admin.md](../server/admin.md)）。默认 `[admin] remote=false`。
- 配对/认证端点仍只走同一个受信任 Tailscale HTTPS 源，并校验 `Origin`；没有明文 HTTP 配对入口，也没有独立远程管理 HTTP 路由/端口。
- 无头服务器通过本机终端或 SSH 执行 CLI；不需要本地图形界面。

## 配对码

- 本机 CLI 生成一次性配对码：至少 128 位随机熵，默认 5 分钟过期；同一服务端只保留一个活动配对码，生成新码使旧码失效。待使用配对码在内存中携带目标设备 role（默认 `operator`；`platform pair --admin` 生成 `admin` 配对码）；role 不发给客户端、不写日志。
- 服务端只保存配对码的哈希/摘要（内存中），不落盘；使用一次后立即失效。过期、重复使用、未知码都拒绝并记录失败计数。
- CLI 同时输出 PWA 入口 URL 与二维码，入口形如 `https://<node>.<tailnet>.ts.net/#pair=<code>`：配对码放在 **URL fragment**，不随 HTTP 请求发送；用户在已打开的 PWA 中也可手工输入配对码。PWA 启动时读取 `#pair=…`，用 `history.replaceState` 清除地址栏/当前历史后再注册设备。**含码的 URL 不得写入日志/分析系统**；二维码/终端输出只在本地管理员控制台显示。
- 配对尝试、挑战、令牌申请都要限速（按来源/设备/全局，失败退避；必要时暂时锁定）；所有失败都返回不泄露码/设备状态的错误。经 Tailscale Serve 反代后来源 IP 可能只是回环/代理地址：限速必须以配对码/设备/全局计数为主，不要把未经验证的转发头当作可信来源。
- 服务端身份：P0 不生成服务端长期身份密钥，配对码/URL/二维码不包含服务端公钥指纹（见 [决策 0002](../decisions/0002-pwa-tls-trust.md)）；PWA 通过 Tailscale HTTPS 的受信任源确认服务端。原生客户端的 pinning 与身份指纹留到后续阶段。

## 设备密钥与角色

- PWA 首次配对时在浏览器内用 WebCrypto 生成 **ECDSA P-256** 密钥对；私钥不可导出，保存在 IndexedDB；公钥以 JWK 形式提交给服务端。
- 设备 ID 由服务端分配；设备记录包含 `deviceId`、显示名、公钥 JWK、`createdAtMs`、可选 `lastSeenMs`、`revokedAtMs` 与 P1 的 `role`（`operator` 默认 / `admin`）。P0 记录缺 role 在加载时视为 `operator`；未知 role 拒绝启动/加载（不猜测/不自动提升）。P0 不保存服务端长期私钥；PWA 的证书信任由 Tailscale HTTPS 提供。
- `admin` 只能由本机显式授予：`platform pair --admin`（本地生成 admin 配对码）或 `platform devices role <deviceId> admin|operator`（本地）；角色变更/撤销仅本地。`platform devices list` 可展示 role。
- 设备密钥只用于证明“这台已配对设备持有私钥”；访问 token 是短期的 bearer 凭据，两者都不得进入 URL、日志或页面标题。token **不带 role/权限位**；每次认证/管理请求从服务端设备记录读取当前 role；角色降级/撤销即时影响后续请求（撤销仍按 4403 关闭活跃连接）。
- 原生客户端未来可以用 Android Keystore 等硬件存储并做证书固定；P0/P1 PWA 的限制（不在硬件安全存储、XSS 可调用签名）由 [sandbox.md](sandbox.md) 的客户端安全约束缓解，设备丢失时立即撤销。

## 配对流程（P0 冻结的 HTTPS 接口）

路径固定为：

- `POST /api/pair`
- `POST /api/auth/challenge`
- `POST /api/auth/token`
- `WSS /ws`（PWA 静态资源在 `/`）

均同源、JSON、`Cache-Control: no-store`，并校验 `Origin` 为配置的 PWA 源。非 2xx 响应体统一为 `{"error":{"code":"...","message":"...","retryable":false,"details":{}}}`；程序判断用 `code`，不使用 HTTP 状态码文字。客户端把路径/错误映射集中在一个适配层。

### 1. 注册设备

`POST /api/pair`，请求：

```json
{"code":"...","name":"Android tablet","publicKey":{"kty":"EC","crv":"P-256","x":"...","y":"..."}}
```

- `publicKey` 为不含私钥参数 `d` 的 JWK；`x`/`y` 为 base64url 无填充。
- 成功 `200` 返回 `{"deviceId":"..."}`。服务端验证配对码（存在、未过期、未使用）、公钥格式、限速；通过后按待用配对码记录的 role（默认 operator）写入设备记录并使配对码作废；请求不携带 role。
- 失败：`400 auth.invalid_request`；`401 auth.failed`（配对码无效/过期/已使用统一为此码，避免泄露状态）；`429 auth.rate_limited`；`503 unavailable`。`name` 可选，若提供不超过服务端限制（建议 64 字符）。

### 2. 申请挑战

`POST /api/auth/challenge`，请求 `{"deviceId":"..."}`：

- 成功 `200` 返回 `{"nonce":"...","expiresAtMs":1766000000000}`。
- `nonce` 为 32 字节随机数的 base64url 无填充；一次性、暂定 2 分钟有效；服务端内存中保存 nonce 与设备绑定。
- 失败：`400 auth.invalid_request`；`401 auth.failed`（设备 ID 未知）；`403 auth.revoked`（设备已撤销）；`429 auth.rate_limited`；`503 unavailable`。

### 3. 签发 token

`POST /api/auth/token`，请求 `{"deviceId":"...","nonce":"...","signature":"..."}`：

- 签名字节串固定为 `ASCII("platform-auth-v1") || 0x00 || nonceBytes`（nonce 为 challenge 返回值的 base64url 解码后的 32 字节），算法 ECDSA P-256 + SHA-256。
- `signature` 为 WebCrypto 产出的 **IEEE P1363（r‖s，64 字节）** 的 base64url 无填充；服务端不得要求/假设 ASN.1 DER，客户端也不做 DER 转换。
- 服务端验证公钥签名、挑战未用且未过期、设备未撤销；成功后生成高熵不透明 token（建议至少 256 位随机值，base64url），TTL 暂定 1 小时；只保存 token 哈希、设备和过期时间。
- 成功 `200` 返回 `{"token":"...","expiresAtMs":...}`。
- 失败：`400 auth.invalid_request`；`401 auth.failed`（签名/设备无效）；`401 auth.expired`（挑战过期或未知，客户端应重新申请）；`403 auth.revoked`；`429 auth.rate_limited`；`503 unavailable`。

### 4. 连接

客户端在 WSS `hello` 中携带 `auth: {"deviceId":"...","token":"..."}`；服务端校验 token 哈希、过期时间与设备未撤销后返回 `welcome`。握手失败的 close code 与 `auth.*` 映射见 [transport.md](transport.md) 与协议 §3；服务端重启导致 token 未知时返回 `auth.expired`，客户端可用设备密钥刷新一次。`welcome.role` 可给出当前 role 的 UI 提示；`platform.admin.v1` 仅在 admin 且 `[admin] remote=true` 时出现在 `welcome.capabilities`，但每次请求仍按设备记录检查（见 [admin.md](../server/admin.md)）。

- 非 PWA 客户端（未来的原生壳）可继续使用同一设备密钥/挑战模型；P0 不实现证书固定（见决策 0002）。原生壳后续可复用 admin WSS/角色，不另立认证。
- 配对码只用于注册设备公钥，不能直接换取长期访问；token 到期后客户端用设备私钥重新申请，无需重新配对。
- 配对成功后 PWA 进入应用；任何一步失败都显示明确错误/可重试操作，不把未配对状态伪装成已连接。

## 持久化

- 设备记录保存在 `<stateDir>/devices.json`（字段：`deviceId`、`name`、`publicKey` JWK、`createdAtMs`、可选 `lastSeenMs`、`revokedAtMs`、P1 `role`），原子写入；权限见 [storage.md](../server/storage.md)。
- 配对码、挑战、token 及其过期时间只保存在内存；服务端重启后全部失效，客户端重新用设备密钥申请 token；设备记录保留。
- 撤销设备时**保留记录并写入 `revokedAtMs`**（不立即删除，以便拒绝并区分 `auth.revoked`）；清空其 token/挑战并关闭活跃连接。设备撤销后不能重新激活，重新配对会生成新 `deviceId`；CLI 的 `devices list` 默认只列活跃设备，可提供包含已撤销项的选项（具体开关由 CLI 实现）。
- `role` 持久化在设备记录；缺失按 `operator` 读取，未知值拒绝加载。角色变更只经本机 admin.sock/CLI（迁移/保存保持原子与 0600）。`devices.json` 损坏/丢失或与 `state.json` 不一致时拒绝启动并保留现场，不静默清空设备；管理员从备份恢复，或显式执行恢复流程（不提供自动重置）。详见 [storage.md](../server/storage.md)。

## 设备管理

- 本机 CLI 提供：生成配对码（`platform pair [--admin]`）、列出设备（设备 ID、名称、创建时间、role，必要时 `lastSeenMs`/`revokedAtMs`）、设置 role、撤销设备、状态检查；本地 `platform console` 经 admin.sock 提供本机管理 UI。命令名和开关由实现文档冻结（P1 建议 `platform pair`、`platform devices list/role/revoke`）。
- 远程 admin（`platform.admin.v1`）只能**只读**设备摘要；配对码、role、revoke 等本地专属操作远程调用返回 `admin.local_only`。远程 admin 默认关闭且仅 admin 角色可用；非 admin `permission.denied`，admin 且关闭 `admin.remote_disabled`（见 [admin.md](../server/admin.md)）。
- 设备丢失：立即在本机撤销；如果怀疑 token 泄露，撤销设备即可使所有 token 失效。服务端重启也会使全部 token 失效。远程撤销不在 P1（后续可单独评估）。
- 恢复访问：如果所有设备都丢失/撤销，有服务器 CLI/SSH 访问权限的管理员生成新配对码即可；没有远程“忘记密码后自动解锁”。主机管理员权限是最终信任根。
- P1 允许多个设备配对；能力/工作区权限对 operator/admin 设备相同（受 workspace scope 约束），role 仅决定管理面能力（`admin` 可在 remote 开启时管理）。没有“首个设备管理员”或远程审批提升；后续如需多管理员审批、远程撤销可再引入。

## 后续

- 原生客户端的证书固定/服务端身份指纹（决策 0001 §7）；PWA 证书信任仍按决策 0002。
- 远程设备撤销、配对审批、多管理员审批、设备密钥硬件存储、按设备工作区 allowlist、细粒度操作审批。
- 若未来引入本地 CA 或其它 HTTPS 入口，配对码/URL 的信任校验需要重新评估。
