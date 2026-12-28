# P0 测试计划（验收、安全、性能与稳定性）

| 项目 | 内容 |
|---|---|
| 状态 | 初稿；已按 [plan/README](README.md) 的“主会话裁决（2026-12-18）”对齐设计树与三份实现计划 |
| 日期 | 2026-12-18 |
| 范围 | P0 终端 + 文件的验收映射、测试层级与工具、安全、性能/RDP 对照、稳定性、里程碑退出、测试数据、依赖与风险 |
| 权威来源 | [顶层架构](../README.md)、[决策 0001](../decisions/0001-p0-baseline.md)、[决策 0002](../decisions/0002-pwa-tls-trust.md)、[协议](../protocol/README.md)、[能力](../capabilities/README.md)、[服务端](../server/README.md)、[客户端](../client/README.md)、[安全](../security/README.md)、[调研报告](../../docs/background/research-report.md)（仅背景） |
| 约束 | 本阶段不写实现代码、不修改设计文档；测试不新增验收口径。已裁决项不再留作待确认；实现期新发现的规格问题回报主会话（§11 只列待实测项） |

## 0. 约定与追溯

- 用例 ID：`AC-n` 对应 [顶层架构 §8.2](../README.md) 的 7 条 P0 验收场景（不重编号）；`T-<域>-nn` 功能/恢复/故障；`SEC-*` 安全；`PERF-*`/`RDP-*` 性能；`SMOKE-*` 部署冒烟。
- 每条用例包含前置、步骤、预期、追溯设计条款、层级；结果只记 `Pass`/`Fail`/`Blocked`。用例验证规格，不增加字段/操作。
- 接口/数值以 [plan/README](README.md) 的“主会话裁决（2026-12-18）”与部署 §5 为准（close code、`#pair=` fragment、P1363、自动附着、1 MiB/流、`limits` 五字段、`onAck`、成对流、`pty.create` 对账、`admin.sock` 等）；用例按这些冻结项断言。需要缩短 TTL/保留/退避的用例用假时钟或测试构建实现并标注，生产默认值（5 min/2 min/1 h、30 s/10 s 心跳、1 MiB/流、256 KiB 窗口）另设核验用例（§10）。
- 证据禁止含 token、配对码、nonce、终端输入/输出原文、文件内容、宿主绝对路径；需内容证据时只存哈希/长度/计数。

## 1. 范围、目标与不测

**目标**：7 条 P0 验收场景端到端成立；配对/撤销/恢复/背压/崩溃/重启/路径安全/日志脱敏等非正流程成立；在真实 Android Chrome + Tailscale HTTPS 上可用；建立同网络、同任务、同设备的 RDP 对照测量和可回归的性能记录。

**不测（P0 之外或本页不替代）**：桌面 GUI/屏幕流/RDP 本身；Extension/WebView/插件母/客户端扩展；Agent/Chat/DSH、code-server、串口/烧录；多用户/多 Session/远程审批；第三方插件安装/市场/沙箱；自有中继、平台本地 CA、证书固定；原生 Android 壳、离线读写、多页面共享连接；压缩、跨服务端重启的实例/流持久化；磁盘加密/备份/主机加固。回归时只确认这些未被偷偷启用。浏览器/OS 自身缺陷记为环境问题；安全评审/渗透见 §6 末。

## 2. 被测版本与环境

| 维度 | P0 基线/要求 | 每次必记 |
|---|---|---|
| 服务端 | Ubuntu LTS x86_64、单用户、真实工作区 fixture；Go 工具链、内核/插件/协议/能力版本锁定到 commit；TOML 配置键按 [deployment.md](deployment.md) §5（`listen.addr` 仅回环、`pwa.origin` 必填） | OS、Go、server commit、插件版本/hash、生效配置（去敏） |
| 客户端 | Android 平板 Chrome 最近两个稳定版；桌面 Chrome 作调试；PWA 安装态；蓝牙键盘、中文 IME、横竖屏、分屏。Android/Chrome 最低版本由实现期矩阵冻结（§11） | 机型、Android/Chrome 版本、安装态、屏幕方向、flags |
| 入口 | 验收只走 Tailscale HTTPS 同源入口（`*.ts.net` 证书 + 反代到只听 127.0.0.1 的服务）；loopback/明文仅开发调试，不计验收 | Tailscale 版本、节点（脱敏）、直连/中继、`tailscale ping` RTT |
| 网络 | LAN/tailnet 直连、校园网、手机热点/5G、中继、丢包 1–3%、限速 1 Mbps、断网/切网 | 实际路径/RTT、限速/丢包参数、时间窗 |
| 运行记录 | 每个测试运行先填 run 头：run ID、日期、环境、版本、网络、操作者 | 无版本/网络记录的结果不作验收证据 |

基线提醒：2026-12-16 测试机 Tailscale 为 relay（约 382–572 ms），这只是环境背景，不是 P0 前提。不得用局域网/loopback 结果代表中继体验（[调研报告 §12.3](../../docs/background/research-report.md)）。

## 3. 验收场景映射（AC-1…AC-7）

