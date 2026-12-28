# 客户端网络状态与 ping（Wave 16）

| 项目 | 内容 |
|---|---|
| 状态 | Wave 16 已实现（2026-12-28）；单元/E2E；线上浏览器 TLS 环境未完成截图 |
| 范围 | 客户端主动 WSS ping、连接 RTT/jitter/丢失、重连/字节/帧/流统计；只读服务端当前连接状态；管理页诊断“网络连接”面板；Tailscale 直连/DERP 路径暂不做 |
| 相关 | [connection.md](connection.md)、[unified-management.md](unified-management.md)、[server/kernel.md](../server/kernel.md) |

## 1. 边界

- 不使用系统 ICMP；客户端 ping 是应用层 WSS `ping/pong`，RTT 包含客户端–Tailscale/WSS–服务端处理路径，不等于裸网络 RTT。
- Tailscale 直连/DERP 路径需要服务端读取 `tailscale status/ping`，作为后续可选增强；本切片不做，也不在 UI 声称显示路径。
- 不记录/展示 token、Cookie、原始 payload、IP、hostRoot；只展示连接计数、耗时、状态与错误码。
- 不新增监听器/端口；全部复用现有 WSS 与 `platform.v1`。

## 2. 服务端只读 op

`platform.v1/connection.status`（空/无参数，严格拒绝未知字段）：

```json
{
  "connectionId": "conn-1",
  "durationMs": 12345,
  "rxBytes": 1234,
  "txBytes": 5678,
  "rxFrames": 10,
  "txFrames": 20,
  "requests": 5,
  "streamInBytes": 0,
  "streamOutBytes": 0,
  "serverTimeMs": 1790000000000
}
```

- 仅当前连接；字段来自 `kernelConn` 既有计数；不返回 deviceId/token/IP/path。
- 只读、无副作用；失败返回协议错误。
- `platform.v1` 当前 `handlePlatformRequest` 增加该 op；客户端通过现有 `connection.request('platform.v1','connection.status')` 获取（无需新 capability）。

## 3. 客户端指标与主动 ping

- `Connection` 可选接口新增只读指标/探测能力（保持向后兼容，旧 fake 可不实现）：
  - `networkStats(): NetworkStats`：`status, sessionId?, connectedAt?, lastError?, reconnectCount, bytesIn, bytesOut, framesIn, framesOut, pingSamplesMs, pingLost, serverStatus?`（具体字段由实现冻结）。
  - `pingServer(count=5, timeoutMs?) -> Promise<PingSummary>`：连续发应用层 ping（复用协议 ping/pong，唯一 requestId，不干扰 heartbeat；超时/断线计 lost；返回 `samplesMs,min,max,avg,jitter,lost,count`）。
- ConnectionImpl 统计：
  - 入站/出站帧数与字节（按实际帧大小；连接级别，不统计业务 payload 内容）；
  - 重连次数、最后一次错误、连接建立时间；
  - active ping 请求匹配 pong；heartbeat ping/pong 与 active ping 不互相误判；
  - 断开/重连后保留计数与样本，直到页面卸载；不持久化。
- 客户端请求 `platform.v1/connection.status` 仅在网络面板打开/刷新/测试时调用；失败隔离显示。

## 4. 管理页诊断“网络连接”面板

- ManagementCenter 诊断 tab 新增 section（`data-role="network-section"`）：
  - 连接状态/会话/连接时长/重连次数/最近错误；
  - 本端 bytes/frames（入/出）；
  - 服务器当前连接只读计数（connectionId、duration、rx/tx、frames/requests/streams）；
  - 延迟：最近/平均/最小/最大/jitter/lost；按钮 `data-action="network-ping"` 连续 5 次 ping，`data-action="network-refresh"` 刷新；
  - 明确提示“应用层 WSS ping，不含 Tailscale 路径信息”。
- 打开诊断懒加载网络数据；刷新当前 tab 重新请求；关闭 overlay/卸载停止定时/避免晚到响应写 DOM；不阻塞其他诊断块；textContent-only。
- Shell 注入 network 适配器（Connection）；无 network 能力时网络块显示不可用，不隐藏其他诊断。

## 5. 测试

- 服务端：connection.status 字段/只读/无敏感字段/严格参数/kernel 当前连接；现有协议测试。
- Client：active ping 正常 RTT/lost/超时/断线；不破坏 heartbeat；帧/字节统计；重连计数/错误；网络面板渲染/按钮/刷新/错误隔离/卸载；TWA/PWA fake 兼容。
- E2E：既有 14 回退；线上/模拟器可手工验证 ping 与连接状态。

## 实现注记（Wave 16 客户端）

- `platform.v1/connection.status` 的线上字段冻结为 `connectionId,durationMs,rxBytes,txBytes,rxFrames,txFrames,requests,streamInBytes,streamOutBytes,serverTimeMs`；§2 示例中的 `streamBytesIn/streamBytesOut` 是较早的文档名，客户端严格解析只接受上述十个字段（缺少或多余字段均报 `client.protocol_error`）。
- `Connection` 新增可选 `networkStats(): NetworkStats` 与 `pingServer(count=5, timeoutMs=3000): Promise<PingSummary>`；未实现这两个方法的旧 fake 继续可用。统计为页面生命周期累计值，重连不清零；`connectedAt/durationMs` 仅描述当前已 ready 的连接。
- `NetworkStats` 字段：`status,sessionId?,connectedAt?,durationMs?,lastError?,reconnectCount,bytesIn,bytesOut,framesIn,framesOut,pingSamplesMs,pingLost`。`lastError` 只保留清洗后的 `{code,message}`（限长、单行，并遮盖 token/URL/IP/本机路径），不保存 details。
- `PingSummary` 字段冻结为 `count,lost,samplesMs,min?,max?,avg?,jitterMs?`；`jitterMs` 是相邻 RTT 样本绝对差值的平均值（单样本为 0）。active ping 顺序逐次发送，使用独立 `ap-*` requestId；heartbeat 继续使用 `hb-*`。单个 ping 超时或连接断开计 lost，已开始的批次在断线后以剩余 lost 结算而不是 reject；连接未 ready 或参数非法时以协议/未连接错误 reject。
- UI 适配器 `ConnectionNetworkAdapter`（`createConnectionNetworkAdapter` / `connectionNetworkAdapter`）提供 `snapshot()`、`requestServerStatus()`（严格解析后缓存）、`ping()`（固定调用 `pingServer(5)`）；Shell 通过 `ManagementCenterOptions.network` 注入。无 provider 时诊断区 `data-role="network-section"` 显示不可用。网络区块只在诊断 tab 激活/刷新时请求 `connection.status`，其错误不进入 tab 级错误列表。
