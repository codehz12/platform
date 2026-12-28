# 0006 · P1 插件管理、客户端扩展与原生 Android 壳

| 项目 | 内容 |
|---|---|
| 状态 | **P1 设计基线（2026-12-19，用户确认 P1 方向）** |
| 日期 | 2026-12-19 |
| 范围 | P1 外部插件包/受信任仓库/生命周期、远端插件管理角色与通道、客户端 Extension 运行时、P2 原生 Android 壳规划 |
| 相关文档 | [插件管理规范](../plugins/manager.md)、[插件设计](../plugins/README.md)、[客户端扩展](../client/extensions.md)、[原生 Android 壳](../client/android-shell.md)、[权限模型](../security/permissions.md)、[沙箱](../security/sandbox.md)、[审计](../security/audit.md)、[决策 0003](0003-android-twa-launcher.md) |

## 背景

P0 的插件只有两个内置、同 UID 的首方插件（`pty`、`fs`）；`platformd` 从内置配置静态加载，配置不能增加第三方插件，客户端也没有 Extension 运行时。用户确认 P1 需要更易用的插件管理（类似 DSH 的安装/启用/停用/卸载，一次点击即可从 Android 安装和更新），并同意现在开始规划未来的原生 Android 客户端。

现有 `design/plugins/` 已有 manifest、包和 Capability/Extension 的草案，但尚未实现安装器、仓库、动态 catalog、插件管理器或客户端扩展宿主。P1 的核心不是在 P0 协议上另起一套业务层，而是把“插件”从静态首方代码升级为可分发、可验证、可管理的部署单位。

## 选项与判断

### A. 保持内置插件，只加 UI 管理外壳（不采用）

无法安装/升级/卸载真实插件，也不能支持外部客户端扩展；只能改变展示，不能解决可扩展性。

### B. 任意 URL/任意二进制一键安装（不采用）

外部插件以服务端用户身份运行；当前 `bwrap`/user namespace 不保证可用，P0 插件没有安全沙箱。把任意包下载并执行会把单用户服务端变成不可控代码执行入口，也会把 Android 管理员设备失陷放大为宿主失陷。

### C. 受信任签名仓库 + 内置 plugin manager + P1 受限 Extension + P2 原生壳（采用）

- 服务端内置 `pluginmgr` 核心服务，管理签名仓库、包存储、catalog 和生命周期；P1 仅接受受信任、策展/签名的插件，明确声明“同 UID、无 OS 沙箱”。
- 远端插件操作通过 `platform.admin.v1` 管理员能力和 `admin` 设备角色，与本地 `admin.sock` CLI 共享语义；默认不向任何设备开放，配对、角色、仓库 URL/公钥只允许本地操作。
- P1 客户端扩展只做 `declarative` 与 `web`（iframe/隔离/短时 token）；`webview` 与 `native` 扩展留到 P2。
- 原生 Android 采用 **WebView 包装现有 PWA + native bridge** 的混合壳，保留 TWA 作为兼容/回退入口；不做全原生 Compose 重写。

## 决定

1. **插件管理是平台核心服务，不是插件。** 新增 `pluginmgr`（运行在 `platformd` 内），拥有仓库客户端、已安装插件目录、启停状态、操作序列和生命周期协调。`pluginhost`、`kernel`、`hostapi` 改为消费动态 catalog/provider 与每插件策略；内核不解析插件业务 payload。规范见 [插件管理规范](../plugins/manager.md)。

2. **内置插件保持只读；外部插件使用独立存储。** `pty`/`fs` 继续随发布集内置、不可远程卸载或覆盖。`plugin-store` 位于 `<stateDir>/plugin-store/`，与当前启动前清空的 `<stateDir>/plugins/<pluginId>/` 运行时数据目录分离；包、catalog、启停状态与临时数据不得混用。

3. **Manifest v1 与包格式。** Manifest 冻结为 `manifestVersion: 1`，支持**多 capability**、包内相对 `runtime.command`、显式 `hostApi` 允许列表、声明式 `permissions` 和可选 `clientExtension`。P1 包为 `.tar.gz`，包含 `manifest.json`、`bin/` 和可选 `client/`；拒绝越界路径、符号/硬链接、超限解压和不安全文件模式。规范见 [manager.md](../plugins/manager.md)。

