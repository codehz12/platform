#!/usr/bin/env bash
# Download/prepare the workspace-local ARM64 VM assets (host-side, no sudo).
# Everything is kept under vm/arm64/assets (gitignored); the ARM64 VM itself
# runs under QEMU TCG because this host is x86_64 without KVM for arm64.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
mkdir -p "$ASSETS/debs" "$ASSETS/toolchain" "$RUN_DIR"

# 1) QEMU + UEFI/ROM + libraries, extracted into the workspace (no root).
cd "$ASSETS/debs"
apt-get download \
  qemu-system-arm qemu-system-common qemu-system-data qemu-utils qemu-efi-aarch64 \
  ipxe-qemu seabios libaio1t64 libfdt1 libpmem1 librdmacm1t64 libslirp0 libndctl6 libdaxctl1
cd "$ASSETS"
rm -rf qemu-root
for d in debs/*.deb; do dpkg-deb -x "$d" qemu-root; done

# 2) Ubuntu 24.04 arm64 cloud image (verify checksum), plus kernel/initrd for
#    direct boot. The direct-kernel path avoids relying on UEFI boot order.
if [[ ! -f "$IMAGE" ]]; then
  base="https://mirrors.tuna.tsinghua.edu.cn/ubuntu-cloud-images/noble/current"
  curl -fL --retry 2 -o "$ASSETS/SHA256SUMS" "$base/SHA256SUMS"
  curl -fL --retry 2 -o "$IMAGE" "$base/noble-server-cloudimg-arm64.img"
  (cd "$ASSETS" && grep 'noble-server-cloudimg-arm64.img' SHA256SUMS | sha256sum -c -)
fi
if [[ ! -f "$KERNEL" || ! -f "$INITRD" ]]; then
  raw="$ASSETS/noble.raw"
  LD_LIBRARY_PATH="$QEMU_LIBS" "$QEMU_IMG" convert -O raw "$IMAGE" "$raw"
  root_guid="$(sgdisk -i 1 "$raw" | awk '/Partition unique GUID:/ {print tolower($4)}')"
  [[ -n "$root_guid" ]] || { echo "cannot determine root PARTUUID" >&2; exit 1; }
  printf '%s\n' "$root_guid" > "$ASSETS/root-partuuid"
  boot_start="$(sgdisk -i 16 "$raw" | awk '/First sector:/ {print $3}')"
  boot_end="$(sgdisk -i 16 "$raw" | awk '/Last sector:/ {print $3}')"
  boot_img="$ASSETS/bootpart.img"
  dd if="$raw" of="$boot_img" bs=512 skip="$boot_start" count=$((boot_end - boot_start + 1)) status=none
  kernel_name="$(debugfs -R 'ls -l /' "$boot_img" 2>/dev/null | awk '/vmlinuz-[0-9]/ {print $NF}' | sort | tail -1)"
  initrd_name="$(debugfs -R 'ls -l /' "$boot_img" 2>/dev/null | awk '/initrd.img-[0-9]/ {print $NF}' | sort | tail -1)"
  [[ -n "$kernel_name" && -n "$initrd_name" ]] || { echo "cannot find kernel/initrd in boot partition" >&2; exit 1; }
  debugfs -R "dump $kernel_name $ASSETS/vmlinuz" "$boot_img" >/dev/null 2>&1
  debugfs -R "dump $initrd_name $ASSETS/initrd.img" "$boot_img" >/dev/null 2>&1
  gzip -dc "$ASSETS/vmlinuz" > "$KERNEL"
  rm -f "$ASSETS/vmlinuz" "$boot_img" "$raw"
fi

# 3) ARM64 toolchains for running the project's checks inside the VM.
[[ -f "$ASSETS/toolchain/go1.27.5.linux-arm64.tar.gz" ]] || \
  curl -fL --retry 2 -o "$ASSETS/toolchain/go1.27.5.linux-arm64.tar.gz" https://golang.google.cn/dl/go1.27.5.linux-arm64.tar.gz
[[ -f "$ASSETS/toolchain/node-v22.22.1-linux-arm64.tar.xz" ]] || \
  curl -fL --retry 2 -o "$ASSETS/toolchain/node-v22.22.1-linux-arm64.tar.xz" https://npmmirror.com/mirrors/node/v22.22.1/node-v22.22.1-linux-arm64.tar.xz
if [[ ! -f "$ASSETS/toolchain/pnpm.tgz" && -d /usr/local/lib/node_modules/pnpm ]]; then
  tar -C /usr/local/lib/node_modules -czf "$ASSETS/toolchain/pnpm.tgz" pnpm
fi
if [[ ! -f "$ASSETS/toolchain/pnpm.tgz" ]]; then
  echo "warning: host pnpm not found at /usr/local/lib/node_modules/pnpm; provision-vm.sh will need it" >&2
fi

echo "ARM64 VM assets ready under $ASSETS"
echo "start: vm/arm64/start.sh ; test: vm/arm64/test-in-vm.sh"
