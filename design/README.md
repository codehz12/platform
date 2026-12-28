# 总体架构

| 项目 | 内容 |
|---|---|
| 文档版本 | v0.5（顶层设计 + P0/P1 索引） |
| 日期 | 2026-12-26 |
| 状态 | P0/P1 设计与实现已落盘；当前实现与验证总览见 [README](../README.md) 与 [docs/README](../docs/README.md)；最新实现记录见 [docs/impl](../docs/impl/README.md)（Wave 13）；本文保留架构边界与权威设计语义 |
| 范围 | 平台定位、对象与边界、数据组织、分层职责、P0 范围与 P1 演进 |

> 整理说明（2026-12-26）：本文保留早期 P0/P1 架构叙述；后续 Wave 1–13 的具体实现、验证与限制以 [README](../README.md)、[docs/impl/README.md](../docs/impl/README.md) 和对应子设计为准。
>
> 本文是设计树的根文档，只写已经形成共识的顶层架构与边界。字段级协议、插件 manifest、客户端/服务端细则、单项能力契约放到子文档，子文档再向下拆分。
> 前置调研和背景材料见 [调研报告](../docs/background/research-report.md)；本设计树不复制其内容。
> 已作出的 P0 技术选型见 [decisions/0001-p0-baseline.md](decisions/0001-p0-baseline.md)；PWA 的 TLS 信任方案（已确认采用 Tailscale HTTPS）见 [decisions/0002-pwa-tls-trust.md](decisions/0002-pwa-tls-trust.md)；Android TWA 启动器见 [0003](decisions/0003-android-twa-launcher.md)。P1 增补决定见 [0004](decisions/0004-terminal-sessions-and-snapshots.md)（终端快照/hostterm）、[0005](decisions/0005-workspaces-scopes-and-admin-plane.md)（多工作区/管理面）、[0006](decisions/0006-plugin-manager-extension-and-native-shell.md)（插件管理/Extension/原生壳规划）及 [P1 设计骨架](plan/p1-skeleton.md)。

---

## 1. 定位与边界

本平台用于在 Android 平板上便携地操作远端 Ubuntu 工作区中的开发工作流。它所做的并非通用远程桌面，而是把 Ubuntu 上的软件能力与人机交互按**语义化协议**暴露给客户端。

- **Server**：运行在 Ubuntu 上，托管工作区、能力实例和服务端插件。
- **Client**：运行在 Android 上，负责本地 UI 渲染、视图管理和人机交互。
- **连接层**：直连、tailnet、中继都是可替换的传输方式；自动重连属于连接层。
- 平台只管理 Ubuntu 侧能力和必要的客户端宿主；平板本地的浏览器、笔记等应用不属于平台。
- 用户（人）是当前首要对象。Agent 是后续可选的服务端 Actor，不进入 P0 链路。

### P0 范围

**P0 只做终端和文件管理器。** 两者采用平台内置的 Capability 契约 + 平台内置 Renderer。

P0 不做，但架构中保留位置：

- 桌面 GUI 软件（不承诺远程化任意 GUI，只说清楚它是后续可能引入的屏幕流能力）；
- 客户端扩展（插件母）、WebView、声明式视图；这些属于 Extension 模式的后续实现；
- Chat / DSH、code-server 等第三方软件；
- 串口 / 烧录；
- 多用户、Agent Tool Bridge、插件市场、第三方插件安装；
- 客户端原生扩展模块。

> 这些能力后移，不代表否定；它们以后各自立子文档，不应把字段和实现细节塞回本文件。

---

## 2. 设计原则

1. **执行与渲染分离**：Ubuntu 侧持有真实状态并执行操作；客户端只负责渲染、本地交互和缓存。断网只影响视图，不自动终止服务端实例。
2. **插件是部署单位，Capability 是共享接口**：Capability 是平台定义的标准语义契约，由平台 Renderer 提供共享 UI；插件公实现该契约。**Capability 不等于“实现都内置”**——实现仍可由首方或第三方服务端插件提供。
3. **内置基础设施与 Capability 分开**：配对、认证、路由、权限、生命周期、存储/缓存、通知/剪贴板等是平台 Host Services；终端、文件这类高频通用交互是 Capability。两者不要混为一谈。
4. **外层统一，内层自治**：跨网络的消息用统一信封和标签；业务 payload 由 Capability 契约解释，或由插件私有协议解释。内核不解析业务数据。
5. **视图管理是客户端的事，实例/服务管理是服务端的事**：打开/关闭/切换标签页、分屏、焦点和布局由客户端完成；创建/停止终端、运行文件任务等需要到服务端实例。
6. **传输重连统一，语义恢复分契约**：连接自动重连由平台提供；快照、增量、游标、检查点和数据恢复由 Capability 契约或插件负责。
7. **默认最小权限**：插件沙箱运行；设备、文件卷和网络按需授权；默认不暴露公网；宿主 API 统一鉴权和审计。
8. **术语精确**：不裸用“原生”。区分为“桌面 GUI 软件”（P0 不做）、“客户端原生控件”（P0 可用）和“客户端原生扩展”（后续再说）。

