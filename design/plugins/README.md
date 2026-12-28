# 插件设计

| 项目 | 内容 |
|---|---|
| 状态 | P0 设计初稿 + P1 插件管理基线（2026-12-19）+ P1.5 市场基础（2026-12-20） |
| 日期 | 2026-12-19 |
| 范围 | 插件包、manifest、Capability/Extension 模式、P1 插件管理与仓库、安装与兼容性规则 |
| 相关文档 | [P1 插件管理规范](manager.md)、[服务端插件宿主](../server/plugins/README.md)、[安全/权限](../security/README.md)、[决策 0001](../decisions/0001-p0-baseline.md)、[决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)、[客户端扩展](../client/extensions.md) |

插件是**部署与分发单位**；能力（Capability）是平台定义的标准契约。P0 只有两个首方插件：终端插件（提供 `pty.v1`）和文件插件（提供 `fs.v1`）。它们随服务端一起内置，不需要安装器或插件市场。

## P0 形态

- 插件是内核启动的子进程；内核按内置配置知道插件身份、启动命令和提供的能力。具体进程/本地 RPC/生命周期规则见 [服务端插件宿主](../server/plugins/README.md)。
- P0 不安装、下载、升级、卸载第三方插件；没有插件目录市场、签名分发、沙箱容器。
- P0 的插件清单/权限声明是内置元数据；[manifest.md](manifest.md) 定义的是后续外部插件包的字段草案，不要求 P0 实现完整安装器。
- P0 每个能力只有一个提供者；Capability 模式使用平台内置 Renderer，不需要客户端扩展。
- 插件代码由项目维护，视为可信；进程隔离用于崩溃隔离，不提供安全隔离。真正的插件沙箱与权限系统见 [security/sandbox.md](../security/sandbox.md)。

## P1 形态（2026-12-19）

- `platformd` 内置 **`pluginmgr`** 核心服务（不是插件）：管理层内受信任仓库、`plugin-store`、已安装目录、启停/更新/回滚/移除操作，以及动态接线到 `pluginhost` 的目标 catalog；`kernel`/`hostapi` 使用动态 provider 和每插件策略。
- P1 只接受 **trusted 插件**：内置插件或本地配置/签名的 curated 仓库。仓库索引用 Ed25519 签名，包为 tar.gz，包含 manifest v1（多 capability）、`bin/` 和可选 `client/`；仓库 URL/公钥本地固定，远端不得传 URL/公钥。
- P1 插件仍与 `platformd` **同 UID** 运行；`permissions` 在 P1 是声明/展示，只有 Host API、能力归属和平台控制面约束实际强制；不得宣称已有 OS 沙箱。容器运行时隔离是后续 `runtime.type=container` 方向，不可用时 fail closed。
- 远端插件管理仅通过 `platform.admin.v1`，需要本地授予的 `admin` 设备；既有设备默认 `operator`，远端管理默认关闭；配对、角色、仓库 URL/公钥只在本地管理。
- 客户端扩展 P1 支持 `declarative` 与 `web`（iframe/origin 隔离/短时 token）；`webview`/`native` 为 P2。原生 Android 混合壳是 P2 规划，见 [android-shell.md](../client/android-shell.md)。
- 规范细节：[manager.md](manager.md)（包/仓库/操作/生命周期/权限/审计）、[marketplace.md](marketplace.md)（P1.5 curated 签名市场基础/打包发布工具/管理端商店）、[client/extensions.md](../client/extensions.md)（客户端扩展宿主）、[决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)（P1 决策）。
- **P1.5 市场基础（2026-12-20）**：开发者工具 `platform-plugin`（keygen/pack/index）生成确定性包与签名索引，管理端提供搜索/仓库筛选/详情/更新提示的插件目录；仍只信本地 `[[pluginRepos]]` 的受信任签名仓库，**不是公共市场**，不自动更新、不改变同 UID/无 OS 沙箱边界。公共市场仍等待沙箱/独立 UID/挂载授权。

## 文档索引

- [manager.md](manager.md)：P1 插件包格式、manifest v1、签名仓库、plugin-store、操作 API、动态 catalog/Host API 策略与安全边界。
- [package.md](package.md)：Plugin Package 的组成、版本与兼容、安装/更新/回滚、P0 内置形态与 P1 分发。
- [manifest.md](manifest.md)：插件 manifest 字段、校验规则与 P1 定稿增补。
- [modes.md](modes.md)：Capability 与 Extension（声明式/WebView/原生）的边界及 P1 选择。
- [marketplace.md](marketplace.md)：P1.5 curated 签名市场基础、发布工具、商店视图与公共市场门禁。

## 术语边界

- **Server Plugin（插件公）**：服务端插件进程，实现能力或私有集成。
- **Client Extension（插件母）**：插件包自带的可选客户端扩展，解析私有数据、更新自己的视图。P1 支持 declarative/web，P2 支持 webview/native；规范见 [客户端扩展](../client/extensions.md)。
- **Plugin Package**：分发单位，可包含服务端插件、可选客户端扩展、可选共享契约/资源；版本需一起声明。
- **Renderer**：平台内置的共享 UI，按 Capability 契约渲染；不是插件母，也不是 Extension。
- **Capability**：平台标准语义接口；可以被多个实现提供，也可以被 Agent/工具复用。P0：`pty.v1`、`fs.v1`。

## 与后续文档的边界

- 插件进程的启动、握手、重启、Host API 已在 [server/plugins/](../server/plugins/README.md) 定义；P1 动态 catalog/策略在该文档与本页 [manager.md](manager.md) 中扩展，本文不重复。
- 配对、设备权限、插件沙箱、网络暴露的规则在 [security/](../security/README.md)；P1 角色/远端管理和无 OS 沙箱的跨文档同步见 [决策 0006](../decisions/0006-plugin-manager-extension-and-native-shell.md)。
- 客户端扩展的 P1 运行时/宿主见 [客户端扩展](../client/extensions.md)；P2 原生宿主见 [android-shell.md](../client/android-shell.md)。
