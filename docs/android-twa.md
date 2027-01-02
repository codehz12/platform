# Android TWA 启动器（Platform）

> 当前发布物（2027-01-02）：`platform-0.1.1-twa.apk`，versionName `0.1.1` / versionCode `101`，SHA-256 `7ccd5dfaaa75bf0cc6b4d1b32aa4d88c491fcabd612468af46af80ee6746a5ea`。下文 2026-12-20 的状态与第 7 节输出保留为 `0.1.0` 轮次历史；真机安装/TWA 全屏启动仍待验证。
>
> 状态（2026-12-20 更新）：**APK 已构建、签名并通过本地校验**；Tailscale Serve 已启用并代理 `/` 到 `http://127.0.0.1:8787`，在线 `/.well-known/assetlinks.json` 返回 200 且与仓库内容一致（2026-12-20 审计）。当前环境仍没有可用 Android 设备/模拟器，`adb` 在沙箱内无法启动，因此**真机安装/TWA 全屏启动尚未验证**；启用 Serve 后的真机验证步骤仍见第 8 节。详见 [Android P2-0 审计](recon/android-p2-0-audit.md)。
>
> 本页只描述 TWA 启动器；部署入口、配置与配对的完整说明见 [deploy.md](deploy.md)，设计决策见 [decision 0003](../design/decisions/0003-android-twa-launcher.md)（TLS 入口仍见 [decision 0002](../design/decisions/0002-pwa-tls-trust.md)）。

## 1. 交付物与身份

| 项目 | 值 |
|---|---|
| APK | `dist/android/platform-0.1.1-twa.apk`（3,900,401 字节；另有同名 `.sha256`） |
| APK SHA-256 | `7ccd5dfaaa75bf0cc6b4d1b32aa4d88c491fcabd612468af46af80ee6746a5ea` |
| 包名 | `com.platform.pwa` |
| 应用显示名 | `Platform` |
| 版本 | `versionName 0.1.1`，`versionCode 101` |
| minSdk / targetSdk / compileSdk | `24` / `36` / `36` |
| 启动 Activity | `com.google.androidbrowserhelper.trusted.LauncherActivity`（AndroidX Browser Helper 的 TWA 启动器，不是 WebView 壳） |
| 启动 URL | `https://<node>.<tailnet>.ts.net/` |
| 签名证书 SHA-256 | `27:DB:57:A7:B1:00:4E:82:73:95:77:65:32:04:D7:27:E8:DA:FC:99:C2:8F:E5:3D:3A:AE:DF:CB:EC:19:DC:55` |
| 签名方案 | APK Signature Scheme v2 + v3（v1 未启用，v4 未启用），单签名者，RSA 4096 |
| assetlinks | `client/public/.well-known/assetlinks.json`（包名 + 上面的证书指纹） |

APK 只包含 dex/资源/图标，没有原生 `.so`，因此与 ABI 无关；`dist/` 已在 `.gitignore` 中，APK 不提交。

`versionCode` 由 `x.y.z` 版本号按 `major*10000 + minor*100 + patch` 计算（`0.1.1` → `101`）。升级时先提升 `client/package.json` 的版本，再重新构建；同一应用升级必须始终使用同一把 release key。

## 2. 入口 URL 与 Tailscale

