# 终端实例生命周期

本文只讲实例的状态与生命周期；流细节见 [streams.md](streams.md)，字段级操作见 [operations.md](operations.md)。

## 状态

```text
create ──▶ running ──┬── shell 自己退出 ──▶ exited
                     ├── stop 请求 ───────▶ stopped
                     └── 插件/内核重启 ───▶ (丢失)
```

- `running`：PTY 和 shell 进程组存活；可以 attach、resize、stop。
- `exited`：shell 自行退出；输出流以 `pty.exit` 结束；实例从 `list` 消失，保留一段宽限元数据供重复 `stop` 返回成功。
- `stopped`：经 `stop` 终止；输出流同样以 `pty.exit` 结束；不再出现在 `list`。
- 插件进程或内核重启：实例直接丢失，不给客户端保证 `pty.exit`；客户端随后会得到 `stream.expired` 或 `instance.not_found`，需要重新 `create` + `attach`。

`list` 只返回 `running` 实例。`exited`/`stopped` 的元数据保留时间由实现决定（暂定不少于 5 分钟），期间 `attach`/`resize` 返回 `instance.stopped`，重复 `stop` 仍返回成功；宽限期后任何操作返回 `instance.not_found`。

## 创建

1. 内核校验 `workspaceId`/插件 grant/scope 后，插件校验 `cols`/`rows` 和初始 `cwd`（所选工作区的相对路径，默认根，必须是已存在目录）；`cwd` 相对所选工作区根解析。
2. 打开 PTY，启动用户默认 shell：
   - 使用独立进程组/新会话，标准输入输出接到 PTY；
   - `TERM=xterm-256color`，继承服务端用户的其余环境；
   - 不接收客户端传入的 argv/env（P0）。
3. 返回 `instanceId`、`workspaceId`、初始尺寸、相对 `cwd`、`createdAtMs`。

创建失败（PTY 打开失败、shell 启动失败等）要清理已分配资源并返回明确错误。创建请求**不返回流**；客户端随后调用 `attach` 挂载自己的 View。

实例数有上限（暂定每 Session 16 个运行中实例，由服务端配置），超限返回 `pty.limit_exceeded`。

## 附着与卸载

- `attach` 为一个 View 建立输出/输入流，不改变实例的生命周期；每次调用产生新的一对流，旧流不会自动失效（客户端负责 `platform.v1/stream.detach`）。
- `attach` 可选带 `restore:"snapshot"`（P1）以请求当前可见屏幕+光标的快照；缺省/`live` 仍以 `reset` 开头。快照来自实例内存中的有界 VT 模型，不是新的持久状态；不可用/超限回退 `reset`。
- VT 屏幕模型属于实例的运行时状态，随实例退出/停止/插件重启释放；跨服务端重启不恢复。
- View 卸载或连接断开只影响流，不影响实例；实例继续运行。
- 关闭终端 Tab 的默认 UI 行为（只卸载 View，还是同时发 `stop`）由客户端/产品决定，**不属于本契约**。本契约保证：卸载 View 本身不停止实例，停止必须显式 `stop`。
- 同一实例被多个 View 附着时，输入合并到同一 PTY；尺寸按最后一次 `attach`/`resize` 生效；P0 不提供镜像 UI，P1 客户端实例面板允许为已有实例打开/再开 View（见决策 0004）。

## 自行退出

- shell 退出（正常退出、收到信号、Ctrl-D 等）后，插件结束该实例的流：
  - 输出流最后一帧 `mode:"end"`，`content:"pty.exit"`，payload 为 JSON 退出信息（见 [streams.md](streams.md#退出信息)）；
  - 输入流停止接收，客户端应同时 detach；
  - 实例从 `list` 消失。
- 退出后、宽限期内的 `stop` 仍返回成功； `attach`/`resize` 返回 `instance.stopped`。

## 停止

`stop` 是唯一的显式终止入口：

1. 对 shell 及其进程组做终止：先关闭 PTY 主端并发送 SIGHUP/SIGTERM，超过宽限期仍未退出则发送 SIGKILL；确保子进程被回收，不留下孤儿进程组。
2. 已附着的输出/输入流结束；输出流最后发 `mode:"end"`，带 `pty.exit`，`reason:"stopped"`。
3. 实例转为 `stopped`，从 `list` 消失，保留宽限元数据。

`stop` 不依赖是否有 View 附着；重复调用在宽限期内返回成功。`stop` 与客户端 View 的关闭互不阻塞。

## 插件/内核重启

- PTY 进程随插件进程结束而终止（插件崩溃、内核重启、服务端重启均如此）。
- 客户端已建立的流全部失效；重连后 `platform.v1/stream.attach` 返回 `stream.expired`，`list` 不再包含旧实例。VT 屏幕模型随插件进程丢失，重新创建的实例没有 attach 前快照。
- 客户端应清理旧终端视图，由用户重新创建终端；不要假装旧终端仍在运行。

## 与 Session/工作区的关系

实例属于创建它的 Session 与一个服务端工作区；`list` 只返回本 Session 的实例。P0 只有默认 Session，但实例 ID 仍按 Session 作用域管理。Session 元数据/工作区注册表可跨服务重启保留，**不包含**运行中的 PTY 实例。工作区根只在服务端/插件侧使用，客户端只看到 `workspaceId` 与相对 `cwd`。
