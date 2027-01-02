#!/usr/bin/env bash
# Build, sign and verify the Platform Android native WebView shell (P2-1).
#
#   scripts/build-android-native.sh [--start-url URL] [--release|--debug]
#
# Native shell appId is com.platform.pwa.shell (coexists with TWA
# com.platform.pwa). It reuses the TWA toolchain/keystore but does not touch
# assetlinks.json. Output: dist/android/platform-<ver>-native.apk (or
# -native-debug.apk).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CACHE="${PLATFORM_ANDROID_CACHE:-$ROOT/.cache/android}"
JDK_DIR="${PLATFORM_ANDROID_JDK:-$CACHE/jdk}"
SDK_DIR="${PLATFORM_ANDROID_SDK:-$CACHE/sdk}"
GRADLE_BIN="$CACHE/gradle-8.11.1/bin/gradle"
BUILD_TOOLS="$SDK_DIR/build-tools/36.0.0"
ANDROID_DIR="$ROOT/android"
CLIENT_DIR="$ROOT/client"
PACKAGE_NAME="com.platform.pwa.shell"
OUT_DIR="$ROOT/dist/android"
KEYSTORE_DIR="$ANDROID_DIR/keystore"
KEYSTORE_PROPS="$KEYSTORE_DIR/keystore.properties"
log() { printf '[android-native] %s\n' "$*"; }
die() { printf '[android-native] error: %s\n' "$*" >&2; exit 1; }
usage() {
  cat <<'USAGE'
Usage: scripts/build-android-native.sh [--start-url URL] [--release|--debug]
  --start-url URL   HTTPS PWA origin (default: Tailscale DNSName or $PLATFORM_TWA_START_URL)
  --release         Release build requiring android/keystore (default)
  --debug           Debug build signed with Android debug key
  -h, --help        Show help
USAGE
}
BUILD_TYPE=release; START_URL_INPUT="${PLATFORM_TWA_START_URL:-}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --start-url) [[ $# -ge 2 ]] || die "--start-url requires a value"; START_URL_INPUT="$2"; shift 2 ;;
    --start-url=*) START_URL_INPUT="${1#*=}"; shift ;;
    --release) BUILD_TYPE=release; shift ;;
    --debug) BUILD_TYPE=debug; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown option: $1" ;;
  esac
done
[[ -x "$JDK_DIR/bin/java" ]] || die "JDK missing at $JDK_DIR (run scripts/android-bootstrap.sh)"
[[ -x "$GRADLE_BIN" ]] || die "Gradle missing at $GRADLE_BIN"
[[ -x "$BUILD_TOOLS/aapt2" && -x "$BUILD_TOOLS/apksigner" ]] || die "Android build-tools 36.0.0 missing at $BUILD_TOOLS"
command -v python3 >/dev/null 2>&1 || die "python3 is required"
export JAVA_HOME="$JDK_DIR" ANDROID_HOME="$SDK_DIR" ANDROID_SDK_ROOT="$SDK_DIR"
export ANDROID_USER_HOME="$CACHE/android-user-home" GRADLE_USER_HOME="$CACHE/gradle"
export PATH="$JDK_DIR/bin:$BUILD_TOOLS:$SDK_DIR/platform-tools:$PATH"
canonical_origin() {
  python3 - "$1" <<'PY'
import ipaddress,re,sys
from urllib.parse import urlsplit
raw=sys.argv[1].strip()
if not raw: sys.exit("empty URL")
p=urlsplit(raw)
if p.scheme!="https": sys.exit("URL must use https://")
if p.username or p.password: sys.exit("URL must not contain userinfo")
if p.path not in ("","/"): sys.exit("URL must point at the origin root")
if p.query or p.fragment: sys.exit("URL must not contain query/fragment")
if p.port not in (None,443): sys.exit("URL must use default HTTPS port")
host=(p.hostname or "").rstrip(".").lower()
if not host: sys.exit("URL has no hostname")
try: ipaddress.ip_address(host)
except ValueError: pass
else: sys.exit("URL must use a DNS name, not an IP")
if host=="localhost" or host.endswith(".local") or host.endswith(".localhost"): sys.exit("URL must not be localhost/.local")
if not re.fullmatch(r"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+",host): sys.exit("invalid DNS hostname")
print(f"https://{host}/")
PY
}
if [[ -n "$START_URL_INPUT" ]]; then START_URL="$(canonical_origin "$START_URL_INPUT")" || die "invalid --start-url: $START_URL_INPUT"; else
  command -v tailscale >/dev/null 2>&1 || die "tailscale not found; pass --start-url"
  DNS_NAME="$(tailscale status --json 2>/dev/null | python3 -c 'import json,sys; print(json.load(sys.stdin)["Self"]["DNSName"])')" || die "cannot derive Tailscale DNS name"
  START_URL="$(canonical_origin "https://${DNS_NAME}")" || die "invalid Tailscale origin"