- 启动 URL 由构建脚本从 `tailscale status --json` 的 `Self.DNSName` 推导：去掉尾部 `.`，规范化成 `https://<dns>/`。实测当前值为 `<node>.<tailnet>.ts.net`。也可用 `--start-url https://…/` 或 `PLATFORM_TWA_START_URL` 显式指定。
- 脚本拒绝非 HTTPS、路径/查询/片段、userinfo、非默认端口、IP 字面量以及 `localhost`/`.local`，避免把测试地址或自签地址打进 APK。
- 这个 URL 必须与 `platformd` 配置中的 `[pwa] origin` **完全一致**（`origin` 无尾斜杠；APK 中带根路径 `/`，二者是同一个源）。构建脚本在 `$HOME/.config/platform/config.toml`（或 `PLATFORM_CONFIG`）、`PLATFORM_PWA_ORIGIN` 存在且非占位符时会自动比对，不一致直接失败；当前还没有用户配置，故尚未实际比对过。
- **节点改名/换 tailnet 的规则**：新 `Self.DNSName` → 改 `pwa.origin` → 用 `--start-url`（或直接重新运行脚本取自 Tailscale）重建 APK → 重新打包/部署 web → 重新安装 APK。入口源变化还会使旧 IndexedDB 设备密钥不可用：需要撤销旧设备并在新源重新配对。assetlinks 本身只绑定包名与证书，不依赖主机名，但新主机必须能提供同一份文件。
- APK 的 `AndroidManifest.xml` 中 `android.support.customtabs.trusted.DEFAULT_URL` 已写入该 URL，构建脚本用 `aapt2 dump xmltree` 做了校验。

## 3. PWA 图标与 manifest

图标全部由仓库内脚本本地绘制（Pillow，无外链、无字体/第三方素材）：深蓝灰渐变背景（`#182033 → #0b1020`）上放置蓝色终端显示器（`#3b82f6 → #60a5fa`），屏幕内是浅色 `>_` 提示符，与 `client/src/styles.css` 的调色板一致。

| 产物 | 说明 |
|---|---|
| `client/public/icons/icon-{48,72,96,144,192,512}.png` | 普通图标（`purpose: any`），全幅背景 |
| `client/public/icons/maskable-{192,512}.png` | 可遮罩图标（`purpose: maskable`），主体落在 80% 安全圆内 |
| `client/public/icons/apple-touch-icon-180.png` | iOS 主屏图标 |
| `client/public/favicon.ico` | 16/24/32/48/64 多尺寸 favicon |
| `android/app/src/main/res/mipmap-*/ic_launcher.png` | Android legacy 图标（48–192 px） |
| `android/app/src/main/res/mipmap-*/ic_launcher_round.png` | 圆形 legacy 图标 |
| `android/app/src/main/res/mipmap-*/ic_launcher_foreground.png` | 自适应图标前景（108dp 画布，主体位于安全圆内） |

- `client/public/manifest.webmanifest` 保留 `name`/`short_name`/`start_url: "/"`/`scope: "/"`/`display: "standalone"`/主题色，仅新增 8 个图标条目（6 个 `any` + 2 个 `maskable`，指向 `/icons/…`）。
- `client/index.html` 只增加 `favicon.ico` 与 `apple-touch-icon` 两个 `<link>`，其余不变。
- 重新生成图标：`python3 scripts/android-icons.py`（需要 Pillow；产物已入库，构建 APK/PWA 不需要 Pillow）。
- 已验证 `pnpm build` 后 `client/dist/manifest.webmanifest`、`icons/*`、`favicon.ico` 均存在，manifest 是合法 JSON，所有图标路径在 dist 中存在；`client` 现有测试/类型检查通过（401 个测试）。

## 4. TWA 工程结构

```text
android/
  settings.gradle.kts          google()/mavenCentral()；可选 Aliyun 镜像（见 §6）
  build.gradle.kts             AGP 8.10.1
  gradle.properties            android.useAndroidX=true、android.builder.sdkDownload=false 等
  gradlew / gradlew.bat / gradle/wrapper/*    Gradle 8.11.1 wrapper（含 SHA-256 校验）
  app/
    build.gradle.kts           namespace/applicationId=com.platform.pwa、minSdk 24、target/compileSdk 36、buildTools 36.0.0、签名配置
    proguard-rules.pro         占位（release 未开混淆/压缩）
    src/main/AndroidManifest.xml
    src/main/res/values/{strings,colors,styles}.xml
    src/main/res/mipmap-anydpi-v26/ic_launcher{,_round}.xml
    src/main/res/mipmap-*/…    legacy/round/foreground 图标
  keystore/                    release key + 口令文件（被 ignore，权限 0700/0600）
```