---

## 3. 术语与核心对象

| 术语 | 含义 | 备注 |
|---|---|---|
| **Server Plugin（插件公）** | 服务端插件，适配真实软件、持有能力实例、使用服务端 Host API | 口语可叫“插件公” |
| **Capability** | 平台定义的标准语义接口（操作、事件、数据类型、权限、呈现方式） | P0：`pty.v1`、`fs.v1` |
| **Capability Instance** | 能力的一次运行实例，**领域状态的所有者** | 一个终端实例 = 一个 PTY；一个文件实例 = 一个工作区根 |
| **Target / Ref** | 某个能力领域对象的不透明引用，可随 View 绑定或请求传递 | 如文件视图的路径、未来聊天视图的对话 ID；由各能力定义 |
| **Renderer** | 平台内置的 Capability 共享 UI | 终端 Renderer、文件 Renderer；不是插件母 |
| **Client Extension（插件母）** | 插件包自带的客户端扩展，解析插件私有数据并更新自己的视图 | Extension 模式用；P0 不实现 |
| **View Host / Shell（母视图）** | 客户端外壳与视图宿主，管理标签页、分屏、焦点、连接和 Host API | 由客户端实现，不是插件 |
| **View** | 客户端子视图实例 | 绑定 `renderer/extension + instance + 可选 target`；只有视图本地 UI 状态 |
| **Tab / Panel** | 宿主中的 UI 容器 | 标签页/分屏是 View 的容器；关闭容器不等于停止实例 |
| **Session** | 用户一次工作会话，聚合工作区、能力实例、视图和权限 | 不是登录会话，也不是聊天里的 Conversation |
| **Host API** | 平台提供给插件/扩展的接口 | 服务端和客户端各有一套，按能力授权 |
| **Plugin Package** | 分发单位：服务端插件 + 可选客户端扩展 + 可选共享契约 | P0 只管理首方核心插件 |
| **Extension** | 插件自有接口/UI/私有数据的集成模式 | 与 Capability 模式并列，见 §6 |
| **Conversation** | chat/Agent 能力内部的领域对象（一条对话） | 属于 chat 能力，不是平台内核对象；后续才需要 |

对象关系：

```text
Session
  └─ 多个 Capability Instance
         └─ 零个或多个 View（每个 View 绑定实例 + 可选 Target）
Plugin Package ── 提供 Server Plugin ── 实现一个或多个 Capability
平台 Renderer ── 一个 Capability 类型对应一个平台渲染器，可挂载多个 View
```

- **一个服务端插件可以管理多个能力实例**（例如多个终端）。
- **一个能力实例可以被多个 View 附着**（需要时支持；P0 可以只在 API 层支持，UI 默认每条终端 Tab 用新实例）。
- **一个 Renderer/插件母只注册一次，但可以实例化多个 View**。
- **View 不拥有业务状态**；它的本地状态（滚动、选择、输入草稿、布局等）不写入服务端作为权威状态。
- **关闭 View ≠ 停止 Instance**：关闭标签页只是卸载视图；停止实例是单独的服务端操作。

---

## 4. 宏观架构

```text
┌──────────────────────── Android Client ────────────────────────┐
│ Shell / View Host（标签页、分屏、焦点、本地缓存）              │
│ Client Host API（输入法/键盘、剪贴板、通知、文件选择、主题……）│
│ Renderers：终端、文件、……                                      │
│ Client Extensions（后续）：WebView / 声明式 / 原生扩展         │
└───────────────────────────┬────────────────────────────────────┘
                            │ Session Protocol
                            │ TLS · 多路复用 · 可恢复 · 自动重连
                            │ 传输可替换：直连 / tailnet / 中继
┌───────────────────────────▼────────────────────────────────────┐
│ Server Kernel（Gateway + 控制平面）                            │
│ 配对/认证 · 会话 · 实例注册 · 路由 · 权限/审批                 │
│ 生命周期 · 序号/游标/快照/检查点 · 任务/流 · 审计             │
│ 服务端 Host API 的宿主侧                                       │
└───────────────────────────┬────────────────────────────────────┘
                            │ 本机 RPC / Unix socket
┌───────────────────────────▼────────────────────────────────────┐
│ Session Runtime / Plugin Runtime（Ubuntu）                     │
│ Workspace：文件、工具链、PTY、设备                              │
│ Server Plugins：终端 pty.v1、文件 fs.v1、后续能力               │
└────────────────────────────────────────────────────────────────┘
```

后续的 Agent 位于服务端：它自己的内部工具直接操作软件/工作区，不经过客户端协议；若要控制平台工具，则通过后续的 **Tool Bridge** 调用平台能力，由内核做权限与审批。Agent 不在 P0 中。

### 4.1 组件职责

