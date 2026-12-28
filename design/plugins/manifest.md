# 插件 manifest（v1）

| 项目 | 内容 |
|---|---|
| 状态 | P1 设计基线（2026-12-19） |
| 日期 | 2026-12-19 |
| 相关文档 | [插件管理规范](manager.md)、[包与分发](package.md)、[模式](modes.md)、[客户端扩展](../client/extensions.md)、[决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md) |

本文定义插件包声明的字段。P0 的两个首方插件使用内置等价元数据，不从磁盘加载完整 manifest；P1 起外部插件使用本文冻结的 manifest v1。包格式、仓库签名、安装/启用/回滚与动态装载的规范见 [manager.md](manager.md)，字段名和规则以本文及该规范为准。

## 顶层结构

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `manifestVersion` | int | 是 | 本 manifest 格式版本；P1 冻结为 `1` |
| `id` | string | 是 | 插件稳定唯一 ID（与能力 ID 不同） |
| `name` | string | 是 | 展示名（多语言资源可选） |
| `version` | string | 是 | 插件语义化版本 |
| `description` | string | 否 | 简要说明 |
| `license` | string | 否 | 许可证标识 |
| `serverApi` | string | 是 | 兼容的服务端 API 范围（如 `>=1 <2`） |
| `capabilities` | string[] | 否 | 提供的能力契约 ID（可多个，如 `["pty.v1","foo.v1"]`）；P1 可启用插件至少声明一个能力 |
| `runtime` | object | 是 | 服务端插件运行方式 |
| `permissions` | object | 是 | 所需权限（显式声明；默认无权限） |
| `hostApi` | string[] | 否 | 需要的服务端 Host API 方法/分组（如 `session.get`、`streams`、`instances`）；未声明调用在 P1 被拒绝 |
| `limits` | object | 否 | 启动超时、健康检查等运行限制 |
| `clientExtension` | object | 否 | Extension 模式的客户端扩展；P1 支持 `declarative`/`web`，P2 支持 `webview`/`native` |

## `runtime`

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `type` | string | 是 | `process`（P1 唯一实现）或未来的 `container`；P1 外部插件必须为 `process` |
| `command` | string | 是 | 包内相对可执行路径；由 pluginhost 直接 exec，不经 shell/PATH；不得指向包外 |
| `args` | string[] | 否 | 传给 `command` 的参数；不经过 shell |
| `workDir` | string | 否 | 工作目录；P1 如使用必须是包内相对路径（不得为宿主绝对路径） |
| `env` | object | 否 | manifest 显式允许的环境变量；外部插件不继承完整宿主环境 |
| `user` | string | 否 | 运行用户/UID（未来容器/独立 UID 阶段；P1 同 UID，不使用此字段授权） |
| `resources` | object | 否 | `cpu`、`memory`、`pids`、`tmpDisk` 等限额（未来） |

## `capabilities` 与 `hostApi`

- `capabilities` 列出本插件实现的能力契约 ID；ID 含主版本。内核/插件管理器校验“声明的能力 = 实际注册的能力”，缺失或额外都禁用该插件并报错。
- P1 单 capability 只允许一个启用提供者（内置插件不可被覆盖）；多实现选择策略不在 P1 实现。
- `hostApi` 列出需要调用的 Host API 分组/方法（如 `session.get`、`streams`、`instances`）。**P1 在 Host API 层按此允许列表强制执行**；未声明/不允许的方法返回 `permission.denied`。首方插件也需声明其使用的方法。
- 插件可以同时声明多个能力；一个能力只能由一个插件提供。

## `permissions`

权限默认拒绝；字段缺失表示不需要。P0 首方插件被视为可信，但声明结构应提前建立：

| 字段 | 说明 |
|---|---|
| `filesystem` | 允许访问的卷/路径与读写模式；工作区根、插件数据目录等由平台授予 |
| `devices` | 允许的设备类别/白名单（串口/烧录等后续能力；P0 不使用） |
| `network` | 出站网络权限（无网络/指定主机等）；P0 插件默认无网络需求 |
| `clipboard` | 剪贴板读写（服务端插件 P0 不需要） |
| `screenCapture` / `inputInjection` | 屏幕采集/输入注入（后续 GUI 兜底/远程控制；高风险） |
| `persistentStorage` | 需要平台提供的持久存储（P0 不提供插件持久数据） |

- 安装/启用时展示权限清单；权限变更需要重新确认。
- P1 受信任插件同 UID 运行；以上 `permissions` 在 P1 是声明/展示，**不是 OS 权限隔离**。真正强制执行的是 Host API 允许列表、能力归属、实例/流归属及平台控制面；详见 [manager.md](manager.md)。
- 被 Curated 的首方插件也不应声明不需要的权限；Host API 调用仍按权限检查。
- 客户端扩展权限只在其宿主和客户端 Host API 中生效，不能绕过服务端内核权限。

## `limits` 与健康

- 启动超时、健康检查/心跳间隔、空闲策略等可作为 manifest 的提示；最终限制由平台配置上限约束，插件不能自授权限或绕过上限。
- 健康检查由插件宿主实现（进程存活、本地 RPC ping、握手）；manifest 不需要声明 socket 路径/密钥，这些由内核分配。

## `clientExtension`（P1/P2）

| 字段 | 说明 |
|---|---|
| `version` | 客户端扩展版本；与包版本一起声明 |
| `mode` | `declarative` / `web`（P1）；`webview` / `native`（P2；P1 拒绝/禁用） |
| `entry` | 包内 `client/` 下的静态资源入口；P1 不允许远程 URL |
| `permissions` / `hostApi` | 客户端侧需要的 Host API 权限与扩展接口权限；由客户端宿主按允许列表裁剪 |

P0 不实现 `clientExtension` 运行时；P1 只实现 `declarative`/`web`，不得把 `webview`/`native` 当作可用模式，也不能伪装成 Capability。P1 客户端扩展的安全/资源/视图规则见 [client/extensions.md](../client/extensions.md)。

## 校验规则

- 必填字段缺失、版本格式非法、能力 ID/插件 ID 冲突、manifest 校验和/签名不匹配 → 拒绝安装/启用，给出明确诊断。
- 未知字段：同一 `manifestVersion` 内可忽略并记录警告；未知权限、未知 `runtime.type` 或未知 `clientExtension.mode` 不能猜测启用，必须拒绝/禁用。
- 能力契约不兼容/服务端 API 不在范围 → 禁用并提示升级或安装匹配版本，不做自动降级。
- P1 安装器、签名索引、包限制和原子更新规则见 [manager.md](manager.md)。