- 依赖：`com.google.androidbrowserhelper:androidbrowserhelper:2.8.0`（传递引入 `androidx.browser 1.10.0`、`androidx.appcompat 1.7.0`、`androidx.core 1.17.0` 等）。
- **minSdk 24** 是 androidbrowserhelper 2.8.0 的 manifest 要求（`minSdkVersion=24`），不是随意选择；target/compileSdk 36 对应当前已安装的 `platforms;android-36` 与 `build-tools;36.0.0`。
- `AndroidManifest.xml` 声明 `INTERNET` 权限、HTTPS/CustomTabsService 的 `<queries>`；`LauncherActivity` 设置 `android:exported="true"`（Android 12+ 必需），并在 `<application>` 上设置 `allowBackup=false`、`usesCleartextTraffic=false` 与 `Theme.LauncherActivity`。主题继承 `Theme.AppCompat.NoActionBar`，深色窗口背景/状态栏颜色与 PWA 一致。
- TWA 的信任校验由 Chrome 在运行时拉取 `https://<host>/.well-known/assetlinks.json` 完成；验证通过时全屏无地址栏，失败时 Browser Helper 退回带工具栏的 Custom Tab。工程里**没有 WebView、没有自签证书、没有忽略证书错误的分支**。
- 验证结果（release APK）：`apksigner verify --verbose --print-certs` → `Verifies`，v2/v3 为 true，单签名者；`aapt2 dump badging` → 包名/版本/`minSdkVersion:'24'`/`targetSdkVersion:'36'`/`application-label:'Platform'`/`launchable-activity: …LauncherActivity`/自适应图标均符合；`zipalign -c 4` 通过。

## 5. 签名策略与 assetlinks

**release 签名材料（不提交、不打印口令）：**

- `android/keystore/platform-release.jks`：PKCS12，alias `platform-release`，RSA 4096，有效期 10000 天，证书 `CN=Platform PWA, OU=Platform, O=Platform, …`。
- `android/keystore/keystore.properties`：`storeFile`/`storePassword`/`keyAlias`/`keyPassword`；口令由 `/dev/urandom` 生成，只在 `keytool`/Gradle 通过环境变量或文件读取时使用。
- 目录 `0700`、文件 `0600`；`android/keystore/` 被 `android/.gitignore` 与根 `.gitignore` 忽略。
- 首次创建：`scripts/android-init-signing.sh`（已执行；若材料已存在会拒绝覆盖）。**请把这两个文件私密备份**：丢失或更换 key 后，旧安装无法覆盖升级（只能卸载重装，且要更新 assetlinks 并重新分发 web）；泄漏则任何人都能签出被 TWA 接受的更新。
- `scripts/android-init-signing.sh` 不会输出或把口令写进文档/assetlinks；`scripts/build-android.sh` 也不会打印口令。
- `--debug` 构建使用 Android debug key（位于 `.cache/android/android-user-home`，不进入 `$HOME`），其证书指纹不在 assetlinks 中，因此 debug APK 的 TWA 校验会回退到 Custom Tab，**不用于分发**；debug 构建不会改写 assetlinks。

**assetlinks（`client/public/.well-known/assetlinks.json`）：**

```json
[
  {
    "relation": ["delegate_permission/common.handle_all_urls"],
    "target": {
      "namespace": "android_app",
      "package_name": "com.platform.pwa",
      "sha256_cert_fingerprints": [
        "27:DB:57:A7:B1:00:4E:82:73:95:77:65:32:04:D7:27:E8:DA:FC:99:C2:8F:E5:3D:3A:AE:DF:CB:EC:19:DC:55"
      ]
    }
  }
]
```