fi
log "start URL: $START_URL"
CONFIG_FILE="${PLATFORM_CONFIG:-$HOME/.config/platform/config.toml}"
if [[ -f "$CONFIG_FILE" ]]; then
  CFG_ORIGIN="$(awk -F= '/^[[:space:]]*origin[[:space:]]*=/{gsub(/[[:space:]"]/,"",$2); print $2; exit}' "$CONFIG_FILE" || true)"
  if [[ -n "$CFG_ORIGIN" && "$CFG_ORIGIN" != *"<"* ]]; then
    NORM_CFG="$(canonical_origin "$CFG_ORIGIN" 2>/dev/null)" || die "pwa.origin is not canonical: $CFG_ORIGIN"
    [[ "$NORM_CFG" == "$START_URL" ]] || die "pwa.origin ($NORM_CFG) != native start URL ($START_URL)"
    log "origin check OK: $NORM_CFG"
  fi
fi
if [[ "$BUILD_TYPE" == release && ! -f "$KEYSTORE_PROPS" ]]; then die "release signing missing: run scripts/android-init-signing.sh"; fi
VERSION="$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' "$CLIENT_DIR/package.json" | head -n1)"
[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "cannot read client version"
IFS=. read -r V_MAJOR V_MINOR V_PATCH <<< "$VERSION"
VERSION_CODE=$((10#$V_MAJOR * 10000 + 10#$V_MINOR * 100 + 10#$V_PATCH))
TASK="assembleRelease"; APK="$ANDROID_DIR/nativeapp/build/outputs/apk/release/nativeapp-release.apk"; SUFFIX=""
if [[ "$BUILD_TYPE" == debug ]]; then TASK="assembleDebug"; APK="$ANDROID_DIR/nativeapp/build/outputs/apk/debug/nativeapp-debug.apk"; SUFFIX="-debug"; fi
log "building :nativeapp:$TASK"
"$GRADLE_BIN" -p "$ANDROID_DIR" ":nativeapp:$TASK" \
  -PnativeStartUrl="$START_URL" -PtwaStartUrl="$START_URL" \
  -PappVersionName="$VERSION" -PappVersionCode="$VERSION_CODE" --console=plain
[[ -f "$APK" ]] || die "APK missing: $APK"
BADGING="$("$BUILD_TOOLS/aapt2" dump badging "$APK")"
printf '%s\n' "$BADGING" | grep -q "package: name='$PACKAGE_NAME'" || die "unexpected package in APK"
printf '%s\n' "$BADGING" | grep -q "versionName='$VERSION'" || die "unexpected version in APK"
log "package/version OK: $PACKAGE_NAME $VERSION"
if [[ "$BUILD_TYPE" == release ]]; then
  "$BUILD_TOOLS/apksigner" verify --verbose "$APK" >/dev/null || die "APK signature verification failed"
  log "signature verified"
fi
mkdir -p "$OUT_DIR"
OUT="$OUT_DIR/platform-${VERSION}-native${SUFFIX}.apk"
cp -f "$APK" "$OUT"
SHA256="$(sha256sum "$OUT" | awk '{print $1}')"
printf '%s  %s\n' "$SHA256" "$(basename "$OUT")" > "$OUT.sha256"
log "APK: $OUT"
