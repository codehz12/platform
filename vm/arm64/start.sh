#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"

if [[ ! -f "$IMAGE" ]]; then
  echo "missing ARM64 cloud image: $IMAGE" >&2
  echo "run vm/arm64/setup.sh first (downloads ~600MB + QEMU packages)" >&2
  exit 1
fi
if [[ ! -x "$QEMU_SYSTEM_AARCH64" ]]; then
  echo "missing extracted QEMU: $QEMU_SYSTEM_AARCH64 (run vm/arm64/setup.sh)" >&2
  exit 1
fi
if [[ ! -f "$KERNEL" || ! -f "$INITRD" ]]; then
  echo "missing ARM kernel/initrd (run vm/arm64/setup.sh)" >&2
  exit 1
fi
mkdir -p "$RUN_DIR" "$(dirname "$SSH_KEY")"
chmod 700 "$(dirname "$SSH_KEY")"

if [[ ! -f "$SSH_KEY" ]]; then
  ssh-keygen -q -t ed25519 -N '' -C 'platform-arm64-vm' -f "$SSH_KEY"
  chmod 600 "$SSH_KEY"
  chmod 644 "$SSH_KEY.pub"
fi

if [[ -f "$PIDFILE" ]] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  echo "VM already running (pid $(cat "$PIDFILE"), ssh 127.0.0.1:$SSH_PORT)"
  exit 0
fi
rm -f "$PIDFILE"

if [[ ! -f "$DISK" ]]; then
  # qcow2 overlay on the read-only cloud image; do not modify the base image.
  LD_LIBRARY_PATH="$QEMU_LIBS" "$QEMU_IMG" create -f qcow2 -F qcow2 -b "$IMAGE" "$DISK" 20G >/dev/null
  echo "created overlay disk: $DISK"
fi
# Cloud-init NoCloud seed (SSH key only; no password, no secrets in user-data).
if [[ ! -f "$SEED" ]]; then
  key_pub="$(cat "$SSH_KEY.pub")"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  cat > "$tmp/meta-data" <<META
instance-id: platform-arm64-vm-001
local-hostname: platform-arm64-vm
META
  cat > "$tmp/user-data" <<USER
#cloud-config
hostname: platform-arm64-vm
manage_etc_hosts: true
users:
  - name: ubuntu
    groups: [adm, sudo]
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    lock_passwd: true
    ssh_authorized_keys:
      - $key_pub
ssh_pwauth: false
package_update: false
runcmd:
  - [ sh, -c, "echo ready > /var/tmp/platform-arm64-vm-ready" ]
  - [ sh, -c, "echo '--- vm network ---' > /dev/ttyAMA0; ip -br a > /dev/ttyAMA0 2>&1 || true; echo '--- ssh listeners ---' >> /dev/ttyAMA0; ss -ltn >> /dev/ttyAMA0 2>&1 || true; systemctl start ssh >/dev/ttyAMA0 2>&1 || true; systemctl is-active ssh >> /dev/ttyAMA0 2>&1 || true" ]
USER
  cat > "$tmp/network-config" <<'NET'
version: 2
ethernets:
  eth0:
    match:
      name: "e*"
    dhcp4: true
NET
  xorriso -as mkisofs -quiet -o "$SEED" -V cidata -J -R "$tmp/user-data" "$tmp/meta-data" "$tmp/network-config"
  chmod 600 "$SEED"
  rm -rf "$tmp"
fi

qemu_common=(
  -L "$QEMU_DATA_DIR" -M virt -cpu max -smp 4 -m 4096
  -kernel "$KERNEL" -initrd "$INITRD"
  -append "console=ttyAMA0 root=PARTUUID=${ROOT_PARTUUID} rw rootwait"
  -drive "if=none,id=disk0,format=qcow2,file=$DISK"
  -device "virtio-blk-device,drive=disk0"
  -drive "if=none,id=seed0,format=raw,file=$SEED"
  -device "virtio-blk-device,drive=seed0"
  -netdev "user,id=net0,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22"
  -device "virtio-net-device,netdev=net0"
  -display none -serial "file:$SERIAL_LOG" -monitor none
)
if [[ "${VM_FOREGROUND:-0}" == "1" ]]; then
  echo $$ > "$PIDFILE"
  echo "ARM64 VM starting in foreground (pid $$, ssh 127.0.0.1:$SSH_PORT)"
  exec env LD_LIBRARY_PATH="$QEMU_LIBS" "$QEMU_SYSTEM_AARCH64" "${qemu_common[@]}"
fi
LD_LIBRARY_PATH="$QEMU_LIBS" "$QEMU_SYSTEM_AARCH64" "${qemu_common[@]}" -daemonize -pidfile "$PIDFILE"
echo "ARM64 VM started: pid $(cat "$PIDFILE"), ssh -i $SSH_KEY -p $SSH_PORT ubuntu@127.0.0.1"
echo "first boot (TCG emulation) can take 1-3 minutes; use vm/arm64/wait-ssh.sh"
