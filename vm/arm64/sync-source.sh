#!/usr/bin/env bash
# Copy the current repository into ~/platform inside the running VM.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
REPO="$(cd "$VM_DIR/../.." && pwd)"
tmp="$(mktemp /tmp/platform-src.XXXXXX.tgz)"
trap 'rm -f "$tmp"' EXIT
tar -C "$REPO" \
  --exclude='./.git' --exclude='./.cache' --exclude='./.tools' --exclude='./dist' \
  --exclude='./client/node_modules' --exclude='./client/dist' --exclude='./client/e2e/.tmp' \
  --exclude='./client/test-results' --exclude='./vm/arm64/assets' --exclude='./vm/arm64/run' \
  --exclude='./vm/arm64/keys' --exclude='./android/.gradle' --exclude='./android/.kotlin' \
  --exclude='./android/build' --exclude='./android/app/build' -czf "$tmp" .
scp -F /dev/null -i "$SSH_KEY" -P "$SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "$tmp" "$SSH_USER@127.0.0.1:/tmp/platform-src.tgz"
ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" '
  set -e
  mkdir -p "$HOME/platform/client"
  # Preserve .cache (Go modules/build cache) and client/node_modules; replace only source.
  find "$HOME/platform" -mindepth 1 -maxdepth 1 ! -name .cache ! -name client -exec rm -rf {} +
  find "$HOME/platform/client" -mindepth 1 -maxdepth 1 ! -name node_modules -exec rm -rf {} +
  tar -C "$HOME/platform" -xzf /tmp/platform-src.tgz
  rm -f /tmp/platform-src.tgz
'
echo "source synced to VM: ~/platform"
