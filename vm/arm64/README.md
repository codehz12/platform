# ARM64（armv8）测试虚拟机

工作区内的 ARM64 Ubuntu 24.04 测试 VM，用于在每次完成后做一次**真实 arm64 环境**回归。宿主是 x86_64，没有可用于 arm64 的 KVM，因此 QEMU 使用 **TCG 软件模拟**：可用但明显较慢（首次启动约 1–2 分钟，完整 `scripts/check.sh` 约 3–5 分钟）。

## 目录

```text
vm/arm64/
  assets/       QEMU 可执行文件/库、ARM64 cloud image、vmlinuz/initrd、Go/Node/pnpm（gitignored）
  run/          qcow2 overlay、cloud-init seed、SSH key、串口日志、QEMU pid（gitignored）
  keys/         一次性生成的 VM SSH key（gitignored）
  setup.sh      下载/解压全部宿主侧依赖（无 sudo）
  start.sh      启动 VM（QEMU daemonize；沙箱内可用 VM_FOREGROUND=1）
  wait-ssh.sh   等待 cloud-init 完成、SSH 可用
  ssh.sh        进入 VM（ubuntu 用户，免密 key）
  stop.sh       关机/强制停止
  provision-vm.sh  将 ARM64 Go/Node/pnpm 安装到 VM
  sync-source.sh   将当前仓库同步到 VM 的 ~/platform
  test-in-vm.sh    启动/同步并在 VM 内跑 `scripts/check.sh`
```

## 首次安装

```bash
vm/arm64/setup.sh
```

依赖：`apt-get`（只用于 `apt-get download`，不需要 root）、`dpkg-deb`、`xorriso`、`curl`、`sgdisk`、`debugfs`、`ssh`/`scp`。VM 直接使用 cloud image 的 ARM64 kernel/initrd，绕过 UEFI 启动问题；根分区用镜像的 PARTUUID 定位。

## 运行一次回归

```bash
vm/arm64/test-in-vm.sh             # Go + client typecheck/unit/build（约 3–5 分钟）
vm/arm64/test-in-vm.sh --go-only   # 只跑 Go
```

脚本会：启动/等待 VM → 安装或复用 ARM64 Go 1.27.5/Node 22/pnpm → 同步源码 → 复制 Go module cache → 首次 `pnpm install` → 在 VM 内执行 `scripts/check.sh`。VM 的 `/home/ubuntu/platform` 和 `node_modules` 会保留，后续只需重新同步源码。

交互/手工命令：

```bash
vm/arm64/ssh.sh 'uname -m; go version'
vm/arm64/ssh.sh 'cd ~/platform && bash scripts/check.sh'
vm/arm64/stop.sh
```

## 说明与限制

- 这是 **QEMU TCG** 模拟，不是硬件虚拟化；不要用它做性能/延迟/8h soak 结论。
- E2E（Playwright Chromium）在 VM 内不运行；VM 回归覆盖 Go 全量测试、client typecheck/unit/build、分层边界检查。浏览器 E2E 仍在 x86 宿主执行。
- 已为 TCG 调度下的测试稳定性做最小调整：`internal/pluginhost` 的 hang helper 用定时器阻塞避免 Go deadlock detector 提前退出；`internal/stream` 的 fake notifier 使用带缓冲 channel；kernel 上传 ack 测试超时放宽到 60s。
- 网络：QEMU user-net NAT（SSH 端口转发 `127.0.0.1:2222`），不把 VM 暴露到 LAN/Tailscale。
- cloud-init seed 只放 SSH 公钥，无密码/私钥；VM 不挂载宿主目录，源码通过 tar 同步。
- `vm/arm64/assets/`、`keys/`、`run/` 已被 `.gitignore` 忽略，不会提交镜像或密钥。