- 指纹来源是签名后 APK 的 `Signer #1 certificate SHA-256 digest`（`apksigner verify --print-certs`），构建脚本同时用 `keytool -list -v` 读取 keystore 证书做交叉校验；格式为 Android assetlinks 要求的大写十六进制冒号分隔。
- 一致性流程：`scripts/build-android.sh` 默认**校验** assetlinks 是否与本次 APK 签名证书一致；不一致时失败并提示重跑 `--update-assetlinks`。带 `--update-assetlinks` 时会从 APK 证书重写 `client/public/.well-known/assetlinks.json`，随后执行 `pnpm build` 刷新 `client/dist`（`--skip-web-build` 可跳过 pnpm 但会提示手动构建）。脚本还会在 `client/dist/.well-known/assetlinks.json` 存在时比较二者，防止 web 产物过期。
- 口令、私钥不会进入 assetlinks 或文档；assetlinks 只含公开的包名与证书指纹。
- `pnpm build`（Vite）会把 `client/public/.well-known/assetlinks.json` 复制到 `client/dist/.well-known/assetlinks.json`（已确认存在且与 public 版本逐字节相同）。`scripts/build-release.sh` 用 `cp -a "$WEB_SRC/." "$STAGE/web/"` 复制，包含点目录；`dist/release-0.1.1/` 已在本轮末尾重新构建（`--force --no-web-build`），其中 `web/.well-known/assetlinks.json` 与新图标均已包含；以后若再改图标/manifest/assetlinks，请重新构建发布集。
- 静态服务验证：用 `httpapi.New(httpapi.Options{StaticDir: "client/dist"})` 构造 handler 后请求 `GET /.well-known/assetlinks.json`，得到 `200`、`Content-Type: application/json`、324 字节、内容含包名与指纹；`/manifest.webmanifest`、`/icons/icon-192.png`、`/favicon.ico`、`/` 也都返回 200。`go test ./internal/httpapi` 通过。未修改 `internal/httpapi`。

## 6. 项目内工具链与复现

全部工具链、Gradle 缓存、Android 用户目录和下载包都在 `.cache/android/`（被忽略），不写 `$HOME`、不用 `sudo`：

| 组件 | 版本 | 位置 | 下载来源（SHA-256 校验） |
|---|---|---|---|
| JDK | Eclipse Temurin `17.0.21.1+2` | `.cache/android/jdk` | 清华 Adoptium 镜像（`mirrors.tuna.tsinghua.edu.cn/Adoptium/17/jdk/x64/linux/`），`0b0ac5…6f7b4` |
| cmdline-tools | 12.0（build 11076708） | `.cache/android/sdk/cmdline-tools/latest` | `dl.google.com/android/repository/`，`2d2d5085…e5e258` |
| Android SDK | platform-tools 37.0.3、platforms;android-36（+35）、build-tools;36.0.0（aapt2 2.20、apksigner 0.9） | `.cache/android/sdk` | Google SDK 仓库（经 `sdkmanager`） |
| Gradle | 8.11.1 | `.cache/android/gradle-8.11.1`（wrapper 分发缓存：`.cache/android/gradle/wrapper/dists/…`） | 腾讯云 Gradle 镜像，`f397b287…151c6`；wrapper 记录官方 URL 与同一 SHA-256 |
| AGP / BrowserHelper | 8.10.1 / 2.8.0 | `.cache/android/gradle`（依赖缓存） | Google Maven / Maven Central；本次因直连 Maven Central 约 0.2 MB/s，设置 `PLATFORM_MAVEN_MIRROR=aliyun` 后使用阿里云镜像补齐，官方仓库保留为 fallback |

复现命令（在仓库根执行；已在当前环境验证）：

```bash
# 1) 工具链（幂等；已存在会跳过）
scripts/android-bootstrap.sh

# 2) release 签名 key（已生成；如丢失/不存在时执行；不要覆盖已有 materials）
scripts/android-init-signing.sh

# 3) 构建/签名/校验 APK；从 Tailscale 取当前主机名
#    Maven Central 慢时加 PLATFORM_MAVEN_MIRROR=aliyun
PLATFORM_MAVEN_MIRROR=aliyun scripts/build-android.sh --update-assetlinks

# 后续常规重建（assetlinks 已一致时不需要 --update-assetlinks）
PLATFORM_MAVEN_MIRROR=aliyun scripts/build-android.sh
# 可选参数：--start-url https://<other-host>/   --debug   --skip-web-build
```

