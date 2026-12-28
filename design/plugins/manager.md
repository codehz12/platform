# 插件管理与仓库（P1）

| 项目 | 内容 |
|---|---|
| 状态 | P1 设计基线（2026-12-19） |
| 日期 | 2026-12-19 |
| 范围 | P1 插件包/manifest v1、受信任仓库与签名、plugin-store、操作 API、动态 catalog/pluginhost、Host API 策略、审计与安全边界 |
| 相关文档 | [决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)、[manifest](manifest.md)、[包与分发](package.md)、[模式](modes.md)、[插件宿主](../server/plugins/README.md)、[Host API](../server/plugins/host-api.md)、[权限](../security/permissions.md)、[沙箱](../security/sandbox.md)、[审计](../security/audit.md)、[客户端扩展](../client/extensions.md) |

本文是 P1 插件管理与外部插件包的规范。P0 内置插件仍按 [插件设计](README.md) 的原有形态运行；从 P1 起，外部插件由 `pluginmgr` 管理并动态装载。AdminService 的线协议与角色配置由决策 0005/admin 文档并行定义，本页只固定插件操作语义、`platform.admin.v1` 能力和管理范围；落地前必须核对两处一致。

## 1. 范围与信任边界

- `pluginmgr` 是 `platformd` 的核心服务，不是插件；它拥有仓库配置/实时索引验证、`plugin-store`、已安装目录、启停状态、操作串行化和 pluginhost 目标 spec。内核不解析插件业务 payload，也不把插件管理做成普通客户端能力。
- P1 只接受**受信任的**插件：内置插件或来自本地配置的 curated 签名仓库、经本地管理员信任的插件。P1 不提供未经沙箱的任意第三方插件市场。
- P1 插件与服务端同 UID 运行，`pluginhost` 的进程隔离不是 OS 安全隔离。`manifest.permissions`（filesystem/devices/network 等）在 P1 是声明和安装展示，**不由 OS 强制**；真正强制执行的是能力归属、Host API 方法允许列表、实例/流归属和平台控制面约束。安装界面/文档不得声称已有 OS 沙箱。
- 不假设 `bwrap`、user namespace 或 rootless 容器可用。后续 `runtime.type=container`（rootless OCI 等）是独立后端；运行时不可用时对 untrusted 插件 fail closed，不回退到“同 UID 但声称隔离”。P1 只有 `runtime.type=process`。
- 仓库 URL/公钥、配对、设备角色和本地信任决定只允许本地管理员操作。远端管理员只能使用已配置的 `repoId`、插件 ID 和版本。
- P1 不包含：完整市场后端/社区仓库、自动后台更新、插件原生客户端扩展、OS 容器沙箱、内置插件热替换、插件间直接 RPC。

## 2. Manifest v1（定稿增补）

基础字段仍见 [manifest.md](manifest.md)。P1 对本版的要求：

| 字段 | P1 规则 |
|---|---|
| `manifestVersion` | 必须为 `1` |
| `id` | 稳定全局唯一；同一安装实例的包、catalog、数据目录使用同一 ID；不得与内置插件 ID 冲突 |
| `version` | 语义化版本；同一插件可并存多个版本目录，但只有一个 active 版本 |
| `serverApi` | 必填范围；P1 平台 API 版本为 `1`；不兼容的包可被下载但不可启用，必须给出 `serverApi` 诊断 |
| `capabilities` | 字符串数组，可多个；P1 启用插件至少声明一个能力（当前 pluginhost 不支持零能力插件）；能力 ID 按能力契约校验 |
| `hostApi` | 显式允许列表（方法或已定义分组，如 `session.get`、`instances`、`streams`）；未声明的 Host API 调用必须被拒绝 |
| `runtime` | P1 必须 `type="process"`；`command` 是包内相对路径，不由 shell 解释；`args`、`env` 由 manifest 给出 |
| `runtime.env` | 只允许 manifest 显式列出的变量；外部插件不得继承完整宿主环境（尤其服务端 secret/token）；实现可加安全默认值（如必要 PATH/时区） |
| `permissions` | 声明式；P1 用于展示/安装确认，不伪装成 OS 权限；未知权限键拒绝 |
| `limits` | 可选的运行提示；平台有最终上限，插件不能自授权限 |
| `clientExtension` | 可选；`mode` 为 `declarative`、`web`、`webview`、`native`；P1 只实现/启用前两种，后两种保留给 P2；`entry` 必须在包内 `client/` 下 |
| 未知字段 | 同一 `manifestVersion` 内可忽略并记录 warning；未知 `runtime.type`、未知权限键、未知 `clientExtension.mode` 不得猜测，必须拒绝/禁用 |