- **Client Shell / View Host**：管理视图生命周期、标签页、分屏、焦点、本地 UI 状态、本地缓存和输入法/键盘；对 Renderer/扩展暴露客户端 Host API；**管理视图无需请求服务端**。
- **Renderer**：平台内置，为对应 Capability 渲染 UI；解析 Capability 契约定义的数据，向内核发请求、订阅事件/流。
- **Client Extension（后续）**：插件包自带的客户端代码，解析插件私有数据、更新自己的 View；只能通过客户端 Host API 和受作用域的通道访问资源。
- **Server Kernel**：维护身份、配对、Session、实例注册、路由、权限/审批、任务/流、序号/游标/快照/检查点、插件生命周期和审计；**不解析业务 payload**。内核只理解信封、标签、通道和平台原语。
- **Server Plugin（插件公）**：适配真实软件，实现 Capability 或 Extension；提供实例的启动/停止/查询等生命周期操作，持有领域状态；通过服务端 Host API 使用平台服务。
- **Workspace**：Ubuntu 中的文件、工具链、PTY、设备等共享执行环境；P0 有一个工作区，单用户。
- **Host API**：平台提供的通用基础操作，按调用方（客户端/服务端）和能力授权；业务插件不能绕过。

### 4.2 实例管理与视图管理

这是两个不同的生命线：

| 动作 | 归属 | 说明 |
|---|---|---|
| 新建/关闭标签页、分屏、切换焦点、布局 | 客户端 | View Host 本地完成；不要求服务端往返 |
| View 挂载/卸载 | 客户端 | 卸载时取消对应订阅；**不等于停止实例** |
| 订阅/退订某视图的数据通道 | 客户端 ↔ 内核 | 只为恢复数据服务；按 View/实例/Target 标识 |
| 启动终端、停止终端 | 客户端 → 内核 → 插件公 | 产生/销毁服务端能力实例；参数由插件解析 |
| 打开文件视图、切换目录 | 客户端 | 视图管理 + 对文件能力的查询/订阅 |
| 文件上传/下载、重命名、删除等 | 客户端 → 内核 → 文件插件公 | 领域操作；大对象按数据包/分块传输 |
| 插件安装/启停/健康检查 | 内核/插件管理器 | P0 仅首方核心插件 |

**打开一个终端 Tab 的用户动作**在内部拆成两件事：

1. 客户端向内核请求“启动一个终端实例”，内核鉴权/路由到终端插件，插件创建 PTY 并返回实例 ID；
2. 客户端本地为这个实例创建并挂载 View（终端 Renderer），开始订阅输出。

关闭 Tab 只卸载 View；若用户明确选择“结束终端”，再向内核发送停止实例的请求。断网时所有 View 只是脱离，实例继续运行。

---

## 5. 数据组织、状态与同步

### 5.1 状态归属

| 状态 | 归属 | 示例 |
|---|---|---|
| 软件/能力领域状态 | 真实软件、Capability Instance 或插件自身 | 终端进程/PTY 状态；工作区文件；插件私有数据 |
| 共享工作区数据 | Workspace | 代码文件、构建产物、工具链目录 |
| 控制平面状态 | 内核 | 身份/配对、Session、View 绑定、实例注册、权限/审批、任务/流元数据、序号/游标/检查点、缓存窗口 |
| 视图本地状态 | 客户端 View / Renderer | 滚动位置、选择、输入草稿、布局、焦点；不作为权威状态 |
| 视图管理状态 | 客户端 View Host | 标签页、分屏、前后台；布局不要求上送服务端 |

**整个服务端是状态权威，但内核只持有控制平面。** 业务状态仍由软件、插件、工作区和插件数据卷负责。插件通过 Host API 获得的存储、包和检查点能力，不改变这一归属。

### 5.2 统一信封与数据边界

跨网络消息使用统一信封，至少能携带：

- Session、插件、Capability/Extension、实例、View/订阅、可选 Target；
- 请求 ID、幂等键、序号、确认/游标、快照/增量/重置/结束标记；
- 内容描述（版本、类型、长度、校验值、编码等）。

具体字段和编码在协议子文档定义，本文件不展开。

边界规则：

- 内核理解信封、路由、权限、生命周期和平台原语；**不理解业务 payload**；
- 共享 Capability 的数据结构由 Capability 契约定义，由平台 Renderer 解析；
- 插件 Extension 的私有数据由插件公/插件母共同定义，由插件母解析；
- 内核可以校验长度、大小、校验值、权限和通道状态，但不能替插件判断业务语义；
- 用户动作一律以**请求**形式回传；P0 不做通用 effects 机制。插件母如有自己的客户端代码，直接使用客户端 Host API 做本地 UI 操作；声明式视图的 invoke/effects 留到后续阶段。

### 5.3 数据描述、打包与恢复

连接层负责自动重连，但自动重连**不等于**把 UI 精确恢复到断线前。

平台在不懂业务内容的前提下，可以统一管理“数据状态”的描述：

