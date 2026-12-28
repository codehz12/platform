# 安全策略

## 报告漏洞

请通过 GitHub 仓库的 **Security Advisories / Private vulnerability reporting** 私下报告；在报告被确认和处理前，不要在公开 issue 中披露可利用细节、秘密或真实设备信息。若仓库尚未启用该功能，请联系维护者在仓库主页公布的安全渠道（不要在公开 issue 发布敏感细节）。

报告时请尽量包含：受影响的组件/版本、复现步骤、影响范围、是否涉及秘密/设备权限，以及建议的修复方向。不要附带真实 token、Cookie、配对码、私钥或文件内容。

## 当前安全模型与已知边界

- 外部入口是 Tailscale Serve HTTPS/WSS；`platformd` 只监听回环。不要把 `platform console` 暴露到 LAN/Tailscale。
- 设备认证与配对、撤销、owner/managed 管理策略在服务端执行；`welcome.capabilities` 只是提示，不是权限依据。
- **插件没有 OS 沙箱**：插件与 `platformd` 同 UID，可访问服务用户可访问的文件、网络和进程。只安装受信任/签名来源的插件；`permissions` 声明不是内核强制隔离。
- owner 模式把所有未撤销配对设备视作 effective owner，适用于单用户个人服务器，不适用于共享/不可信设备。
- Android 原生壳的本地取送 WebView 与 PWA 主 WebView 隔离，但仍同属应用进程/UID；不把本地网页 Cookie 同步给服务器。
- Android 更新只能下载后由用户确认安装；不要把服务器描述成可被客户端自动升级。
- 不记录 token/Cookie/配对码/密钥/文件内容；如发现日志、错误或界面泄露，请按安全问题处理。

详细设计：[design/security/README.md](design/security/README.md)、[design/server/plugins/README.md](design/server/plugins/README.md)。
