# 文件 Renderer

文件 Renderer 使用 `fs.v1` 展示工作区目录、执行文件管理操作、上传/下载文件。能力语义以 [fs.v1 契约](../../capabilities/fs/README.md) 为准；传输流细节见 [../connection.md](../connection.md)。

绑定信息：文件实例 `instanceId` + 当前路径（视图本地状态，初始为根 `""`）。P0 不提供文件内容预览/编辑；需要读取内容时下载或留给后续 Renderer。

## 挂载与列表

1. 取得默认文件实例（Shell 已从 `fs.v1/instances` 解析，或在此调用）；实例不可用则显示错误。
2. 调用 `fs.v1/list {path}` 获取第一页；显示面包屑（根显示为工作区 `/`，不显示宿主绝对路径）、条目列表、加载状态。
3. 条目按服务端返回顺序显示：名称、类型、大小、修改时间；`kind` 为 `file` / `dir` / `symlink` / `other`。目录可进入；`other` 特殊文件不提供打开或下载（只能重命名/删除）；普通文件不提供“打开”语义但可下载；符号链接由服务端解析规则决定能否进入，失败时显示错误。
4. 分页：`nextCursor` 非空时提供“加载更多”；翻页不是快照，目录变化可能导致重排/重复，客户端遇到异常可重新刷新第一页；提供刷新按钮。
5. 不实现 watch；本地操作完成后刷新当前目录（或受影响的父目录）；焦点恢复时可重新 list（可选）。

## 导航

- 点击目录、面包屑、返回上一级都会更新本地当前路径并重新 `fs.list`；路径始终是工作区相对路径，拼接新名称时检查不含 `/`、不是 `.`/`..`。
- 当前路径保存到 Shell 的 View 定义（本地持久化）；页面重载后按保存路径重新 list。
- 服务端返回 `fs.not_found`（路径被外部删除）时显示空/错误状态并回到可恢复的上级或根。

## 本地文件操作

| 操作 | 请求 | 客户端行为 |
|---|---|---|
| 新建文件夹 | `fs.v1/mkdir {path}` | 输入名称（校验单段名称），成功后刷新当前目录 |
| 重命名/移动 | `fs.v1/rename {from, to, overwrite?}` | 默认 `overwrite=false`；目标已存在时显示 `fs.exists`，由用户选择改名或（仅文件）确认覆盖后用 `overwrite=true` 重试 |
| 删除 | `fs.v1/remove {path, recursive?}` | 删除前确认；目录由用户选择是否递归（`recursive=true`），否则 `fs.not_empty` 提示 |
| 刷新 | `fs.v1/list {path}` | 重新拉取第一页，丢弃旧游标 |

操作完成后刷新受影响的目录视图；失败时保留原列表并显示错误，不静默假装成功。删除/覆盖等破坏性操作需要明确确认，递归删除尤其要显示影响范围。

## 上传

1. 通过 Host API `files.pick` 选择 `File`（可多选）；目标路径 = 当前目录 + 文件名。
2. 每个文件调用 `fs.v1/upload`（信封带 `instanceId`，`params` 含 `path`、`size`、`overwrite`）；若目标存在，先提示用户选择覆盖或改名，再以相应 `overwrite` 发起。P0 不传整文件 `sha256`（浏览器端计算整文件哈希需要额外实现），可选地对每个块计算 SHA-256 放在帧头 `digest` 中。
3. 按 `connection.limits.maxPayload` 切块读取 `File.slice(offset, offset + chunkSize)`，通过上传流的 `write(payload, {digest})` 发送；遵守未确认窗口，显示已发送/已确认字节进度。
4. 全部字节发完后 `end()`；等待流把全部未确认帧（含 end）确认（`drain`/等 ack 完成），再调用 `fs.v1/uploadCommit {uploadId}`。提交成功显示结果并刷新目录。
5. 断线：连接层自动重连并尝试 `stream.attach` 续传未确认帧；若流过期，用 `uploadId` 重新调用 `fs.v1/upload` 获取新流和当前 `offset`，从该偏移继续读文件。服务端返回 `fs.upload_not_found` 时只能重新上传。
6. 取消：停止读取/发送，`detach` 上传流并调用 `fs.v1/uploadCancel`；刷新/关闭 View 时若有活动上传，需向用户确认，确认后取消并清理（P0 不提供后台传输任务）。
7. 支持多个上传/下载任务并行（P0 可限制并发数，但不在协议/客户端层强制串行）；每个任务独立显示进度、错误、取消。`fs.exists`/`fs.conflict` 等错误展示明确原因；不要自动覆盖已有文件。