- 帧/消息的顺序号、确认、窗口和有界原始缓存；
- `snapshot` / `delta` / `ack` / `reset` 标记；
- 数据包的清单、分块、大小、校验、编码、版本和保留期；
- 每个订阅/视图的游标和检查点；
- 客户端本地缓存中的清单与实际已收分块。

建议把“数据包 API”作为平台 Host API 设计为：插件公把数据封装成带描述的数据包/帧，平台负责校验、缓存、分块、传输、确认和保留；插件定义 payload 格式与快照语义。精确字段在协议子文档确定。

恢复规则（顶层）：

- **共享 Capability**：契约要定义快照/增量/恢复语义；Renderer 按契约重新获得状态。
- **Extension（后续）**：由插件公/母决定是否支持快照/恢复；平台只提供通道、游标、可选原始帧缓存；不支持恢复的扩展在重连时重新同步或重新加载。
- **WebView 等整应用（后续）**：走自己的 HTTP/WS，重连后重新加载；平台只维持实例和认证，不承诺语义恢复。
- **服务重启**：内存中的原始帧缓存会丢失；磁盘上的插件数据、工作区数据和检查点由插件/软件自己持久化。平台不替应用生成持久快照。
- **数据丢失**：客户端可凭清单/游标只重新请求缺失分块或缺失区间；若该区间已过保留期，插件需重新提供快照。

### 5.4 多实例、多视图

```text
Session S1
├─ 终端插件
│  ├─ 实例 T1（PTY 1）→ View「终端 A」
│  ├─ 实例 T2（PTY 2）→ View「终端 B」
│  └─ 实例 T3（PTY 3）→ View「终端 C」
└─ 文件插件
   └─ 实例 F1（工作区根）
      ├─ View「文件」target = src
      └─ View「文件」target = docs
```

- **一个服务端插件可以管理多个能力实例**：终端 Tab 通常各自新建实例；P0 UI 默认新开 Tab/分屏 = 新终端实例。
- **一个能力实例可以被多个 View 附着**：协议和对象模型支持；P0 可先只在 API 层支持，UI 暂不提供“镜像同一终端”。文件场景会立即用到多 View（不同 target）。
- **一个 Renderer/插件母注册一次，可挂载多个 View**。
- 每个 View 的订阅有独立的序号、游标和缓存窗口；同一实例的输出可扇出到多个订阅；输入请求携带 View 和实例标识，由内核路由到插件。
- 文件的多视图并发操作由文件插件处理锁/冲突；平台负责路由和任务元数据。
- 实例与视图是多对多关系，不要求一一对应。

---

## 6. 插件模式与模式边界（顶层约定）

### 6.1 Capability 模式（P0 使用）

- 平台定义标准契约和共享 Renderer；
- 服务端插件公实现契约，提供实例及操作/事件/流；
- 客户端不需要该插件的专属客户端扩展；
- 同一个 Renderer 可以服务多个实现（例如后续的本地 PTY、SSH）；
- 适合终端、文件这类高频、通用、需要统一 UI 和 Agent 复用的能力。

### 6.2 Extension 模式（后续预留，不在 P0 实现）

- 插件自有 UI 和/或私有数据协议；
- 客户端由插件提供 **Client Extension（插件母）**，或使用平台提供的通用宿主（WebView、声明式视图等）；
- 平台负责外层标签、路由、生命周期、Host API；私有 payload 由插件解析；
- 插件母的呈现方式未来可以分为 WebView、声明式视图、客户端原生扩展；**它们不是 Capability**，而是 Extension 的 UI 承载方式；
- P0 只保留概念位置，不实现运行时、不定义 effects。

### 6.3 插件包、兼容与管理

- **Plugin Package** 是分发单位：可包含服务端插件、可选客户端扩展、可选共享契约，版本需一并声明。
- 后续若客户端扩展缺失或版本不匹配：**由插件管理器报告明确错误、禁用该插件并提示安装/升级**；不要求自动降级。
- Capability 实现不需要插件母，只要平台有对应 Renderer 和契约版本即可。
- P0 只处理首方核心插件的内置版本；第三方插件安装/升级机制后移。

### 6.4 Agent（后续）

- Agent 运行在服务端，其内部工具直接操作软件/工作区，不经过客户端协议；
- 后续通过 **Tool Bridge** 将平台 Capability 作为工具暴露给 Agent；这些调用才由内核做权限、审批和审计；
- “Agent 作为 Actor”只适用于平台工具调用，不覆盖 Agent 内部工具；
- P0 不实现 Agent、Chat 或 Tool Bridge。

---

## 7. 主要流程

### 7.1 配对与连接

- 客户端通过连接层与内核建立认证连接；配对、设备凭据和首次引导的实现细节放在客户端/连接子文档。
- 连接层自动重连、复用和多路复用；多个 View/通道共享连接，但各自订阅相互隔离。
- 连接断开时，View 脱离；服务端 Session、实例、任务继续存在（是否终止实例由生命周期策略决定）。