- 构建脚本用项目内 JDK/Gradle/SDK，设置 `JAVA_HOME`、`ANDROID_HOME`/`ANDROID_SDK_ROOT`、`ANDROID_USER_HOME`、`GRADLE_USER_HOME`；优先使用 `.cache/android/gradle-8.11.1/bin/gradle`，并已用 seeded 缓存验证 `./gradlew` 可用。
- 环境已知坑：仓库路径含空格时会让 `sdkmanager` shell 脚本把 `-Dcom.android.sdklib.toolsdir=$APP_HOME` 拆开，报出“无法获取源列表/找不到主类”的假网络错误；`scripts/android-bootstrap.sh` 直接调用 `SdkManagerCli` 的 Java 入口并用 `ANDROID_USER_HOME` 指向项目内，绕开该问题。AGP lint 可能打印 `Unable to initialize metrics, ensure /home/<user>/.android is writable`，只是 AGP 指标不可写，不影响构建，也不会把缓存写到 `$HOME`。
- 实际耗时：JDK/Gradle/cmdline-tools 下载与解压合计约 3–4 分钟（cmdline-tools 约 40 MB/s、Gradle 约 4–5 MB/s、JDK 约 2 MB/s）；首次 `assembleRelease` 在依赖基本就绪后约 38 秒；最终增量构建约 6 秒。离线复现依赖 `.cache/android/gradle` 中的缓存。
- Gradle 依赖解析：`PLATFORM_MAVEN_MIRROR=aliyun` 时按 Aliyun google/central/gradle-plugin → 官方仓库的顺序；不设置时只用官方仓库。下载包与缓存都在 `.cache/android/downloads/`、`.cache/android/gradle/`。

## 7. 本地验证记录

> 2027-01-02 对 `platform-0.1.1-twa.apk` 复核：`aapt2` 输出 `versionCode=101 versionName=0.1.1`，`apksigner` v2/v3 验证通过，签名证书指纹不变；SHA-256 见 §1。以下 2026-12-20 的完整输出保留为 `0.1.0` 轮次记录。

```text
$ scripts/build-android.sh             # release, assetlinks 一致
[android] signature OK: APK signer == android/keystore certificate
[android] assetlinks OK: package=com.platform.pwa fingerprint=27:DB:…:DC:55
  apksigner: Verifies
  apksigner: Verified using v2 scheme (APK Signature Scheme v2): true
  apksigner: Verified using v3 scheme (APK Signature Scheme v3): true
  aapt2:     package=com.platform.pwa versionCode=100 versionName=0.1.0 minSdk=24 targetSdk=36
  launcher:  com.google.androidbrowserhelper.trusted.LauncherActivity (Platform)
  start URL: https://<node>.<tailnet>.ts.net/
  signer:    27:DB:57:A7:B1:00:4E:82:73:95:77:65:32:04:D7:27:E8:DA:FC:99:C2:8F:E5:3D:3A:AE:DF:CB:EC:19:DC:55
[android] APK: dist/android/platform-0.1.0-twa.apk
```

- `client`：`pnpm build`、`pnpm typecheck`、`pnpm test` 全部通过（32 个测试文件 / 401 个测试）。
- `go test ./internal/httpapi`：通过（静态路径相关逻辑未改动）。
- 静态资产：`client/dist/.well-known/assetlinks.json` 存在且与源文件一致；httpapi 对 assetlinks 返回 `200 application/json`（见 §5）。
- `adb devices`：当前环境没有可用设备/模拟器；沙箱内 adb 无法启动 server，所以**未做真机安装**（项目本地 `.cache/android` 有 JDK/SDK/adb，详见 P2-0 审计）。
- `tailscale serve status`（2026-12-20 复核）：已启用，`https://<node>.<tailnet>.ts.net/` → `http://127.0.0.1:8787`；在线 `/.well-known/assetlinks.json` 可拉取且匹配。仍未在真机 Chrome 中验证 TWA 全屏启动。

