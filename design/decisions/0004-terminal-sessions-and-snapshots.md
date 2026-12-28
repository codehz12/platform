# 0004 · P1 终端会话与屏幕快照

| 项目 | 内容 |
|---|---|
| 状态 | **已确认（2026-12-19）** |
| 日期 | 2026-12-19 |
| 范围 | 托管 `pty.v1` 的可选屏幕快照；主机 tmux/screen 会话发现与附着；客户端实例面板与 Renderer 适配 |
| 相关文档 | [决策 0001](0001-p0-baseline.md)、[pty.v1](../capabilities/pty/README.md)、[hostterm.v1](../capabilities/hostterm/README.md)、[终端 Renderer](../client/renderers/terminal.md) |

## 背景

P0 的 `pty.v1` 是无头 PTY：服务端不维护屏幕状态；新 View 的 `attach` 从 `reset` 开始，关闭 View 后实例仍在，但客户端没有入口找回它。用户要求（2026-12-19 确认）：

1. 客户端能发现服务器上仍在运行的终端实例，并为已有实例重新创建 View；重新附着时希望恢复终端画面（而不是只看到之后输出）。
2. 能发现并继续使用 Ubuntu 主机上已经打开的终端会话；但“电脑上出现终端窗口”不是硬性要求。
3. 保持低带宽、服务端实例/客户端视图分离和现有能力模型；不把终端变成桌面截屏。

普通 GNOME Terminal 标签页没有读取屏幕或接管输入的标准 API；`/proc` 只能看到 PID/tty，`reptyr`/无障碍抓取不可靠且会改变 tty 归属。因此“主机会话”只指用户主动运行在 tmux 或 GNU screen 中的会话。当前环境 tmux 未安装（apt 候选 3.6a），GNU screen 4.09.01 已安装；适配器不得假设 tmux 一定存在。

## 决定

### 1. 托管终端与快照

- **保持 `pty.v1` 为托管无头 PTY；不把 tmux/screen 作为托管终端的默认后端，本轮不引入 `pty.v2`。**
- 服务端终端插件为每个运行中实例维护**有界的 VT 屏幕模型**（可见屏幕、光标、属性、备用屏等必要状态）。它只用于可选的屏幕恢复，不是终端业务状态权威，也不做历史回放。
- `pty.v1/attach` 新增可选参数 `restore: "snapshot" | "live"`，缺省 `"live"`：
  - `"live"` 或未提供：保持 P0 行为，输出流首帧是 `mode:"reset"`、空 payload，之后 `delta`。
  - `"snapshot"`：服务端在快照可用时以 `mode:"snapshot"` 作为首帧，内容为当前**可见屏幕 + 光标**的可重建重绘（xterm 兼容 ANSI/能力定义序列，`content:"pty.output"`）；不承诺滚动历史、历史全量回放或跨插件重启恢复。客户端必须同时接受 `snapshot` 与 `reset`。
  - 快照不可用、序列化失败或超过协议 `limits.maxPayload`（P0 默认 64 KiB）时，服务端 MUST 回退到与 `"live"` 相同的 `reset` 首帧，不算请求失败。
  - 只有客户端明确请求 `"snapshot"` 时服务端才可发送 `snapshot` 帧；老客户端默认仍收到 `reset`，不被破坏。
- **顺序保证**：快照必须与 attach 点之后的 `delta` 无重叠、无缺口。实现以实例级输出串行锁协调“更新 VT / 取快照 / 登记输出流”，新输出流在写快照首帧前保持流级串行锁；pump 后续的 `delta` 排在其后。不得在持有阻塞锁时做 Host 流写入。
- 新客户端/老服务端：老服务端忽略可选参数时返回 `reset`，新客户端照常工作；若老服务端因未知参数报错，客户端可去掉 `restore` 重试一次。老客户端/新服务端：不发送该参数，始终走 `reset`。
- 页面刷新、新 View 重建或 `stream.expired` 后的新 `attach` 可请求 `snapshot`；短暂断线且流仍在保留窗口内时仍优先 `stream.attach` 游标补发，不重建流。
- 实现阶段为 **P1b**。若采用自研/第三方 VT 模型，必须限制每实例内存与快照大小，并覆盖备用屏、宽字符、清屏、滚动、光标和 resize 等用例。

### 2. 主机会话 `hostterm.v1`

- 新增**独立的可选能力 `hostterm.v1`**（可选插件，默认禁用），不复用 `pty.v1`，避免把外部会话的所有权和 stop 语义混入托管实例。
- 能力只发现/附着**当前用户自己的、主动运行在 tmux 或 GNU screen** 中的会话；tmux 优先（结构化列表与重绘），GNU screen 作为兼容适配器（文本列表与 `-x`/`-r` 多重附着）。不能发现或接管普通 GNOME Terminal、任意已有 bash/SSH 会话；UI 与文档必须明确这一边界。
- 仅同 UID、用户默认 socket/目录，配置显式白名单启用；不读取 root/其他用户会话，不接受客户端传入的 socket 路径或命令。默认关闭。
- 每次 `attach` 为 View 启动一个独立的 mux 客户端 PTY（输出/输入流绑定该 PTY），首帧 `reset` 后由 tmux/screen 重绘内容；不在服务端保存主机屏幕快照。提供 `list`、`attach`、`resize`、`detach`；**不提供 stop/kill 主机会话的操作**。关闭 View/断开流只释放本 View 的附着，不终止主机 mux 会话。
- 回收必须处理僵尸 mux 客户端：优先通过流关闭通知/显式 `detach` 释放；连接异常时用租约/无附着超时兜底。当前 `pluginkit` 还没有把 `plugin.stream.closed` 通知交给插件，P1c 需要增加可选通知接口或等效机制。
- 具体契约（字段、错误、流、生命周期、隐私）见 [design/capabilities/hostterm/README.md](../capabilities/hostterm/README.md)。

