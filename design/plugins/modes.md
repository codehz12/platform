# Capability 与 Extension 模式

| 项目 | 内容 |
|---|---|
| 状态 | P0 设计初稿 + P1 模式基线（2026-12-19） |
| 日期 | 2026-12-19 |
| 范围 | Capability/Extension 边界、P1 客户端扩展模式选择、P2 预留 |
| 相关文档 | [插件管理规范](manager.md)、[客户端扩展](../client/extensions.md)、[原生 Android 壳](../client/android-shell.md)、[决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)、[服务端插件宿主](../server/plugins/README.md)、[package.md](package.md)、[manifest.md](manifest.md) |

本文固定“插件能提供哪类能力/界面”的边界。P0 状态保留为历史；P1 选择与宿主规范见 [客户端扩展](../client/extensions.md)，服务端包/生命周期见 [manager.md](manager.md)。

## 两种模式

| 模式 | 接口归属 | 客户端 UI | 数据解析 | P0 | P1 |
|---|---|---|---|---|---|
| **Capability** | 平台定义的标准契约 | 平台内置 Renderer（共享） | Renderer 按契约解析 | 是：`pty.v1`、`fs.v1` | 保持；可选外部能力/内置能力不变 |
| **Extension** | 插件自己 | 插件母（Client Extension）或通用宿主 | 插件母/插件解析 | 否，保留结构 | `declarative`、`web`；`webview`/`native` 为 P2 |

Extension 的客户端承载方式（P1 只实现前两项）：

- **声明式视图（`declarative`）**：插件发组件树/数据，平台通用声明式 Renderer 执行白名单效果；不执行插件 JS。P1 默认安全模式。
- **Web（`web`）**：插件包内静态 Web 资源运行在 iframe 中，必须有独立/不透明 origin、严格 CSP、视图级短时 token 与受控 bridge；P1 不嵌入任意远程 Web 应用。
- **WebView（`webview`）**：原生 Android WebView 宿主，P2；插件可在隔离 WebView 中运行自己的前端。code-server 类应用属于后续方向。
- **客户端原生扩展（`native`）**：真正的客户端原生代码，成本最高，P2 之后评估。

**声明式/Web/WebView/屏幕流是呈现方式，不是 Capability。** 一个插件可以同时提供 Capability 和 Extension；Capability 实现不需要客户端扩展，只要平台有对应 Renderer 和契约版本。

## 判定与边界

- 出现多个实现、共享 UI、Agent/工具复用需求 → 提升为 **Capability**（如终端、文件、未来 chat）。
- UI 独特、数据私有、只是快速接现有软件 → **Extension**（如 code-server、某个 GUI 应用）。
- 平台定义的 Capability 契约由平台维护；插件不能把私有协议冒充公开 Capability。
- 内核不解析任何模式的业务 payload；Capability 的 payload 由 Renderer 解析，Extension 的私有 payload 由插件母解析。
- **P0 不做** Extension 运行时、WebView 承载、声明式视图、effects、客户端扩展；P0 客户端只有两个内置 Renderer。**P1** 实现 `declarative`/`web` 宿主，仍不做本机 WebView/native 扩展；P2 再规划 WebView/native。
- 面向 Agent 的 Tool Bridge（后续）只把平台 Capability/工具暴露给 Agent，不覆盖 Agent 自己的内部工具；P0 不做。

## 与插件包的关系

- 一个 Plugin Package 可以包含服务端插件（必需）、可选客户端扩展（Extension 模式需要）、可选私有共享契约/资源。
- 只提供 Capability 的包不需要客户端扩展；Extension 包若缺少匹配版本的客户端扩展，插件管理器应禁用并给出明确错误/升级提示，不自动降级。P1 的 `clientExtension` 资源来自签名插件包；P1 客户端只接受 `declarative`/`web`，`webview`/`native` 作为 P2 预留，不得在本机执行。
- 版本兼容、签名、仓库/安装规则见 [manager.md](manager.md)、[package.md](package.md)、[manifest.md](manifest.md)；客户端扩展的域隔离/权限见 [client/extensions.md](../client/extensions.md)；OS 沙箱边界见 [../security/sandbox.md](../security/sandbox.md)。

## P0 具体落点（历史）

- `pty.v1`、`fs.v1` 均为 Capability；实现者为两个首方服务端插件；客户端使用内置终端/文件 Renderer。
- 不定义 Extension 的 UI 入口、effects 白名单、客户端扩展加载器；这些留到后续阶段，不提前塞进 P0 代码。
- 架构上保留 Extension 位置（插件包可带客户端扩展、View 可绑定 extension），但 P0 不实现其运行时或协议。

## P1 具体落点

- P1 启用 `declarative` 与 `web` Extension 宿主；具体绑定、资源/版本、iframe/origin/token、CSP 与客户端 Host API 权限由 [client/extensions.md](../client/extensions.md) 定义。
- P1 包/仓库/生命周期由 [manager.md](manager.md) 定义；P1 单 capability 单提供者，内置 pty/fs 不变。
- `webview`/`native` 作为 P2 预留；P1 遇到这两种 mode 必须禁用/诊断，不得降级为不安全同源执行。P2 原生壳规划见 [client/android-shell.md](../client/android-shell.md)。