### 7.2 打开终端

```text
用户选择新建终端
  →（客户端）请求内核启动终端实例
  →（内核）鉴权、路由到终端插件
  →（插件）创建 PTY/实例、返回 instanceId
  →（客户端）在本地创建 View，绑定实例，订阅输出
  →（用户）输入 → View → 内核 → 插件 → PTY
  →（输出）插件 → 事件/流 → 内核 → 所有订阅该实例的 View
```

- 视图创建和实例创建是两个操作，前者在客户端，后者在服务端。
- 终端插件负责启动/停止终端实例；内核只转发、鉴权和记录控制信息，不解析终端参数和字节流。
- 终端断线后的输出恢复/重绘语义由 `pty.v1` 契约定义（例如保留输出窗口、tmux 重绘、或重开终端），具体在能力子文档决定。

### 7.3 打开文件视图与文件操作

- 文件服务实例绑定一个工作区根；打开文件 View 时绑定该实例和可选 target 路径。
- 列表/读写/删除/重命名等是文件 Capability 的请求；大文件、上传下载走分块/数据包 API。
- 多个文件 View 可以指向不同路径；也可以并发执行多个文件任务，进度/取消用 Job/Stream 元数据管理。
- 文件视图关闭只卸载 View，不停止文件服务实例；文件插件的数据和锁语义由 `fs.v1` 契约定义。

### 7.4 断线、重连与恢复

1. 连接层自动重连；
2. 客户端重新建立订阅，携带各 View/通道的已知游标或最近快照标识；
3. 内核按通道和插件返回增量、快照或重置；插件负责生成/恢复 payload；
4. 若缓存窗口不足或插件不支持恢复，内核返回“无法恢复”，客户端重新拉取或重新挂载视图；
5. 实例和任务继续运行；非幂等请求不得在重连时盲目重放，需由幂等键/查询结果/用户确认保护。

### 7.5 关闭视图、停止实例与服务重启

- **关闭视图**：卸载本地挂载、退订通道；服务端实例默认继续存在，用户可另行选择“结束终端/停止实例”。
- **停止实例**：客户端发起停实例请求，内核路由到插件，插件执行实际清理。
- **断网**：只发生视图脱离，不自动停止实例。
- **服务/插件重启**：服务端按插件契约重启实例并恢复其持久状态；平台只恢复控制平面元数据。恢复失败要给出明确错误，由插件/用户决定重开或重建。

### 7.6 插件不兼容、缺失与错误

- 插件/契约/客户端版本不兼容时，插件管理器应**拒绝启用、显示明确错误并给出安装或升级路径**。
- 不要求平台自动降级；不把不兼容错误伪装成普通网络错误。
- 后续第三方插件机制建立在同一规则上。

---

## 8. P0 范围与验收

### 8.1 P0 交付

- 单用户；Ubuntu 工作区；Android 客户端（客户端壳的具体技术形态在客户端子文档决定）。
- Capability 模式：`pty.v1`（终端）、`fs.v1`（文件管理器）；平台内置 Renderer。
- 连接层自动重连、多路复用；统一信封；帧/序号、快照/增量、确认/游标；按视图订阅。
- 核心 Host API：实例生命周期（创建/停止/查询）、事件/流/任务、服务端存储/数据包最小子集、客户端视图/输入/键鼠/剪贴板/通知/文件选择等。
- 插件只管理首方核心插件；模型内预留 Client Extension/Plugin Package 的边界但不实现。

### 8.2 P0 验收场景

1. 同时打开多个终端，各自独立输出、输入、运行任务；单个连接复用所有通道。
2. 同时打开多个文件视图，浏览不同 target 路径；可并发上传/下载并显示进度。
3. 标签页/分屏切换、前后台、焦点变化只发生在客户端，不触发服务端实例重启。
4. 关闭一个 View（含终端 Tab）后其他 View 和实例不受影响；另发明确请求才停止终端实例。
5. 断网重连后，各 View 按自己的实例/游标恢复；不重复执行非幂等命令。
6. 服务端插件不依赖内核解析业务 payload；内核能正确路由、鉴权、审计并维持通道状态。
7. 能力缺失/版本不兼容时，插件管理器给出明确错误与处理提示。

### 8.3 不阻塞根文档的待定项

已作出的 P0 技术选型（插件运行时形态、传输与编码、文件数据通道、Session 模型、客户端壳、`pty.v1` 恢复方式、首次配对路径、实现栈）集中记录在 [decisions/0001-p0-baseline.md](decisions/0001-p0-baseline.md)，不再散落在本文件。

仍属于子文档或 P0 实现策略、根文档先不固定的：

