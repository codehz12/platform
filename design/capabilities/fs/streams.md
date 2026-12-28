# 文件传输流

本文只讲 `fs.v1` 的大对象传输：下载流、上传流、分块、校验、断点与临时文件。小读写在 [operations.md](operations.md)，路径规则在 [paths.md](paths.md)。

## 下载流（`download`）

`download` 请求（信封带 `instanceId`，`params: {path, offset?}`）返回：

```json
{
  "path": "build/out.bin",
  "size": 10485760,
  "mtimeMs": 1766000000000,
  "streams": {
    "data": {"streamId":"st-dl...","direction":"server->client","content":"fs.chunk","ack":"cumulative"}
  }
}
```

- 流方向 `server->client`，内容类型 `fs.chunk`。每帧 payload 是文件从 `offset` 开始的一段连续字节；帧内 payload 不超过 `limits.maxPayload`（暂定 64 KiB）。
- 每帧带 `digest`（该帧 payload 的 SHA-256）；客户端应校验。
- 客户端按 `seq` 顺序追加到本地文件；`ack` 表示已写入/保存到的最后帧。**流控**：未确认窗口暂定 256 KiB；服务端在没有窗口时暂停读取，不静默丢帧。
- 正常结束：`mode:"end"`、空 payload；客户端收到的总字节数应等于 `size - offset`。读文件出错时结束帧带 `error`（如 `fs.io`）。
- `offset` 用于断点续传：服务端从该偏移开始读；`offset` 必须是 `0..size` 的整数，否则 `fs.invalid_argument`。文件在传输期间可能被其他操作修改；P0 不提供快照或一致性保证，客户端可用返回的 `size`/`mtimeMs` 判断是否发生变化。
- 断线时，流由平台保留一个有界窗口：若 `cursor` 在窗口内，用 `platform.v1/stream.attach` 接着收；窗口不够则 `stream.expired`。此时客户端用已经落盘的字节数作为新的 `offset` 重新调用 `download`（或从更早的可信偏移重下）。
- 显式 `stream.detach` 表示不再消费该下载；服务端可暂停读取并在保留期内保留流状态，过期后回收。P0 不单独提供取消下载的操作，丢弃本地数据即可；要续传就从已保存的偏移重新 `download`。
- 只支持普通文件（按 [paths.md](paths.md) 跟随根内符号链接）；目录 → `fs.is_dir`，特殊文件 → `fs.not_supported`。

## 上传流（`upload`）

上传分两步：**数据流**把字节写入服务端临时文件，**提交**（`uploadCommit`）校验并原子替换到目标路径。上传状态由 `uploadId` 标识。

### 开始/恢复

请求 `upload`（信封带 `instanceId`）：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 目标文件（工作区相对路径，最终必须是普通文件路径） |
| `size` | int | 是 | 目标文件总大小（字节），≥ 0 |
| `sha256` | string | 否 | 整文件 SHA-256（小写 hex）；提供时在提交时校验 |
| `overwrite` | bool | 否 | 目标已存在时是否允许覆盖，默认 `false` |
| `uploadId` | string | 否 | 恢复已有的未完成上传；提供时必须与原上传的 `instanceId`/`path`/`size`/`sha256`/`overwrite` 一致 |

返回：

```json
{
  "uploadId": "up-...",
  "path": "build/out.bin",
  "offset": 0,
  "size": 10485760,
  "streams": {
    "data": {"streamId":"st-ul...","direction":"client->server","content":"fs.chunk","ack":"cumulative"}
  }
}
```

- `offset` 是服务端已经写入临时文件的字节数。新上传为 0；带 `uploadId` 恢复时返回当前已保存偏移，客户端应从该偏移继续发送，不能重发 `offset` 之前的数据。
- 恢复会产生一条**新**的 `client->server` 流，旧的同 uploadId 流随之失效。恢复时参数与第一次不一致返回 `fs.upload_mismatch`；`uploadId` 不存在、已提交/取消或超过保留期返回 `fs.upload_not_found`。
- 临时数据存放在服务端私有位置，不出现在 `list`/`stat` 等文件 API 中；实现应保证临时文件与目标位于同一文件系统，或用等价方式保证提交时的原子替换。

### 数据流

- 客户端按顺序发送 `fs.chunk` 帧，payload 从 `offset` 开始连续；单帧不超过 `limits.maxPayload`。帧头 `digest` 可选，提供时服务端校验。
- 服务端收到并写入临时文件后才累计 `ack`。客户端遵守未确认窗口（暂定 256 KiB）；进度按已发送/已确认字节计算。
- 客户端发完 `size - offset` 字节后发送 `mode:"end"` 的空帧；服务端确认最后一帧即可。**这时文件还没有提交**，目标路径仍是旧文件或不存在。
- 若服务端收到的字节数超过声明的 `size`、`digest` 校验失败或写入临时文件失败，应将此次上传标记为失败并停止后续确认；客户端在 `uploadCommit` 时得到明确错误。服务端不得把超出声明大小的数据写入目标。
- 断线重连：先尝试 `platform.v1/stream.attach` 续接原上传流（对 `client->server` 流，`fromSeq` 是服务端期望的下一个序号，客户端重发未确认帧）；若 `stream.expired`，用 `uploadId` 重新调用 `upload` 获取新的流和当前 `offset`。

### 提交（`uploadCommit`）

请求（信封带 `instanceId`，`params: {uploadId}`）：

- 服务端检查：数据已收齐（收到 `size` 字节）、整文件 `sha256`（若声明）、目标路径合法性、父目录存在、`overwrite` 规则。全部通过后原子替换/创建目标文件。
- 成功返回 `{path, size, mtimeMs}`；之后 `uploadId` 进入已提交状态，保留期内重复 `uploadCommit` 返回相同结果（幂等重试）。
- 失败错误：
  - `fs.upload_not_found`：未知/过期/已取消；
  - `fs.size_mismatch`：收到的字节数少于声明大小（可继续恢复后重试提交）；
  - `fs.hash_mismatch`：整文件 SHA-256 不匹配（或上传帧 digest 失败），此次上传数据作废，需重新开始；
  - `fs.exists`：目标已存在且 `overwrite=false`（上传状态仍保留，可取消）；
  - `fs.is_dir` / `fs.not_dir` / `fs.outside_root` 等路径错误（上传状态仍保留，可取消）。
- 提交成功后缓存/临时数据回收；保留期结束后 `uploadId` 失效。

### 取消（`uploadCancel`）

请求（信封带 `instanceId`，`params: {uploadId}`）：丢弃临时文件和上传状态，返回 `{}`。重复取消或已过期的 uploadId 得到 `fs.upload_not_found`。已提交的上传不能再取消（`fs.upload_not_found`）。取消后客户端需要重新开始上传。

## 保留与清理

- 未完成上传在**最后一次活动（开始、恢复、发送帧、提交失败）后**保留一段空闲时间，P0 暂定 1 小时。
- 已提交上传保存 tombstone（用于幂等重复提交）同样暂定 1 小时；之后删除状态。
- Session 结束或文件插件重启时，未完成/已提交 tombstone 与临时文件全部丢弃；客户端需要重新上传。
- 上传/下载不产生独立 Job 对象；进度由流序号和字节数表达，取消/清理用流 detach 或 `uploadCancel`。
