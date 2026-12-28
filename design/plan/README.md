# P0 实现计划

| 项目 | 内容 |
|---|---|---|
| 状态 | 四份 P0 实现计划已按主会话裁决对齐完成（2026-12-18）；P1 设计骨架与阶段顺序见 [p1-skeleton.md](p1-skeleton.md)（2026-12-19） |
| 日期 | 2026-12-19 |
| 范围 | 从现有设计文档到可实施 P0 的模块拆分、接口/数据结构、测试验收与部署计划；**本阶段不写实现代码** |
| 权威来源 | [顶层架构](../README.md)、[决策](../decisions/README.md)、[协议](../protocol/README.md)、[能力](../capabilities/README.md)、[服务端](../server/README.md)、[客户端](../client/README.md)、[插件](../plugins/README.md)、[安全](../security/README.md) |

本目录把已达成共识的 P0 设计落成实现计划。实现计划不重新讨论架构；字段/接口冲突以主会话裁决和设计树为准。

## 工作流与文件职责

| 文件 | 负责范围 | 依赖 |
|---|---|---|
| [server-implementation.md](server-implementation.md) | 服务端模块/包划分、内核/流管理器/插件宿主/Host API/存储/CLI 的实现接口与数据、并发与错误、服务端测试 | 协议、能力、server/、plugins/、security/ |
| [client-implementation.md](client-implementation.md) | PWA 模块划分、连接层/Shell/Renderer/本地存储/构建与浏览器适配、客户端测试 | 协议、能力、client/、security/ |
| [test-plan.md](test-plan.md) | P0 验收场景、测试矩阵/自动化、安全测试、性能/RDP 对照、退出条件 | 以上两页 + capabilities/ + security/ |
| [deployment.md](deployment.md) | 部署与运维：Tailscale HTTPS 入口、服务配置/systemd、状态目录、CLI 配对/设备、日志/备份/升级 | server/、security/、plugins/ |
| [p1-skeleton.md](p1-skeleton.md) | P1 设计骨架：工作区/管理面/终端/插件的数据流、接口索引、迁移兼容与 P1a–P1h 阶段 | 决策 0004/0005/0006、server/、plugins/、client/、security/ |

约束：每个子文档只写自己范围；交叉引用其他文档，不复制字段 schema；需要改架构/协议时在“待确认”中提出，不直接修改设计树文件。

## 主会话裁决（2026-12-18）

以下跨文档项已由主会话统一，四份计划按此对齐（canonical 位置见各条）：

