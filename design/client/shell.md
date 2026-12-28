# Shell / View Host

Shell（View Host）是客户端外壳：管理连接之上的本地视图世界（标签页、分屏、焦点、布局），把能力客户端和 Host API 注入 Renderer。它不持有业务状态，也不直接解析能力 payload。连接与流见 [connection.md](connection.md)，Renderer 名单见 [renderers/README.md](renderers/README.md)。

## View 模型

```text
View {
  viewId        客户端生成，本地唯一；并随本地持久化保留
  renderer      "terminal" | "files"（P0 内置）
  binding       capability + instanceId（+ 可选 target/路径）
  title         可由 Renderer 经 Host API 更新
  localState    滚动、选择、当前目录、输入草稿等，只存在 Renderer 内存
}
```

- 视图与实例分开：一个 View 绑定某个实例；关闭 View 不停止实例。P0 默认每个终端 Tab 是一个独立终端实例；文件 View 可以多个指向同一工作区实例的不同路径。
- `target` 在 P0 对文件 View 是当前路径（客户端保存）；终端 View 用 `instanceId` 绑定实例。
- 服务端不持久化 View/布局；`viewId` 也只是可选标签。

## 标签页、分屏、焦点与布局

- 新建/关闭 Tab、分屏、拖拽、切换焦点、键盘焦点、前后台切换全部在客户端完成，**不向服务端发请求**。
- 关闭 Tab/Panel 只卸载其中的 View：
  1. 通知 Renderer unmount；
  2. Renderer 停止消费输入、退订自己的流（`platform.v1/stream.detach`）；
  3. 丢弃该 View 的本地状态。
- 用户明确选择“结束终端”（例如 Tab 菜单）时才向服务端发 `pty.v1/stop`；这需要确认，并说明会结束同一个实例上的其他 View（如果存在）。文件 View 的关闭没有对应的服务端停止操作。
- 断网/服务端不可达时，布局与焦点操作仍可进行；涉及服务端的能力操作失败并显示错误。
- 已裁定（2026-12-18）：P0 默认关闭终端 Tab 只卸载 View；显式“结束终端”才经确认 stop；P0 UI 不暴露镜像同一终端的入口。P0 提供简单的分屏按钮/菜单（不要求拖拽），布局树与 API 支持拖拽留后续。
- **P1 增补（2026-12-19，决策 0004/0005）**：工具栏增加“终端实例”面板，调用 `pty.v1/list`（若 welcome 有可选 `hostterm.v1` 则合并 `hostterm.v1/list`）；每个实例显示来源、ID、初始 cwd/会话名、尺寸、当前打开的本地 View 数，提供“打开视图/再开视图”和“结束终端”（后者仅对 `pty.v1`，确认后调 `pty.v1/stop`；`hostterm.v1` 只允许关闭本地 View/断开，不 kill 主机 mux 会话）。重新附着不发送 create；托管终端带 `restore:"snapshot"`（不可用时接受 `reset`），hostterm 由 mux 重绘。面板刷新在打开/操作/重连后发生，不轮询。
- **P1 工作区选择**：`platform.v1/workspaces.list` 提供客户端可见工作区；新建终端在信封顶层带 `workspaceId`；文件 View 绑定 `workspaceId + 相对路径`，重连/插件重启后按 `fs.v1/instances` 重解析随机 `instanceId`。宿主机绝对路径不出现在本地布局/UI/错误中。
- 连接重连 ready 后，已挂载的 files View 要重新解析默认文件实例并重新挂载受影响的 View（不只页面重载时）；terminal View 仍按保存 instanceId 重新 attach，不自动 create/stop。
- P0 建议保持所有打开的 View 处于 mounted 状态（非当前焦点/不可见的终端仍消费并确认输出），避免隐藏 Tab 的输出在服务端堆积。若将来要卸载不可见 View，必须明确处理流的保留/过期策略，不能静默丢数据。

## 打开终端

```text
用户选择“新建终端”
  → Shell 生成 viewId，创建本地 View（loading，renderer=terminal）
  → 能力客户端发 pty.v1/create（可带默认 cwd/尺寸）
  → 收到 instanceId（或错误）
  → 挂载 Terminal Renderer（viewId + instanceId）
  → Renderer 发 pty.v1/attach，建立输入/输出流
  → 终端进入 ready
```

- 创建实例与创建 View/流是两个操作：客户端本地视图先存在，服务端实例由 `create` 产生，流由 `attach` 产生。失败时把 View 标为错误并提供重试/关闭，不要留下假实例。
- 如果经 `pty.list` 发现关闭 View 后仍在运行的终端，Shell 可提供“重新附着”：为它创建新 View，调用 `attach`；P1 请求 `restore:"snapshot"` 以恢复当前可见屏（不可用/超限回退 `reset`，旧滚动历史仍不保证；PTY 进程继续运行）。P1 允许对同一实例“再开视图”，多 View 尺寸按最后一次 resize/attach 生效。
- 终端 Renderer 的屏幕/滚动/选择状态在 Renderer 内存；关闭后不保留。

## 打开文件视图

```text
用户选择“文件”
  → 能力客户端发 fs.v1/instances（可缓存本连接内的默认实例）
  → Shell 创建本地 View（renderer=files, instanceId, path=""）
  → File Renderer 调用 fs.v1/list 加载当前目录
```

