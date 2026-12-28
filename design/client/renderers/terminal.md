# 终端 Renderer

终端 Renderer 使用 xterm.js 渲染 `pty.v1` 的原始字节流；P1 起通过后端适配层同时支持可选 `hostterm.v1`（两者均用 xterm surface，见文末 P1 增补）。它只写本地屏幕状态，不解析 shell 业务；PTY 进程与实例在服务端。能力语义以 [pty.v1 契约](../../capabilities/pty/README.md) 为准，连接与流恢复见 [../connection.md](../connection.md)。

## 挂载

绑定信息：`instanceId`（终端实例）。进入视图时：

1. 创建 xterm 实例、包装容器与 fit 逻辑；根据容器计算初始 `cols`/`rows`。
2. 发送 `pty.v1/attach`（信封带 `viewId`、`instanceId`，`params` 可带初始尺寸；P1 重新附着可带 `restore:"snapshot"`）；`hostterm.v1` 使用对应的 attach 接口。
3. 结果给出 `output` 与 `input` 两个流句柄；立即注册输出帧处理与输入写入口（在等待其他异步操作之前，避免建立流后漏帧）。
4. 输出流首帧应为 `mode:"snapshot"`（P1 请求时，清屏后应用可见屏+光标快照）或 `mode:"reset"`（P0 默认/回退）：清屏/清滚动后进入正常渲染。
5. 尺寸变化时用 xterm fit 计算新行列并调用 `pty.v1/resize`（去抖）。
6. 聚焦终端输入区域（移动端可由用户点按后聚焦）。

`instance.not_found`/`instance.stopped`：视图进入“终端已结束/不存在”状态，提供关闭或由 Shell 新建终端；不要自动创建新实例。`capability.unavailable`：显示能力暂不可用，等重连/插件恢复。

## 输出

- **按字节流消费**：payload 不做 UTF-8 行处理，多字节字符可跨帧；直接交给 xterm.js 的写入缓冲。
- **模式**：
  - `reset`：清空屏幕与滚动，写 payload（若为空则仅清屏）；同时丢弃本地待显示输入草稿，保持连接后继续。
  - `delta`：追加写入。
  - `snapshot`：P1 仅在请求 `restore:"snapshot"` 时允许收到；先清空/重置本地终端状态，再写入 payload（可重建的 ANSI 屏幕+光标），不得当普通 delta 追加；快照不可用/超限时服务端回退为 `reset`。P0 旧服务端不会发送。
  - `end`：先取得退出信息（见下），完成 xterm 写入后再确认；视图进入已退出状态，输入关闭。
- **确认时机**：必须在 xterm 的写入回调完成/数据已被应用后才通过流句柄确认 ack；不能收到帧就立刻确认导致服务端释放未显示数据。
- **退出信息**：`content:"pty.exit"` 的 `end` 帧 payload 为 JSON（`reason`、`exitCode`、`signal`）。按 `exited`/`stopped` 显示状态（例如“进程已退出（code 0）”“已结束”）；`reason` 缺失/无法解析时显示通用结束状态。带 `error` 的结束帧显示错误信息。
- **背压**：xterm 写入较慢时，未确认窗口之外的数据由服务端暂停；Renderer 不额外缓存无限输出。
- 标题：xterm.js 的 OSC 标题事件（标题变化）通过 `host.view.setTitle(viewId, title)` 更新 Tab 标题；没有标题事件时用“终端”。

## 输入

- `xterm.onData(data)` 给出终端字节字符串（包含控制字符、IME 提交、粘贴生成的转义序列）；按 UTF-8 编码成字节。
- 输入通过 `input` 流的 `write(payload)` 发送；单帧 payload 不得超过 `connection.limits.maxPayload`，大段粘贴由 Renderer 切块发送并遵守窗口。**不做本地预测回显**（P0）。
- 连接未 ready 时，视图显示断线提示并禁止输入（避免用户以为输入已送达）；已发送未确认的输入由连接层保留并在流恢复时重发，流过期则丢弃（不静默重投新流）。
- IME 组合输入：不拦截 composition 事件；交给 xterm.js 处理，只发送最终 `onData` 字节。
- 复制/粘贴：使用 Host API 的 clipboard。xterm 有选区时复制选中文本；粘贴通过 `xterm.paste(text)`（或等价方式）触发正常输入路径。浏览器需要用户手势；失败时给出提示。
- 本地快捷键（如复制/粘贴以及浏览器允许的本地操作）与发往远端终端的按键要区分；不要把被浏览器拦截的快捷键当作一定送到远端。P0 提供可见的复制/粘贴 UI 入口作为兜底。