| AC | 场景 | 可执行用例（前置：已配对且连接 ready，除非注明） | 通过判据 |
|---|---|---|---|
| AC-1 | 多终端、单连接复用 | **T-PTY-01** 同一页面开 3 个终端 Tab，各运行带唯一 token 的命令与持续输出，向各 Tab 输入不同命令；抓包/服务端连接计数。 | 输出只进入对应 View、无串流；输入路由正确；全程只有 1 条 WSS 承载所有流。 |
| AC-2 | 多文件视图、并发上传下载 | **T-FS-01** 两个文件 View 指向不同路径，各自 list/进出目录；**T-FS-02** 同时上传 ≥1 MiB 文件并下载另一文件，以 `onAck` 的已确认字节显示进度，上传 `end` 后 `drain` 再 `uploadCommit`。 | 两个 View 互不影响；并发流独立推进、不互相阻塞；进度基于已确认字节；落盘/保存字节与 sha256 正确。 |
| AC-3 | 标签/分屏/焦点只发生在客户端 | **T-LAYOUT-01** 先记录 `pty.list` 的 instanceId/createdAtMs；切换 Tab/分屏/焦点/前后台（含 DevTools 断网），不触发 create/attach/stop；恢复后复查。 | 实例不重启、instanceId 不变；无 create/attach；最多有允许的 resize/重排请求；断网时布局操作仍可用。 |
| AC-4 | 关闭 View ≠ 停止实例 | **T-PTY-03** 关闭一个终端 Tab，其他 Tab 继续输出并 `pty.list`；重新 attach 新 View；**T-PTY-04** 显式 `pty.v1/stop` 后再观察；**T-FS-03** 关闭文件 View 后重开。 | 关闭后实例仍 running、其他 View 不受影响、重新 attach 得到 reset；显式 stop 才结束并收到 `pty.exit`；文件实例/文件不受影响。 |
| AC-5 | 断线重连按游标恢复、不重复非幂等 | **T-REC-01** 窗口内断网 10 s 重连；**T-REC-02** 令输出超过每流 1 MiB 保留后重连；**T-REC-03** 输入未 ack 时断网，观察 `fromSeq`；**T-REC-04** `pty.create` 等非幂等操作结果未知时不自动重放，用 `pty.list` 对账；**T-REC-05** 上传/下载中断后续传；**T-REC-06** 页面重载；**T-PTY-06** 成对流任一方向过期。 | 窗口内续接无丢失、无重复应用；越界返回 `stream.expired` 后 `pty.attach` 得 reset 且 PTY 存活；输入只从未确认序号重发一次、服务端不重复写；非幂等不重放、用查询对账；任一方向过期时 detach 另一条并重建整对；重载不复用旧游标。 |
| AC-6 | 内核不解析业务 payload，能路由/鉴权/审计 | **T-KERN-01** 用测试假插件（§10）发未知 op/非法参数/二进制 payload，断言内核原样转发并返回插件错误；**T-KERN-02** 发未知 capability/op、伪造 instanceId/sessionId；**T-KERN-03** 跑终端输入+文件操作后扫描日志；**T-KERN-04** 依赖边界检查（内核包不 import 能力实现）。 | 内核不解释 params/payload；未知能力有明确错误；伪造归属被拒；日志含事件/错误码而无 payload/终端输入/文件名内容/绝对路径；依赖检查通过。 |
| AC-7 | 能力缺失/版本不兼容时明确报错 | **T-PLUG-05** 移除/禁用插件或令其握手不声明能力；**T-PLUG-06** 令插件声明错误能力/协议版本；**T-PLUG-07** 客户端接收 `welcome` 缺能力与请求错误。 | 服务仍启动；`welcome.capabilities` 不含不可用能力；请求返回 `capability.version`/`capability.not_found` 而非网络错误；诊断含插件/期望/实际版本；客户端显示修复/升级提示；不自动降级。 |

每个 AC 的“主用例”与相关补充用例（§4）都通过才算该 AC 通过；任一失败即该 AC 未通过。

## 4. 补充关键流程用例

层级：服务端/协议侧用例主要在 L1–L3，客户端/UI 侧在 L4–L5，真机与 Tailscale 入口在 L6 复跑（§5）；AC 表中的主用例可由多层组合执行。

### 4.1 认证、插件、服务端

| 用例 | 步骤要点 | 预期 |
|---|---|---|
| **T-AUTH-01** 配对→token→重连 | CLI `platform pair` 输出 `#pair=<code>` 入口；PWA 读 fragment 后 `history.replaceState` 清除，再 `POST /api/pair`→`POST /api/auth/challenge`→签名→`POST /api/auth/token`→hello/welcome；用假时钟推进 token TTL 到期后再自动 challenge。 | 整个流程无需重新配对；fragment 不进入请求/日志、清除后不留在地址栏；token 只在内存；新连接仍绑定同一 session；token 不入日志/URL。 |
| **T-AUTH-02** 配对码一次性/过期/新码 | 同一码并发/先后注册两次、过期码注册、生成新码后使用旧码；检查错误体 `{"error":{...}}` 与 `auth.*` 码。 | 仅首次成功（并发下 1 成 1 败）；其余 `401 auth.failed` 且不区分“不存在/已用/过期”；限速返回 `429 auth.rate_limited`；详见 §6。 |
| **T-AUTH-03** 撤销设备 | 设备 A、B 同时连接同一 Session；CLI 经 `admin.sock` `revoke` A；检查 `devices.json`、活跃连接、重连、token 与 B。 | A 的记录保留并写 `revokedAtMs`（不立即删除）；活跃连接以 4403 关闭；A 的 token/挑战失效、重连得到 `auth.revoked` 并停止自动重试；B 不受影响；实例与文件不因此删除；重新配对产生新 deviceId。 |
| **T-AUTH-04** 服务端重启后的认证 | 重启服务端（设备记录保留），用旧 token 重连；再由客户端用设备密钥换新 token。 | 旧 token 连接得到 4408 `auth.expired`；客户端刷新 token 一次后成功；无需新配对码；token/挑战/配对码失效、设备保留。 |
| **T-AUTH-05** Close code 与一次刷新/停止重试 | 对实时 `platformd` 触发：坏首帧/坏信封（4400）、坏 token/设备（4401）、已撤销（4403）、过期/重启后未知 token（4408）、版本不符（4426）、限速（4429）、错误 Origin（1008）；对每种码观察客户端。 | 服务端发送正确 close code，reason 为错误码字符串（不依赖 JSON 错误体）；客户端对 4408 只刷新 token 并重试一次（再次失败则停止）；4401/4403/4426/1008/4400 停止并给出对应提示，4429 退避而不立即重试；不无限重连、不提示成功；正常 1000/1001 不误判。 |
| **T-AUTH-06** 配对接口/签名/fragment | 直接调用三个端点：无 Origin/错 Origin、错方法/内容型、缺字段、错码；用 WebCrypto P-256 对 `ASCII("platform-auth-v1")‖0x00‖nonceBytes` 签名，提交 P1363（r‖s 64 字节）base64url 无填充；另提交 DER 签名、错域前缀、过期/重放 nonce、错误公钥 JWK。 | 端点仅同源、POST+JSON、`Cache-Control: no-store`；成功/失败体符合 [pairing](../security/pairing.md)（错误 `{"error":{...}}`，`auth.invalid_request/failed/expired/revoked/rate_limited`）；nonce 32 字节/2 min 一次性；token ≥256 位/1 h、客户端仅内存、服务端仅存哈希；P1363 通过而 ASN.1 DER 被拒；`#pair=` 不出现在查询串/日志。 |
| **T-AUTH-07** admin.sock 管理命令 | 经 `<runtimeDir>/admin.sock`（0600、同 UID；测试可用真实 socket 或测试替身）执行 `pair`、`devices list`、`devices revoke`、`status`；服务未启动时再执行；检查权限/帧格式。 | 命令只走本地管理通道，不直接读写 `devices.json`；`status` 返回就绪、Session、插件/能力健康；`devices list` 默认列活跃设备；服务未运行 CLI 明确报错；远端/HTTP 无管理接口；非法 peer/权限被拒。 |
| **T-PLUG-01** 终端插件崩溃 | 终端持续输出时 `kill -9` 终端插件。 | 内核不崩；实例注销；未结束流补发带 `capability.unavailable` 的 end；请求返回 `capability.unavailable`；按退避重启（1 s 起，上限 30 s）；旧实例 `instance.not_found`；无孤儿 PTY。 |
| **T-PLUG-02** 连续失败停止重启 | 1 分钟内令插件连续失败 5 次。 | 标记 `failed`、停止无限重试；日志明确；修复/重启服务端后恢复。 |
| **T-PLUG-03** 文件插件崩溃 | 上传进行中杀文件插件；检查文件与 uploadId。 | 已落盘工作区文件完整；临时上传与 tombstone 丢失（`fs.upload_not_found`）；文件实例重建后可 list/读。 |
| **T-PLUG-04** 双向 RPC 并发 | 同时大输出、上传、Host API 调用和普通请求。 | 无死锁/串响应；超时返回 `capability.unavailable`；控制请求不被长时间阻塞；非幂等不自动重试。 |
| **T-SRV-01** 服务重启 | 输出/上传进行中正常重启，以及 `kill -9` 模拟崩溃。 | Session ID/工作区保留；旧流 `stream.expired`、旧实例 `instance.not_found`；客户端可重建终端/文件；状态文件不损坏。 |
| **T-SRV-02** 状态/设备损坏与不一致 | 截断/破坏 `state.json`、未知 `schemaVersion`；破坏/缺失 `devices.json`；仅 `devices.json` 存在而 `state.json` 缺失；两者不一致。 | 均拒绝启动并保留现场，不静默重建 Session、不静默清空设备、不覆盖原文件；错误信息明确；只能由管理员备份恢复或显式恢复流程。 |
| **T-SRV-03** 单实例锁 | 同一 stateDir 启动第二个内核。 | 明确报错退出；不产生双写。 |
| **T-SRV-04** 启动失败 | 工作区根缺失、回环端口占用。 | 明确错误、不自动创建空工作区、不退回监听公网。 |

