#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
exec ssh "${SSH_OPTS[@]}" "$SSH_USER@127.0.0.1" "$@"
