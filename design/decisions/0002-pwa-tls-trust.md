# 0002 · PWA 的 TLS 信任方式

| 项目 | 内容 |
|---|---|
| 状态 | **已确认（2026-12-18 用户确认采用 A）** |
| 日期 | 2026-12-18 |
| 范围 | P0 PWA 客户端如何验证服务端 TLS / 获取 HTTPS 入口 |
| 相关文档 | [决策 0001 §5/§7](0001-p0-baseline.md)、[客户端 PWA 页](../client/pwa.md)、[客户端连接层](../client/connection.md) |

## 背景

决策 0001 §5 选定 P0 客户端为浏览器 PWA；§7 约定首次配对用配对码携带的服务端公钥指纹**固定 TLS 证书**。实现 PWA 时发现这两条存在冲突：

- 浏览器中的 WebSocket API 不暴露服务端证书，JavaScript 也**无法做证书固定**；浏览器总是按操作系统/浏览器的信任库验证 TLS。
- PWA 要在 Android Chrome 中作为安全上下文使用（WebCrypto、剪贴板、Service Worker 等），需要受信任的 HTTPS 来源；自签名证书加“继续访问”的例外既不可靠也不安全。
- 因此，决策 0001 §7 的“证书固定”适用于未来原生壳/自定义 TLS 客户端；PWA 需要另一条受信任的 TLS 路径。

## 选项

### A. 使用 Tailscale 提供的 HTTPS（已采用）

- 通过 Tailscale 的证书能力（如 `tailscale cert` / `tailscale serve`）为节点的 `*.ts.net` 名称取得公开 CA 签发的证书，并让 Tailscale 把 HTTPS/WSS 反向代理到只监听本机的平台服务。
- 浏览器信任公开 CA；PWA 静态资源与 WSS 同源（同一个 `https://<node>.<tailnet>.ts.net` 入口）。
- 用户当前已有 Tailscale；网络加密同时有 WireGuard 与 HTTPS。平台自己的配对、设备密钥和 token 认证照常进行，**不把认证外包给 Tailscale**。

**代价**：依赖 tailnet 提供 HTTPS 入口（协议与认证不依赖它）；不使用 Tailscale 时需要另一条入口。

### B. 平台本地 CA 安装到设备

- 服务端生成 CA + 服务端证书（SAN 包含配置的主机名/IP）；用户把 CA 证书安装到 Android 的受信任证书存储。
- PWA 与 WSS 从平台自己的 HTTPS 入口提供服务。
- **不进入 P0 实现；仅作为未来不支持/不想使用 Tailscale HTTPS 时的备选方案保留讨论。**

### C. 先做原生壳

原生壳可以固定证书，但违背决策 0001 §5 的 P0 顺序，不采用。

### D. 自签名证书 + 浏览器例外

不采用：浏览器对证书错误的例外不可靠、会削弱安全语义，移动端还可能影响 PWA 安装和安全上下文能力。

## 决定

1. P0 的 PWA 使用 **A：Tailscale HTTPS** 作为浏览器信任的 HTTPS 入口；PWA 静态资源与 WSS 同源。
2. P0 不实现证书固定，也不做“忽略证书错误继续连接”；浏览器按系统信任库验证 TLS。
3. 决策 0001 §7 的证书固定属于未来原生客户端的能力；PWA 不固定。配对码、设备密钥、短期 token 的应用层认证保持不变。
4. B（平台本地 CA）不在 P0 实现；若将来需要脱离 Tailscale 的部署，再另立决策/部署方案。
5. P0 **不生成服务端长期身份密钥**，配对 CLI/二维码也不提供服务端公钥指纹；PWA 通过 Tailscale HTTPS 的受信任源确认服务端。原生客户端阶段的证书 pinning 与服务端身份密钥/指纹一起引入（决策 0001 §7 的 pinning 约定只适用于该阶段）。

## 影响

- 服务端仍需实现应用层设备认证；TLS 由 Tailscale HTTPS 入口提供，平台服务可以只监听本机并由 Tailscale 反代。部署文档需记录 Tailscale 的证书/代理配置。
- PWA 不实现证书固定；原生壳加入时再实现 0001 §7 的 pinning。
- 协议、能力契约与客户端连接层都不依赖具体证书实现，只依赖“PWA 通过浏览器信任的 HTTPS 同源入口连接 WSS”。
- 若目标环境无法使用 Tailscale HTTPS，需要重新评估客户端形态/入口，不把未验证的本地 CA 方案当作已实现能力。
