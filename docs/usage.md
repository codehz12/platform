# 使用指南

本文按日常操作组织。部署/首次安装见 [quickstart.md](quickstart.md) 和
[deploy.md](deploy.md)；设计语义见 [design/](../design/README.md)。

## 首页与 View

首页按钮：

| 入口 | 用途 |
|---|---|
| 新建终端 | 创建新 PTY，打开终端 View |
| 已有终端 | 查看/重新附着已有终端；启用 hostterm 时可发现 tmux/screen |
| 打开文件 | 打开工作区文件管理器，当前目录由 View target 决定 |
| 应用 | 打开 DSH / code-server 等受管 Web 应用 |
| 任务 | 查看/取消插件任务和 WebTask 下载；失败/取消且可重试的下载显示重试 |
| 浏览器 | 打开语义浏览器 view |
| 管理 | 统一管理页（overview/access/workspaces/plugins/apps/tasks/diagnostics/config） |

规则：关闭 View 只卸载客户端视图，不等于停止服务端实例；断线只影响视图，重连后按
契约恢复/重新同步。工作区选择在工具栏/文件视图中管理，状态不写入 View 布局。

## 终端

- **新建终端**：创建服务端 PTY 实例并挂载终端 Renderer。
- **已有终端**：列出已有平台终端实例；如果服务端启用了 `[hostterm] enabled=true`，
  同时列出当前用户的 tmux/screen 主机会话，可打开/再开视图。
- 终端实例属于服务端；平板关闭/重启后可在“已有终端”中重新附着。
- hostterm 只能发现 tmux/screen，不能发现普通 GNOME Terminal 或任意已有 bash/SSH。
- 启用 hostterm 意味着所有已配对设备可见/附着这些会话；按需开启。
- 编码/输入使用平台协议；I/O 不经日志传输。软键盘/中文 IME 在 Android 真机仍应按
  客户端版本实测。

## 文件

### 工作区与基本操作

文件视图支持工作区切换、目录浏览、刷新、上一级、新建文件夹、上传、下载、重命名、
删除；路径以工作区为根，不允许跳出根目录。删除/重命名有确认；目录删除按非空确认
规则执行，不会无提示递归删除。

- **上传**：网页/浏览器端选择本地文件；原生壳通过 Android SAF 选择器；大文件使用
  分块流、进度、失败可取消/重试；断线可续传（同一 uploadId）。
- **下载**：浏览器端生成 Blob 下载（保留延迟清理以适配 Android/TWA）；原生壳使用
  `PlatformNative` token 分块桥保存到系统 Downloads（API 29+ MediaStore；26–28 为应用
  外部 Downloads）。
- 文件视图一次显示一页条目，列表是服务端快照；其他设备修改后点刷新重新读取。

### 从网页取回（WebTask）

文件视图 → **从网页取回**：

1. 输入 URL，点 **检测**；
2. 服务器以无 Cookie 的公网 GET/Range 探测：
   - 附件或非 HTML 内容 → 可直接下载；
   - 401/403/407、登录 HTML、HTML/XHTML、私网/loopback、网络/超时等 → 不可直连；
3. 可直连时填写目标文件名 → **取回**；任务在后台执行，面板关闭不取消；
4. **管理 → 任务** 查看状态/字节数/错误；运行中可取消；失败/取消且仍有 URL/工作区
   内存信息的任务可 **重试**（生成新 job，旧 job 保留，不续传）；
5. 不可直连时按提示用客户端浏览器打开并下载，再上传到工作区（服务器不转发 Cookie）。

### 发送到网页（原生取送 WebView）

原生 Android 壳中，文件行有 **发送到网页**：

1. 平台把该工作区文件经 `fs.v1` 下载流式暂存到原生壳私有目录；
2. 打开最小“本地取送”WebView（独立 Activity/进程；只有地址栏/Go/Back/Reload）；
3. 网页的 `<input type=file>` 使用自定义选择器，提供“本地文件”与暂存的“服务器文件”；
4. 选择服务器文件后，通过只读 `content://` URI 交给网页上传；
5. 页面下载仍走系统 DownloadManager；暂存文件可在多次打开取送页时复用（最近 20 个）。

限制：本地取送页不是完整浏览器；不注入 PWA bridge；`usesCleartextTraffic=true` 仅为取送页 http/https；PWA 主 WebView 仍强制 HTTPS；真机登录/IME/下载需验证。

