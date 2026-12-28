# 能力契约（Capabilities）

| 项目 | 内容 |
|---|---|
| 状态 | 初稿（P0） |
| 日期 | 2026-12-19 |
| 范围 | 所有能力契约共同遵守的格式；具体能力见各自目录 |

协议外层（帧、信封、请求/结果、流、序号/确认、错误、版本）见 [协议骨架](../protocol/README.md)。P0 的横切选型见 [决策 0001](../decisions/0001-p0-baseline.md)。平台对象（Session、Capability Instance、View、Renderer）和边界定义见 [顶层架构](../README.md)。

本文只写**所有能力共享的约定**，不写某个能力的操作和字段；具体内容按能力放在自己的目录中，总览、生命周期、流、操作分开成页。

## 能力索引

| 能力 | 目录 | P0 | 说明 |
|---|---|---|---|
| `pty.v1` | [pty/README.md](pty/README.md) | 是 | 终端：PTY 实例、输入/输出流、恢复窗口；P1 增加可选快照恢复 |
| `fs.v1` | [fs/README.md](fs/README.md) | 是 | 文件：工作区根实例、列表/读写/增删改、上传/下载流 |
| `hostterm.v1` | [hostterm/README.md](hostterm/README.md) | 否（P1 可选，默认关闭） | 主机会话：发现/附着当前用户的 tmux/screen 会话；不是 pty 实例，不提供停止/杀死 |

后续能力（不在 P0）各自新建目录，不往本文件塞细节。`hostterm.v1` 为 P1 可选能力，默认禁用。

## 通用约定

### 能力 ID 与版本

- 能力 ID 形式为 `<name>.<major>`，例如 `pty.v1`、`fs.v1`。主版本不兼容时升级 major（`pty.v2`）。
- 同一主版本内只能加可选字段、加新操作、加新内容类型；已有字段的含义和必填性不得改变。
- 请求中的 `capability` 决定内核路由到的提供者（P0 一个能力只有一个插件实现）；`op` 是该能力定义的操作名。
- 能力 ID 不是插件 ID：插件可以同时提供多个能力（P0 两个首方插件各提供一个）。

### 请求、结果与载荷

- 请求参数放在 `params`（JSON），结果放在 `result`（JSON）；需要随请求/结果携带的二进制放在帧的 payload。
- 实例相关操作把 `instanceId` 放在请求信封的 `instanceId` 字段，不在 `params` 里重复；创建/列表类操作不要求 `instanceId`。
- 单帧 payload 不超过协议声明的 `limits.maxPayload`。超过时使用流，不把大对象塞进 JSON 或 base64。
- 结果中创建的流放在 `result.streams`，键名由能力定义（如 `output`、`input`、`data`）；每个流描述包含 `streamId`、`direction`、`content`、`ack`。
- 流的内容、分块、快照/重置语义由能力契约定义；序号、确认、缓存窗口、重连附着由平台协议负责。
- 流结束时通过 `mode: "end"` 的帧通知；带业务结果的结束帧在 `content` 中声明类型，并在 payload 中使用能力定义的 JSON 或字节内容。

### 实例

- 能力实例是领域状态的所有者，ID 由服务端分配、不透明（客户端不要从 ID 推断类型或含义）。
- 实例属于 Session；P0 每个 Session 可创建多个终端实例，文件能力只有一个默认实例。
- 实例生命周期由能力定义；实例是否存在与客户端 View 是否挂载无关。关闭 View / 断开连接不自动停止实例。
- 实例不跨插件进程或服务端重启自动持久化；需要持久化的领域状态由插件自己负责（P0 不承诺）。

### View、target 与客户端状态

- View 由客户端创建和持有；`viewId` 由客户端生成，服务端只当作不透明标签，不持久化。
- `target` 是信封中可选的、由能力定义的不透明领域引用；内核不解释。P0 的 `pty.v1`/`fs.v1` 把路径、尺寸等业务参数放在 `params`；文件 View 当前显示的路径作为 View 本地状态保存，不要求每条请求都放进 `target`。
- 滚动位置、选择、输入草稿、当前目录、布局等视图状态不写回服务端作为权威状态。

### 时间、尺寸与格式

- 时间字段统一为 Unix 毫秒整数，字段名带 `Ms` 后缀，例如 `mtimeMs`、`createdAtMs`。
- 字节数、行列数、偏移量都是整数；偏移从 0 开始。
- 路径规则见 [fs/paths.md](fs/paths.md)；`pty.v1` 的初始工作目录也使用同一套工作区相对路径规则。
- 哈希值使用小写十六进制 SHA-256（64 个字符），字段名 `sha256`。

### 错误

- 能力错误码使用 `<能力>.<名称>`，例如 `pty.invalid_size`、`fs.not_found`；消息不带主机绝对路径、内部堆栈或敏感数据。
- `message` 面向人，程序判断只能用 `code`；`retryable` 只表示同一请求稍后可能成功，不表示可以自动重放非幂等请求。
- 平台级错误码（`instance.not_found`、`instance.stopped`、`permission.denied`、`stream.expired` 等）可直接复用，能力不再重复定义同义码。

### P0 边界

- P0 只有终端和文件两个能力，采用 Capability 模式；不存在 Extension、WebView、声明式视图、effects。
- P0 不做服务端终端模拟（不解析 VT 状态、不做屏幕快照）、不内建 tmux、不承诺服务端重启后实例存活。
- P1 仅以可选扩展方式加入：`pty.v1` 的 `attach` 可请求屏幕快照（服务端有界 VT 模型；默认仍是 P0 的 `reset`），以及默认关闭的可选能力 `hostterm.v1`。P0 默认行为、`fs.v1` 与工作区语义不变。
- P0 不做文件 watch/搜索/预览专用接口；文件视图刷新由客户端重新调用列表/元数据操作完成，预览由 Renderer 根据读/下载结果自行渲染。
- 多 View 附着同一实例在 API 上成立，但 P0 UI 不承诺提供镜像入口。

## 文档树

```text
capabilities/
├─ README.md                 ← 本文：通用约定
├─ pty/
│  ├─ README.md              ← pty.v1 总览、对象模型、索引
│  ├─ lifecycle.md           ← 实例状态、创建/停止/退出
│  ├─ streams.md             ← 输入/输出流、恢复窗口、尺寸与退出信息
│  └─ operations.md          ← 操作字段级定义与错误码
├─ hostterm/
│  └─ README.md              ← hostterm.v1 主机会话（P1 可选，默认关闭）
└─ fs/
   ├─ README.md              ← fs.v1 总览、对象模型、索引
   ├─ paths.md               ← 工作区相对路径、符号链接、特殊文件
   ├─ streams.md             ← 下载/上传流、分块、断点与临时文件
   └─ operations.md          ← 操作字段级定义与错误码
```