- 文件 View 的当前路径是本地状态；用户导航只更新本地路径并刷新列表，不改变实例。
- 关闭文件 View 不影响文件系统；后续重新打开同一路径会重新 `list`。P1 文件 View 用 `workspaceId + 相对 path` 作为持久绑定，实例 ID 在重连后按 `fs.instances` 重新解析。
- P0 不提供服务端 watch；File Renderer 通过刷新按钮/操作后刷新/focus 时重新拉取（focus 刷新可配置）。

## 本地持久化

P0 本地保存（IndexedDB 或 localStorage，按浏览器支持选择；敏感数据仅设备凭据放 IndexedDB/WebCrypto）：

- **布局与视图定义**：标签页/分屏树的几何关系、每个 View 的 `viewId`、renderer 类型、绑定的 `instanceId` 与文件路径/标题。
- **UI 偏好**：字体大小、文件视图排序/列宽等（可由 Host API 的 `store` 管理）。
- **不保存**：终端屏幕/滚动内容、文件列表缓存、流的 `streamId`/`cursor`、请求 pending 状态、设备私钥（由连接层管理）。
- 布局和视图定义必须带本地 schema 版本；版本不符或数据损坏时丢弃本地布局并给出提示，不影响服务端 Session/工作区。

### 页面重载后的恢复

页面刷新/重建后，连接层从零建立 WSS，旧流全部失效；Shell 按以下流程恢复：

1. 显示本地布局和 View 占位（不假装数据还在）。
2. 连接 ready 后：
   - **终端 View**：用保存的 `instanceId` 调用 `pty.attach`（新流从 `reset` 开始）。实例已退出/不存在（`instance.not_found`/`instance.stopped`）时，把 View 标为“终端已结束”，提供“关闭”或“新建终端”；不要自动新建实例。
   - **文件 View**：重新解析文件实例（`fs.instances`）；列表/路径重新加载。若实例不可用，标为错误。
3. 不允许用页面重载前的流游标直接续接：屏幕/Renderer 状态已丢失，强行续接会跳过输出并造成画面错误。

### 页面重载与 PIP/多标签页

P0 是单页面应用；同一浏览器打开第二个页面不共享连接/View；不保证两个页面同时操作同一终端的语义（服务端会为每个 View 建独立流，输入合并到同一 PTY）。用户自己开多个页面属于“多 View/多连接”的 API 层能力，P0 UI 不承诺协调。

## 连接与错误呈现

- Shell 顶部/底部显示连接状态（连接中/已连接/重连中/已断开）；断线时禁用或修复需要服务端输入的操作，但保留布局切换。
- 每个 View 有自己的状态：`loading`、`ready`、`error`、`ended`；能力错误按原 `code` 映射成用户可读提示，不吞掉错误。
- 连接层在重连后会通知各 Renderer 流过期；Terminal Renderer 应重新 `attach`（接受 `reset`），File Renderer 应重新 `download`（按已保存偏移）或重新 `upload`（按 `uploadId`）；详见各 Renderer 文档。
- 服务端返回 `capability.unavailable` 时显示“能力暂不可用”，等待插件重启；不要把旧实例当作还在运行。

## Shell 不负责什么

- 不做业务状态权威、不解析 PTY/文件 payload、不替 Renderer 选择重试策略。
- 不把布局/焦点/视图开关发给服务端。
- 不停止终端实例（除非用户显式触发“结束终端”并确认）。
- 不实现多用户/多会话切换；P1 的 declarative/web Extension 宿主与工作区选择见 [extensions.md](extensions.md)/本节 P1 增补；WebView/原生扩展由 P2 原生壳规划承载。


## View DOM 持久化（Wave 5.1）

- **不变量**：View 未关闭时，其 wrapper/Renderer DOM 不得被移出原父节点；Tab 切换、分屏/布局变化只改变 slot 几何和 `hidden`，不得 reparent。
- **实现**：活动 tab 的布局树只渲染空 `.shell-view-slot`；所有已挂载 View wrapper 固定在一个绝对定位的 `.shell-view-layer`，`syncViewPositions()` 按 slot 的 `getBoundingClientRect()` 更新 left/top/width/height。无 wrapper 移动，因此 iframe 不会因 DOM reparent 重载，终端的 xterm/WebSocket 和任务视图内存状态也保留。
- **隐藏**：非活动 tab 的 wrapper 只设置 `hidden`；没有活动 slot 的 View 也隐藏。关闭 View 才 `removeViewContainer` 并调用 Renderer.unmount。隐藏层不参与命中测试（`pointer-events:none`，wrapper 自身 `auto`）。
- **原因**：旧实现把 wrapper 在活动布局树和 `.shell-views-inactive` 隐藏池之间移动；浏览器在 iframe 被 reparent 时会重新加载文档（DSH Web 会重新 bootstrap），用户表现为“切回视图就重新加载”。
- **测试**：`ui-shell.test.ts` 断言切换 tab/分屏/关闭后 wrapper 始终属于同一 layer；真实浏览器验证 DSH iframe 在 tab 切换和向右分屏后保持 app-origin 文档、无 bootstrap 重载。
