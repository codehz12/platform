#!/usr/bin/env bash
# Run the project's normal baseline check inside the ARM64 VM.
# Usage: vm/arm64/test-in-vm.sh [--go-only] [--force-install]
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
GO_ONLY=0
FORCE_INSTALL=0
for arg in "$@"; do
  case "$arg" in
    --go-only) GO_ONLY=1 ;;
    --force-install) FORCE_INSTALL=1 ;;
    -h|--help) sed -n '2,5p' "$0"; exit 0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done
REPO="$(cd "$VM_DIR/../.." && pwd)"
if [[ ! -f "$PIDFILE" ]] || ! kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  echo "starting ARM64 VM..." >&2
  "$VM_DIR/start.sh"
fi
"$VM_DIR/wait-ssh.sh" 300
"$VM_DIR/provision-vm.sh"
"$VM_DIR/sync-source.sh"

# Provide the Go module cache once (subsequent syncs leave it intact).
if ! ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'test -d "$HOME/platform/.cache/go-mod"' 2>/dev/null; then
  if [[ -d "$REPO/.cache/go-mod" ]]; then
    tmp="$(mktemp /tmp/go-mod.XXXXXX.tgz)"
    tar -C "$REPO/.cache" -czf "$tmp" go-mod
    scp -F /dev/null -i "$SSH_KEY" -P "$SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "$tmp" "$SSH_USER@127.0.0.1:/tmp/go-mod.tgz"
    rm -f "$tmp"
    ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'mkdir -p "$HOME/platform/.cache" && tar -C "$HOME/platform/.cache" -xzf /tmp/go-mod.tgz && rm -f /tmp/go-mod.tgz'
  fi
fi

if [[ "$GO_ONLY" == "1" ]]; then
  ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'export PATH=$HOME/.local/bin:$PATH GOCACHE=$HOME/.cache/go-build GOMODCACHE=$HOME/platform/.cache/go-mod GOPATH=$HOME/.cache/go GOTOOLCHAIN=local; cd "$HOME/platform" && go test ./...'
  exit $?
fi

if [[ "$FORCE_INSTALL" == "1" ]] || ! ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'test -f "$HOME/platform/client/node_modules/.modules.yaml"' 2>/dev/null; then
  ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'export PATH=$HOME/.local/bin:$PATH PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1; cd "$HOME/platform/client" && pnpm install --frozen-lockfile'
fi

ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'export PATH=$HOME/.local/bin:$PATH PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1; cd "$HOME/platform" && bash scripts/check.sh'
