#!/usr/bin/env bash
# 构建平台发布集：八个 Go 二进制 + PWA 静态包（web/）+ VERSION（版本与 SHA-256 清单）。
#
# 用法：scripts/build-release.sh [--version VER] [--out DIR] [--web-dir DIR]
#                               [--no-web-build] [--force]
#
# - 默认版本 0.1.0，产物输出到 <repo>/dist/release-<version>/。
# - 默认先在 client/ 运行 `pnpm build`，再把 client/dist 复制为 web/；
#   指定 --web-dir 时直接使用该构建产物目录（不自动运行 pnpm build）；
#   --no-web-build 使用已有的 client/dist。
# - 五个二进制由同一次源码调用 `go build` 构建，使用项目内缓存与本地 Go 工具链。
# - VERSION 为文本清单：`version=<ver>` 加每文件一行 `<sha256>  <相对路径>`。
# - 失败时清理临时目录，不触碰已有 release；同名已存在默认拒绝，--force 才替换。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
CALLER_PWD="$(pwd)"

VERSION="0.1.0"
OUT=""
WEB_DIR_ARG=""
FORCE=0
NO_WEB_BUILD=0

usage() {
  cat <<'EOF'
usage: build-release.sh [options]

Build a platform release set:
  <out>/bin/platformd
  <out>/bin/platform
  <out>/bin/platform-pty
  <out>/bin/platform-fs
  <out>/bin/platform-hostterm
  <out>/bin/platform-dsh
  <out>/bin/platform-code-server
  <out>/bin/platform-browser
  <out>/web/                 (PWA static build output)
  <out>/VERSION              (version + SHA-256 manifest of bin/ and web/)

options:
  --version VER       release version (default: 0.1.0)
  --out DIR           output release directory (default: <repo>/dist/release-<VER>)
  --web-dir DIR       prebuilt PWA directory to copy as web/ (default: <repo>/client/dist)
                      Supplying this skips the automatic `pnpm build` in client/.
  --no-web-build      do not run `pnpm build`; use the existing client/dist
  --force             replace an existing output directory with the same path
  -h, --help          show this help

Relative --out/--web-dir paths are resolved against the directory you invoke this
script from. If --out already exists it is left untouched unless --force is given.
A failed build removes its temporary staging directory and leaves existing releases
unchanged.
EOF
}

die() {
  echo "build-release: $*" >&2
  exit 1
}

info() {
  echo "build-release: $*"
}

abs_from_caller() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s\n' "$CALLER_PWD/$1" ;;
  esac
}

need_value() {
  [[ $# -ge 2 && -n "$2" ]] || die "$1 requires a non-empty value"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      need_value "$@"
      VERSION="$2"
      shift 2
      ;;
    --version=*)
      VERSION="${1#*=}"
      [[ -n "$VERSION" ]] || die "--version requires a non-empty value"
      shift
      ;;
    --out)
      need_value "$@"
      OUT="$2"
      shift 2
      ;;
    --out=*)
      OUT="${1#*=}"
      [[ -n "$OUT" ]] || die "--out requires a non-empty value"
      shift
      ;;
    --web-dir)
      need_value "$@"
      WEB_DIR_ARG="$2"
      shift 2
      ;;
    --web-dir=*)
      WEB_DIR_ARG="${1#*=}"
      [[ -n "$WEB_DIR_ARG" ]] || die "--web-dir requires a non-empty value"
      shift
      ;;
    --no-web-build)
      NO_WEB_BUILD=1
      shift
      ;;
    --force)
      FORCE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown argument: $1 (try --help)"
      ;;
  esac
done

