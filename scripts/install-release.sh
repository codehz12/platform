#!/usr/bin/env bash
# 安装/升级平台发布集到用户级布局（不启动/重启服务，不覆盖用户配置/非平台文件）。
#
# 用法：scripts/install-release.sh [options] <release-dir>
#
# 布局（PREFIX 默认 $HOME/.local）：
#   $PREFIX/lib/platform/releases/<version>/   发布集（bin/ web/ VERSION）
#   $PREFIX/lib/platform/current               -> releases/<version>（原子替换）
#   $PREFIX/bin/platform                       -> $PREFIX/lib/platform/current/bin/platform
#   $HOME/.config/platform/config.toml         仅 --install-example-config 且文件不存在时写入
#   $HOME/.config/systemd/user/platform.service 仅 --install-service 时写入
#
# 测试请在临时 HOME / --prefix 下运行；脚本不会写当前用户真实 home（除非传入）。
set -euo pipefail

shopt -u patsub_replacement 2>/dev/null || true

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
CALLER_PWD="$(pwd)"

PREFIX_ARG=""
BIN_DIR_ARG=""
SERVICE_DIR_ARG=""
FORCE=0
FORCE_SERVICE=0
INSTALL_SERVICE=0
INSTALL_EXAMPLE_CONFIG=0
RELEASE_DIR=""

usage() {
  cat <<'EOF'
usage: install-release.sh [options] <release-dir>

Install a built platform release set into the user-level layout.

options:
  --prefix DIR            install prefix (default: $HOME/.local)
  --bin-dir DIR           CLI link directory (default: <prefix>/bin)
  --service-dir DIR       systemd --user unit directory (default: $HOME/.config/systemd/user)
  --install-service       install deploy/platform.service (default: off)
  --install-example-config
                          copy deploy/config.toml.example to
                          $HOME/.config/platform/config.toml only if it does not exist
                          (never overwrites an existing config)
  --force                 replace an existing release with the same version and
                          replace a conflicting non-platform CLI link
  --force-service         back up and replace a differing existing systemd unit
                          (requires --install-service)
  -h, --help              show this help

The script verifies VERSION, the seven executables in bin/, web/index.html and all
SHA-256 entries before installing. It never starts, restarts, enables or disables a
service, never runs loginctl, and never edits Tailscale Serve configuration.
Relative paths passed as options are resolved against your current directory.
Run with a temporary HOME (and/or --prefix) for tests.
EOF
}

die() {
  echo "install-release: $*" >&2
  exit 1
}

info() {
  echo "install-release: $*"
}

warn() {
  echo "install-release: warning: $*" >&2
}

abs_from_caller() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s\n' "$CALLER_PWD/$1" ;;
  esac
}

norm_path() {
  # 仅做词法规范化（不解析符号链接），使 current 目标比较不受链接影响。
  realpath -ms -- "$1"
}

need_value() {
  [[ $# -ge 2 && -n "$2" ]] || die "$1 requires a non-empty value"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --prefix)
      need_value "$@"
      PREFIX_ARG="$2"
      shift 2
      ;;
    --prefix=*)
      PREFIX_ARG="${1#*=}"
      [[ -n "$PREFIX_ARG" ]] || die "--prefix requires a non-empty value"
      shift
      ;;
    --bin-dir)
      need_value "$@"
      BIN_DIR_ARG="$2"
      shift 2
      ;;
    --bin-dir=*)
      BIN_DIR_ARG="${1#*=}"
      [[ -n "$BIN_DIR_ARG" ]] || die "--bin-dir requires a non-empty value"
      shift
      ;;
    --service-dir)
      need_value "$@"
      SERVICE_DIR_ARG="$2"
      shift 2
      ;;
    --service-dir=*)
      SERVICE_DIR_ARG="${1#*=}"
      [[ -n "$SERVICE_DIR_ARG" ]] || die "--service-dir requires a non-empty value"
      shift
      ;;
    --install-service)
      INSTALL_SERVICE=1
      shift
      ;;
    --install-example-config)
      INSTALL_EXAMPLE_CONFIG=1
      shift
      ;;
    --force)
      FORCE=1
      shift
      ;;
    --force-service)
      FORCE_SERVICE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --)
      shift
      while [[ $# -gt 0 ]]; do
        [[ -z "$RELEASE_DIR" ]] || die "unexpected extra argument: $1"
        RELEASE_DIR="$1"
        shift
      done
      ;;
    -*)
      die "unknown option: $1 (try --help)"
      ;;
    *)
      [[ -z "$RELEASE_DIR" ]] || die "unexpected extra argument: $1"
      RELEASE_DIR="$1"
      shift
      ;;
  esac