- 包的 manifest 中的 `id`/`version`/能力/权限/扩展声明必须与索引中的对应项一致；不一致视为包校验失败。
- 握手时 `hello` 实际声明的 capability 集合必须与 manifest/catalog 中的声明**完全一致**（不是子集）；否则插件被禁用并报告 `plugin.incompatible`/`capability.version`，不自动降级。
- 平台 API 版本与 manifest 格式版本均是硬校验；平台升级后不兼容插件不得静默加载。

### 包格式

P1 包为一个普通 `.tar.gz`：

```text
manifest.json
bin/<executable>           # runtime.command 指向包内普通文件
client/...                 # 可选；P1 clientExtension 静态资源，不得引用远程脚本
```

- 解压前限制压缩包与解压后总大小/文件数；拒绝绝对路径、`..`、符号链接、硬链接、设备文件、setuid/setgid/sticky 位和非普通文件；拒绝逃出包根的路径。`command` 必须是包内相对路径且最终为可执行普通文件。
- 保存的文件模式由安装器规范化；插件代码目录只读（同一 UID 的进程仍能在系统层面写文件，见沙箱边界；安装器不授予写权限）。包解压到 staging，校验/原子改名后才进入 store。
- P1 `clientExtension` 资源必须是包内 `client/` 的静态资源；不允许在扩展中直接加载任意远程 URL（现有外部 Web 应用属于 P2 WebView/受控代理讨论）。

## 3. 仓库索引、签名与本地信任

仓库索引是静态 JSON；本地管理员在 `platformd` 本地配置/管理仓库 URL 与受信任公钥，远端不能修改。建议 schema（字段名在 P1 冻结）：

```json
{
  "schema": 1,
  "repoId": "curated",
  "generatedAt": "2026-12-19T00:00:00Z",
  "expiresAt": "2027-01-19T00:00:00Z",
  "plugins": [{
    "id": "dev.example.foo",
    "name": "Foo",
    "summary": "Optional description",
    "versions": [{
      "version": "1.0.0",
      "serverApi": ">=1 <2",
      "capabilities": ["foo.v1"],
      "hostApi": ["session.get", "instances", "streams"],
      "permissions": {"filesystem": ["workspace"]},
      "package": {"url": "https://example.invalid/foo-1.0.0.tgz", "sha256": "lowercase-hex", "size": 1234},
      "clientExtension": {"mode": "web", "entry": "client/index.html", "clientApi": ">=1 <2"}
    }]
  }]
}
```

- 索引以 **Ed25519** 对原始索引字节签名；签名文件为同目录 `<index>.sig`（detached，原样持有签名字节）。本地配置固定一个或多个受信任公钥；验签可用任一已固定 key，key 轮换由本地管理员完成。签名/版本/索引格式不匹配时拒绝该仓库视图。
- 包完整性以已签名索引中的 `sha256` 和 `size` 为准（SHA-256，小写十六进制，单位字节）；下载后必须核对。P1 不要求 publisher 独立签名；允许后续增加，但不得替代索引签名。
- `package.url` 接受 HTTPS 或相对于索引 URL 的路径（解析后必须为 HTTPS），不得带 userinfo；索引/包下载限制超时、大小和重定向；不接受客户端提交任意 URL。仓库 URL/公钥的变化是本地管理操作，受审计但不属于远端插件操作 API。
- `expiresAt` 过期的索引不能用于新安装/更新；已安装插件仍可 list/enable/disable，除非本地策略另有规定。索引序号/防回滚可在后续增加，P1 至少拒绝明显过期或签名不适用的索引。
- 能力冲突：P1 单 capability 只允许一个启用提供者。安装时检查 catalog 中已启用插件/内置插件；冲突返回 `plugin.capability_conflict`。更新同一插件或停用旧提供者后才允许切换；当前不允许 UI 任意选择多实现。
- 内置插件是只读 catalog 项，不通过仓库安装、启用、禁用、移除或回滚。内置 capability 不得被外部插件声明；外部插件可提供新 capability，或由后续更新平台契约决定如何复用标准能力。