- 已裁定（2026-12-18）：终端 Tab 关闭只卸载 View/detach；显式“结束终端”经确认后才 stop；P0 UI 不暴露多 View 镜像同一终端。文件管理器 P0 维持 [client/renderers/files.md](client/renderers/files.md) 当前范围（单条目操作，不做多选/排序切换/拖拽/预览/搜索/watch/外部设备/回收站；覆盖与递归删除确认）；简单分屏 UI（不做拖拽）已实现。
- 终端/文件 Capability 的字段级契约、错误码、配额和恢复协议（初稿已写，评审中）；
- `plugins/`、`security/` 初稿的评审；P0 网络/多设备策略已由 [security/network.md](security/network.md)、[security/permissions.md](security/permissions.md) 初步确定（仅 Tailscale HTTPS、无自有中继；所有已配对设备同权、无单控制端锁）。

---

## 9. 设计树

本文是 `design/` 的根文档。后续子文档按主题向下长，不把字段级细节重新塞回本文件：

```text
design/
├─ README.md                 ← 本文：顶层架构
├─ decisions/
│  ├─ README.md              ← 决策记录索引与格式
│  ├─ 0001-p0-baseline.md    ← P0 基线选型（已确认）
│  ├─ 0002-pwa-tls-trust.md  ← PWA 的 TLS 信任方式（已确认：Tailscale HTTPS）
│  ├─ 0003-android-twa-launcher.md ← TWA 可选启动器
│  ├─ 0004-terminal-sessions-and-snapshots.md ← P1 终端快照/hostterm
│  ├─ 0005-workspaces-scopes-and-admin-plane.md ← P1 多工作区/管理面
│  └─ 0006-plugin-manager-extension-and-native-shell.md ← P1 插件/Extension/原生壳规划
├─ protocol/
│  └─ README.md              ← 协议外层骨架：信封、流、恢复、错误、版本
├─ server/
│  ├─ README.md              ← 服务端总览与组件图
│  ├─ kernel.md              ← 内核：请求路由/权限/错误
│  ├─ session.md             ← Session、工作区、持久化边界
│  ├─ workspaces.md          ← P1 工作区注册表、scope/grants
│  ├─ admin.md               ← P1 管理控制面/角色/console/远程 admin
│  ├─ webapps.md             ← Wave 3 DSH Web 首切片设计（独立 app origin/网关协议）
│  ├─ webapps-plugin.md      ← Wave 4 A1 DSH 受管内置插件/插件中心启停
│  ├─ owner-mode.md          ← Wave 6 owner 模式（单用户管理面简化）
│  ├─ observability.md       ← Wave 6.1 服务器流量/网络日志首片
│  ├─ browser.md             ← Wave 7 受管 browser 插件（Chromium/CDP/browser.v1）
│  ├─ webtask.md             ← Wave 9 服务器直连下载探测/下载（webtask.v1）
│  ├─ dsh-remote.md          ← Wave 4 DSH Remote 语义客户端调研与 Phase 0 POC
│  ├─ code-server.md         ← Wave 4 code-server 接入设计与 standalone POC
│  ├─ streams.md             ← 服务端流管理器
│  ├─ storage.md             ← 状态目录与持久化
│  └─ plugins/
│     ├─ README.md           ← 插件宿主与进程生命周期
│     ├─ rpc.md              ← 内核↔插件本地 RPC
│     └─ host-api.md         ← 服务端 Host API
├─ client/
│  ├─ README.md              ← 客户端总览与组件图
│  ├─ shell.md               ← Shell/View Host
│  ├─ connection.md          ← 连接层、请求/流状态、重连
│  ├─ host-api.md            ← 客户端 Host API
│  ├─ pwa.md                 ← PWA 壳与浏览器约束
│  ├─ extensions.md          ← P1 客户端 Extension（declarative/web）
│  ├─ plugin-center.md       ← Wave 2 PWA 插件中心 overlay（插件管理与受信任市场）
│  ├─ webapp-view.md         ← Wave 3 PWA Webapp View（DSH Web 的独立 origin iframe/bootstrap）
│  ├─ android-shell.md       ← P2 原生 Android 壳规划
│  └─ renderers/
│     ├─ README.md           ← Renderer 契约
│     ├─ terminal.md         ← 终端 Renderer（xterm.js）
│     └─ files.md            ← 文件 Renderer
├─ plugins/
│  ├─ README.md              ← 插件总览与 P0 内置形态
│  ├─ package.md             ← 插件包/版本/兼容/安装更新
│  ├─ manifest.md            ← manifest 字段草案
│  ├─ manager.md             ← P1 插件管理/签名仓库/store/动态 catalog
│  ├─ marketplace.md         ← P1.5 curated 签名市场基础/打包发布工具/商店视图
│  └─ modes.md               ← Capability 与 Extension 模式
├─ capabilities/
│  ├─ README.md              ← 能力通用约定
│  ├─ pty/                   ← 终端能力契约（P0 初稿）
│  │  ├─ README.md           ← 总览/对象模型/索引
│  │  ├─ lifecycle.md        ← 实例生命周期
│  │  ├─ streams.md          ← 输入/输出流与恢复
│  │  └─ operations.md       ← 字段级操作与错误码
│  ├─ hostterm/              ← P1 可选主机会话能力（tmux/screen）
│  └─ fs/                    ← 文件能力契约（P0 初稿 + P1 多工作区）
│     ├─ README.md           ← 总览/对象模型/索引
│     ├─ paths.md            ← 路径与访问规则
│     ├─ streams.md          ← 上传/下载流
│     └─ operations.md       ← 字段级操作与错误码
├─ security/
│  ├─ README.md              ← 信任边界、威胁摘要、P0 安全基线
│  ├─ pairing.md             ← CLI 配对码、设备密钥、撤销与恢复访问
│  ├─ transport.md           ← Tailscale HTTPS 入口、token 认证、撤销与重连
│  ├─ permissions.md         ← P0 设备/会话/实例边界、后续权限与审批
│  ├─ sandbox.md             ← P0 进程边界、后续插件/扩展沙箱与 PWA 安全
│  ├─ network.md             ← 监听地址、Tailscale HTTPS、禁止公网暴露
│  └─ audit.md               ← 日志/审计、隐私、遥测与数据保留
└─ plan/                     ← 实现计划
   ├─ README.md
   ├─ server-implementation.md
   ├─ client-implementation.md
   ├─ test-plan.md
   ├─ deployment.md
   └─ p1-skeleton.md         ← P1 设计骨架/数据流/阶段顺序
```