done

[[ -n "$RELEASE_DIR" ]] || die "missing <release-dir> (try --help)"
RELEASE_DIR="$(abs_from_caller "$RELEASE_DIR")"
[[ -d "$RELEASE_DIR" ]] || die "release directory not found: $RELEASE_DIR"

[[ -n "${HOME:-}" ]] || die "HOME is not set (set HOME or run under the target user)"
HOME_DIR="$(norm_path "$HOME")"

if [[ -n "$PREFIX_ARG" ]]; then
  PREFIX="$(norm_path "$(abs_from_caller "$PREFIX_ARG")")"
else
  PREFIX="$(norm_path "$HOME_DIR/.local")"
fi
[[ -n "$PREFIX" && "$PREFIX" != "/" ]] || die "refusing to use '$PREFIX' as the install prefix"

if [[ -n "$BIN_DIR_ARG" ]]; then
  BIN_DIR="$(norm_path "$(abs_from_caller "$BIN_DIR_ARG")")"
else
  BIN_DIR="$(norm_path "$PREFIX/bin")"
fi

if [[ -n "$SERVICE_DIR_ARG" ]]; then
  SERVICE_DIR="$(norm_path "$(abs_from_caller "$SERVICE_DIR_ARG")")"
else
  SERVICE_DIR="$(norm_path "$HOME_DIR/.config/systemd/user")"
fi

CONFIG_DIR="$(norm_path "$HOME_DIR/.config/platform")"
CONFIG_TARGET="$CONFIG_DIR/config.toml"
UNIT_SRC="$ROOT/deploy/platform.service"
UNIT_DEST="$SERVICE_DIR/platform.service"
EXAMPLE_SRC="$ROOT/deploy/config.toml.example"

PLATFORM_ROOT="$PREFIX/lib/platform"
RELEASES_DIR="$PLATFORM_ROOT/releases"
CURRENT_LINK="$PLATFORM_ROOT/current"
CLI_LINK="$(norm_path "$BIN_DIR/platform")"
CLI_TARGET="$(norm_path "$CURRENT_LINK/bin/platform")"

STAGE=""
TMP_LINK=""
TMP_CLI=""
TMP_UNIT=""
TMP_CONFIG=""