WebTask 边界：最大 2 GiB；任务元数据持久化但 **URL/workspaceId 不落盘**，所以
platformd 重启后的 `interrupted` 任务不能重试，需重新发起；TTL 1 小时；不解析
JavaScript/验证码/客户端会话。

### 浏览器登录后交接

- 需要登录的站点在客户端浏览器完成登录、下载；
- 下载文件回到工作区时，用文件视图上传选择它；
- 需要把服务器工作区文件上传到网站时：文件视图下载到平板，再在网站文件选择器里
  选择（原生壳用 SAF；服务器工作区 DocumentsProvider/自动交接仍属后续）；
- 如果只是需要服务器网络出口，可用 Tailscale exit node/代理让浏览器流量经过服务器，
  但这不等同于服务器托管会话。

## 管理页

单入口“管理”，八个分区：

| 分区 | 内容 |
|---|---|
| 概览 | 就绪/实例/插件/任务/设备计数；“待处理”汇总插件异常、WebTask 运行/失败、长期离线设备，按钮跳转 |
| 设备与访问 | 设备列表、在线/最后出现、有效角色/owner、重命名、撤销/角色/配对（按权限）；不支持的操作显示仅本机/锁定 |
| 工作区 | 列表、label/scopes/enabled；owner 可创建/删除/root/默认（有确认与影响提示） |
| 插件 | 已安装/受信任仓库市场/任务；安装/更新/启停/回滚/移除；变更后提示重新连接 |
| 应用 | DSH / code-server 等应用状态与打开入口（不显示 secret/cookie） |
| 任务 | 插件操作 jobs + WebTask 下载任务；取消/重试/刷新；错误按块显示 |
| 诊断 | 状态/能力/插件健康快照、复制诊断命令、最近管理操作审计时间线 |
| 配置 | 受管/owner 下的只读/锁定说明；仓库、监听、`[admin] mode`、DSH/code-server 配置仍本地 |

### 权限模式

- **owner（单用户推荐）**：所有未撤销配对设备为 effective owner，可管理插件、工作区、
  配对/撤销、设备在线状态/重命名等；`devices.role` 仍是本地存储角色，远程不可改。
- **managed**：需要 admin 角色 + `[admin] remote=true` 才能远程管理；本地-only 操作
  （配对、撤销、角色、工作区 root 等）仍只能本机；operator 不显示管理入口。
- 仓库信任根、TLS/监听、`[admin] mode` 和 DSH/code-server 配置仍需本机配置+重启。
- 所有配对设备共享服务器状态；owner 模式不是 OS 沙箱/多用户隔离。

### 操作后重连

插件安装/更新/启停/回滚、能力变化后，管理页会显示提示和“重新连接”按钮。点击后
使用当前 PWA 连接重连，新的 capability 才会进入 `welcome`。不要通过刷新整个应用
代替，以免丢失当前 View 布局。

### 任务/审计

- 管理 → 任务：插件任务与 WebTask 任务统一查看；WebTask 运行中可取消；失败的下载
  若 `retryable=true` 显示“重试”。
- 管理 → 诊断：“最近管理操作”显示操作时间、op、来源/设备、成功/失败码、目标 ID；
  不显示 URL、名称、root、token 等。只读 `audit.list`，默认 50 条，最多 200。
- 策略拒绝的管理变更尝试（permission/remote-disabled/local-only）也进入审计；未知/
  已撤销设备在认证边界被拒绝时没有 actor，不记录。
- 审计为有界 JSONL（默认 500 条/1MiB），不是长期归档；长期保存由 journald/外部负责。

## 浏览器视图

语义截图浏览器，不是完整远程桌面：

- 单行 chrome：后退/前进/刷新/URL/前往/菜单；
- 截图填充当前视口，直接点按；竖向滑动滚动、横向滑动历史；滚轮滚动有防抖；
- 菜单可切换元素抽屉和输入 composer；进入可编辑元素会自动展开输入栏；
- 元素列表最多 80 项，不读取输入值；截图 JPEG 压缩到协议预算；
- 导航等待加载，复杂/慢站点可能受超时或登录/验证码/anti-bot 限制；Google 在本机
  网络不可达时仍会失败（不是浏览器错误）。

