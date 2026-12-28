# 快速上手

本文面向第一次使用平台的用户。已有服务器和发布集时，按“0→可用”的顺序走完配对、终端、文件和管理入口。部署细节见 [deploy.md](deploy.md)，日常操作见 [usage.md](usage.md)。

## 0. 你需要什么

```text
Ubuntu 服务器（当前用户，不需要 sudo）
  ├─ 已构建/安装平台发布集
  ├─ Tailscale 已登录，MagicDNS + HTTPS 可用
  └─ platformd 作为用户级 systemd 服务运行

Android 平板
  ├─ Chrome/PWA（Tailscale HTTPS 可访问）
  └─ 或者可选 Android TWA / 原生混合壳 APK
```

平台只监听回环地址；外部入口必须是 Tailscale Serve 的 HTTPS/WSS，不使用明文或自签名证书。

## 1. 服务器首次准备

如果还没有安装，在仓库根目录：

```bash
scripts/build-release.sh
scripts/install-release.sh --install-service --install-example-config \
  --force dist/release-0.1.0

platform setup
platform doctor
```

`platform setup` 会询问 workspace、监听端口和 `pwa.origin`，并生成
`~/.config/platform/config.toml`。`pwa.origin` 必须是实际访问的 Tailscale
HTTPS 根地址，例如 `https://<node>.<tailnet>.ts.net`，不带路径。

启用并启动用户服务：

```bash
systemctl --user daemon-reload
systemctl --user enable --now platform.service
# 可选：未登录时也保持用户服务
loginctl enable-linger "$USER"
platform status
```

配置 Tailscale Serve（端口与 `listen.port` 一致，当前常用 `8787`）：

```bash
tailscale serve --bg http://127.0.0.1:8787
tailscale serve status
```

然后用 tailnet 内的设备打开 `https://<node>.<tailnet>.ts.net`。如果已经有
DSH/code-server，继续按 [deploy.md](deploy.md) 配置额外的 Serve 端口；它们默认关闭。

## 2. 配对第一台设备

在服务器上生成一次性配对码：

```bash
platform pair
```

在平板浏览器/原生壳打开平台地址，会看到“配对设备”页面：

1. 输入 `platform pair` 输出的配对码；
2. 填写设备名称（例如“Android 平板”）；
3. 点“配对”。

配对成功后进入首页。服务端保存设备记录和公钥；配对码一次性使用，不要在聊天、
日志或截图中传播。设备丢失或更换时，用 `platform devices revoke <deviceId>`
撤销。

> 原生 Android 壳与 TWA/Chrome 使用不同的应用存储，**需要各自配对一次**；
> 它们可以同时安装，设备记录可以分别保留或撤销。

## 3. 第一分钟：终端和文件

首页：

- **新建终端**：创建一个服务端 PTY 并打开终端 View；
- **已有终端**：列出已有终端实例；开启 `hostterm` 后也可以列出 tmux/screen 会话；
- **打开文件**：打开工作区文件视图；
- **应用**：打开已启用的 DSH/code-server（若有）；
- **任务**：查看插件和 WebTask 下载任务；
- **浏览器**：打开语义浏览器；
- **管理**：打开管理页（owner 模式下所有已配对设备可见）。

先开一个终端，再开一个文件视图。关闭标签页/视图不等于停止终端实例；需要结束
终端时使用终端面板里的结束操作。

## 4. 从网页取回 / 发送到网页

公开直链优先用服务器直连：

1. 文件视图 → **从网页取回**；
2. 输入 URL → **检测**；
3. 如果显示“服务器可直接下载”，填写目标文件名 → **取回**；
4. 到 **管理 → 任务** 查看进度/取消/重试，成功后文件在当前目录。

如果检测结果为“需要登录/返回 HTML/私网”，按面板提示用**客户端浏览器**打开并下载，再通过文件视图 **上传** 到工作区。服务器不会要求或转发你的浏览器 Cookie。

Chrome 分享 URL 到原生 Android 壳（`Platform Native`）时，会打开文件视图并预填“从网页取回”面板；仍需点击检测。

### 发送服务器文件到网页

1. 文件视图找到文件 → 该行 **发送到网页**（仅原生壳显示）；
2. 平台把文件流式暂存到原生壳私有目录，并打开最小本地取送 WebView；
3. 在取送页打开目标网站、登录；点击网页的上传按钮时，选择器同时提供“本地文件”和“服务器文件”；
4. 选择服务器文件（名称/大小来自暂存），网页上传；上传流量经过平板（如网站需要看到服务器 IP，需自行配置 exit node/代理）。

暂存文件不写入聊天/日志，保留最近 20 个、单文件上限 2 GiB；本地取送 WebView 与 PWA 主 WebView 隔离，不注入平台 bridge。

## 5. 安装 Android 客户端

### 方式 A：浏览器/PWA

直接用 Chrome 打开平台 HTTPS 地址并配对即可，也可以“添加到主屏幕”。

### 方式 B：TWA 启动器（可选）

按 [android-twa.md](android-twa.md) 构建/安装 `platform-0.1.0-twa.apk`。
包名 `com.platform.pwa`，需要对应的 Digital Asset Links；如果验证不可用会退回
Custom Tab。它只是打开同一个 PWA 的薄启动器。