[[ "$VERSION" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] ||
  die "invalid version '$VERSION': use letters, digits, '.', '_', '+', '-'"

if [[ -n "$OUT" ]]; then
  OUT="$(abs_from_caller "$OUT")"
else
  OUT="$ROOT/dist/release-$VERSION"
fi
OUT="${OUT%/}"
[[ -n "$OUT" && "$OUT" != "/" ]] || die "refusing to use '$OUT' as the release directory"

WEB_SRC=""
if [[ -n "$WEB_DIR_ARG" ]]; then
  WEB_SRC="$(abs_from_caller "$WEB_DIR_ARG")"
else
  WEB_SRC="$ROOT/client/dist"
fi

# ---- project-local toolchain/caches (no reliance on a system-wide Go) ----------
if [[ -x "$HOME/.local/go/bin/go" ]]; then
  PATH="$HOME/.local/go/bin:$PATH"
fi
if [[ -d "$HOME/.local/bin" ]]; then
  PATH="$HOME/.local/bin:$PATH"
fi
if [[ -d "$ROOT/.tools/bin" ]]; then
  PATH="$ROOT/.tools/bin:$PATH"
fi
export PATH
export GOCACHE="${GOCACHE:-$ROOT/.cache/go-build}"
export GOMODCACHE="${GOMODCACHE:-$ROOT/.cache/go-mod}"
export GOPATH="${GOPATH:-$ROOT/.cache/go}"
export GOTOOLCHAIN="${GOTOOLCHAIN:-local}"
export GOPROXY="${GOPROXY:-https://goproxy.cn,https://proxy.golang.org,direct}"

command -v go >/dev/null 2>&1 || die "go not found (expected Go under \$HOME/.local or PATH)"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum not found"

# ---- preflight: never wipe an existing release unless --force ------------------
if [[ -e "$OUT" || -L "$OUT" ]]; then
  if (( ! FORCE )); then
    die "output already exists: $OUT (re-run with --force to replace this same release)"
  fi
  [[ -d "$OUT" ]] || die "output exists and is not a release directory: $OUT"
fi

# ---- PWA build output ----------------------------------------------------------
if [[ -z "$WEB_DIR_ARG" && "$NO_WEB_BUILD" -eq 0 ]]; then
  command -v pnpm >/dev/null 2>&1 || die "pnpm not found (needed to build client/; pass --web-dir or --no-web-build to use an existing build)"
  info "building PWA in client/ (pnpm build)"
  (cd "$ROOT/client" && pnpm build)
fi
[[ -d "$WEB_SRC" ]] || die "web build directory not found: $WEB_SRC (build client/ with 'pnpm build' or pass --web-dir)"
[[ -f "$WEB_SRC/index.html" ]] || die "web build directory has no index.html: $WEB_SRC"
# 防止把 client/ 源码目录或依赖树当成构建产物打进发布集。
if [[ -e "$WEB_SRC/node_modules" ]]; then
  die "web build directory contains node_modules: $WEB_SRC (pass client/dist, not client/)"
fi

# ---- staging directory next to the final output (atomic rename on success) -----
OUT_PARENT="$(dirname "$OUT")"
mkdir -p "$OUT_PARENT"
STAGE="$(mktemp -d "$OUT_PARENT/.release-$VERSION.tmp.XXXXXX")"
OLD_BACKUP=""

cleanup() {
  local rc=$?
  if [[ -n "${STAGE:-}" && -d "${STAGE:-}" ]]; then
    rm -rf -- "$STAGE" || true
  fi
  # 若替换已有 release 时中途失败且备份还在，尝试恢复旧目录。
  if (( rc != 0 )) && [[ -n "${OLD_BACKUP:-}" && -e "$OLD_BACKUP" ]]; then
    if [[ ! -e "$OUT" ]]; then
      mv -- "$OLD_BACKUP" "$OUT" 2>/dev/null || true
    fi
  fi
  return "$rc"
}
trap cleanup EXIT

mkdir -p "$STAGE/bin" "$STAGE/web"

# ---- Go binaries (same source tree/version) ------------------------------------
info "building Go binaries (version $VERSION)"
(
  cd "$ROOT"
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platformd" ./cmd/platformd
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform" ./cmd/platform
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform-pty" ./cmd/platform-pty
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform-fs" ./cmd/platform-fs
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform-hostterm" ./cmd/platform-hostterm
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform-dsh" ./cmd/platform-dsh
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform-code-server" ./cmd/platform-code-server
  go build -trimpath -buildvcs=false -o "$STAGE/bin/platform-browser" ./cmd/platform-browser
)
chmod 0755 "$STAGE/bin"
chmod 0755 "$STAGE/bin/platformd" "$STAGE/bin/platform" "$STAGE/bin/platform-pty" "$STAGE/bin/platform-fs" "$STAGE/bin/platform-hostterm" "$STAGE/bin/platform-dsh" "$STAGE/bin/platform-code-server" "$STAGE/bin/platform-browser"

# ---- PWA static artifacts (copy only the build output) -------------------------
info "copying PWA build output from $WEB_SRC"
cp -a -- "$WEB_SRC/." "$STAGE/web/"
# 静态产物统一为可读权限（不保留构建机 umask/临时文件权限，也不带可执行位）。
chmod 0755 "$STAGE/web"
find "$STAGE/web" -type d -exec chmod 0755 {} +
find "$STAGE/web" -type f -exec chmod 0644 {} +

# ---- VERSION manifest ----------------------------------------------------------
info "writing VERSION manifest"
{
  printf '# platform release manifest v1\n'
  printf 'version=%s\n' "$VERSION"
  # sha256sum output is already "<sha256>  <path>"; sort for deterministic order.
  (cd "$STAGE" && find bin web -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum)
} > "$STAGE/VERSION"
chmod 0644 "$STAGE/VERSION"
chmod 0755 "$STAGE"

# ---- publish: swap into place; replace existing output only with --force -------
if [[ -e "$OUT" || -L "$OUT" ]]; then
  OLD_BACKUP="$OUT_PARENT/.release-$VERSION.old.$$.$RANDOM"
  [[ ! -e "$OLD_BACKUP" && ! -L "$OLD_BACKUP" ]] || die "backup path unexpectedly exists: $OLD_BACKUP"
  mv -- "$OUT" "$OLD_BACKUP"
  if ! mv -- "$STAGE" "$OUT"; then
    mv -- "$OLD_BACKUP" "$OUT" || true
    die "failed to move the new release into $OUT; previous release restored"
  fi
  STAGE=""
  rm -rf -- "$OLD_BACKUP" || true
  OLD_BACKUP=""
else
  mv -- "$STAGE" "$OUT"
  STAGE=""
fi

echo
echo "release built: $OUT"
echo "version: $VERSION"
echo "contents: bin/{platformd,platform,platform-pty,platform-fs,platform-hostterm,platform-dsh,platform-code-server,platform-browser} web/ VERSION"
echo "PWA source: $WEB_SRC"
echo "manifest: $OUT/VERSION"