## 4. plugin-store 与版本存储

P1 新增独立目录，不复用当前临时数据目录：

```text
<stateDir>/plugin-store/
  catalog.json                 # schema、installed/enabled/active/previous、来源与哈希；原子写
  packages/<pluginId>/<version>/manifest.json + bin/ + client/
  staging/                     # 下载/解压/校验中的临时包
```

- 当前 `<stateDir>/plugins/<pluginId>/` 仍是每次启动前清空的**临时运行时数据**（见 [存储设计](../server/storage.md)），不得放插件代码、catalog 或启用状态。`design/server/storage.md` 的 P1 布局说明需后续补充；P1 实现以本页为准，落地前核对。
- `catalog.json` 建议记录每个插件：`enabled`、`activeVersion`、`previousVersion`、按版本的 `sourceRepoId`、`sha256`、安装时间、manifest 摘要/扩展信息。安装完成后保留至少上一版本用于显式 rollback；`plugins.remove` 删除该插件的已安装版本（可要求确认）；没有 rollback 目标时返回 `plugin.not_installed`/`plugin.version_not_found`。
- 所有写入使用临时文件/目录 + 原子 rename；中途失败不留下半解压的 active 版本；启动时清理 staging、检测损坏。catalog 损坏不得静默清空已安装插件；应 fail closed 并给出可诊断信息，由本地管理员修复/重新安装。
- 权限：store、版本目录、catalog 为 0700/0600 或等价私有模式；不跟随符号链接。插件运行时数据目录可由当前 `store.PreparePluginDir` 语义继续清空。
- 持久化插件业务数据、插件配置或跨重启状态不在 P1 范围；需要时新增独立 plugin-data 目录与 manifest 字段，不能复用临时数据目录。

## 5. 管理操作与 API

本地 `admin.sock` 与远端 `platform.admin.v1` 使用同一操作语义；本地 CLI 是最终管理入口，远端只对 `admin` 角色开放。具体 AdminService 参数编码、角色配置键和 CLI 名称由决策 0005/admin 文档定义；下列操作名/语义为 P1 规定的边界。所有插件管理操作（包括只读的 `plugins.list`/`plugins.available`/`plugins.operation`）对远端都要求 `admin` 角色；`operator` 不得调用插件管理能力。

| 操作 | 输入 | 语义 |
|---|---|---|
| `plugins.list` | 无/过滤 | 返回内置与已安装插件（来源、版本、enabled、active、能力、权限摘要、健康/错误）；不含秘密路径或 token |
| `plugins.available` | 可选 `repoId` | 实时获取并验证已配置仓库索引摘要（无持久缓存）；不下载/执行包；远端不能传入 URL/公钥 |
| `plugins.install` | `{repoId, pluginId, version, enable?}` | 校验索引/签名/哈希/包/manifest/兼容/冲突；写入 store；enable 时动态装载；返回操作 ID |
| `plugins.update` | `{pluginId, version?, repoId?}` | 同上并切换 active 版本；启用插件会重启/切换；失败恢复旧 active 并报告 |
| `plugins.enable` | `{pluginId, version?}` | 装载最近启用/指定版本；需健康握手；成功后能力可见；失败保留诊断且不报告成功 |
| `plugins.disable` | `{pluginId}` | 停止插件并清理实例/流；保留包与安装状态 |
| `plugins.remove` | `{pluginId}` | 停止并移除已安装版本/active 指针；不可 remove 内置插件 |
| `plugins.rollback` | `{pluginId, version}` | 切到已安装版本并重新装载；失败恢复切换前状态 |
| `plugins.operation` | `{operationId}` | 查询异步操作状态/阶段/错误；不含下载凭据 |