1. **命名与入口**：二进制约为 `platformd`（内核）、`platform`（CLI）、`platform-pty`、`platform-fs`；源码目录建议同名。PWA 静态资源 `/`、WSS `/ws`、配对/认证端点 `POST /api/pair`、`/api/auth/challenge`、`/api/auth/token`；全部经同一 Tailscale HTTPS 同源入口。内核不终结 TLS，只监听回环 HTTP/WS，由 Tailscale 入口终结 TLS。
2. **配置**：TOML；键为 `listen.addr`、`listen.port`、`pwa.origin`、`web.dir`、`state.dir`、`runtime.dir`、`workspaceRoot`、`log.level`（见 [deployment.md](deployment.md) §5）。`workspaceRoot` 只在首次创建 Session 时写入，P0 不支持运行中更换。
3. **CLI 管理通道**：CLI 通过 `<runtimeDir>/admin.sock`（0600、同 UID、本地 RPC 帧）调用运行中的内核；不直接写 `devices.json`，服务未运行时 CLI 报错。`pair`、`devices list/revoke`、`status` 走此通道。见 [security/pairing.md](../security/pairing.md)。
4. **握手失败信号**：`welcome` 之前用 WebSocket Close code + 错误码 reason：4400 protocol.bad_frame、4401 auth.failed、4403 auth.revoked、4408 auth.expired、4426 protocol.version_mismatch、4429 auth.rate_limited、1008 permission.denied；正常关闭 1000/1001。见 [协议 §3](../protocol/README.md)。
5. **配对 API/签名**：`platform-auth-v1` + `0x00` + nonce 字节，ECDSA P-256/SHA-256，签名使用 WebCrypto P1363（r‖s 64 字节）后 base64url 无填充；公钥为 JWK；nonce 32 字节/2 分钟、token 256 位/1 小时、配对码 5 分钟。错误体统一 `{"error":{...}}`，错误码 `auth.*`。见 [security/pairing.md](../security/pairing.md)、[security/transport.md](../security/transport.md)。
6. **配对码 URL**：入口使用 fragment `#pair=<code>`，PWA 读取后立即 `history.replaceState` 清除；不得进入查询串/日志。
7. **新流注册**：`result.streams` 中的新流由内核在 result 之后自动附着到发起请求的连接；服务端保证 result 先于该流首个 frame；客户端不用为新流调用 `stream.attach`，收到 result 后注册并绑定回调（允许有界预处理器队列）。见 [协议 §5](../protocol/README.md)、[server/streams.md](../server/streams.md)。
8. **流 attach/游标**：重连逐流调用 `stream.attach`；server→client 用客户端已应用 cursor，校验失败/越界返回 `stream.expired`；client→server `fromSeq` 由服务端 appliedSeq 决定（通常 +1），游标不用于回退；同一流新附着顶掉旧连接。见 [协议 §5.3/§5.4](../protocol/README.md)。
9. **保留窗口**：每条输出流 1 MiB（P0 默认每实例一个视图，约等于 1 MiB/实例）；多视图各流独立保留。决策 0001 §6 与协议 §9 已统一措辞。
10. **limits 字段**：`maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`（30000）、`heartbeatTimeoutMs`（10000）。见 [协议 §3/§9](../protocol/README.md)。
11. **流句柄**：暴露 `onAck`/已确认序号与字节（供进度和 `drain`），`write` resolve 仅表示进入缓冲；Renderer apply 成功后才 ack。见 [client/renderers/README.md](../client/renderers/README.md)。
12. **终端成对流**：input/output 一对；任一方向过期即 detach 另一条并重新 `pty.attach` 整对，不存在只重建单方向的 P0 操作。
13. **幂等**：内核不缓存/不去重，插件负责；`pty.create` 在 P0 不声明幂等，结果未知时客户端用 `pty.list` 对账、不自动重试。见 [pty operations](../capabilities/pty/operations.md)。
14. **apply 失败/超时**：`plugin.stream.apply` 失败则停止该流后续交付、不 ack；apply 超时按插件不健康处理；P0 不为 client→server 流加反向 error 帧，由 capability 后续结果/相关输出流结束/重新 attach 的 `stream.expired` 体现。
15. **设备撤销**：记录保留并写 `revokedAtMs`（不立即删除），以支持 `auth.revoked`；清空 token/挑战、关闭活跃连接。`devices.json`/`state.json` 损坏或互相不一致时拒绝启动、保留现场。见 [security/pairing.md](../security/pairing.md)、[server/storage.md](../server/storage.md)。
16. **服务端身份**：P0 不生成长期身份密钥/不输出公钥指纹；PWA 用 Tailscale HTTPS，原生 pinning 与身份指纹留后。
17. **Tailscale 源变化**：`*.ts.net` 主机名变化会换 IndexedDB 源，设备密钥不可迁移；需撤销旧设备并重新配对；部署固定主机名。
18. **限速**：配对/认证以配对码哈希、deviceId、全局计数为主，不信任未经验证的转发头（Tailscale Serve 后来源 IP 可能失真）。
19. **设备记录损坏**：`devices.json`/`state.json` 损坏或不一致 → 拒绝启动、保留现场、备份恢复；P0 不自动重置设备。

## 仍待实现期验证（不阻塞设计）

- CSP 与 xterm.js/同源 WSS 的兼容（需要 Android Chrome 实测，冻结最小策略）。
- Android 实机自动化/触控、后台标签页节流与流过期后的 `reset` 体验。
- 8 小时稳定性、RDP 带宽/延迟对照、资源上限与背压阈值；ps/端点/限速在 Tailscale 反代下的实际行为。
- `platform doctor`/健康检查端点是否在 M1 之后增加；P0 先保证 `admin.sock status`。

## 里程碑（初步）

1. **M1 服务端核心**：配置/状态、内核握手与路由、流管理器、插件宿主与 `pty.v1` 插件、认证/配对基础、CLI 基础。
2. **M2 终端闭环**：客户端连接层 + Shell + 终端 Renderer；断开重连、窗口内恢复、退出/停止、手机浏览器可用。
3. **M3 文件闭环**：文件插件、文件 Renderer、上传/下载、断点/校验、冲突/错误处理。
4. **M4 验收与加固**：并发视图、安全测试、Tailscale HTTPS 部署、RDP 对照测量、8 小时稳定性与退出条件。

## 交接规则

- 每个子文档末尾写“依赖/交接”和“待确认”：后续模块可以直接据此拆任务。
- 测试计划应可追溯到 `design/README.md` 的 P0 验收场景和 `security/README.md` 的测试清单；不要另造验收口径。
- 部署文档中的配置名/命令与 server/security 设计保持一致；可执行但不在本阶段实际编码。
- 主会话负责最终的跨文档一致性检查、更新设计树/导航/handoff，以及向用户汇报。