### 4.2 文件、路径、流、客户端

| 用例 | 步骤要点 | 预期 |
|---|---|---|
| **T-FS-PATH-01** 路径语法边界 | 绝对路径、`..` 越根、NUL、非 UTF-8、重复斜杠、`./`、根 `""`/`"."`、中文/空格/隐藏名。 | 合法路径规范化正确；越根 `fs.outside_root`、非法 `fs.invalid_path`；错误/结果不含宿主绝对路径。 |
| **T-FS-PATH-02** 符号链接矩阵 | fixture 含根内/根外（canary）/悬空/环/最终分量/父目录符号链接，按 [fs paths](../capabilities/fs/paths.md) 表逐操作。 | list 不跟随、stat/read/download/write 跟随且目标须在根内、mkdir/rename/remove 不跟随最终分量；越界一律 `fs.outside_root`；canary 不被读/写/删。 |
| **T-FS-PATH-03** 特殊文件 | FIFO、socket（可建则建；设备文件需 root 时记为 Blocked）；list/stat/read/write/download/upload/remove。 | `kind:"other"`；I/O 返回 `fs.not_supported` 且不阻塞（FIFO 不得被打开）；可删除目录项。 |
| **T-FS-PATH-04** 根保护/递归删除 | 删除/重命名根；递归删除含指向根外 canary 的链接目录。 | 根返回 `fs.invalid_path`；递归仅删链接本身，canary 不变。 |
| **T-FS-PATH-05** 硬链接/挂载点 | 若测试用户可创建，检查硬链接/挂载点是否可绕出根；无权限记为 Blocked 并记录。 | 不得经链接/挂载点访问根外；实现采用锚定解析（如 openat2 或等价）。 |
| **T-FS-UP-01** 上传续传 | 流断在未确认窗口内用 `stream.attach`；令流过期后用 `uploadId` 恢复；发完 `end` 后 `drain`（含 end 已确认）再 `uploadCommit`；比对最终 sha256。 | 续接不重复/不缺字节；过期从服务端 `offset` 续传；参数不一致 `fs.upload_mismatch`；`drain` 前不提交。 |
| **T-FS-UP-02** 提交原子性/幂等 | 提交前读目标旧内容；成功提交、重复提交、`overwrite=false` 冲突、取消/过期。 | 提交前目标不变；提交后原子替换；重复提交同结果；冲突 `fs.exists` 且临时状态保留；临时文件不出现在 list/stat。 |
| **T-FS-UP-03** 上传错误 | 少发字节、超发、分块/整文件摘要不符、磁盘满、取消后提交。 | 对应 `fs.size_mismatch`（可续）/`fs.hash_mismatch`/`fs.io`/`fs.upload_not_found`；不写超声明大小数据；不产生目标文件。 |
| **T-FS-DL-01** 下载续传 | 中途断网续接；过期后按已收字节 `offset` 重下；传输中修改源文件。 | 总字节等于 `size-offset`；摘要校验；`size/mtimeMs` 变化时客户端提示，不拼接损坏文件。 |
| **T-FS-04** 列表分页 | 子目录含 >limit 条目；翻页、游标失效、翻页期间增删、超 limit。 | 名称 UTF-8 字节序；`nextCursor` 正确；非法游标 `fs.invalid_cursor`；参数越界 `fs.invalid_argument`。 |
| **T-FS-05** 文件变更语义 | mkdir/rename/remove 的 exists/not_empty/conflict/is_dir/not_dir；`overwrite` 默认；并发重命名/写入；只读目录。 | 与 [fs operations](../capabilities/fs/operations.md) 一致；无半写文件；错误码/消息不泄露宿主路径。 |
| **T-FS-06** 文件实例生命周期 | `fs.instances`；插件崩溃/重启/禁用后的实例与请求。 | 默认单实例；崩溃期间能力不可用、重启后按根重建；文件持久。 |
| **T-STR-01** 输出背压 | 慢消费者/不 ack 时产生大输出（含 >1 MiB）；检查插件 write 阻塞、进程与内存；再恢复 ack；多 View 各自产生输出。 | 未确认 ≤256 KiB、每条流保留 ≤1 MiB（多 View 各流独立，不互相挤占）；不丢帧（seq 连续）；ack 后继续；内存有界；背压可观测（计数日志）。 |
| **T-STR-02** 输入流控 | 连续发送超过窗口的输入且不等待 ack；乱序/重复 seq；实例结束后的输入。 | 超窗口被拒/等待；重复/乱序不重复写入；结束后输入被拒；累计 ack 正确。 |
| **T-STR-03** stream.attach 游标与重复 attach | 重连后逐流 attach：server→client 用已应用 cursor（在窗口内/高于已发最大序号/早于窗口最早可恢复帧）；client→server 用已确认 cursor，检查服务端按 `appliedSeq` 返回 `fromSeq`；同一流被另一连接重复 attach；旧连接随后仍发 ack；attach 不存在/已过期流。 | 窗口内补发正确 `fromSeq`；窗口外/过高游标返回 `stream.expired`；client→server 的 `fromSeq` 为服务端期望下一序号、游标不回退；重复 attach 顶掉旧连接、旧 ack 被忽略；不存在/过期分别 `stream.not_found`/`stream.expired`。 |
| **T-STR-04** 协议限制 | 超 `maxHeader`/`maxPayload`、文本帧、未知 kind、缺必需字段、未知字段、`end` 后再发帧；握手前版本不匹配见 T-AUTH-05。 | 明确错误/关闭；未知字段忽略；不产生业务副作用；不崩溃。 |
| **T-STR-05** 保留与总量 | 用假时钟令无连接超过 5 min；单流 1 MiB 保留边界（恰好/超出）；总流数/总缓存上限；流 detach 后再 attach。 | 超期/越界返回 `stream.expired`/`stream.not_found`；每流 1 MiB 边界精确可判定；超限明确拒绝且日志记录；detach 不停止实例、保留期内可重附着。 |
| **T-STR-06** `limits` 五字段 | 握手检查 `welcome.limits` 必含 `maxHeader`、`maxPayload`、`streamWindow`、`heartbeatIntervalMs`（30000）、`heartbeatTimeoutMs`（10000）；客户端按这些值裁剪发送、计算窗口并发/收心跳；用假时钟跨过超时。 | 五字段齐全且类型/值正确；客户端发送不超 maxHeader/maxPayload、窗口遵守 streamWindow；按 heartbeatIntervalMs 发 ping，至 heartbeatTimeoutMs 无 pong 判失效并重连；未知字段忽略。 |
| **T-STR-07** 新流自动附着与顺序 | 发 `pty.attach`/`fs.download` 等返回 `result.streams` 的请求；观察连接上的帧顺序与流状态；客户端不为新流调用 `stream.attach`。 | 内核读 `result.streams` 在 result 发送后自动把新流附着到发起请求的连接；result 先于该流任何 frame；客户端注册流/绑定回调后按序应用（允许有界预处理器队列）；不为新流额外 attach；仅重连恢复时调用 stream.attach。 |
| **T-CLI-01** 页面重载 | 刷新/重建页面（有终端、文件 View、进行中上传/下载）。 | 布局/View 保留；旧 streamId/cursor 不恢复；终端重新 `pty.attach` 得到新流（自动附着，无需 `stream.attach`）并接受 reset；文件重新 list；实例已消失时标“已结束”，不自动新建；上传/下载按契约重建。 |
| **T-CLI-02** 本地数据/凭据 | 清空/破坏/升级本地布局 schema；检查 localStorage/IndexedDB/页面标题；尝试导出设备密钥。 | 布局损坏时丢弃并提示，不影响服务端；token/流游标/业务内容不在持久存储/URL；私钥不可导出；Renderer 拿不到凭据。 |
| **T-CLI-03** 同一实例多 View（API 层） | 两个 View 调 `pty.attach` 同一实例。 | 各有独立流/seq/游标，且各自流按 result 自动附着；输入合并；最后 resize 生效；关闭一个不影响另一个；P0 UI 不暴露镜像入口。 |
| **T-CLI-04** 能力不可用 UI | 插件崩溃/禁用时在终端、文件 View 操作。 | 显示“能力暂不可用/已失效”，不把旧实例当运行中；不自动重试非幂等操作；恢复后可新建。 |
| **T-CLI-05** onAck/进度/drain | 上传大文件、下载大文件、终端慢渲染时观察流句柄：`write` 返回与 ack 时序、`onAck(ackedSeq, confirmedBytes)`、`drain()`、window 满时等待。 | `write` resolve 只表示入缓冲；ack 只在 Renderer apply 成功后发出；进度按已确认字节而非已发送；`drain` 等到含 `end` 的出站帧全部确认；窗口满时等待 credit，不丢未确认帧、不提前 ack。 |
| **T-MULTI-01** 多设备并发 | A、B 两设备同 Session 同时开终端/文件、并发输入/写文件、同时 resize。 | 无单控制端互斥；两设备都可操作；终端尺寸按最后写入；文件冲突按文件系统/`overwrite` 规则；撤销 A 不影响 B。 |
| **T-PTY-02** 终端创建校验 | 非法 cols/rows、越根/不存在 cwd、达到每 Session 16 个实例上限。 | 对应 `pty.invalid_size`/`pty.invalid_cwd`/`pty.limit_exceeded`；失败的 create 不留实例/进程。 |
| **T-PTY-05** 退出/停止/尺寸 | shell 自行退出、`stop` 重复调用、宽限期后访问、`resize` 触发 SIGWINCH、attach 后尺寸。 | 输出 `end`+`pty.exit`（reason 正确）；子进程组被回收无孤儿；重复 stop 幂等；宽限期后 `instance.not_found`；窗口变化生效。 |
| **T-PTY-06** 成对流过期 | 终端已 attach 后令输入流过期（保留窗口/断线）或令输出流过期；观察客户端处理。 | 任一方向过期即 detach 另一条并重新 `pty.attach` 建立整对，输出从 `reset` 开始；PTY/shell 进程继续运行、不自动 stop/create；不把旧未确认输入重投新流；不为单方向做 P0 不存在的重建。 |
| **T-PTY-07** `pty.create` 结果未知对账 | `pty.create` 发出后在 result 返回前断开连接（结果未知）；客户端不自动重试；重连后调用 `pty.list`。 | 客户端不自动重发 create；结果未知状态可见；若实例已存在则让用户 attach，否则在用户确认后重新 create；不假设 `idempotencyKey` 去重；不因对账产生重复终端。 |