## 下载

1. 对文件调用 `fs.v1/download {path, offset}`；目标路径/名称用于保存。
2. 结果包含 `size`、`mtimeMs` 和 `data` 流；每个 `fs.chunk` 帧带 SHA-256 `digest`：先校验，再把字节追加到本地块缓冲，**存储/校验完成后**才确认 ack。显示已接收字节进度。
3. 正常 `end` 后确认，比较接收总字节数与 `size`；组装 Blob 并调用 Host API `files.save({name, blob})`。`fs.io`/校验失败等显示错误，允许重新下载。**移动端/TWA**：`files.save` 点击隐藏 anchor 后不立即撤销 Blob URL 或移除 anchor（默认 1s 移除、60s 撤销），避免 Android Chrome 异步交给 DownloadManager 前 URL 失效导致无文件/0 字节；桌面行为不变。
4. 断线：连接层若能在保留期内续接则继续；流过期时用已保存的字节数作为新 `offset` 重新 `fs.v1/download`（在页面内保留已收块缓冲）。若新结果的 `size`/`mtimeMs` 与之前不一致，提示文件已变化，让用户选择重新下载，避免拼接出损坏文件。
5. 取消：`detach` 下载流并丢弃本地块缓冲；P0 不单独调用服务端取消操作，服务端按保留期处理流。
6. 页面刷新/关闭：未保存的本地缓冲丢失，重新打开后从 0 下载（P0 不持久化部分文件，避免浏览器存储复杂化）。

## 错误与边界

- 能力错误（`fs.not_found`、`fs.permission_denied`、`fs.invalid_path`、`fs.outside_root`、`fs.conflict` 等）按 `code` 映射为可读提示；`message` 可直接显示辅助说明。
- 目录列表为空是正常状态，不是错误；`other` 类型条目不可读写，不能对它发起上传/下载/读取。
- 宿主绝对路径永不展示；错误信息也不应泄露宿主机路径（服务端契约要求）。
- P0 不做：文件预览/编辑器、搜索、缩略图、压缩包、回收站、外部设备/多根、watch、排序切换（按服务端名称顺序展示）、拖拽移动（可通过重命名/移动实现后续增强）。
- 关闭 View 会 detach 传输流并取消未完成上传（需确认）；文件本身和服务端实例不受影响。

## 本地状态

当前路径、列表游标、已加载条目、选中的条目、上传/下载任务进度、确认弹窗状态；页面刷新后列表与传输任务丢失，仅当前路径可经 Shell 的 View 定义保留。


## P1 增补（2026-12-19，决策 0005）

- P1 起 `fs.v1/instances` 可返回多个工作区对应的文件实例（每项 `instanceId`、`workspaceId`、`label`、`scopes`）。文件 Renderer 在新建/恢复 View 时通过 `platform.v1/workspaces.list` 与 `fs.v1/instances` 选择/解析工作区，看到的是 `workspaceId`/label/有效 scopes，不接触 `hostRoot`。
- 本地布局/持久化绑定 **`workspaceId + 相对路径`**；`instanceId` 是运行时随机值，重连或插件重载后按 `workspaceId` 重新映射。旧 P0 布局迁移到 `ws-legacy`。
- 可见/可操作范围按 effective scopes（`workspace.scopes ∩ pluginGrants`）显示与限制；拒绝/越权由插件/内核返回能力错误，UI 仅作为提示。无插件 OS 沙箱时不要声称这是文件系统隔离。
- 多工作区选择、切换根属于客户端本地 UI；文件操作/流仍指向当前 View 绑定的实例。当前工作区根缺失时该实例不出现，View 显示不可用状态并允许选择其他工作区。
