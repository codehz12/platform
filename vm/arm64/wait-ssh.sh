#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
seconds="${1:-300}"
deadline=$(( $(date +%s) + seconds ))
while (( $(date +%s) < deadline )); do
  if [[ -f "$PIDFILE" ]] && ! kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
    echo "QEMU exited; see $SERIAL_LOG" >&2
    exit 1
  fi
  if ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'test -f /var/tmp/platform-arm64-vm-ready' >/dev/null 2>&1; then
    echo "ARM64 VM SSH ready on 127.0.0.1:$SSH_PORT"
    exit 0
  fi
  sleep 3
done
echo "timed out waiting for ARM64 VM SSH (serial log: $SERIAL_LOG)" >&2
exit 1