## 5. 测试层级与工具建议

| 层级 | 范围与替身 | 工具建议（不写实现代码） | 说明 |
|---|---|---|---|
| L1 服务端单元 | 帧/信封编解码、流状态机（seq/ack/窗口/过期/背压）、状态原子写、路径规范化、token/限速、插件退避 | Go `testing`、`-race`、`-fuzz`；fake clock；文件系统与时钟替身 | 不依赖真实网络；覆盖错误分支与边界值。 |
| L2 服务端集成 | 内核 + 真实插件子进程 + 临时 stateDir/workspace/runtime dir + loopback + runtime 的 `admin.sock`；脚本化 WSS 测试客户端；Unix socket 本地 RPC；测试可用真实 socket 或测试替身 | Go 集成测试、进程信号/故障注入、协议 golden frames（服务端 `pkg/protocol`） | 覆盖 AC-6/7、崩溃/重启/恢复/背压/撤销、close code、配对 HTTP/P1363、result 先于帧、解除/重复 attach、管理 socket；断言结构化日志事件。 |
| L3 本地 RPC 替身 | 测试假插件或回放式插件，验证内核不解析 payload、双向并发、超时 | 使用 [server-implementation.md](server-implementation.md) §7 的测试假插件/假时钟/故障注入；禁止进入生产发布 | AC-6 证据之一；故障注入不依赖生产代码分支。 |
| L4 客户端单元 | 连接层、重连/退避、请求/流状态、ack/重放、Close code 处理与一次刷新、fragment 清理、onAck/drain、本地存储迁移、Renderer 适配 | Vitest + fake timers + Mock WebSocket；与服务端共用的协议 golden fixtures；xterm.js 适配在受控浏览器中测 | Mock server 必须回放真实协议样例，并注入乱序/重复/延迟/半开连接、Close code、过期/撤销；不能自定义“简化协议”。 |
| L5 浏览器 E2E | 真实服务端测试实例 + PWA 的 UI 路径、上传下载、页面重载、CSP/WebCrypto/IndexedDB | Playwright/Chromium（桌面）；Android Chrome 真机手动矩阵；File API 注入测试文件 | Android 后台/锁屏/切网/IME/蓝牙键盘难以稳定自动化（§11）；L5 必须能在 CI 跑非真机部分。 |
| L6 部署与现场 | Tailscale HTTPS + 真实平板 + systemd 生产形态；部署 smoke、RDP 对照、8h soak、安全手工复核 | 抓包/pcap、`tailscale ping`/status、systemd/journal、网络故障工具 | 需要网络/设备/root 权限；发布前人工执行并留档。 |

