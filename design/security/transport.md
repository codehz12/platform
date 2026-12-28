# 传输安全与连接认证

本文定义 P0 的 HTTPS/WSS 入口、设备认证、token 生命周期与撤销。配对流程见 [pairing.md](pairing.md)，权限模型见 [permissions.md](permissions.md)；协议字段见 [../protocol/README.md](../protocol/README.md)。

## 传输

- **唯一外部入口：Tailscale HTTPS**（决策 0002）。Tailscale 用节点的 `*.ts.net` 证书终止 TLS，并把 HTTPS/WSS 反向代理到只监听本机的平台服务；浏览器看到的是受信任的同源 HTTPS。
- 平台服务默认只绑定回环地址（见 [network.md](network.md)）；局域网/公网接口不直接暴露 HTTP 或 WSS。不得使用自签名证书 + 浏览器例外，也不做明文降级。
- PWA 不固定证书，由浏览器系统信任库验证 Tailscale 证书；原生客户端未来可做 pinning（决策 0001 §7）。
- 配对/认证辅助端点为 `POST /api/pair`、`/api/auth/challenge`、`/api/auth/token`，WSS 为 `/ws`；都走同一个 HTTPS 源、POST + JSON、`Cache-Control: no-store`。token 不得进入 URL；配对码只允许出现在入口 URL 的 fragment（`#pair=…`，见 [pairing.md](pairing.md)），不得进入查询串或日志。
- WebSocket 服务端校验 `Origin` 为配置的 PWA 源，防止跨站 WebSocket 劫持；其他来源的握手拒绝。

## 握手认证

1. 浏览器建立 WSS（TLS 由 Tailscale 入口提供）。
2. 客户端发送 `hello`，其中 `auth` 携带 `{deviceId, token}`（token 由 [pairing.md](pairing.md) 的挑战流程取得）。
3. 服务端校验：token 格式与哈希存在、未过期、`deviceId` 与设备记录匹配、设备未撤销。失败不进入请求阶段，直接以 WebSocket Close 帧结束：`4401 auth.failed`、`4403 auth.revoked`、`4408 auth.expired`（token 过期/服务端重启后未知，客户端可刷新后重试一次）、`4429 auth.rate_limited`；Origin/策略拒绝用 `1008 permission.denied`；协议版本不符用 `4426 protocol.version_mismatch`。Close 帧 reason 为错误码字符串，不承诺发送 JSON 错误体。完整表见 [协议 §3](../protocol/README.md)。
4. 通过后返回 `welcome`（`sessionId`、能力、限制）；连接绑定到该设备与默认 Session。后续请求只使用这条已认证连接。
5. token 在连接建立后**不因短期到期而自动断开**；断线重连时必须使用仍有效、已轮换或重新申请的 token。服务端重启/设备撤销会使活跃 token 失效；处于断开状态的旧 token 再次连接时归入 `auth.expired` 或 `auth.revoked`。

## token 规则

- token 是随机高熵不透明字符串（P0 建议 256 位随机值，base64url），不是自包含 JWT；服务端只存其哈希、所属设备和过期时间，**不存明文**，不写日志/URL。
- 默认 TTL 暂定 1 小时；到期后客户端用设备私钥重新走“挑战 → 签名 → 签发”，无需重新配对。
- token 不包含权限位；P0 所有已配对设备权限相同（见 [permissions.md](permissions.md)），后续可加 scope。
- 认证材料失败/限速在日志中只记录结果与来源摘要，不记录 token、nonce 或签名全文。

## 撤销与重连

- CLI 撤销设备后：服务端在设备记录写入 `revokedAtMs`（保留记录以区分 `auth.revoked`），清空该设备的 token/挑战；内核查找该设备的所有活跃连接并关闭（客户端收到断开后不应无限重试，显示“设备已被撤销/需要重新配对”）。
- 撤销不会删除工作区文件或停止服务端实例；其他设备仍可在保留期内附着已有流（P0 单用户模型）。
- 服务端重启后设备记录仍在，token/挑战全部丢失；客户端重新用设备密钥申请 token 即可，不需要重新生成配对码。
- 客户端在 token 过期时自动执行挑战/签发；设备已撤销或签名失败时停止自动重试并给出明确错误。重连/刷新需要新的 token；不得把 token 持久化到 `localStorage`、URL 或日志中。

## 错误与速率

- 配对/挑战/token 端点都限速，失败有退避；经 Tailscale Serve 反代后来源 IP 可能失真，限速以配对码哈希、deviceId、全局计数为主，不信任未经验证的转发头。重复错误不泄露详细状态。
- 认证失败计数可记录到控制平面日志，但日志轮转由系统服务负责；暴力尝试不应拖垮内核（限制并发/队列）。
- 后续 native 客户端的证书固定、mTLS、服务端身份签名与 token scope 属于扩展项，不阻塞 P0。