## 8. 启用 Tailscale Serve 后的真机安装/验证（待做）

前置：Tailscale 管理端已为该 tailnet 启用 MagicDNS 与 HTTPS，手机已登录同一 tailnet。以下步骤没有在当前环境执行。

1. **核对源**：`platformd` 配置的 `[pwa] origin` 必须是 `https://<node>.<tailnet>.ts.net`（或重建 APK 时用的 `--start-url`）。若主机名变了，按 §2 重建 APK 并改配置。
2. **部署 web / 必要时重打发布集**（`dist/release-0.1.1` 已包含 `assetlinks.json` 与新图标）：
   ```bash
   # 若之后又改过图标/manifest/assetlinks 再重建：
   (cd client && pnpm build)
   scripts/build-release.sh --version 0.1.1 --force --no-web-build
   scripts/install-release.sh dist/release-0.1.1 --force
   systemctl --user restart platform.service
   ```
   确认发布集里 `web/.well-known/assetlinks.json` 存在（`VERSION` 会包含它），并且服务在 `127.0.0.1:8787` 就绪。
3. **启用 HTTPS 入口**：
   ```bash
   tailscale serve --bg http://127.0.0.1:8787
   tailscale serve status
   ```
4. **从 tailnet 内另一台设备/手机验证在线文件**：
   ```bash
   curl -i https://<node>.<tailnet>.ts.net/.well-known/assetlinks.json
   # 期望：HTTP 200、Content-Type: application/json、包名 com.platform.pwa 与 §5 指纹一致
   curl -fsS https://<node>.<tailnet>.ts.net/manifest.webmanifest
   ```
   若手机实际访问的 origin 与上面不同，TWA 启动的 URL 和配置都必须改成手机用的那个 origin，并重新构建。
5. **安装 APK**（手机先连上 tailnet；需要 Chrome 或支持 Custom Tabs 的浏览器）：通过 USB 执行 `adb install -r dist/android/platform-0.1.1-twa.apk`（`adb` 需在可写 `$HOME/.android` 或设置 `ANDROID_USER_HOME` 的机器上运行），或把 APK 传到手机后授权“安装未知应用”。首次安装/升级必须使用同一把 release key；若误装过 debug/其他签名的同包名应用，先卸载旧应用。
6. **验证表现**：
   - 打开 “Platform”：若 assetlinks 可访问且匹配 → TWA 全屏启动、无地址栏，最近任务中显示应用名/图标；站点数据与 Chrome 的该 origin 共用。
   - 若 assetlinks 不可达/内容不匹配/未用同一证书 → Browser Helper 退回带工具栏的 Custom Tab（不是 TWA 生效）；必须先修好 HTTPS 文件与指纹。
   - 可辅助检查：`adb shell pm list packages | grep com.platform.pwa`；`adb shell dumpsys package com.platform.pwa | grep -E 'versionName|signatures'`；Chrome 侧可在 `chrome://version`/日志中观察 TWA 验证。Chrome 可能缓存验证结果，修正 assetlinks 或重装后必要时清除该站点数据再试。
7. **配对/业务验收**：TWA 与 PWA 走同一套 `platformd` 配对与 WSS；用 `platform pair` 生成的一次性码完成配对，重连并确认终端/文件功能正常（见 [deploy.md](deploy.md)）。

## 9. 未覆盖/已知限制

- 未做真机/模拟器安装与启动验证，未做 `adb` 校验；Tailscale Serve 与在线 assetlinks 已验证可达/匹配（2026-12-20），TWA 全屏行为仍依赖真机 Chrome 验证。
- 未开启 ProGuard/R8 压缩（保持最小配置，TWA 库反射/资源兼容风险低）；APK 约 3.9 MB。
- 没有自定义启动页/SplashScreen 资源（使用应用图标与 `windowBackground`），没有通知、后台服务、WebView 或离线缓存（这是 TWA 启动器的限制；原生壳单独提供 WebView 与后台保活）。
- 更换签名 key、清除 `android/keystore` 或修改包名都属于不兼容升级：必须同步更新 assetlinks、重新构建 web 发布集，并卸载重装客户端。


