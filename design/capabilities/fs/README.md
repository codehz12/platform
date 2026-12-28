# fs.v1 文件能力

| 项目 | 内容 |
|---|---|
| 状态 | P0 契约 + P1（2026-12-19）多工作区/scope 扩展 |
| 日期 | 2026-12-19 |
| 提供者 | 文件插件（首方，独立子进程；P1 版本 1.1.0） |
| 相关文档 | [能力通用约定](../README.md)、[协议骨架](../../protocol/README.md)、[workspaces.md](../../server/workspaces.md)、[决策 0001 §3](../../decisions/0001-p0-baseline.md)、[决策 0005](../../decisions/0005-workspaces-scopes-and-admin-plane.md) |

文件能力把服务端工作区目录暴露给客户端：列目录、查元数据、读写小文件、上传/下载大文件、增删改。P1 支持多个服务端工作区；每个**被授予**且有效 scope 非空的工作区对应一个文件实例。客户端文件 Renderer 负责呈现；服务端负责真实文件系统操作、路径安全、scope 检查与分块传输。

## 对象模型

| 对象 | 含义 | 归属 |
|---|---|---|
| 工作区 | 服务端配置的根目录、scope 与稳定 `workspaceId`（见 [workspaces.md](../../server/workspaces.md)） | 平台 Workspace Registry |
| 文件实例 | 一个被授予工作区的根（逻辑实例，不是进程）；每个授权工作区一个 `fs-...` | 文件插件 |
| 路径 | 相对**该实例工作区根**的 POSIX 路径，根为 `""`/`"."` | 由 [paths.md](paths.md) 定义 |
| 文件 View | 客户端文件界面；本地保存当前工作区、路径、选择、滚动等 | 客户端 Renderer |
| 数据流 | `fs.chunk` 的下载/上传流 | 平台流 + 文件插件 |

- **P1**：文件插件在初始化/重载时通过 `host.workspace.list` 取得被授予且有效 fs scope 非空的工作区，逐个 `os.OpenRoot` 并注册实例；`fs.instances` 返回全部当前可用实例。无授权工作区时插件仍可健康运行，实例列表为空。
- 工作区根由服务端配置；客户端只看到 `workspaceId`、`label`、`state`、`scopes`；看不到 `hostRoot`。文件 View 持久绑定 **`workspaceId` + 相对路径**；运行时 `instanceId` 是随机值，重连/插件重载后由 `fs.instances` 按 `workspaceId` 重新解析；关闭 View 不影响实例或文件。
- 文件本身保存在磁盘上，插件重启不会丢文件；上传中的临时状态会丢。P1 不提供客户端创建/销毁文件实例的操作；根新增/删除/变更由本地管理面触发插件重载（见 [workspaces.md](../../server/workspaces.md) §5）。
- 不提供 watch 流；刷新通过重新 `list`/`stat` 完成。没有服务端文件锁、版本号或 ETag；并发写/改名的行为由文件系统操作本身和 `overwrite` 规则决定（见 [streams.md](streams.md) 与 [operations.md](operations.md)）。

## P1 scope 与有效权限

- 工作区 scope 上限与 fs 插件 grant 的交集是**有效 fs scope**：`fs.read`、`fs.write`、`fs.delete`。映射与操作见 [operations.md](operations.md) 的 scope 表；未授予/被撤销的操作返回 `fs.permission_denied`。
- `fs.instances` 只列出被授予 fs scope 的 enabled 工作区；每项含 `{instanceId,workspaceId,label,scopes}`，`scopes` 是该实例的有效 fs scope。宿主根缺失/不可访问的工作区不注册实例（客户端从 `platform.v1/workspaces.list` 看到其 `state`）。
- scope/grant 改动可能要求重载文件插件以重建实例；scope 的逐操作检查不能仅依赖启动缓存。插件不检查工作区外的路径；路径始终在实例根内。跨工作区复制/移动不支持。
- 与 P0 兼容：旧 `fs.instances` 的 `instanceId`/`label` 字段仍保留；默认工作区实例排最前，旧客户端取第一个实例时落到默认工作区（前提是其有 fs 授权）；新客户端按 `workspaceId` 绑定。

## 文档索引

- [paths.md](paths.md)：工作区相对路径、符号链接、特殊文件、根目录保护。
- [streams.md](streams.md)：下载/上传流、分块校验、断点续传、临时文件与提交。
- [operations.md](operations.md)：操作参数/结果、分页游标、scope 要求、错误码。

## 操作地图

| `op` | 作用 | 关键点 |
|---|---|---|
| `instances` | 列出可用文件实例 | P1 每授权工作区一个；返回 `workspaceId`/`label`/`scopes` |
| `list` | 目录列表 | `fs.read`；分页；条目类型/大小/mtime |
| `stat` | 单个路径元数据 | `fs.read`；跟随根内符号链接 |
| `read` | 小范围读取 | `fs.read`；内联 payload，单次不超过 `maxPayload` |
| `write` | 小文件整体写入 | `fs.write`；内联 payload；默认覆盖；≤ `maxPayload` |
| `mkdir` | 新建目录 | `fs.write`；父目录必须存在 |
| `rename` | 重命名/移动 | `fs.write`；同实例（同工作区）内；默认不覆盖 |
| `remove` | 删除文件/目录 | `fs.delete`；目录递归需显式 `recursive` |
| `download` | 打开下载流 | `fs.read`；支持按 `offset` 续传 |
| `upload` | 开始/恢复上传流 | `fs.write`；写入临时文件，需 `uploadCommit` 完成 |
| `uploadCommit` | 校验并提交上传 | `fs.write`；原子替换目标；幂等重试 |
| `uploadCancel` | 丢弃未完成上传 | `fs.write` 检查；清理临时文件与状态 |

## 流内容

| `content` | 方向 | 用途 |
|---|---|---|
| `fs.chunk` | `server->client` | 下载文件块 |
| `fs.chunk` | `client->server` | 上传文件块 |

流的具体语义（分块大小、校验、end、续传）见 [streams.md](streams.md)。流描述中的 `direction` 用于区分上传/下载。scope 撤销/工作区禁用的在途流处理见 [workspaces.md](../../server/workspaces.md) §5。

## 范围与边界

- 文件管理器 P1 功能裁剪（预览、搜索、冲突 UI、外部设备等）属于渲染/产品层；本契约只保证上表基础操作和上传/下载流。
- 不提供文件 watch 事件、全文搜索、缩略图/预览专用接口、压缩包浏览、外部卷/设备访问、跨根复制/移动、回收站。
- 不提供多用户权限模型；操作以服务端用户身份执行；工作区 scope/plugin grant 是应用层授权，**不是 OS 沙箱**（见 [workspaces.md](../../server/workspaces.md) §8）。权限错误按 `fs.permission_denied` 返回。
- 文件访问严格限制在实例根内；绝对宿主机路径不出现在结果/错误中。工作区根由 `os.Root` 锚定，符号链接/特殊文件规则见 [paths.md](paths.md)。
- 不做跨请求事务；多个请求并发执行时由文件系统提供单操作原子性，冲突按操作规则返回错误。
- P1 仍可能有一个工作区根不可用；文件插件只为可用根注册实例，不因单个根失败让全部 fs 能力不可用（根目录不可用状态见 [workspaces.md](../../server/workspaces.md) §5）。
