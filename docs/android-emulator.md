# 自包含 Android 模拟器（原生壳验证）

安装位置：`$HOME/android-emulator`（主目录，独立于项目 `.cache`；无系统级/sudo 安装）。

```text
$HOME/android-emulator/
  jdk/                OpenJDK（无空格路径）
  sdk/                emulator/platform-tools/system-images;android-36;google_apis;x86_64
  avd/                AVD platform_native_api36（Android 16 / API 36，x86_64）
  user-home/          ANDROID_USER_HOME
  logs/               sdk/emulator 日志与 smoke 截图
  scripts/            create-avd.sh / start-emulator.sh / wait-boot.sh / stop-emulator.sh
  env.sh              环境变量（JAVA_HOME/ANDROID_HOME/ANDROID_AVD_HOME/PATH/AVD_NAME）
  README.md           本机使用说明
```

- 项目路径含空格会破坏 `sdkmanager` shell launcher；因此 SDK/JDK 放在无空格的主目录，使用该目录自带的 `cmdline-tools`。
- `/dev/kvm` 存在且 ACL 授予 `bithz:rw`；x86_64 镜像走 KVM 加速（冷启动约 19–23 秒）。ARM64 QEMU VM 是 Ubuntu 回归环境，不是 Android 模拟器。
- 镜像内 WebView：`com.google.android.webview 133.0.6943.137`。

## 使用

```bash
source $HOME/android-emulator/env.sh
$HOME/android-emulator/scripts/start-emulator.sh
$HOME/android-emulator/scripts/wait-boot.sh
adb install -r "<repo>/dist/android/platform-0.1.0-native.apk"
adb shell am start -n com.platform.pwa.shell/com.platform.pwa.shell.MainActivity
# ...
$HOME/android-emulator/scripts/stop-emulator.sh
```

模拟器默认 headless、屏幕 320×640；截图 `adb exec-out screencap -p > out.png`。停止后可重新启动复用 AVD；测试后的原生壳应用数据可 `adb shell pm clear com.platform.pwa.shell`，服务端测试设备用 `devices.json` 清理。

## 已用模拟器验证（2026-12-25）

1. 首次安装启动：`com.platform.pwa.shell` 的 WebView 正常打开 PWA，显示配对页；
2. 在 WebView 输入配对码：配对成功、WSS 连接、首页显示“已连接”；
3. 文件视图：显示工作区；下载 `Screenshot_20261224-172959.png`（1.14 MB）经 `PlatformNative` 分块桥保存到 `/sdcard/Download/`，`MediaProvider` 日志确认发布；
4. 文件上传：上传按钮拉起 Android DocumentsUI/SAF；选择 Downloads 中文件上传到工作区 `newdoc/`，服务端文件大小 1,140,104 字节一致；
5. 设备列表/测试文件清理后保留用户设备与原始文件。

模拟器验证发现并修复了两个问题：

- `MainActivity` 读取 START_URL 时错误读取 application metaData（声明在 activity 上），导致“no valid start URL”；改为 `getActivityInfo(...).metaData`。
- 原生文件选择器返回后 WebView 可能处于重连中，上传首个请求直接失败 `client.not_connected`；文件 Renderer 在首个 upload 前等待 `connectionReady`（并有回归单测），上传成功。

未验证：WebView 中文 IME、DSH/code-server iframe、长时后台/Doze、真实尾网路由/证书差异、Keystore、Extension host、DocumentsProvider。


## Wave 11 管理页模拟器验证（2026-12-25）

原生壳重新配对后打开“管理”：确认 owner 模式、概览“待处理 / 暂无需要处理”、设备与访问 tab 显示设备状态列“在线/最后出现”和“重命名”按钮、工作区 tab 可打开。截图：`$HOME/android-emulator/logs/w11-emu-management.png`、`w11-emu-access2.png`。测试设备与文件已清理。


## 分辨率/insets 回归（2026-12-27）

原生壳如发生状态栏/导航栏遮挡，使用 `FrameLayout` + systemBars/displayCutout/ime insets 后重新验证。已测：

- 320×640（默认，`logs/res-default.png`）
- 800×1280 竖屏（`logs/res-portrait-800.png`）
- 1280×800 横屏（`logs/res-landscape.png`）

测试前用 `adb shell wm size ...` / `wm density ...` 改显示，结束后 `wm size reset`、`wm density reset`。配对页在三种尺寸下均正常，内容在状态栏和手势导航条之上；`resizeableActivity` 与扩展 `configChanges` 已加入，旋转/小窗不重建 WebView。真机分屏/折叠屏/键盘仍待确认。


## Wave 16 网络面板模拟器验证（2026-12-28）

安装最新 release APK 并配对后：管理 → 诊断 → 网络连接 显示连接状态/会话/连接时长/重连/本端与服务端收发计数；点击“延迟测试（5 次）”返回 `最近 1 ms / 平均 1 ms / 最小 0 ms / 最大 3 ms / jitter 1.5 ms / lost 0/5`。截图：`$HOME/android-emulator/logs/w16-diagnostics.png`、`w16-ping.png`。测试设备已清理。


## Wave 17 配置表单模拟器验证（2026-12-28）

配对后管理 → 配置显示 owner 结构化表单（hostterm enabled/tmux/screen；code-server workspace；同步 profile/扩展开关与源路径；保存/恢复按钮）。截图：`$HOME/android-emulator/logs/w17-config-form.png`。测试设备清理。