### 方式 C：原生混合壳 P2-1（可选）

```bash
scripts/build-android-native.sh --debug     # 调试
scripts/build-android-native.sh             # release
```

安装 `dist/android/platform-0.1.0-native.apk`，应用名 **Platform Native**，包名
`com.platform.pwa.shell`。与 TWA 可并存；首次打开需要在 WebView 中重新配对。

原生壳支持应用内提示更新：服务器发布 `web/update.json`（见
[deploy.md](deploy.md) §9）后，原生壳按 versionCode 提示可选或强制更新；点击更新
会下载 APK 并校验 SHA-256，最终由 Android 系统安装确认，不能静默安装。TWA/浏览器
中的 PWA 随服务器更新，不使用该清单。

原生壳提供：

- WebView 加载同一 PWA；
- 网页文件上传使用系统 SAF 文件选择器；
- http/https 下载交给系统 DownloadManager；
- PWA 自身 Blob 下载通过 token 保护的 `PlatformNative` 分块桥保存到系统 Downloads。

真机验证仍需你确认中文输入法、iframe、前后台/Doze 等；详细说明见
[android-twa.md](android-twa.md) 和 [design/client/android-native-shell-p2-1.md](../design/client/android-native-shell-p2-1.md)。

## 6. 本机 Android 模拟器（可选）

主目录下有自包含模拟器，不安装系统级组件：

```bash
source $HOME/android-emulator/env.sh
$HOME/android-emulator/scripts/start-emulator.sh
$HOME/android-emulator/scripts/wait-boot.sh
adb install -r "<repo>/dist/android/platform-0.1.0-native.apk"
adb shell am start -n com.platform.pwa.shell/com.platform.pwa.shell.MainActivity
# 停止
$HOME/android-emulator/scripts/stop-emulator.sh
```

说明与已验证项见 [android-emulator.md](android-emulator.md)。模拟器不是 `vm/arm64`：
后者是 Ubuntu ARM64 回归 VM，不能直接运行 APK。

## 7. 网络诊断与 code-server 配置同步

- 管理 → 诊断 → **网络连接** 可查看连接状态/重连/字节/帧、服务端当前连接计数，并测试 5 次应用层 WSS ping（RTT/jitter/丢失）；它不等于裸网络/ICMP 或 Tailscale 路径。
- 如需让 code-server 继承桌面 VS Code 常用配置，在服务器 `[code-server]` 手工启用：
  ```toml
  sync_profile = true
  profile_source = "/home/<user>/.config/Code/User"
  sync_extensions = false   # 可选；默认关闭
  extensions_source = "/home/<user>/.vscode/extensions"
  ```
  只同步 settings/keybindings/tasks/launch/snippets；不共享 globalStorage/登录态/整个 profile；扩展目录复制可能受版本/许可证限制，启用前先阅读 docs/deploy.md。

## 8. 在客户端修改部分插件设置

owner 模式下：管理 → 配置，可编辑白名单设置（hostterm enabled/tmux/screen；code-server 工作区、profile 同步开关和源目录）。保存写入 `<stateDir>/plugin-settings.json`，**重启 `platform.service` 后生效**；不修改 config.toml，不暴露秘密/命令/仓库/TLS/监听。点“恢复 config.toml”会删除覆盖文件，同样需重启。managed 远程不可编辑（只读）。

## 9. 常见问题

| 现象 | 检查 |
|---|---|
| 浏览器打不开 PWA | `platform status`、`tailscale serve status`、`pwa.origin` 是否完全一致 |
| 配对被拒绝 | 配对码已过期/已使用；重新 `platform pair` |
| PWA 显示无管理入口 | 需要 owner 模式或 managed admin+remote；见 [deploy.md](deploy.md) |
| 从网页取回提示不能直连 | 该 URL 需要登录/JS/HTML 页面；用客户端浏览器下载后上传，或通过 Chrome 分享 URL 预填面板后重试；服务器不转发 Cookie |
| 上传后连接断开 | 已实现重连/续传；回到文件视图或检查网络；服务端日志用 `journalctl --user -u platform.service -f` |
| 原生壳没有保存文件 | 检查 `PlatformNative` bridge/Downloads 权限与日志；TWA/浏览器下载到 Chrome 的 Downloads |
| 修改插件后未生效 | 管理页提示“重新连接”时点按钮；插件能力变化需要重连 |
| 服务起不来 | `platform doctor`、`journalctl --user -u platform.service -n 100`；检查配置文件权限 0600 |

## 8. 数据/日志在哪里

```text
~/.config/platform/config.toml           配置（不要提交/泄露）
~/.local/state/platform/devices.json     设备与公钥
~/.local/state/platform/webtask/jobs.json  WebTask 任务元数据（不含 URL）
~/.local/state/platform/audit.jsonl      管理操作审计（有界）
~/.local/state/platform/plugin-store/    插件安装/状态
journalctl --user -u platform.service     服务/插件/流量日志
```

不要手工删除 `devices.json` 来“重置设备”；用 `platform devices revoke` 或管理页，
避免把设备公钥/撤销记录一并弄丢。备份时连同目录权限一起保留（`0700`；敏感文件
`0600`）。