4. **受信任仓库与签名。** 仓库索引是静态 JSON，使用 **Ed25519** 对索引原始字节签名；仓库 URL 与公钥在本地配置/本地管理员处固定，package 的 SHA-256 和大小来自已签名索引。远端只能选择已配置的 `repoId`、`pluginId` 和版本，**不得传入任意 URL 或公钥**。P1 不实现完整市场后端/社区仓库，只提供策展签名索引的基础。更新、回滚、失败恢复、原子写和包校验规则见 [manager.md](../plugins/manager.md)。

5. **P1 信任级别只有 trusted；不假装有沙箱。** P1 仅允许 curated/签名仓库中的受信任插件或本地管理员显式信任的包。插件仍以服务端同一 UID 运行；manifest 的 `filesystem`/`devices`/`network` 等权限在 P1 只是声明与展示，**只有 Host API 调用、能力归属和平台控制面约束真正强制执行**。不依赖 `bwrap`/user namespace；容器运行时作为后续 `runtime.type=container` 可选后端，不可用时拒绝启用 untrusted，不降级为假沙箱。旧插件/新插件的数据、日志、资源和进程限制边界见 [manager.md](../plugins/manager.md)。

6. **动态 catalog 与生命周期。** `pluginmgr` 生成“内置 + 已启用外部插件”的目标 spec，`pluginhost` 支持多能力握手、`Start`/`Reconcile` 动态启停与健康状态。更新、停用、移除必须清理受影响插件的实例和流，并让在途请求、连接收到明确的 `capability.unavailable`/流失效，不得静默继续使用旧插件实例。新能力通过新连接/重新握手对客户端可见；P1 不要求向现有连接推送能力变更事件。`pluginmgr` 操作串行化，安装/更新返回可查询的操作状态；失败保持上一可用版本或回滚。详见 [manager.md](../plugins/manager.md)。

7. **远端管理角色与通道。** 设备角色增加 `admin`/`operator`，P0 的既有设备迁移为 `operator`；分配/降级 `admin` 只能在本地进行（`platform pair --admin` 或本地设备管理命令），**remote admin 默认关闭**（未显式授予 admin 设备的部署没有远端插件管理入口）。保留能力名固定为 **`platform.admin.v1`**，由 AdminService 提供；`plugin install/update/enable/disable/remove/rollback` 是管理员操作，通过 AdminService/plugin manager 暴露。`operator` 的调用被拒绝。远端不得管理配对/角色/仓库 URL/公钥，不得访问本地 `admin.sock`；本地同 UID 管理仍是最终入口。所有插件管理操作写审计，具体 AdminService 线协议、角色字段与配置键与决策 0005/admin 文档并行对齐（当前挂起）。

8. **客户端 Extension 分级。** P1 实现 `declarative`（宿主按白名单数据渲染）与 `web`（iframed、独立/不透明 origin、严格 CSP、短时 view token、打包资源）；`webview`（原生 WebView 宿主）与 `native`（原生编译扩展）留到 P2。Extension 资源必须来自已签名插件包，P1 不允许在扩展中直接嵌入任意远程 URL，也不得让扩展取得设备私钥/长期 token/原始 WebSocket。规范见 [client/extensions.md](../client/extensions.md)。

9. **原生 Android 是 P2，先规划不实施。** 采用混合壳：原生 Android 外壳用 WebView 加载现有 PWA，复用 PWA 的协议、认证、Renderer 和测试；native bridge 只暴露白名单能力，WebView extension host 在 P2 引入。TWA 继续作为 Chrome 兼容/回退入口；原生壳使用**不同 applicationId**，不复用 TWA 包。WebView 与 Chrome 存储隔离，现有 TWA 的不可导出设备密钥不能迁移，原生壳需要重新配对；这是迁移的预期代价。放弃全原生 Compose 重写作为当前路线；将来只对壳层或确有需要的视图逐步 Compose 化。规划见 [client/android-shell.md](../client/android-shell.md)。