## 10. 文件下载注意（2026-12-25）

- 文件 Renderer 通过 `files.save` 使用同源 `Blob` URL + 隐藏 `<a download>` 触发下载；CSP `img-src` 额外允许 `blob:` 仅用于浏览器视图截图，不放开外部图片。
- Android Chrome/TWA 的下载管理是异步的：点击 anchor 后立即 `revokeObjectURL`/移除节点可能使下载失败或得到空文件。当前 `files.save` 默认保留 anchor 1 秒、Blob URL 60 秒后再清理；桌面 Chromium E2E 下载通过，Android 真机仍建议复测（本环境无真机）。
- 未经真机验证的 TWA 限制仍需保留：下载落盘位置由 Chrome 下载管理器决定，系统通知/存储权限由 Android/Chrome 控制；如需应用内文件选择/直接落盘，需要 P2 原生壳。


## 11. 原生混合壳 P2-1（2026-12-25）

- 独立应用 `com.platform.pwa.shell`（label `Platform Native`），与 TWA `com.platform.pwa` 并存；不修改 TWA 或 `assetlinks.json`。
- 产物：`dist/android/platform-0.1.1-native.apk`（release，复用 `android/keystore` 签名）与 `-native-debug.apk`；构建：`scripts/build-android-native.sh [--start-url URL] [--release|--debug]`。
- WebView 加载同一 `pwa.origin`；仅同源主 frame 留在 WebView，外部 https 交系统浏览器；禁止 file/content/mixed；不忽略 SSL；debug 构建才启用 WebView 调试。
- 网页文件上传走 `onShowFileChooser` → 系统 SAF 多选；http/https 下载走 DownloadManager（带 WebView Cookie）；PWA 自身 Blob 保存通过 `PlatformNative` 分块桥写入 Downloads（token 每次页面加载随机，仅主页面注入），TWA/桌面仍走原 anchor 逻辑。
- 安装后在原生壳首次配对（WebView 存储独立于 TWA/Chrome，不能复用 TWA 设备密钥）；与 TWA 可同时安装。无 Keystore/扩展宿主/服务器工作区 DocumentsProvider；后台保活见 §14（前台服务 + 常驻通知）。


## 12. 分辨率、屏幕尺寸与系统栏适配（2026-12-27）

原生壳（`com.platform.pwa.shell`）使用 WebView 全屏承载同一 PWA，没有写死像素布局或宽高比：

- `MainActivity` 用 `FrameLayout` 包装 WebView，按 `systemBars | displayCutout | ime` insets 给容器加 padding，覆盖状态栏、导航栏、刘海/挖孔和软键盘；Android 15/16 强制 edge-to-edge 不再遮住 PWA 顶部；
- 根 Activity 支持 `resizeableActivity=true`，`configChanges` 覆盖 `orientation|screenSize|screenLayout|smallestScreenSize|keyboardHidden|keyboard|navigation|density`，横竖屏、分屏/小窗、折叠屏尺寸变化不重建 WebView；
- PWA 本身使用响应式 CSS、`viewport-fit=cover` 和 safe-area；管理页/文件/终端/浏览器等 View 会按 WebView viewport 自适应；
- 模拟器实测（2026-12-27）：320×640 竖屏、800×1280 竖屏、1280×800 横屏，配对页布局正常，内容不再压到状态栏/导航栏下；截图在 `$HOME/android-emulator/logs/res-*.png`；
- 仍需真机确认：超宽/折叠屏、系统字体缩放、分屏拖拽、软键盘弹出时输入、横竖屏切换在真实平板上的最终表现。模拟器验证不能完全替代真机。


## 13. 网页取送与本地取送页（Wave 14，2026-12-28）

