#!/usr/bin/env bash
# Copy/install the ARM64 toolchains into a running VM (idempotent).
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
[[ -f "$PIDFILE" ]] || { echo "VM is not running (start it first)" >&2; exit 1; }

for f in "$ASSETS/toolchain/go1.27.5.linux-arm64.tar.gz" "$ASSETS/toolchain/node-v22.22.1-linux-arm64.tar.xz" "$ASSETS/toolchain/pnpm.tgz"; do
  [[ -f "$f" ]] || { echo "missing toolchain asset: $f" >&2; exit 1; }
done

# Only transfer tarballs that are not already installed.
if ! ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'test -x "$HOME/tools/go/bin/go" && test -x "$HOME/tools/node-v22.22.1-linux-arm64/bin/node" && test -f "$HOME/tools/pnpm/bin/pnpm.mjs"' 2>/dev/null; then
  scp -F /dev/null -i "$SSH_KEY" -P "$SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    "$ASSETS/toolchain/go1.27.5.linux-arm64.tar.gz" \
    "$ASSETS/toolchain/node-v22.22.1-linux-arm64.tar.xz" \
    "$ASSETS/toolchain/pnpm.tgz" \
    "$SSH_USER@127.0.0.1:/tmp/"
  ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" '
    set -e
    mkdir -p "$HOME/tools" "$HOME/.local/bin"
    rm -rf "$HOME/tools/go" "$HOME/tools/node-v22.22.1-linux-arm64" "$HOME/tools/pnpm"
    tar -C "$HOME/tools" -xzf /tmp/go1.27.5.linux-arm64.tar.gz
    tar -C "$HOME/tools" -xJf /tmp/node-v22.22.1-linux-arm64.tar.xz
    tar -C "$HOME/tools" -xzf /tmp/pnpm.tgz
    ln -sf "$HOME/tools/go/bin/go" "$HOME/.local/bin/go"
    ln -sf "$HOME/tools/go/bin/gofmt" "$HOME/.local/bin/gofmt"
    for b in node npm npx; do ln -sf "$HOME/tools/node-v22.22.1-linux-arm64/bin/$b" "$HOME/.local/bin/$b"; done
    ln -sf "$HOME/tools/pnpm/bin/pnpm.mjs" "$HOME/.local/bin/pnpm"
    chmod +x "$HOME/tools/pnpm/bin/pnpm.mjs"
    rm -f /tmp/go1.27.5.linux-arm64.tar.gz /tmp/node-v22.22.1-linux-arm64.tar.xz /tmp/pnpm.tgz
  '
fi
ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'export PATH=$HOME/.local/bin:$PATH; go version; node --version; pnpm --version'