**Mock/帧 fixture 要求**：至少覆盖 hello/welcome、request/result、frame（delta/reset/end）、ack、attach 成功/expired、错误、认证失败与 Close code（4400/4401/4403/4408/4426/4429/1008）、三个认证端点及错误体、P1363 签名样例、`#pair=` fragment 清理、`result.streams` 自动附着与 result 先于 frame；由服务端 `pkg/protocol` golden frames 或双方共享生成方式提供，测试客户端/浏览器 Mock 复用同一套。xterm.js 的尺寸/fit 与输入法路径在真实浏览器中验证，不靠 jsdom 猜。**Android 手动矩阵**：Android 版本×Chrome 版本、横竖屏、分屏、蓝牙键盘、中文 IME、触控笔、锁屏/后台/切网、PWA 安装更新；记录机型和结果。

同目录实现计划已提供可复用基础：服务端测试假插件/假时钟/故障注入与“不提供测试专用网络端点”的边界（[server-implementation.md](server-implementation.md) §7/§8）、客户端 Vitest/Playwright 与仓库内 `tests/fake-server/`（[client-implementation.md](client-implementation.md) §6）、部署 smoke 与诊断入口（[deployment.md](deployment.md) §6/§7）。本页只定义验收矩阵和测量方法，不重复其接口细节。

## 6. 安全测试清单（对应 [security/README](../security/README.md) 威胁表与“实现前必须补齐/验证”）

| 类别 | 用例/方法 | 预期与证据 |
|---|---|---|
| 配对码 | **SEC-PAIR-01** 一次性、用假时钟推进过期、新码使旧码失效、并发注册；码只内存不落盘。 | 仅一次成功；其余 `auth.failed` 统一失败；stateDir/日志/页面/地址栏无码（fragment 已清除）；测试抓取 CLI stdout 也不写日志。 |
| 配对重放/暴力/限速 | **SEC-PAIR-02** 重放注册、重放 challenge/签名、未知设备/已撤销设备；按配对码哈希/deviceId/全局高频请求与并发轰炸；在 Tailscale Serve 反代后（来源 IP 变回环/代理）及伪造 `X-Forwarded-For` 时重复。 | nonce 一次性且 2 min 过期；错误不泄露设备/码是否存在；限速不依赖来源 IP，按码哈希/deviceId/全局计数仍生效并退避；不信任未经校验的转发头；请求不拖垮内核；并发/队列有上限。 |
| token | **SEC-TOK-01** TTL 到期、活跃连接到期不自动断、服务端重启失效、旧 token 连接得到 4408、只存哈希、扫描日志/浏览器存储/URL。 | 到期后可用设备密钥换新 token；重启后旧 token 以 `auth.expired` 拒绝、客户端刷新一次；无明文 token；`localStorage`/URL/标题/日志均无。 |
| 配对接口/签名/fragment | **SEC-PAIR-03** 三个端点方法/Origin/内容型/错误体；P1363 vs ASN.1 DER、错域前缀、错 nonce/重放、公钥 `d` 参数；入口 `#pair=` fragment。 | 仅 POST+JSON、同源、`Cache-Control: no-store`、错误体 `{"error":{...}}` 且 `auth.*` 码；只接受 P1363 base64url 无填充（r‖s 64 字节）与正确消息前缀；fragment 不随请求发送、清除后才注册；日志无码。 |
| 撤销/活跃连接 | **SEC-REV-01** 撤销设备时有多条连接、多设备并存；检查 `devices.json` 保留记录并写 `revokedAtMs`、token/挑战清空；检查其他设备与文件实例。 | 所有活跃连接以 4403 关闭；客户端停止自动重连；记录保留用于区分 `auth.revoked`（不立即删除）；B 不受影响；重新配对生成新 deviceId。 |
| Origin/入口 | **SEC-ORIGIN-01** 错误/缺失 Origin、非配置源连接 WSS 与三个认证端点；检查 close code、响应头、重定向、明文入口；端口扫描与监听地址。 | 非配置源握手以 1008 关闭、认证端点拒绝；`Cache-Control: no-store`；只监听 127.0.0.1；无 `0.0.0.0`/`::`；不降级明文、不提供忽略证书选项；浏览器信任 Tailscale 证书。 |
| 路径逃逸/符号链接/特殊文件 | **SEC-PATH-01** 执行 §4 的 T-FS-PATH-01…05；对根外 canary 做读/写/删探测；检查错误消息与日志。 | 锚定根解析；任何越根被拒；canary 不变；FIFO/socket/设备不被打开；无宿主绝对路径泄露。 |
| “实现前验证”项 | 与上述配对的限速/重放、token 撤销/过期、路径、流控、崩溃重启、日志脱敏——均需在实现前有自动化用例并在 CI 留档。 | 未覆盖项列入 Blocked/风险，不算通过。 |
| CSP/无第三方脚本 | **SEC-PWA-01** 抓取所有静态响应与浏览器网络请求；检查 CSP；用含 HTML/JS 的文件名、终端标题、OSC 8 链接、错误 message 触发渲染；审计 `innerHTML` 路径。 | 仅同源资源、无 CDN/分析/字体/外链；无 `unsafe-eval`（内联策略见 §11）；不可信文本不执行脚本；不向第三方发请求。 |
| 设备密钥/客户端存储 | **SEC-KEY-01** 页面脚本尝试导出私钥；检查 IndexedDB/WebCrypto 用法；Renderer 与连接层隔离；设备撤销后旧密钥。 | P-256 私钥 `extractable=false`、不可导出；持久于 IndexedDB；Renderer/token 不可直取；撤销后无法再换 token。 |
| 日志/审计/隐私 | **SEC-LOG-01** 全套主流程后用 sed/grep 扫描日志与 journal：token、配对码、nonce、签名、终端输入/输出、文件名、文件内容、完整 URL（含 `#pair=`/查询串）、宿主绝对路径；静态/抓包检查遥测与外联。 | 只出现事件名、错误码、设备 ID/来源摘要等；无业务内容与凭据；CLI 含码 URL 不进日志；无遥测；服务端不主动出站。 |
| 资源与滥用 | **SEC-RES-01** 慢客户端、大输出、大上传、超量流/请求、超时、发布畸形帧；查看内存/CPU/fd/缓存上限。 | 窗口/保留/总量/并发/速率上限生效；明确拒绝或背压；不 OOM、不无限增长；失败可恢复。 |
| 权限/隔离边界 | **SEC-PERM-01** 未认证发请求、伪造 sessionId/instanceId/其他设备、远程调用配对/列/撤销；确认无远程 admin API；检查 `admin.sock` 与插件 socket 的 `0600`/同 UID/监听面。 | 未认证被拒；跨 Session/实例被拒；管理操作只经本机 `admin.sock` 与 CLI；socket 均 `0600` 且仅同用户可连；插件不监听网络；准确记录 P0 无容器沙箱的已知缺口。 |
| 破坏性操作 | **SEC-UI-01** 删除、递归删除、覆盖、结束运行中终端的确认流程（E2E）。 | 有明确确认与影响说明；取消不产生副作用；误操作风险有可见提示。 |
| 供应链/依赖 | 依赖与构建审计、静态检查、构建产物 hash、无第三方客户端脚本；P0 不做插件签名。 | 记录工具版本与结果；第三方插件/沙箱缺口不在 P0 假装已满足。 |