## 尺寸

- 使用 ResizeObserver/窗口变化检测容器尺寸，调用 fit 计算 `cols`/`rows`；变化后调用 `pty.v1/resize`。
- 初始尺寸随 `attach` 传入；每次 attach 后重算并发送当前尺寸。去抖时避免发送 0×0/非法尺寸；PTY 侧合法范围 1–1000。
- 多 View 附着同一实例时以最后一次 resize/attach 为准（服务端行为）；P0 UI 不暴露镜像入口，P1 实例面板提供“打开视图/再开视图”。hostterm 的尺寸由 mux 客户端/mux 管理，适配层传等价 resize。

## 重连与流过期

- 连接层透明地把同一流 `stream.attach` 到新连接；除非收到 `reset`，Renderer 保留本地屏幕并继续追加补发帧。
- 若连接层通知 `stream.expired`（输出或输入），Renderer 停止使用旧流并调用 `pty.v1/attach` 重新建立一对流；P1 重新 attach 可请求快照（首帧 snapshot 或 reset 回退），失败/旧服务端则旧画面可能丢失。**PTY 进程继续运行**，不要自动 `stop` 或重新 `create`。
- 重新 attach 期间显示“正在恢复终端”状态，避免重复按键进入不确定的流；若 attach 返回 `instance.stopped/not_found`，按实例结束处理。
- 服务端重启/插件崩溃时，实例通常已丢失；显示“终端已失效”，由用户重新新建终端。

## 卸载与结束

- 关闭 Tab/视图：停止输入监听、取消 ResizeObserver/定时器、detach 输出/输入流、销毁 xterm；**不调用 `pty.v1/stop`**。
- “结束终端”是 Shell/菜单的显式动作：确认后调用 `pty.v1/stop`；同一个实例若还有其他 View，会一起结束。终端 Renderer 只负责呈现结果/退出信息。
- 用户退出 shell 时实例已不在 `pty.list`；关闭 Tab 无需再 stop。

## 本地状态（不持久化）

xterm 屏幕/滚动缓冲、选区、光标、当前输入、字体/主题偏好（偏好可经 Host API 持久化）。页面刷新后屏幕内容丢失；恢复时重新 attach，P1 接受 `snapshot` 或 `reset` 回退。

## P1 增补（2026-12-19）

- **后端适配层**：`TerminalBackendAdapter`（或等价接口）封装 `capability`、attach/resize/stream content/结束语义；`pty.v1` 与可选 `hostterm.v1` 分别实现，共用 xterm surface、输入法、复制粘贴、尺寸与结束展示。Shell/View 的 `binding.capability` 决定使用哪个后端；旧布局的 `pty.v1` 绑定保持不变。
- **重新附着**：Shell 从实例面板为已有实例新建本地 View 时，Renderer attach 不可调用 `create`/`stop`；`pty.v1` 请求 `restore:"snapshot"`，收到 `reset` 或 `snapshot` 均正常，`instance.stopped/not_found` 显示结束状态并由 Shell 刷新实例面板。
- **hostterm.v1**：每 View 一个 mux 客户端 PTY；attach 输出流首帧按 hostterm 契约为 `reset` 后跟 mux 重绘；无 kill 操作。View 卸载/流关闭只 release 该客户端的流，不终止主机会话；适配层需处理流关闭/租约回收（见 [hostterm 契约](../../capabilities/hostterm/README.md)）。
- **多 View**：P1 允许为同一实例打开多个 View（“再开视图”）；`pty.v1` 最后一次 resize/attach 生效，`hostterm.v1` 由 mux 管理；快照只恢复当前可见屏+光标，不承诺滚动历史。
- **能力发现**：`hostterm.v1` 为可选能力；welcome 未宣告/不可用时实例面板隐藏该分组并说明需要启用适配器，不阻塞 `pty.v1`/`fs.v1`。