- 文件视图：原“网页下载”改为 **从网页取回**；每文件行新增 **发送到网页**（仅原生壳显示）；工具栏 **打开取送网页**。
- Share Target：`MainActivity` 接受 `ACTION_SEND text/plain`，提取第一个 http/https URL 并加载 `pwa.origin/#web-download=<encoded>`；PWA 清掉 fragment 后存内存 pending，配对/连接 ready 后打开文件 View 并预填面板。分享 URL 不写日志/网络请求之外的存储。
- 暂存桥：`PlatformNative` 新增 `beginTransfer/appendTransfer/finishTransfer/cancelTransfer/openTransferBrowser`（token 保护）；PWA `BrowserFiles.stageForTransfer` 分块 64KiB 暂存到 app 私有 `files/transfer`（0600/目录 0700，最多 20 个、单文件 2GiB）。
- 本地取送 WebView（`LocalBrowseActivity`，`:transfer` 进程）：
  - http/https + about:blank；地址栏/Go/Back/Reload；JS/DOM storage；禁止 file/content/mixed；不注入 PWA bridge；
  - 文件选择器：无暂存时系统 `ACTION_OPEN_DOCUMENT` 多选；有暂存时弹“本地文件/服务器文件”；
  - 只读 `TransferFileProvider`（`content://com.platform.pwa.shell.files/staged/<id>`）流式提供暂存文件；
  - http/https 下载走 DownloadManager（带 WebView Cookie）；blob/data 不自动处理；
  - 暂存文件由 `finishTransfer` 提交，重启清理 `.part`/孤儿文件/索引临时文件；PWA 关闭只取消未提交的暂存，不删除已提交暂存。
- 偏差：全局 `usesCleartextTraffic=true` 是为了允许取送页打开 http；PWA 主 WebView 仍由原 OriginPolicy 限制 HTTPS；如安全评审要求全局禁止明文需拆分网络策略。模拟器已验证 share intent/预填、暂存桥 33 项单测、provider chooser、本地 http 页面/cookie；模拟器镜像缺`download`系统服务，下载落盘未端到端验证。


## 14. 原生壳后台保活与恢复（2026-12-29）

原生壳默认在 `onCreate`/`onResume` 启动 `PlatformKeepAliveService`（`specialUse` 前台服务），常驻通知显示“Platform 保持连接”，避免应用切到后台后进程/WebView 被系统当作普通缓存进程回收、切回时整页重新加载：

- Android 13+ 首次启动请求 `POST_NOTIFICATIONS`；用户拒绝通知权限时服务仍可存在，但常驻通知可能不可见，应用会给出提示。
- 通知栏提供 **暂停后台保活** 动作：停止当前前台服务；回到应用（`onResume`）会恢复默认开启。用户从最近任务划掉应用（`stopWithTask`）或返回退出时停止服务。
- `MainActivity.onResume()` 在恢复 WebView 后调用 `window.__platformOnForeground()`；PWA 同时监听 `visibilitychange` / `pageshow` / `focus` / `online`，在 `disconnected`/`reconnecting` 状态立即 `connect()`（`Connection.connect()` 在重连退避期间会立即重试），不重建 Shell/layout。
- 这不是绝对保真：Android 仍可在低内存、强制停止、厂商省电策略下杀进程；此时切回仍会重新加载，只是前台服务显著降低普通后台回收概率。TWA/纯 PWA 不能在网页层启动前台服务。
- 未使用 WakeLock/WifiLock，也未做开机自启；若需要后台期间持续传输（而非仅避免重载），下一步应把协议连接下沉到原生 Service（见 [architecture.md](architecture.md) 的后台方案讨论）。
- 模拟器验证（Android 16，debug APK）：允许通知后服务为 `isForeground=true`，HOME 25–30 秒后进程仍为同一 PID，切回显示原 Shell 且未重新加载；通知栏“暂停后台保活”可停止服务，回到应用后自动恢复。测试设备已清理。真机/Doze/厂商 ROM 仍需验证。