### 3. 客户端与 UI

- 工具栏/侧栏增加“终端实例/会话”面板，合并：
  - `pty.v1/list` 的托管实例；
  - 若 welcome 宣告可选 `hostterm.v1`，则 `hostterm.v1/list` 的主机会话。
  
  按来源分组/标识，显示稳定可用的元数据（如实例 ID、初始 cwd/会话 cwd、创建时间、尺寸、tmux/screen 来源、附着数）。
- 为已有实例**打开新 View 不发送 create**：本地创建绑定该 `capability + instanceId` 的 View，再执行对应 `attach`。托管终端继续由 `pty.v1/stop` 显式结束（必须确认）；主机会话只允许关闭/断开 View 或显式 `detach`，**不调用 `pty.v1/stop`，不提供 kill**。
- 重新打开视图/刷新后的恢复：托管终端 `attach` 请求 `restore:"snapshot"`；hostterm 走自身的 `attach`（mux 重绘）。已存在实例的重新附着不自动停止实例。
- 抽出终端 Renderer 的后端适配层（capability、attach、resize、输出/输入内容与退出处理），使 `pty.v1` 与 `hostterm.v1` 复用 xterm surface；当前 Renderer 硬编码 `pty.v1` 的地方需要参数化。通道流仍按原样处理。
- `snapshot` 帧只在渲染器请求恢复时接受；未请求或后端不支持时按 `reset`/旧流程处理；对 `snapshot` 要重置本地终端状态后再应用，不能当普通 `delta` 追加。
- 协议/服务端允许同一实例多 View（包括外部 mux 多 client）。**P1 决定在实例面板暴露“打开视图/再开视图”**（2026-12-19 用户确认需要为已有实例创建视图）；尺寸规则：pty.v1 为最后一次 attach/resize 生效，hostterm 由 mux 管理；新 View 画面恢复由 `restore:"snapshot"` / mux 重绘决定。

### 4. 安全、配置与隐私

- `hostterm` 默认关闭；配置显式启用并限制允许的 source（tmux/screen）；未启用或适配器不可用时服务端不宣告 `hostterm.v1`，运行时失效返回 `hostterm.unavailable`。
- 主机会话列表/内容对已配对设备可见；当前所有已配对设备权限相同。若将来引入按设备权限，`hostterm` 附着应作为独立权限和审计项。不得把终端输出、快照、会话名/主机路径写入日志；UI 以文本节点显示不可信名称。
- 执行 mux/listing 时只用固定可执行路径解析和 `exec.Command` 参数数组，禁止 `sh -c`/字符串拼接；清除 `TMUX`/`STY` 污染，明确 `TERM=xterm-256color`。不依赖 root、userns、容器或特权 helper。
- 主机会话是 host-scoped，不受 workspace Root 限制；托管 `pty.v1` 的初始 cwd 规则保持不变。不要把主机 mux 会话伪装成 workspace 实例或引入文件能力的新根目录语义。

### 5. 分阶段实现与验证

| 阶段 | 内容 | 必须验证 |
|---|---|---|
| P1a | 客户端实例面板；`pty.v1/list` 发现托管实例；为已有实例打开 View（先不要求恢复屏幕）；显式 stop 仍仅针对托管实例 | Shell/布局持久化的 capability 绑定；关闭 View 后实例仍在并可重开；不误 stop；E2E 覆盖重开 |
| P1b | 服务端 VT 状态与 `restore:"snapshot"`；Renderer 快照路径与 reset 回退；顺序/并发 | 新旧客户端/服务端兼容；快照与后续 delta 无丢失重复；超限/不可序列化回退；关闭、重载、流过期后恢复；备用屏/宽字符/颜色/resize；并发 attach/输出/stop；race 与 E2E |
| P1c | 可选 `hostterm.v1` 适配器插件（tmux 优先、screen 兼容）、默认关闭、实例面板合并、attach/resize/detach、mux 客户端回收 | 同 UID/关闭开关/不可用门禁；恶意/特殊字符会话名；会话消失与重命名；关闭 View 只 detach；流关闭通知/租约无僵尸 client；不 ps/kill/编辑主机会话；fake mux 单测与可用的真实 mux 手测 |

环境限制：本沙箱无 tmux，且 `/run/screen` 只读导致 screen 无法启动/列举；P1c 的真实 tmux/screen 集成测试需在具备用户会话/可写 socket 的真实主机执行，沙箱用 fake CLI 覆盖解析与生命周期。外部适配器不是 P0 默认路径，不得阻塞 P1a/P1b。

## 代价与边界

- VT 模型增加插件 CPU/内存和屏幕序列化正确性负担；首版仅承诺可见屏幕+光标，不承诺滚动历史或长期回放。超限/失败一律安全回退 `reset`。
- `hostterm` 依赖宿主机已运行 tmux/screen；普通桌面终端仍不可发现。关闭/断开附着不等于关闭主机会话。
- 新增可选能力会带来插件配置/可发现性和客户端能力协商；但保持 P0 `pty.v1` 默认行为与 `fs.v1` 不变。

## 可逆性

中：移除 `hostterm` 可选插件不影响 `pty.v1`/P0；`restore` 是可选字段，关闭快照即可恢复 P0 `reset` 语义。若今后要把托管实例改成 mux-backed 或引入持久会话，再另立 `pty.v2` 决策，不在本决定内。