- install/update/enable/disable/remove/rollback 是串行的 catalog 变更：同一时刻最多一个变更操作；并发请求返回 `plugin.operation_in_progress`。读取类操作可并行。
- 变更操作返回 `operationId`（也可在完成很快时附最终结果）；状态至少包含 `queued/running/succeeded/failed` 与阶段（download/verify/extract/validate/store/reconcile）。失败必须给出插件错误码且不宣称成功。下载/校验失败不改变 active 版本。
- 仓库配置、刷新索引、公钥增删仅本地管理员可做；远端 `plugins.available` 每次实时获取并验证索引（无持久缓存）。远端不得访问 `admin.sock`，也不得把请求代理为任意本地 RPC。
- 审计：每个变更记录 actor（本地/设备 ID+角色）、操作、插件 ID/版本/repoId、结果与错误码；不记录完整包 URL 查询串、环境值、内容/业务数据。沿用 [审计](../security/audit.md) 的本地日志边界。
- 错误码（P1 约定；新增错误需同步协议/客户端）：`plugin.not_found`、`plugin.not_installed`、`plugin.already_installed`、`plugin.version_not_found`、`plugin.invalid_manifest`、`plugin.incompatible`、`plugin.capability_conflict`、`plugin.signature_invalid`、`plugin.hash_mismatch`、`plugin.download_failed`、`plugin.operation_in_progress`、`plugin.operation_not_found`、`plugin.disabled`、`permission.denied`、`capability.unavailable`。
- install 数据流：本地/远端管理员请求 → AdminService/pluginmgr 校验角色与仓库 → 取签名索引 → 下载/校验大小与 SHA-256/验签 → 安全解压到 staging → 校验 manifest/版本/能力冲突 → 写 store/catalog → 可选 enable → pluginhost `Reconcile` → 审计/操作完成。更新失败按旧版本回滚；任何失败不留下 half-active 状态。
- 角色与默认关闭：`admin`/`operator` 由本地管理员授予；旧设备为 `operator`。未显式授予 admin 设备时，`platform.admin.v1` 不被任何设备使用。admin 可以执行上表操作，但不能通过 `platform.admin.v1` 调整角色、配对/撤销设备、仓库 URL/公钥。具体对齐见 [决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md) 与并行中的决策 0005/admin 文档。

## 6. 动态 catalog 与 pluginhost 生命周期

当前 P0 的 `pluginhost.Manager` 从 `config.Plugins` 读取静态集合，`kernel.resolvePlugin` 每次扫描配置，`hostapi.SetCapabilities` 是静态单能力映射。P1 改造为动态 provider 模型：

```text
pluginmgr（core） ──目标 spec──▶ pluginhost（进程监管/握手/健康）
        │                              │
        └── ProviderDirectory ◀────────┘
kernel / hostapi ──查询当前 provider/权限策略──▶ pluginmgr/catalog
```

