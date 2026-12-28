#!/usr/bin/env bash
# 项目基线检查：Go 构建/测试、客户端类型检查/测试/构建，以及冻结的分层边界。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

export PATH="$HOME/.local/bin:$PATH"
export GOCACHE="$ROOT/.cache/go-build"
export GOMODCACHE="$ROOT/.cache/go-mod"
export GOPATH="$ROOT/.cache/go"
export GOTOOLCHAIN=local
export GOPROXY="${GOPROXY:-https://goproxy.cn,https://proxy.golang.org,direct}"

echo "== gofmt =="
mapfile -t go_files < <(find . -name '*.go' -not -path './.cache/*' -not -path './client/*' -not -path './.tools/*' -not -path './.vscode/*')
if ((${#go_files[@]})); then
  unformatted="$(gofmt -l "${go_files[@]}")"
  if [[ -n "$unformatted" ]]; then
    echo "$unformatted"
    echo "go files need gofmt" >&2
    exit 1
  fi
fi

echo "== go build/test =="
go build ./...
go test ./...

echo "== layering: plugins must only depend on pluginkit (+ stdlib) =="
bad_plugin_imports="$(go list -f '{{.ImportPath}}: {{join .Imports " "}}' ./plugins/... 2>/dev/null \
  | grep -E '(^| )platform/(internal/|pkg/(protocol|rpc))(/|$| )' || true)"
if [[ -n "$bad_plugin_imports" ]]; then
  echo "$bad_plugin_imports" >&2
  echo "plugins must not import internal packages or lower protocol/rpc packages directly" >&2
  exit 1
fi

check_no_import() {
  local pkg="$1"; shift
  local imports
  imports="$(go list -f '{{join .Imports "\n"}}' "$pkg")"
  for pattern in "$@"; do
    if grep -Eq "$pattern" <<<"$imports"; then
      echo "$pkg imports forbidden package matching: $pattern" >&2
      exit 1
    fi
  done
  echo "ok: $pkg"
}

check_no_import ./internal/stream '^platform/internal/(kernel|pluginhost|hostapi)(/|$)'
check_no_import ./internal/httpapi '^platform/internal/kernel(/|$)'
check_no_import ./internal/pluginhost '^platform/internal/(kernel|hostapi)(/|$)'
check_no_import ./internal/hostapi '^platform/internal/kernel(/|$)'
check_no_import ./internal/kernel '^platform/(plugins/|pkg/pluginkit|pkg/rpc)(/|$)'
check_no_import ./pkg/pluginkit '^platform/internal/'
check_no_import ./cmd/platform '^platform/internal/(store|auth)(/|$)'

echo "== layering: client modules =="
if grep -R -n -E "from ['\"][^'\"]*(transport/connection|/auth/)" client/src/renderers --include='*.ts' >/dev/null 2>&1; then
  echo "renderers must not import transport/connection or auth modules" >&2
  exit 1
fi
if grep -R -n -E "from ['\"][^'\"]*(renderers|app)/" client/src/transport client/src/auth client/src/host client/src/persistence --include='*.ts' >/dev/null 2>&1; then
  echo "lower client modules must not import renderers/app" >&2
  exit 1
fi

echo "== client typecheck/test/build =="
(cd client && pnpm typecheck && pnpm test && pnpm build)

echo "OK"