10. **P0 核心不变。** 服务端实例归属、客户端视图/布局、单 WSS、流/恢复、Capability 与内置 Renderer、`admin.sock` 本地管理边界继续有效。P1 只是把插件从“内置部署单位”升级为“可验证、可管理、可动态装载的部署单位”，不改变 P0 能力契约。P0 安全/客户端文档中“无角色/无 Extension”的表述在 P1 文档同步前按历史状态理解。

## 代价与边界

- 插件管理器、动态 pluginhost、仓库校验和客户端扩展宿主是多个新组件；不能在 P1 一次做完市场、沙箱、原生壳和全 UI。推荐先完成本地 plugin manager/动态生命周期，再开放 Android 管理页，再实现 Extension，原生壳放到 P2。
- 远端 `admin` 仍等价于服务端用户级别的软件安装权限；P0 的 `operator` 已经能通过终端取得同等用户级命令执行能力，角色主要提供管理/审计和未来细粒度控制，不应当被当作恶意设备隔离。
- 受信任仓库、签名密钥和策展名单是新的供应链信任根；公钥/仓库只能本地配置，更新失败/回滚必须可诊断。P1 不把“完成签名”宣传成“插件已被 OS 隔离”。
- Extension 的 web 模式必须真正解决 origin/iframe/token 隔离，不能以“先同源 iframe 后补安全”交付；若隔离机制未定，web 模式保持关闭，仅启用 declarative。
- 原生壳会影响设备密钥、存储、TWA 共存和用户迁移；P2 计划必须包含兼容矩阵和明确的重配对流程，不能在 P1 悄悄替换 TWA。

## 可逆性

高到中。`pluginmgr`/动态 catalog 与现有内置插件并存；P1 可关闭外部插件安装，退回纯内置形态。新增插件包、store、角色与 Extension 可保留但暂不启用；原生壳作为独立应用与 TWA 并存，可停止分发。设备角色迁移与 web Extension 隔离一旦落地，移除需要数据/兼容迁移。

## 影响

- 设计：新增 [插件管理规范](../plugins/manager.md)、[客户端扩展](../client/extensions.md)、[原生 Android 壳](../client/android-shell.md)，并增补 [插件设计](../plugins/README.md) 的 manifest/package/modes。
- 服务端：新增 `pluginmgr` 服务、仓库/签名校验、包存储与操作管理；`pluginhost` 支持多能力/动态 reconcile；`kernel`/`hostapi` 使用动态 provider 与每插件权限策略；AdminService 增加管理员操作（与决策 0005 对齐）。
- 管理面：设备 `admin`/`operator` 角色、`platform.admin.v1`、本地 CLI 管理命令；默认不开放远端管理。
- 客户端：P1 新增 declarative/web Extension 宿主与扩展视图；P2 规划 WebView 混合壳/TWA 共存。
- 安全/审计：插件来源、签名、安装/启停/回滚审计；Host API 权限按插件策略强制；明确无 OS 沙箱限制。
- 后续需同步：`design/security/permissions.md`、`design/security/sandbox.md`、`design/security/audit.md`、`design/client/README.md`/`shell.md`、`design/server/storage.md` 等 P1 角色/Extension/store 叙述；本决策不修改它们。

## 待对齐 / 开放项

- 决策 0005/admin 文档（并行编写）负责 AdminService 线协议、`platform.admin.v1` 参数结构、角色配置键与 CLI 具体名称；本页只固定角色语义、操作范围和 `platform.admin.v1` 名称。落地前检查两者一致。
- 声明式 Extension 的组件/effects schema、客户端扩展目录查询（如 `platform.v1/extensions.list`）和 web extension 的具体 origin/iframe 方案需要在协议/客户端实现文档中冻结。
- 仓库地址/公钥的本地配置键、CLI 命令名，以及 `plugin-store` 与 `design/server/storage.md` 的目录说明需要后续同步。
- P1 被测环境若没有可用容器运行时，不影响 trusted 插件路径；untrusted/container 插件从开始就 fail closed。