后续每个子文档应保持单一主题、控制篇幅，并只链接真正存在的子文件。本文不包含字段 schema、manifest 示例、容器细节和终端/文件实现细节。

---

## 10. P1 演进（2026-12-19 用户确认方向）

P0 的原则与边界继续有效；P1 在**不重写**内核、实例/视图分离、Capability/Extension 和单 WSS/流模型的前提下，增加以下平台能力。跨文档数据流与阶段顺序见 [plan/p1-skeleton.md](plan/p1-skeleton.md)。

| 方向 | 决策/规范 | 概要 |
|---|---|---|
| 终端实例发现与恢复 | [0004](decisions/0004-terminal-sessions-and-snapshots.md)、[hostterm](capabilities/hostterm/README.md) | `pty.v1` 保持无头 PTY，新增可选 `restore:"snapshot"` 与服务端 VT 可见屏快照；独立可选 `hostterm.v1` 仅发现/附着用户自己的 tmux/screen 会话，默认关闭、不 kill 主机会话；客户端实例面板允许为已有实例打开视图（含“再开视图”）。普通 GNOME Terminal/任意 bash 不可发现 |
| 多工作区与权限 | [0005](decisions/0005-workspaces-scopes-and-admin-plane.md)、[server/workspaces.md](server/workspaces.md)、[server/admin.md](server/admin.md) | `workspaces.json` 成为运行时权威；旧 `workspaceRoot`/`state.json` v1 迁移为 `ws-legacy`；scopes（fs.read/write/delete、pty.exec）× plugin grants；每授权工作区一个 fs 实例；pty 按顶层 workspaceId 选根；客户端只见展示字段与相对路径 |
| 管理面与设备角色 | [0005](decisions/0005-workspaces-scopes-and-admin-plane.md)、[server/admin.md](server/admin.md) | 抽出 AdminService；本地 `admin.sock`/CLI/`platform console`（临时回环）为根管理面；`platform.admin.v1` 默认关闭、仅 `admin` 角色设备；旧设备迁移为 `operator`；工作区根、配对、角色、仓库信任根仅本地 |
| 插件管理/市场基础 | [0006](decisions/0006-plugin-manager-extension-and-native-shell.md)、[plugins/manager.md](plugins/manager.md)、[plugins/marketplace.md](plugins/marketplace.md)、[client/plugin-center.md](client/plugin-center.md) | 内核级 `pluginmgr` + 独立 plugin-store；manifest v1 多能力；签名 Ed25519 仓库索引；安装/更新/回滚/启停/卸载；受信任 curated 插件（同 UID、无 OS 沙箱，权限声明不冒充强制）；动态 Reconcile。P1.5 增加 `platform-plugin` 打包/签名/索引工具与商店视图；Wave 2 将 PWA 插件管理拆为独立插件中心 overlay（管理页仅保留状态计数），本机 console 扩展插件管理；公共市场仍等待 OS 沙箱/独立 UID |
| 客户端扩展与原生壳 | [0006](decisions/0006-plugin-manager-extension-and-native-shell.md)、[client/extensions.md](client/extensions.md)、[client/android-shell.md](client/android-shell.md) | P1 Extension 仅 declarative + web（隔离 iframe/短时 token）；原生壳为 P2 规划（WebView 包装现有 PWA + native bridge，TWA 保留/兼容入口，需不同 applicationId/重新配对），不做全原生重写 |
| P1 实现骨架 | [plan/p1-skeleton.md](plan/p1-skeleton.md) | 数据流、接口索引、迁移/兼容、P1a–P1h 阶段与验收 |
| Wave 3 DSH Web 首切片（设计冻结） | [server/webapps.md](server/webapps.md)、[client/webapp-view.md](client/webapp-view.md) | 平台内置首方 DSH Web 适配器（非外部插件包）；独立 app origin（第二个 Tailscale Serve HTTPS 端口）；`webapp.v1` list/open/renew/close；bootstrap token + 服务端 DSH cookie + 应用 origin 会话；所有已认证配对设备可用；DSH 隔离 HOME/默认关闭/不自动重启。实现待做；code-server、外部 wrapper 注册、原生 WebView、公共市场不在本切片 |
| Wave 6 owner 模式 + 统一管理 HCI（2026-12-21） | [server/owner-mode.md](server/owner-mode.md)、[client/unified-management.md](client/unified-management.md) | 新配置默认 owner；所有配对设备有效 owner、远程 pair/revoke/workspace 管理；PWA 单一管理 overlay（8 分区）合并 Admin/PluginCenter；local console S1b 后续 |
| Wave 5 DSH 任务视图 + code-server 多 app（2026-12-21） | [server/dshremote-protocol.md](server/dshremote-protocol.md)、[client/dshremote-view.md](client/dshremote-view.md)、[server/webapps-multiapp.md](server/webapps-multiapp.md) | `dshremote.v1` 只读语义视图（sessions.list/snapshot，无自动轮询/写）；A2 多 app/每 app origin + `platform-code-server` 受管插件 + 7 二进制；code-server 默认关闭需外部二进制+8444 Serve |
| Wave 4 受管 DSH 插件/语义客户端/code-server（2026-12-20） | [server/webapps-plugin.md](server/webapps-plugin.md)、[server/dsh-remote.md](server/dsh-remote.md)、[server/code-server.md](server/code-server.md) | DSH 迁移为 pluginhost 受管内置插件（A1）；只读 DSH API POC（session list/follow，无 Web UI）；code-server 独立 origin/认证设计 + standalone POC；多 app/每 app origin 未实现 |
| P1.5/HCI 与插件分发（2026-12-20 Wave 1） | [plugins/marketplace.md](plugins/marketplace.md)、[server/webapps.md](server/webapps.md)、[client/android-shell.md](client/android-shell.md) | 客户端首页/移动端工具栏与空状态、doctor 的 hostterm/插件仓库/store 诊断；`platform-plugin` 打包/签名/索引 + 管理端插件目录/详情/更新提示；远程 Web 应用安全设计 + `internal/webappproxy` 受控代理 POC；Android P2-0 审计（TWA 现状/工具链/设备缺口）；不包含完整 code-server/DSH 接入或原生壳 |