安全门禁：P0 内部使用前完成上述自动化与手工威胁复核；对外 Beta 前再做独立安全评审/渗透测试（[security/README](../security/README.md) 要求，不属 L1–L5 自动用例）。

## 7. 性能与网络测试

### 7.1 指标定义（先定义，后测量）

| 指标 | 测量方法 | 记录要求 |
|---|---|---|
| **PERF-BW-01** 带宽 | 客户端与服务端两侧抓包/帧字节计数；区分 wire（含 TLS/WS 开销）与 payload；按“空闲（无操作 ≥5 min）”“固定交互脚本”“固定文件传输”分窗口统计中位值/峰值 | pcap/导出文件、窗口时长、客户端 Network 面板对照、测试脚本版本 |
| **PERF-LAT-01** 交互延迟 | 注入唯一输入的时间戳到对应输出首帧到达/被 xterm 渲染的时间；同时记录网络 RTT；终端无本地预测回显，故为端到端往返 | 客户端 `performance.now`、服务端打点、p50/p95、样本数；区分 RTT 与处理时间 |
| **PERF-START-01** 启动/恢复 | 冷启动：服务就绪→welcome→终端 ready→文件首列表；重连：断网→welcome→流 attach 完成/首帧；页面重载、插件重启、服务端重启后首次可用 | 时间戳来源、次数、p50/p95 或单次值；网络/负载条件 |
| **PERF-RES-01** CPU/内存/句柄 | 服务端按进程采样 CPU%、RSS、goroutine/fd；客户端用 Chrome 性能面板记录 CPU、JS heap；电量作粗测 | 空闲/固定负载/8h 前后对比；采样频率与工具版本；趋势是否持续增长 |
| **PERF-DISK-01** 磁盘 | stateDir、插件目录、上传临时文件的占用与清理后残留 | 起始/结束占用、异常增长、tmp 清理证据 |

**不编造数值**：本计划不声称已有实测结果；目前只有调研报告的建议基线，需在 POC/M4 测量后校准。

### 7.2 网络条件与 RDP 对照

- 条件矩阵：LAN/tailnet 直连；校园网；Tailscale 中继（尽量构造真实 relay 路径并记录节点/RTT，可复现性见 §11）；手机热点/5G；1–3% 丢包；1 Mbps 限速；300–500 ms 高 RTT；断网/切网/半开连接。用 `tc netem`/代理/防火墙时记录工具与参数。
- 每个条件至少跑：终端输出/输入、文件列表、上传/下载、断线恢复；记录**实际**条件而非标签；禁止用 loopback/局域网结果替代中继体验。
- **RDP-01 对照方法**：同一平板、同一网络、同一服务端主机、同一脚本化操作序列（打开终端、固定输入/输出量、列目录、滚动长文件/大输出、上传下载固定大小文件、开多 Tab/分屏）；RDP（Windows App）与平台各重复 ≥3 次，每次稳定窗口 ≥2 min；两侧分别抓包测带宽、截图/录屏或客户端打点测输入延迟、记录 CPU/内存/粗测电量；保存 pcap/原始导出、RDP 分辨率/会话配置、脚本与版本。必须注明网络路径/RTT、设备、版本、插件配置；RDP 基线尚未实测（[调研报告](../../docs/background/research-report.md) 附录 C 明确要求补测）。

### 7.3 目标与结论方式

调研报告的建议（相对 RDP 1080p 同任务中位带宽降低 ≥90%、断线恢复 ≤5 s、首次可用 3–6 s、插件崩溃重启 <5 s、8 h 稳定、空闲带宽近 0）只作为候选；未经本平台 POC 校准前**不作为硬性退出条件**（§11 实现期校准）。M4 必须给出：同条件实测值、原始数据位置、与候选的差距、结论是否可宣称“低带宽”。性能结论必须附网络/设备/版本条件。

## 8. 稳定性与故障注入