cleanup() {
  local p
  if [[ -n "${STAGE:-}" && -d "${STAGE:-}" ]]; then
    rm -rf -- "$STAGE" || true
  fi
  for p in "${TMP_LINK:-}" "${TMP_CLI:-}" "${TMP_UNIT:-}" "${TMP_CONFIG:-}"; do
    if [[ -n "$p" && ( -e "$p" || -L "$p" ) ]]; then
      rm -f -- "$p" || true
    fi
  done
  return 0
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Release validation (no writes): VERSION + bin/ + web/ + SHA-256 manifest
# ---------------------------------------------------------------------------
RELEASE_VERSION=""

validate_release() {
  local src="$1"
  local version version_count line hash rel actual count=0
  local manifest_list actual_list

  [[ -d "$src" ]] || die "release directory not found: $src"
  [[ -f "$src/VERSION" ]] || die "missing VERSION in release: $src"
  [[ -d "$src/bin" ]] || die "missing bin/ in release: $src"
  [[ -d "$src/web" ]] || die "missing web/ in release: $src"
  [[ -s "$src/web/index.html" ]] || die "missing or empty web/index.html in release: $src"

  version_count="$(grep -c '^version=' "$src/VERSION" || true)"
  [[ "$version_count" == "1" ]] || die "VERSION must contain exactly one version= line"
  version="$(sed -n 's/^version=//p' "$src/VERSION")"
  [[ "$version" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] ||
    die "VERSION has invalid version: '$version'"

  for bin_name in platformd platform platform-pty platform-fs platform-hostterm platform-dsh platform-code-server platform-browser; do
    [[ -f "$src/bin/$bin_name" ]] || die "missing bin/$bin_name in release"
    [[ -x "$src/bin/$bin_name" ]] || die "bin/$bin_name is not executable in release"
    grep -Eq "^[0-9a-f]{64}  bin/$bin_name\$" "$src/VERSION" ||
      die "VERSION has no SHA-256 entry for bin/$bin_name"
  done
  grep -Eq '^[0-9a-f]{64}  web/index\.html$' "$src/VERSION" ||
    die "VERSION has no SHA-256 entry for web/index.html"

  while IFS= read -r line || [[ -n "$line" ]]; do
    case "$line" in
      ''|'#'*) continue ;;
      version=*) continue ;;
    esac
    if [[ ! "$line" =~ ^([0-9a-f]{64})\ \ (.+)$ ]]; then
      die "VERSION contains a malformed manifest line: $line"
    fi
    hash="${BASH_REMATCH[1]}"
    rel="${BASH_REMATCH[2]}"
    case "$rel" in
      bin/*|web/*) ;;
      *) die "VERSION entry is outside bin/ or web/: $rel" ;;
    esac
    if [[ "$rel" == *..* || "$rel" == *//* ]]; then
      die "VERSION entry has unsafe path: $rel"
    fi
    [[ -f "$src/$rel" ]] || die "file listed in VERSION is missing: $rel"
    actual="$(sha256sum -- "$src/$rel" | awk '{print $1}')"
    [[ "$actual" == "$hash" ]] || die "SHA-256 mismatch for $rel (release is corrupted or was modified)"
    count=$((count + 1))
  done < "$src/VERSION"
  (( count > 0 )) || die "VERSION contains no SHA-256 entries"

  # 清单必须与实际 bin/ 与 web/ 文件集合完全一致（不能夹带未登记文件）。
  manifest_list="$(awk '/^[0-9a-f]{64}  /{print substr($0, 67)}' "$src/VERSION" | LC_ALL=C sort)"
  actual_list="$(cd "$src" && find bin web -type f | LC_ALL=C sort)"
  if [[ "$manifest_list" != "$actual_list" ]]; then
    die "VERSION file list does not match the actual bin/ and web/ contents (release is incomplete or has unlisted files)"
  fi

  RELEASE_VERSION="$version"
}

validate_release "$RELEASE_DIR"
TARGET_DIR="$RELEASES_DIR/$RELEASE_VERSION"

# ---------------------------------------------------------------------------
# Conflict preflight: fail before touching anything
# ---------------------------------------------------------------------------
if [[ -e "$TARGET_DIR" || -L "$TARGET_DIR" ]]; then
  if (( ! FORCE )); then
    die "release $RELEASE_VERSION is already installed at $TARGET_DIR (use --force to replace it)"
  fi
fi

if [[ -e "$CURRENT_LINK" && ! -L "$CURRENT_LINK" ]]; then
  die "$CURRENT_LINK exists and is not a symlink; refusing to replace it (inspect and remove it manually)"
fi

is_managed_cli_link() {
  local link="$1" raw target_norm
  [[ -L "$link" ]] || return 1
  raw="$(readlink -- "$link")" || return 1
  if [[ "$raw" == /* ]]; then
    target_norm="$(norm_path "$raw")"
  else
    target_norm="$(norm_path "$(dirname "$link")/$raw")"
  fi
  [[ "$target_norm" == "$CLI_TARGET" ]]
}

if [[ -e "$CLI_LINK" || -L "$CLI_LINK" ]]; then
  if ! is_managed_cli_link "$CLI_LINK"; then
    if (( ! FORCE )); then
      die "$CLI_LINK exists and is not a link to $CLI_TARGET (use --force to replace it)"
    fi
    if [[ -d "$CLI_LINK" && ! -L "$CLI_LINK" ]]; then
      die "$CLI_LINK is a directory; refusing to replace it"
    fi
  fi
fi

systemd_quote() {
  # 为自定义前缀渲染 ExecStart 时做 systemd 双引号转义（空格、引号、反斜杠、
  # 百分号说明符）；默认布局不改模板，保持 deploy/platform.service 原样。
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//%/%%}"
  printf '"%s"' "$s"
}

render_unit() {
  local content exe_q
  content="$(cat -- "$UNIT_SRC")"
  if [[ "$(norm_path "$PREFIX")" != "$(norm_path "$HOME_DIR/.local")" ]]; then
    exe_q="$(systemd_quote "$PREFIX/lib/platform/current/bin/platformd")"
    content="${content//%h\/.local\/lib\/platform\/current\/bin\/platformd/$exe_q}"
  fi
  printf '%s\n' "$content"
}

if (( INSTALL_SERVICE )); then
  [[ -f "$UNIT_SRC" ]] || die "systemd unit template not found: $UNIT_SRC"
  if [[ -e "$UNIT_DEST" || -L "$UNIT_DEST" ]]; then
    if [[ -d "$UNIT_DEST" && ! -L "$UNIT_DEST" ]]; then
      die "$UNIT_DEST is a directory; refusing to replace it"
    fi
    unit_content="$(render_unit)"
    existing_content="$(cat -- "$UNIT_DEST" 2>/dev/null || true)"
    if [[ "$unit_content" != "$existing_content" ]]; then
      if (( ! FORCE_SERVICE )); then
        die "$UNIT_DEST already exists with different content; use --force-service to back it up and replace it (or install the unit manually)"
      fi
    fi
  fi
fi

if (( INSTALL_EXAMPLE_CONFIG )); then
  [[ -f "$EXAMPLE_SRC" ]] || die "example config template not found: $EXAMPLE_SRC"
  if [[ -d "$CONFIG_TARGET" && ! -L "$CONFIG_TARGET" ]]; then
    die "$CONFIG_TARGET is a directory; refusing to install the example config"
  fi
fi

# ---------------------------------------------------------------------------
# Install release into releases/<version> via a validated staging directory
# ---------------------------------------------------------------------------
mkdir -p "$RELEASES_DIR"
STAGE="$(mktemp -d "$RELEASES_DIR/.release-$RELEASE_VERSION.tmp.XXXXXX")"
cp -a -- "$RELEASE_DIR/." "$STAGE/"
chmod 0755 "$STAGE"
chmod 0755 "$STAGE/bin/platformd" "$STAGE/bin/platform" "$STAGE/bin/platform-pty" "$STAGE/bin/platform-fs" "$STAGE/bin/platform-hostterm" "$STAGE/bin/platform-dsh" "$STAGE/bin/platform-code-server" "$STAGE/bin/platform-browser"

validate_release "$STAGE"
[[ "$RELEASE_VERSION" == "$(sed -n 's/^version=//p' "$STAGE/VERSION")" ]] || die "VERSION changed while copying"

if [[ -e "$TARGET_DIR" || -L "$TARGET_DIR" ]]; then
  old_backup="$RELEASES_DIR/.release-$RELEASE_VERSION.old.$$.$RANDOM"
  [[ ! -e "$old_backup" && ! -L "$old_backup" ]] || die "backup path unexpectedly exists: $old_backup"
  mv -- "$TARGET_DIR" "$old_backup"
  if ! mv -- "$STAGE" "$TARGET_DIR"; then
    mv -- "$old_backup" "$TARGET_DIR" || true
    die "failed to move the new release into $TARGET_DIR; previous release restored"
  fi
  STAGE=""
  rm -rf -- "$old_backup" || true
else
  mv -- "$STAGE" "$TARGET_DIR"
  STAGE=""
fi
info "installed release $RELEASE_VERSION at $TARGET_DIR"

# ---------------------------------------------------------------------------
# Atomically switch current -> releases/<version>
# ---------------------------------------------------------------------------
TMP_LINK="$PLATFORM_ROOT/.current.tmp.$$.$RANDOM"
[[ ! -e "$TMP_LINK" && ! -L "$TMP_LINK" ]] || die "temporary link path unexpectedly exists: $TMP_LINK"
ln -s -- "releases/$RELEASE_VERSION" "$TMP_LINK"
mv -Tf -- "$TMP_LINK" "$CURRENT_LINK"
TMP_LINK=""
info "current -> releases/$RELEASE_VERSION"

# ---------------------------------------------------------------------------
# CLI link: <bin-dir>/platform -> <prefix>/lib/platform/current/bin/platform
# ---------------------------------------------------------------------------
mkdir -p "$BIN_DIR"
TMP_CLI="$(mktemp -u "$BIN_DIR/.platform.tmp.XXXXXX")"
[[ ! -e "$TMP_CLI" && ! -L "$TMP_CLI" ]] || die "temporary CLI link path unexpectedly exists: $TMP_CLI"
ln -s -- "$CLI_TARGET" "$TMP_CLI"
mv -Tf -- "$TMP_CLI" "$CLI_LINK"
TMP_CLI=""
info "CLI link: $CLI_LINK -> $CLI_TARGET"

# ---------------------------------------------------------------------------
# Optional systemd user unit (never overwrite differing unit without --force-service)
# ---------------------------------------------------------------------------
if (( INSTALL_SERVICE )); then
  mkdir -p "$SERVICE_DIR"
  unit_content="$(render_unit)"
  existing_content=""
  if [[ -e "$UNIT_DEST" || -L "$UNIT_DEST" ]]; then
    existing_content="$(cat -- "$UNIT_DEST" 2>/dev/null || true)"
  fi
  if [[ -e "$UNIT_DEST" || -L "$UNIT_DEST" ]] && [[ "$unit_content" == "$existing_content" ]]; then
    info "systemd user unit already up to date: $UNIT_DEST"
  else
    if [[ -e "$UNIT_DEST" || -L "$UNIT_DEST" ]]; then
      backup="$(mktemp -u "$UNIT_DEST.bak.$(date -u +%Y%m%dT%H%M%SZ).XXXXXX")"
      cp -a -- "$UNIT_DEST" "$backup"
      info "backed up existing systemd unit to $backup"
    fi
    TMP_UNIT="$(mktemp "$SERVICE_DIR/.platform.service.tmp.XXXXXX")"
    printf '%s\n' "$unit_content" > "$TMP_UNIT"
    chmod 0644 "$TMP_UNIT"
    mv -Tf -- "$TMP_UNIT" "$UNIT_DEST"
    TMP_UNIT=""
    info "installed systemd user unit: $UNIT_DEST"
  fi
else
  info "systemd user unit not installed (pass --install-service to install it; existing units are never overwritten without --force-service)"
fi

# ---------------------------------------------------------------------------
# Optional example config (only when absent; never overwrite user config)
# ---------------------------------------------------------------------------
if (( INSTALL_EXAMPLE_CONFIG )); then
  if [[ -e "$CONFIG_TARGET" || -L "$CONFIG_TARGET" ]]; then
    info "keeping existing config (not overwritten): $CONFIG_TARGET"
  else
    mkdir -p "$CONFIG_DIR"
    TMP_CONFIG="$(mktemp "$CONFIG_DIR/.config.toml.tmp.XXXXXX")"
    cp -- "$EXAMPLE_SRC" "$TMP_CONFIG"
    chmod 0600 "$TMP_CONFIG"
    mv -Tf -- "$TMP_CONFIG" "$CONFIG_TARGET"
    TMP_CONFIG=""
    info "installed example config at $CONFIG_TARGET (contains placeholders; edit before starting the service)"
  fi
fi

# ---------------------------------------------------------------------------
# Next steps (printed only; no service/loginctl/tailscale commands are executed)
# ---------------------------------------------------------------------------
CLI_PATH_Q="$(printf '%q' "$BIN_DIR/platform")"

cat <<EOF

Installed release $RELEASE_VERSION.
  release : $TARGET_DIR
  current : $CURRENT_LINK -> releases/$RELEASE_VERSION
  CLI     : $CLI_LINK -> $CLI_TARGET

Next steps (run as the target user; the installer did not start or enable anything):

  1. Configure:
       mkdir -p "$CONFIG_DIR"
       [ -e "$CONFIG_TARGET" ] || cp "$EXAMPLE_SRC" "$CONFIG_TARGET"
       edit "$CONFIG_TARGET"                 # installer never overwrote an existing config
     - Replace pwa.origin with your actual HTTPS origin https://<node>.<tailnet>.ts.net
       (it must exactly match the browser address used for the PWA; no path or slash).
     - Replace the /home/<user>, <uid> placeholders in state.dir, runtime.dir and
       workspaceRoot; workspaceRoot must already exist and be writable.
     - web.dir may be omitted; platformd then derives <release>/web from its own
       executable path ($PREFIX/lib/platform/current/bin/platformd).

  2. systemd user service (if not installed yet, re-run this script with --install-service):
       systemctl --user daemon-reload
       systemctl --user enable --now platform.service
       loginctl enable-linger "\$USER"
     The linger command keeps user services running without an active login; run it
     on the host as instructed by the host's policy (do not use sudo blindly).

  3. Tailscale HTTPS ingress (enable MagicDNS + HTTPS for the tailnet first; do not
     use Funnel or a plaintext/self-signed fallback):
       tailscale serve --bg http://127.0.0.1:8787
       tailscale serve status
     Check the exact serve syntax with 'tailscale serve --help'; keep the target on
     127.0.0.1 and the same port as listen.port. The 'tailscale serve' command may
     prompt for a login/approval link from the tailnet admin.

  4. Verify and pair:
       $CLI_PATH_Q status
       $CLI_PATH_Q pair
       journalctl --user -u platform.service -f
EOF
