# 服务器流量日志与性能观测（Wave 6.1 首片）

| 项目 | 内容 |
|---|---|
| 状态 | 已实现首片（2026-12-21）；只会话/监听器字节计数，不含 TURN/Tailscale 加密层开销 |
| 范围 | 服务器端网络/流量日志、日志字段、隐私边界、查看方式；不改协议、不新增远程采集端口 |
| 相关 | [deploy](../../docs/deploy.md)、[server/README](README.md)、[kernel](kernel.md)、[webapps-multiapp](webapps-multiapp.md) |

## 1. 目标

在不记录 token/路径/网页内容/终端内容的前提下，回答：

- PWA/API 与各 Web 应用（DSH、code-server）各使用了多少上下行字节；
- 连接数、连接持续时间、WSS 帧数、请求数、终端/文件流字节；
- 某段操作（如打开 DSH workbench、切任务视图、开终端）前后的流量变化，以便定位带宽瓶颈。

## 2. 实现

- `internal/traffic`：
  - 包装 `net.Listener`/`net.Conn`，按 listener 名称累计 `rx_bytes`/`tx_bytes`、活跃连接数、新连接数；
  - 不读取或解析业务 payload；只对 `Read`/`Write` 返回值累加；
  - 每 **60 秒**输出一条 `traffic summary`（仅在有流量/新连接时）；进程退出输出 `traffic final summary`。
- 监听器标签：
  - `api`：PWA 静态资源、WSS（`platform.v1`/`platform.admin.v1` 与所有控制请求）、配对等；
  - `webapp_<appId>`：独立 app origin 网关（如 `webapp_dsh`、`webapp_code-server`）；包含 iframe 的 HTTP 与 WebSocket 流量。
- `internal/kernel` 每条 WSS 连接关闭时输出 `traffic connection`：
  - `conn`、`device`、`duration_ms`；
  - `rx_bytes`/`tx_bytes`、`frames_in`/`frames_out`、`requests`；
  - `stream_in_bytes`/`stream_out_bytes`（流帧字节；含终端/文件/受管能力数据）。
- 日志写入现有 `slog` 输出 → systemd journal；不新增日志监听端口/文件。journal 持久化按 systemd 配置；需要独立文件/轮转时由系统 journald 管理。
- 计数位置是 **Tailscale Serve 之后的 platformd 回环 listener**：反映应用层 HTTP/WS 负载；不含 Tailscale/TLS 封装、重传、协议头等网络层开销。`api` 与 webapp 计数不含浏览器到 Tailscale 的本地链路。

## 3. 日志示例

```text
traffic summary interval_seconds=60 api_rx_bytes=... api_tx_bytes=... api_new_connections=... api_active_connections=... webapp_dsh_rx_bytes=... webapp_dsh_tx_bytes=...
traffic connection conn=conn-3 device=dev-... duration_ms=... rx_bytes=... tx_bytes=... frames_in=... frames_out=... requests=... stream_in_bytes=... stream_out_bytes=...
traffic final summary ...
```

隐私/安全：

- 不记录 token、配对码、cookie、URL 路径、查询串、请求/响应 payload、终端内容、文件内容、网页内容；
- `device` 仅在已认证 WSS 连接关闭时出现（与现有审计日志相同的 deviceId 粒度）；
- 失败连接/未认证连接只可能在 API listener 计数，不会生成带设备身份的 connection 日志；
- 首片不记录代码内容/IP/地理位置；需要 IP 级分析时应在 Tailscale/journal 层单独评估。

## 4. 如何看

```bash
# 实时看流量汇总与连接摘要
journalctl --user -u platform.service -f | grep -E 'traffic (summary|connection|final)'

# 最近一小时
journalctl --user -u platform.service --since '1 hour ago' | grep 'traffic '
```

配合服务器侧指标：

```bash
ps -o pid,rss,pcpu,cmd -C code-server -C platformd -C node
# 或 systemctl --user status platform.service
```

## 5. 局限与后续

- 首片只有字节/连接/帧/请求计数，不包含分 capability/op 的延迟、p50/p95、HTTP 路径聚合；
- 只有 60 秒聚合；短操作需看 WSS 连接关闭日志（长连接可能很久不关闭，需改用 summary 或后续实时指标）；
- 不含 Tailscale 线缆开销、CPU/内存采样；code-server 等子进程 RSS 需 `ps`/systemd/cgroup 另行观测；
- 后续可增加：按 capability/op 的请求数/响应字节/延迟直方图、按 app 的 HTTP 状态/大小、RSS/cgroup 采样、可选指标文件/CSV 导出、可配置采样间隔。采集仍不得返回业务内容或认证秘密。
