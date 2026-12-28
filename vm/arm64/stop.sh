#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
if [[ ! -f "$PIDFILE" ]]; then
  echo "no VM pidfile: $PIDFILE"
  exit 0
fi
pid="$(cat "$PIDFILE")"
if ! kill -0 "$pid" 2>/dev/null; then
  rm -f "$PIDFILE"
  echo "VM not running"
  exit 0
fi
if ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" 'sudo poweroff' >/dev/null 2>&1; then
  for _ in $(seq 1 30); do
    if ! kill -0 "$pid" 2>/dev/null; then
      rm -f "$PIDFILE"
      echo "ARM64 VM powered off"
      exit 0
    fi
    sleep 1
  done
fi
kill "$pid" 2>/dev/null || true
sleep 2
kill -9 "$pid" 2>/dev/null || true
rm -f "$PIDFILE"
echo "ARM64 VM stopped"