- 新的 spec 至少含 `id`、`version`、`capabilities []string`、`hostApi []string`、包内 `command`/`args`、来源与信任级别。pluginhost 不再直接读取 TOML 中的静态插件 map；内置插件的 spec 由平台生成，外部来自 pluginmgr catalog。
- 建议接口：`Start(ctx, []Spec)`、`Reconcile(ctx, []Spec)`（按 ID/版本/能力/命令等 diff）、`Provider(capability) (pluginID, ok)`、`Stop()`。启动时加载内置 + 已启用外部；外部启动失败不阻断其他插件或内置能力。
- Reconcile 规则：新增插件启动；移除/禁用停止并释放；版本/命令/能力变化先停止旧实例再启动新实例；未变化不动。旧插件实例被注销，关联流结束/失败，在途请求返回 `capability.unavailable`。停用/更新/移除是管理动作，**不得进入崩溃自动重试**；建议生命周期回调携带原因（disabled/update/removed/crash）。握手不兼容继续走现有禁用/诊断规则，但状态需要能被 pluginmgr 读取。
- 更新失败：pluginmgr 尝试恢复上一个 active 版本并重新 reconcile；旧实例不会恢复。更新/回滚的失败可能仍使当前插件短暂不可用，UI 必须把结果与客户端影响说清楚。
- 能力变更对连接：`welcome.capabilities` 是握手时快照。P1 安装/启用新插件后，现有连接不会自动出现新能力；管理 UI/客户端应重连/重新握手或依赖新连接。被禁用/移除的能力在现有连接上的请求返回 `capability.unavailable`，流按平台流规则失效/结束。是否增加 `platform.v1` 能力刷新/事件留待后续协议设计，不作为首个切片要求。
- Host API 策略：pluginhost 将 manifest 的 `hostApi` 交给 hostapi；hostapi 按插件 ID + 方法检查允许列表，并要求 capability 属于该插件；未声明/不允许的方法返回 `permission.denied`。`host.session.get` 也需声明/授权（内置插件继续允许）；P1 不新增任意 Host API。插件不能访问其他插件的实例/流、不能直接持有客户端连接或取得设备凭据。
- 外部进程启动：使用包内绝对路径，不经 shell/PATH；不继承宿主全部 env（仅 manifest 允许项 + 必要安全项）；继续传 `--socket`/`--data-dir`，数据目录仍按 P0 语义准备/清空；stdout/stderr 由宿主收集。P1 不假设独立 UID/cgroup；资源控制限于进程组、超时、重启退避、日志行限制、包/下载/解压大小和操作并发。
- 原始 `config.Plugins` 可作为内置插件声明继续存在，但不再作为外部插件 catalog 的唯一来源；P1 需避免把同一插件/能力同时声明成内置和外部。`platformd` 启动顺序：加载/验证 plugin-store → 生成目标 catalog → 构建 Host API 策略/provider → 启动 pluginhost → kernel 对外。`admin` 服务在 pluginhost 可用后接受操作。

## 7. 安全、限制与 P1 非目标

- **信任边界**：P1 签名仓库/本地信任决定是插件代码的信任根；签名索引保护包哈希/版本，但不提供运行时隔离。被恶意/受控插件利用的仍是服务端用户权限；P1 的安装/启用 UI 必须展示“同 UID、无 OS 沙箱”的事实。
- **网络**：pluginmgr 需要访问已配置仓库的出站 HTTPS；仓库 URL/公钥本地固定；不接受请求方指定 URL，限制重定向/大小/超时。插件自身进程的网络仍按 P1 trusted 语义（不受 OS 限制）；不得把声明式 `network` 当作已隔离。
- **权限**：manifest 权限在 P1 只用于展示/确认和未来策略输入；Host API/capability/实例/流归属是真实施的控制。不得把 `permissions.filesystem` 宣传成 OS 文件系统隔离。
- **审计**：安装/更新/回滚/启停/移除、来源/版本/哈希结果、失败原因；不记录凭据、秘密环境、业务 payload。成功/失败操作应有可诊断错误，但不暴露任意宿主绝对路径给远端。
- **兼容性**：旧 P0 客户端在没有 Extension 时仍使用 pty/fs 内置 Renderer；有外部能力但无对应客户端扩展时不显示可用 UI（客户端能力列表可包含 capability；Renderer/Extension 兼容性由客户端声明）。P1 不自动卸载不兼容插件，只禁用并报告。
- **P1 明确不做**：活跃插件升级时的跨版本实例迁移、零 downtime 热切换、插件间数据共享、市场评分/评论/支付、自动更新、社区未验证仓库、浏览器/原生插件代码分发、任意 Web 应用代理、OS 沙箱。 

## 8. 待同步

- 决策 0005/admin 文档：AdminService 传输、`platform.admin.v1` 参数/结果细节、角色字段和 CLI 精确命令。
- `design/server/storage.md`：补充 `plugin-store` 目录与保留上一版本/回滚语义；当前临时数据目录语义不变。
- 协议文档：声明式 Extension 的目录/视图查询、客户端能力是否包含扩展、`platform.v1` 刷新/事件策略（若实现需要）需后续冻结。
- `design/security/*`：P1 角色、远端管理、插件安装审计和“无 OS 沙箱”状态需同步到权限/沙箱/审计文档。