| 场景 | 方法 | 观察/预期 |
|---|---|---|
| 8 h soak | 脚本循环终端输出、文件上传下载、定期断线重连、切换视图；每小时采样 CPU/RSS/fd/goroutine/缓存/临时文件；客户端前台与间歇后台；记录电量/温度粗测 | 无持续线性增长、无流/实例/临时文件泄漏、无孤儿进程；重连后状态正确；结束时全部资源可清理；样本留存。阈值见 §11 实现期校准。 |
| 断网/切网 | Wi-Fi↔热点、飞行模式、Tailscale 断开、TCP 半开（不回 FIN）、30 s/5 min/1 h 断网 | 退避重连；流 attach 成功或 expired 后按能力重建；无重复副作用；UI 显示真实状态；不假装成功。 |
| 锁屏/后台/被杀 | Android 锁屏 30 min、后台切换、系统杀页、恢复、token 在后台期间过期 | 回前台检查连接并重连/重建；自动重新申请 token；旧视图不显示过期内容；无离线写入。 |
| 插件崩溃/卡死 | `kill -9`、`SIGSTOP`（ping 超时）、忽略 SIGTERM；连续崩溃 | 内核与另一插件不受影响；重置/退避/failed 按设计；PTY/上传状态清理；请求不挂死。 |
| 服务端重启 | 正常重启、`kill -9`、主机关机；启动后检查状态 | Session/工作区保留；实例/流失效；客户端可重建；状态文件原子写入未损坏。 |
| 磁盘满/只读/临时文件 | 填满 stateDir/工作区/临时目录（`fallocate` 等，需 root）；恢复空间；只读挂载可选 | `fs.io`/上传失败明确、不破坏已有目标文件；状态写入失败有明确错误；清理后恢复；启动会清空插件临时目录。 |
| 数据损坏/恢复 | `state.json`/`devices.json` 损坏或不一致；本地布局损坏；上传/下载中断；源文件在传输中被修改；并发写/重命名 | 状态/设备文件拒绝启动、保留现场、由管理员备份恢复（不自动重置设备）；本地布局丢弃并提示；上传/下载可续传/重试；下载检测 size/mtime 变化；工作区文件不被半写覆盖；无自动备份承诺。 |
| USB/设备 | P0 不做；仅在设计/风险中记录未来测试（热插拔、udev、设备授权） | 不计入 P0 退出；防止把当前测试误当已验证。 |

注入工具与分工：`kill`/systemd、`tc netem`/iptables、填盘等需要的 root/网络权限由部署者或专用测试主机执行；不得在真实工作区操作。当前工作区环境不能 `sudo`，执行前需确认。每次故障记录：注入方式、收敛时间、是否需要人工步骤、用户可见状态、日志/证据链接。

## 9. 里程碑退出条件、记录与测试数据

### 9.1 里程碑退出条件（对应 [plan/README](README.md) 的 M1–M4，可按子计划调整）

| 里程碑 | 必须通过 | 产物/门槛 |
|---|---|---|
| M1 服务端核心 | L1/L2：协议/流、存储与损坏拒绝、认证/配对（三端点+P1363）、Close code、`admin.sock`、插件宿主与 pty.v1；T-AUTH-05/06/07（服务端侧）、T-PLUG-01/02、T-SRV-02/03、T-STR-03/04/05/06/07；假客户端完成配对→token→hello→终端 create/attach→输入回显→流恢复 | 全部 L1/L2 用例绿；无 open S1；集成测试可在 loopback 复跑 |
| M2 终端闭环 | AC-1/3/4 的终端部分、AC-5 终端部分、AC-6/7 服务端部分；T-AUTH-01~03、T-AUTH-05（客户端侧）、T-PTY-02/05/06/07、T-STR-01/02、T-REC-01~04（终端）；Android Chrome 手动 smoke（新建/输入/输出/resize/复制粘贴/退出） | E2E 记录；性能初测记录（未要求 RDP 结论）；无 open S1/S2 |
| M3 文件闭环 | AC-2、AC-4 文件部分、AC-5 文件部分、AC-6/7 文件相关；T-AUTH-06（客户端侧 fragment/P1363）、T-FS-01…06、T-FS-PATH-01~04、T-FS-UP/DL、T-REC-05/06、T-CLI-01/02/05；CSP 初检 | 文件 E2E 记录；无 open 路径/越权类问题；无 open S1/S2；安全项有 Blocked 清单 |
| M4 验收与加固 | AC-1…7 全部；§6 自动化 + 手工威胁复核；8 h soak；RDP 对照报告；Tailscale HTTPS 部署与 T-SRV-01~04、部署 smoke；恢复演练（含设备/状态备份恢复）；多设备 T-MULTI-01；Android 真机矩阵、CSP 冻结、后台节流验证 | 无 open S1/S2 与高危安全问题；性能门槛已由主会话确认或缺口获批；验收记录签字（测试负责人+主会话） |

### 9.2 验收记录与缺陷格式

- **运行记录**：run ID、日期、提交/构建版本、OS/浏览器/设备、Tailscale 路径与 RTT、生效配置（去敏）、用例 ID、结果、期望/实际、证据（脱敏路径）、操作者、备注。原始指标/脚本一并归档（建议 `test-results/<日期>/`，由测试执行方维护，不入代码仓库）。
- **缺陷**：`BUG-P0-xxx`；严重级、状态、版本/环境、复现步骤、期望/实际、证据、复现率、影响/规避、关联用例与设计条款。分级：**S1** 数据丢失/损坏、越权或安全边界失守、凭据泄露、核心不可用且无规避、实例无法停止；**S2** 验收场景失败或功能失效但有明确规避/需人工；**S3** 体验/性能/兼容性缺陷且有规避；**S4** 文档/提示。**退出规则**：S1 或安全高危必须修复并复测；S2 需主会话书面豁免并记录；缺陷与用例双向可追溯。

### 9.3 测试数据与重置

- **fixture 工作区**（实现期提供 seed，不进入产品功能）：空文件、小文本、1 MiB/10 MiB 随机文件（附 sha256 清单）、中文/空格/特殊字符/隐藏名、嵌套目录、空目录、chmod 000 目录、只读目录、FIFO/socket（可建则建）、符号链接（根内、根外 canary、悬空、成环、最终分量、父目录）。**根外 canary 目录**保存机检文件，任何用例结束校验其 sha256 不变。设备文件/挂载点无 root 时记 Blocked。
- **重置步骤**：停服务→恢复工作区 fixture 与 canary→按用例决定清空或保留 stateDir（Session/devices/plugins 临时目录）、runtime socket→重启→按需 `platform pair` 重新配对→清空/隔离浏览器 profile（IndexedDB、localStorage、Service Worker）→执行用例→核对 canary/版本/日志。需要保留设备记录的用例单独标注，不以“全清”掩盖状态依赖。
- 测试数据不得包含真实密钥、工作文件或个人隐私；证据脱敏后保存。需要缩短 TTL/窗口/退避的用例使用假时钟或测试构建（§10）并标注与默认值差异；生产默认值（5 min/2 min/1 h、30 s/10 s 心跳、1 MiB/流、256 KiB 窗口）另设核验用例，不因此放宽。

## 10. 依赖与交接（向服务端/客户端/部署文档提出）