适用：简单站点登录、表单、低频手动浏览、服务端网络出口场景。完整浏览器 HCI/视频/
WebRTC/下载上传自动化仍不在该 View 中。

## 应用（DSH / code-server）

- 应用通过独立 origin 和 `platformd` 受控网关打开，不在 PWA 同源运行；
- DSH 支持 launch/attach；attach 共享桌面已有 DSH 会话（只读/原有任务），DSH 不是
  Bash shell；
- code-server 当前为 launch-only、`--auth none`、loopback only，依赖独立 Serve 端口；
- 应用与平台同 UID、无 OS 沙箱；secret/cookie 不写入 PWA/日志；
- 应用未健康时 PWA 显示不可用；启停/重连后重新打开。

## 原生 Android 混合壳（P2-1）

安装 **Platform Native**（`com.platform.pwa.shell`），与 TWA 并存：

- 首次打开在 WebView 内配对；WebView 的设备存储与 TWA/Chrome 独立；
- 连接后按服务器同源 `/update.json` 检查自身 APK 更新：低于最低兼容版本时强制提示，
  否则按需提示；点更新会下载 APK、校验 SHA-256，并由 Android 系统安装器确认（不静默）；
  TWA/浏览器不做 APK 检查。发布方式见 [deploy.md](deploy.md) §9；
- WebView 只允许主 frame 同源导航；外部 https 交系统浏览器；禁止 file/content/
  mixed、不支持的情况下不忽略 SSL；debug 构建才开 WebView 调试；
- 网页 `<input type=file>` 拉起系统 SAF 多选；
- http/https 下载交给 DownloadManager（带 WebView Cookie）；PWA 自身 Blob 下载经
  `PlatformNative` token 分块桥写入 Downloads；
- 关闭文件面板不取消 WebTask；在管理 → 任务取消/重试；
- Chrome 分享 URL 到 `Platform Native` 会在文件视图预填“从网页取回”面板；
- 文件行“发送到网页”暂存工作区文件并打开本地取送页，网页文件选择器可选“本地文件/服务器文件”；
- 本地取送页独立进程、无 PWA bridge；网页下载落系统 Downloads，回传工作区仍需在 PWA 文件视图上传；
- 尚未实现：Keystore、WebView Extension host、服务器工作区 DocumentsProvider、网站 blob/data 下载自动拦截；真实平板中文 IME/iframe/Doze 仍需验证。原生壳已有前台服务后台保活（常驻通知，可暂停），见 [android-twa.md](android-twa.md) §14。

## 网络连接诊断

管理 → 诊断 → 网络连接：连接状态/时长/重连次数/最近错误；本端与服务端当前连接 bytes/frames/requests 计数；“测试延迟”连续 5 次 WSS ping，显示最近/平均/最小/最大 RTT、jitter、丢失。说明：这是应用层 WSS ping，包含服务端与 Tailscale 路径，不能区分直连/DERP，也不是 ICMP。

## 配置（owner 可编辑白名单）

管理 → 配置：hostterm enabled/sources、code-server workspace、syncProfile/syncExtensions、profileSource/extensionsSource；保存后显示重启命令（不自动执行），重启 platform.service 后生效；“恢复 config.toml”删除覆盖；managed 远程只读；秘密/命令/仓库/TLS/监听仍本地-only。

## 常用排查

```bash
platform status                  # 就绪/能力/插件健康
platform doctor                  # 配置/单元/Tailscale/发布集诊断
platform devices list            # 活跃设备
platform pair                    # 新设备配对码
systemctl --user restart platform.service
journalctl --user -u platform.service -f
tailscale serve status
```

状态/日志文件位置见 [quickstart.md](quickstart.md) §8。日志不包含 token/Cookie/文件
内容；不要把 `platform console` 暴露到 LAN/Tailscale，它是本机 break-glass。


## 后台保活（原生壳）

Platform Native 默认使用前台服务 + 常驻通知保持进程/WebView，切到后台再回来不会因为进程被回收而重新加载；连接断了会在回到前台时立即重连。通知栏可点“暂停后台保活”，回到应用后恢复默认；从最近任务划掉应用会停止服务。TWA/纯 PWA 不支持该机制；Android 强制停止或厂商省电仍可能杀进程。详见 [android-twa.md](android-twa.md) §14。