P1 的客户端 UI 改变（相对 P0 的“暂不提供多 View 镜像入口”）：实例面板可选择已有实例“再开视图”；选中托管终端会请求快照恢复，旧客户端/旧服务端仍按 `reset`/默认工作区兼容。未实现独立全站管理后台；管理可视化以本机 `platform console` 与 PWA 管理员页/原生壳规划承载。

**2026-12-20 Wave 1 补充**：HCI 首轮（空状态首页、移动端工具栏/面板、已有终端提示与 doctor 诊断）与受信任插件市场基础（`platform-plugin` + 管理端搜索/详情/更新提示）已实现；远程 Web 应用（code-server/DSH Web）完成了 P2 安全设计、受控代理 POC 和只读集成侦察，但**未接入 platformd/发布集，也没有完整 code-server/DSH 插件**；原生 Android 壳仍停留在 P2-0 审计/规划，TWA 继续作为当前 Android 入口。详见 [实现阶段记录](../docs/impl/README.md) 与 [会话交接](../docs/handoff.md)。

**2026-12-20 Wave 2 设计补充**：插件管理 UI 从通用管理页拆为 PWA 一级 **插件中心** overlay（admin+remote，只用既有 `platform.admin.v1` ops，不含新服务端 op），管理页保留工作区/授权/设备；本机 `platform console` 扩展为完整插件管理并增加 `--plugins` 初始聚焦参数（同一回环/一次性 token，不新增监听器）；公共市场只提供禁用占位，operator 只读插件发现延期。规范见 [client/plugin-center.md](client/plugin-center.md)，并同步到 [server/admin.md](server/admin.md)、[plugins/marketplace.md](plugins/marketplace.md)。


**Wave 3 设计冻结（2026-12-20）**：DSH Web 作为平台内置首方适配器接入，使用独立 app origin（第二个 Tailscale Serve HTTPS 端口）和回环网关；`webapp.v1` 对全部已认证配对设备开放；bootstrap token 仅经 WSS/内存/postMessage 传递，浏览器只持应用 origin 的 HttpOnly 会话 cookie，DSH cookie 由网关服务端持有。规范见 [server/webapps.md](server/webapps.md) 与 [client/webapp-view.md](client/webapp-view.md)；尚未实现。code-server、外部插件 wrapper、原生 WebView 与公共市场仍为后续。