**服务端实现需提供**（[server-implementation.md](server-implementation.md) §7/§8 已有假插件、假时钟、故障注入等基础；可测边界为 WSS 帧 + HTTP 认证端点 + 管理 socket，不提供测试专用网络端点）：① 可按 [deployment.md](deployment.md) §5 键指定 `state.dir`/`runtime.dir`/`workspaceRoot`/`listen.addr`/`listen.port`/`pwa.origin` 与插件命令，测试只监听回环；② 假时钟/测试构建用于缩短 TTL、保留期、退避，默认值按裁决另测；③ 稳定的结构化控制平面日志事件名/错误码（无敏感内容）及可扫描的输出位置；④ 故障注入方式可覆盖：测试假插件、强制握手不匹配、强制流溢出/断连、kill/信号；⑤ `admin.sock` 与 CLI 可自动化：`platform status`（就绪、Session、插件/能力健康）、`pair`、`devices list/revoke` 输出可机读；测试可经真实本地 socket 或测试替身；⑥ fixture/seed 与重置脚本或步骤；⑦ 给客户端 Mock 用的 `pkg/protocol` golden frames 或共享编解码/样例；⑧ P0 的本地健康检查用 `platform status`（经 `admin.sock`）；`platform doctor` 可在 M1 后增加，不新增远程 admin API、不记录敏感信息。

**客户端实现需提供**：① 可注入 WebSocket/时钟/退避与测试端点配置；② 与真实服务端共用的 Mock 协议 fixtures/一致性测试（含 Close code、认证端点/错误体、P1363 样例、`result.streams` 自动附着顺序）；③ 不暴露凭据的可测边界（E2E 通过 UI/可访问性选择器或仅测试构建的调试状态，禁止 token 进 DOM）；④ 可审计的构建产物/CSP 配置、Service Worker 策略与版本、本地存储 schema 版本；⑤ Android 真机手动矩阵模板与构建 hash 展示；⑥ fragment 清理、`onAck`/`drain`、成对流过期重建的测试接口。

**与部署文档的 smoke test 衔接**：[deployment.md](deployment.md) §7 的验收表是部署基线，测试计划沿用其七项并编号：SMOKE-01 安装/服务（服务 active、`platform status` 经 `admin.sock` 可读、仅 127.0.0.1 监听、插件握手）；SMOKE-02 HTTPS 入口（证书受信任、静态资源/认证端点/`/ws` 同源、Tailscale 目标正确、非 tailnet/公网不可达）；SMOKE-03 配对（一次性/过期/未知码、`#pair=` 清除、含码 URL 不落日志、设备列表）；SMOKE-04 认证恢复（重启后自动换 token、撤销保留 `revokedAtMs` 并关闭活跃连接、后续以 `auth.revoked` 被拒）；SMOKE-05 终端（两实例互不影响、窗口内恢复、越窗 reset、重启后失效可新建）；SMOKE-06 文件（浏览/上传/下载校验、越根拒绝、关闭 View 不停止文件实例）；SMOKE-07 暴露检查（无公网/局域网监听、无明文回退/自签例外）。测试计划追加 SMOKE-08 错误 Origin/无效 token 被拒、SMOKE-09 无遥测/无意外出站与日志脱敏扫描。部署 smoke 全部通过是 M4 前置。

**交接**：`server-implementation.md`、`client-implementation.md`、`deployment.md` 已落盘，接口名/路径/配置键按主会话裁决与本页对齐；实现期新发现的规格问题回报主会话，不直接改设计文档。测试负责人维护用例 ID 与结果归档。

## 11. 实现期验证（已裁决，不再作为设计待确认）

主会话 2026-12-18 已裁决本页此前列出的全部跨文档项（[plan/README](README.md) 的“主会话裁决”；close code 与一次刷新、配对 API/P1363/fragment、`result.streams` 自动附着、attach 游标/`fromSeq`/重复 attach、1 MiB/流、`limits` 五字段、`onAck`/`drain`、成对流整对重建、`pty.create` 对账、`devices.json`/`state.json` 损坏拒绝启动、撤销 tombstone/活跃连接关闭、`admin.sock`、限速不信任转发头等）。以下只在实现/验收期实测并冻结，不再改变设计口径：

1. **Android 实机与自动化**：中文 IME 组合与提交、软键盘/蓝牙键盘、剪贴板权限被拒、文件选择器、Blob 下载、锁屏/后台/回前台、Wi-Fi↔热点切换、Tailscale 重连、多标签页、PWA 安装/更新；哪些可由 adb/Chrome DevTools 自动化、哪些走手工矩阵，以及最低 Android/Chrome 版本，由实现期实测冻结。需真机资源；本环境不能 `sudo`，Tailscale/netem/填盘/系统服务重启由部署者或专用测试机执行。
2. **CSP 与 xterm.js/同源 WSS**：在 Android Chrome 实测严格 CSP 下 xterm.js 的样式/字体/worker 需求，冻结最小策略（优先 external CSS、无 eval；仅在确需时放宽 `style-src` 并记录原因）；验证 `connect-src 'self'` 对 `/ws` 的匹配。Service Worker 是否启用、只缓存静态资源与版本更新的策略在实测后冻结，不得缓存业务数据/凭据。
3. **后台节流与终端 ack**：xterm 写入完成回调/`onFrame` 在后台标签可能被节流；需实测服务端背压、保留期与流过期后的 `reset` 体验，确认不提前 ack、不显示假存活；后台恢复以整对重建为准。
4. **性能/8 h/RDP/资源阈值**：RDP 对照基线尚未测量；调研建议值需 POC 校准，本计划不写死数值。M4 需实测并校准带宽/交互延迟/启动/重连、`PERF-*`、8 h soak、每流 1 MiB 保留与 256 KiB 窗口的实际边界、总流数/总缓存、插件退避、单文件/工作区配额与 PWA Blob 内存限制；阈值冻结方案由主会话在 M4 前确认。
5. **Tailscale Serve 反代下实际行为**：验证限速在来源 IP 失真（回环/代理）与伪造 `X-Forwarded-For` 下仍按配对码哈希/deviceId/全局计数生效；在真实入口复测端点、Origin、心跳/超时、TLS/同源连接与部署 smoke，并评估中继路径可复现性（裁决已定，此处只验证实现与部署）。
6. **本地诊断与恢复演练**：P0 用 `platform status`（经 `admin.sock`）做本地健康检查；`platform doctor`/额外健康端点是否在 M1 后增加由实现决定，不替代 status、不新增远程管理面。演练 `state.json`+`devices.json`+工作区备份恢复、fragment/IndexedDB 源变化后的重新配对流程。
7. **测试工具链落地**：假插件/假时钟、`pkg/protocol` golden frames、客户端 fake-server、`admin.sock` 测试替身、Android 手动矩阵与 CI 集成是否按 §5/§10 可用；工具缺口须在里程碑记录，不能降低验收口径。
8. **UI 行为冻结**：`outcome:"unknown"` 提示、删除/覆盖/结束终端确认文案、终端 Tab 关闭的 UI 默认等由产品/客户端实现冻结后固化 E2E 断言；本页 AC 用例按明确 `stop` 与“关闭 View 不停止实例”验证，不预设尚未冻结的 UI 默认。
