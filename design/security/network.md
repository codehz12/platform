# 网络暴露

| 项目 | 内容 |
|---|---|
| 状态 | P0 入口基线 + P1（2026-12-19）本地 admin.sock、临时回环 console、可选远程 admin WSS |
| 日期 | 2026-12-19 |
| 相关文档 | [决策 0002](../decisions/0002-pwa-tls-trust.md)、[决策 0001](../decisions/0001-p0-baseline.md)、[决策 0005](../decisions/0005-workspaces-scopes-and-admin-plane.md)、[admin.md](../server/admin.md)、[permissions.md](permissions.md) |

本文定义平台服务端的监听与对外入口。核心：**外部只有 Tailscale HTTPS/WSS 一个入口；平台主服务只监听本机回环。** 管理不新增对外监听。

## 入口

```text
浏览器/Android（PWA 或管理员 UI）
  │  HTTPS + WSS，证书由 Tailscale 签发并终止（*.ts.net）
  ▼
Tailscale Serve（本机反向代理）
  │  HTTPS/WSS 反代到回环
  ▼
平台服务 platformd（只监听 127.0.0.1:<port>）
  ├─ 静态 PWA 资源
  ├─ 配对/认证辅助端点（HTTPS 入口之上）
  └─ WSS 会话协议（hello/welcome + 能力请求/流 + 可选 platform.admin.v1）
```

- 平台服务默认只绑定回环地址；不绑定 `0.0.0.0`、`::`、局域网 IP 或公网 IP。
- 对外 HTTPS 入口由 Tailscale 提供：PWA 静态资源、认证端点和 WSS 在浏览器看来是同一个受信任 HTTPS 源。平台内部回环段不跨网络接口，部署时不要把回环端口再暴露出去。
- 浏览器侧的协议仍按 [协议骨架](../protocol/README.md) 的 WSS 处理；TLS 由 Tailscale 入口终止，平台不另开明文公网监听。
- 不提供公网端口转发、UPnP/NAT-PMP、RDP/VNC 暴露或反向隧道；也不把 PWA 放到第三方公共域名/CORS 入口。
- 配对/认证端点只走同一 HTTPS 源，并校验 `Origin`；对除配置 PWA 源外的握手拒绝。

## P1 管理面与网络

- **本地 admin.sock**：仅 `<runtimeDir>/admin.sock`（0600、同 UID、本地 RPC 帧）；本机 `platform` CLI 使用，永不绑定到 TCP/网络接口。
- **本地 `platform console`**：由本机 CLI 启动的**临时回环 HTTP 监听**（`127.0.0.1:<临时端口>`，进程退出即关闭）；只在主机本机访问，token/cookie/Origin/CSRF 约束见 [admin.md](../server/admin.md) §6。不向 `platformd` 增加持久管理端口/路由，**不得把该 console 加入 Tailscale Serve 反代**；Serve 继续只反代平台主入口（如 `127.0.0.1:<listen.port>`）。
- **远程 admin**：复用现有 Tailscale HTTPS/WSS 与认证，经保留 capability `platform.admin.v1`；由配置 `[admin] remote = false` 默认关闭，只有 `admin` 设备角色且显式开启时接受管理请求（见 [admin.md](../server/admin.md)）。不新增独立管理端口、独立 HTTPS 入口或 `/admin` HTTP 路由；不要把管理接口挂在 PWA 静态路径下。
- **不接受**把 admin.sock/console 暴露到 Tailscale Serve、局域网或公网；不允许通过 URL 查询串/路径传递管理 token（console 一次性 token 仅 fragment → 本机会话兑换）。

## 网络与认证的职责

- Tailscale/WireGuard 负责设备互联与链路加密；平台自己的配对、设备密钥、短期 token、角色与工作区权限校验照常执行，**不把认证外包给 tailnet 身份**。
- Tailscale ACL 可以作为额外的网络层限制，但不是平台权限系统；平台不读取/管理 tailnet ACL。
- PWA 无证书固定；证书校验由浏览器信任 Tailscale 签发的 `*.ts.net` 证书完成（[决策 0002](../decisions/0002-pwa-tls-trust.md)）。
- 服务端不需要主动出站网络（插件默认无网络需求）；Tailscale 进程不属于平台服务，但部署上必须正常运行并提供 HTTPS 入口。
- 远程 admin 设备默认不因网络位置获得管理权：必须在本机显式授予 `admin` role；operator 设备即使在同一 tailnet 也不能调用 `platform.admin.v1`（`permission.denied`）。TLS 由 Tailscale 终止并校验 Origin；管理请求与普通请求共用 WSS 连接限额/心跳/超时。

## 监听与运维约束

- 启动时若无法绑定回环端口/证书入口未就绪，应给出明确错误而不是退回到公网监听。
- 主机防火墙应保持默认拒绝入站；只允许管理所需的 SSH/Tailscale 机制。
- 主机管理员通过本机终端/SSH 执行 `platform` CLI 或启动 `platform console`；`platform console` 的临时端口只应绑定 `127.0.0.1`，不得设置为 `0.0.0.0`/`::`/局域网地址。
- SSH/管理访问由主机自行保护（口令/密钥、防火墙）；平台不提供替代的远程 Linux 登录或公网管理面。
- 状态目录、日志和插件 socket 的权限见 [storage.md](../server/storage.md) 与 [pairing.md](pairing.md)；不把 hostRoot、业务内容、token/配对码放入网络日志。

## 非目标/后续

- 不使用 Tailscale 时的直连/局域网 HTTPS 入口（平台本地 CA 方案）需重新决策；当前不实现。
- 自有中继/rendezvous、私有部署、多网络入口、手机蜂窝网络直连评估留给后续；不得顺手启用。
- 若未来产品增加 WebView 插件/外部服务访问，需要单独设计出站网络权限与隔离；P1 插件仍默认无网络需求，第三方插件出站/管理面需沙箱/网络策略（见 [sandbox.md](sandbox.md)）。
- 远程设备撤销、远程角色管理不在 P1；若后续开放，需单独安全评审与显式授权，不得将此网络入口私自扩展为公网管理面。
