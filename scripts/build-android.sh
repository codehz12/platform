#!/usr/bin/env bash
# Build, sign and verify the Platform Android TWA launcher APK.
#
#   scripts/build-android.sh [--start-url URL] [--release|--debug]
#                            [--update-assetlinks] [--skip-web-build]
#
# Defaults: release build, start URL derived from `tailscale status --json`
# (Self.DNSName -> https://<dns>/), APK copied to
# dist/android/platform-<version>-twa.apk, and assetlinks.json must already
# match the signing certificate (use --update-assetlinks to rewrite it and
# refresh client/dist).
#
# The release key/password live in android/keystore/ (git-ignored, mode 0600;
# create with scripts/android-init-signing.sh). Nothing is installed into
# $HOME: toolchain, Gradle caches, Android user home and temp files stay under
# .cache/android.
#
# Environment:
#   PLATFORM_TWA_START_URL   same as --start-url
#   PLATFORM_MAVEN_MIRROR    set to "aliyun" to resolve Gradle deps through
#                            Aliyun mirrors first (official repos remain as
#                            fallbacks); useful when Maven Central is slow.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CACHE="${PLATFORM_ANDROID_CACHE:-$ROOT/.cache/android}"
JDK_DIR="${PLATFORM_ANDROID_JDK:-$CACHE/jdk}"
SDK_DIR="${PLATFORM_ANDROID_SDK:-$CACHE/sdk}"
GRADLE_BIN="$CACHE/gradle-8.11.1/bin/gradle"
GRADLE_USER_HOME_DIR="$CACHE/gradle"
ANDROID_USER_HOME_DIR="$CACHE/android-user-home"
BUILD_TOOLS="$SDK_DIR/build-tools/36.0.0"

ANDROID_DIR="$ROOT/android"
CLIENT_DIR="$ROOT/client"
PACKAGE_NAME="com.platform.pwa"
APP_LABEL="Platform"
LAUNCHER_ACTIVITY="com.google.androidbrowserhelper.trusted.LauncherActivity"
KEYSTORE_DIR="$ANDROID_DIR/keystore"
KEYSTORE="$KEYSTORE_DIR/platform-release.jks"
KEYSTORE_PROPS="$KEYSTORE_DIR/keystore.properties"
ASSETLINKS="$CLIENT_DIR/public/.well-known/assetlinks.json"
DIST_ASSETLINKS="$CLIENT_DIR/dist/.well-known/assetlinks.json"
OUT_DIR="$ROOT/dist/android"

log() { printf '[android] %s\n' "$*"; }
die() { printf '[android] error: %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'USAGE'
Usage: scripts/build-android.sh [options]

Builds the signed Platform TWA APK, verifies it, and copies it to
dist/android/platform-<version>-twa.apk.

  --start-url URL       HTTPS origin baked into the APK (default: derive
                        https://<Self.DNSName>/ from `tailscale status --json`,
                        or $PLATFORM_TWA_START_URL). Must match pwa.origin.
  --release             Release build signed with android/keystore (default).
  --debug               Debug build signed with the Android debug key; the
                        assetlinks check is skipped (not for distribution).
  --update-assetlinks   Rewrite client/public/.well-known/assetlinks.json from
                        the signed APK's certificate, then refresh client/dist
                        via `pnpm build` (unless --skip-web-build).
  --skip-web-build      Do not run `pnpm build` when assetlinks is updated.
  -h, --help            Show this help.

Environment: PLATFORM_TWA_START_URL, PLATFORM_MAVEN_MIRROR=aliyun.
USAGE
}

BUILD_TYPE=release
UPDATE_ASSETLINKS=0
SKIP_WEB_BUILD=0
START_URL_INPUT="${PLATFORM_TWA_START_URL:-}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --start-url)
      [[ $# -ge 2 ]] || die "--start-url requires a value"
      START_URL_INPUT="$2"; shift 2 ;;
    --start-url=*) START_URL_INPUT="${1#*=}"; shift ;;
    --release) BUILD_TYPE=release; shift ;;
    --debug) BUILD_TYPE=debug; shift ;;
    --update-assetlinks) UPDATE_ASSETLINKS=1; shift ;;
    --skip-web-build) SKIP_WEB_BUILD=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown option: $1" ;;
  esac
done

# --- toolchain ---------------------------------------------------------------
[[ -x "$JDK_DIR/bin/java" ]] || die "JDK 17 missing at $JDK_DIR (run scripts/android-bootstrap.sh)"
[[ -x "$GRADLE_BIN" ]] || die "Gradle 8.11.1 missing at $GRADLE_BIN (run scripts/android-bootstrap.sh)"
[[ -x "$BUILD_TOOLS/aapt2" && -x "$BUILD_TOOLS/apksigner" && -x "$BUILD_TOOLS/zipalign" ]] \
  || die "Android build-tools 36.0.0 missing at $BUILD_TOOLS (run scripts/android-bootstrap.sh)"
command -v python3 >/dev/null 2>&1 || die "python3 is required for URL/assetlinks validation"

export JAVA_HOME="$JDK_DIR"
export ANDROID_HOME="$SDK_DIR"
export ANDROID_SDK_ROOT="$SDK_DIR"
export ANDROID_USER_HOME="$ANDROID_USER_HOME_DIR"
export GRADLE_USER_HOME="$GRADLE_USER_HOME_DIR"
export PATH="$JDK_DIR/bin:$BUILD_TOOLS:$SDK_DIR/platform-tools:$SDK_DIR/cmdline-tools/latest/bin:$PATH"

# --- version (from the client package) ---------------------------------------
VERSION="$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' "$CLIENT_DIR/package.json" | head -n1)"
[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] \
  || die "cannot derive a numeric x.y.z version from $CLIENT_DIR/package.json (got '$VERSION')"
IFS=. read -r V_MAJOR V_MINOR V_PATCH <<< "$VERSION"
VERSION_CODE=$((10#$V_MAJOR * 10000 + 10#$V_MINOR * 100 + 10#$V_PATCH))

# --- start URL -----------------------------------------------------------------
# Canonicalizes https://host[/] -> https://host/ and rejects paths, queries,
# fragments, userinfo, non-default ports, IP literals and localhost/.local.
canonical_origin() {
  python3 - "$1" <<'PY'
import ipaddress
import re
import sys
from urllib.parse import urlsplit

raw = sys.argv[1].strip()
if not raw:
    sys.exit("empty URL")
p = urlsplit(raw)
if p.scheme != "https":
    sys.exit("URL must use https://")
if p.username or p.password:
    sys.exit("URL must not contain userinfo")
if p.path not in ("", "/"):
    sys.exit("URL must point at the origin root (no path other than /)")
if p.query or p.fragment:
    sys.exit("URL must not contain a query or fragment")
if p.port not in (None, 443):
    sys.exit("URL must use the default HTTPS port")
host = (p.hostname or "").rstrip(".").lower()
if not host:
    sys.exit("URL has no hostname")
try:
    ipaddress.ip_address(host)
except ValueError:
    pass
else:
    sys.exit("URL must use a DNS name, not an IP address")
if host == "localhost" or host.endswith(".local") or host.endswith(".localhost"):
    sys.exit("URL must be the public HTTPS entry, not localhost/.local")
if not re.fullmatch(r"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+", host):
    sys.exit("URL hostname is not a valid fully-qualified DNS name")
print(f"https://{host}/")
PY
}

if [[ -n "$START_URL_INPUT" ]]; then
  START_URL="$(canonical_origin "$START_URL_INPUT")" || die "invalid --start-url/PLATFORM_TWA_START_URL: $START_URL_INPUT"
  log "start URL (explicit): $START_URL"
else
  command -v tailscale >/dev/null 2>&1 || die "tailscale not found; pass --start-url https://<node>.<tailnet>.ts.net/"
  TS_JSON="$(tailscale status --json 2>/dev/null)" || die "tailscale status failed; pass --start-url explicitly"
  DNS_NAME="$(printf '%s' "$TS_JSON" | python3 -c 'import json,sys; print(json.load(sys.stdin)["Self"]["DNSName"])')" \
    || die "cannot read Self.DNSName from tailscale status; pass --start-url explicitly"
  START_URL="$(canonical_origin "https://${DNS_NAME}")" || die "Tailscale Self.DNSName is not a usable HTTPS origin: $DNS_NAME"
  log "start URL (tailscale Self.DNSName): $START_URL"
fi

# The APK's start URL must equal platformd's configured pwa.origin. Check the
# existing config when present; placeholders (<node> etc.) mean "not yet set".
check_origin() { # context, origin
  local context="$1" origin="$2" normalized
  [[ -n "$origin" && "$origin" != *"<"* ]] || return 0
  normalized="$(canonical_origin "$origin" 2>/dev/null)" \
    || die "$context is not a canonical HTTPS origin: $origin (expected e.g. https://<node>.<tailnet>.ts.net)"
  [[ "$normalized" == "$START_URL" ]] \
    || die "$context is $normalized but the TWA start URL is $START_URL; make them match (fix the config or pass --start-url)"
  log "origin check OK: $context = $START_URL"
}

CONFIG_FILE="${PLATFORM_CONFIG:-$HOME/.config/platform/config.toml}"
if [[ -f "$CONFIG_FILE" ]]; then
  CONFIG_ORIGIN="$(awk '
    /^[[:space:]]*\[/ { in_pwa = ($0 ~ /^[[:space:]]*\[pwa\][[:space:]]*$/); next }
    in_pwa && /^[[:space:]]*origin[[:space:]]*=/ {
      line = $0
      sub(/^[^=]*=[[:space:]]*/, "", line)
      sub(/[[:space:]]*#.*$/, "", line)
      gsub(/^"|"$/, "", line)
      print line
      exit
    }' "$CONFIG_FILE")"
  check_origin "config pwa.origin ($CONFIG_FILE)" "$CONFIG_ORIGIN"
else
  log "note: no $CONFIG_FILE yet; future pwa.origin must be exactly $START_URL"
fi
if [[ -n "${PLATFORM_PWA_ORIGIN:-}" ]]; then
  check_origin "PLATFORM_PWA_ORIGIN" "$PLATFORM_PWA_ORIGIN"
fi

mkdir -p "$CACHE"

# --- signing prerequisites -----------------------------------------------------
if [[ "$BUILD_TYPE" == release ]]; then
  [[ -f "$KEYSTORE" && -f "$KEYSTORE_PROPS" ]] \
    || die "release signing material missing under $KEYSTORE_DIR; run scripts/android-init-signing.sh first"
  chmod 600 "$KEYSTORE" "$KEYSTORE_PROPS" 2>/dev/null || true
fi

# --- build ---------------------------------------------------------------------
TMP_DIR="$(mktemp -d "$CACHE/tmp-build.XXXXXX")"
ASSETLINKS_TMP=""
APK_TMP=""
SHA_TMP=""
cleanup() {
  rm -rf "$TMP_DIR"
  [[ -z "$ASSETLINKS_TMP" ]] || rm -f "$ASSETLINKS_TMP"
  [[ -z "$APK_TMP" ]] || rm -f "$APK_TMP"
  [[ -z "$SHA_TMP" ]] || rm -f "$SHA_TMP"
}
trap cleanup EXIT

if [[ "$BUILD_TYPE" == release ]]; then
  GRADLE_TASK=":app:assembleRelease"
  APK_SRC="$ANDROID_DIR/app/build/outputs/apk/release/app-release.apk"
  OUT_APK="$OUT_DIR/platform-${VERSION}-twa.apk"
else
  GRADLE_TASK=":app:assembleDebug"
  APK_SRC="$ANDROID_DIR/app/build/outputs/apk/debug/app-debug.apk"
  OUT_APK="$OUT_DIR/platform-${VERSION}-twa-debug.apk"
fi

log "building $BUILD_TYPE ($PACKAGE_NAME $VERSION, versionCode $VERSION_CODE)"
(
  cd "$ANDROID_DIR"
  "$GRADLE_BIN" --no-daemon --console=plain --stacktrace \
    -PtwaStartUrl="$START_URL" \
    -PappVersionName="$VERSION" \
    -PappVersionCode="$VERSION_CODE" \
    "$GRADLE_TASK"
)
[[ -f "$APK_SRC" ]] || die "Gradle finished without producing $APK_SRC"

# --- verify signature + manifest ----------------------------------------------
VERIFY_LOG="$TMP_DIR/apksigner.txt"
LC_ALL=C "$BUILD_TOOLS/apksigner" verify --verbose --print-certs "$APK_SRC" > "$VERIFY_LOG" 2>&1 \
  || { cat "$VERIFY_LOG" >&2; die "apksigner verify failed"; }
grep -q '^Verifies$' "$VERIFY_LOG" || { cat "$VERIFY_LOG" >&2; die "apksigner did not report Verifies"; }
grep -q '^Verified using v2 scheme (APK Signature Scheme v2): true$' "$VERIFY_LOG" || die "APK is not v2-signed"
if [[ "$BUILD_TYPE" == release ]]; then
  grep -q '^Verified using v3 scheme (APK Signature Scheme v3): true$' "$VERIFY_LOG" || die "release APK is not v3-signed"
fi

FP_HEX="$(sed -n 's/^Signer #1 certificate SHA-256 digest: //p' "$VERIFY_LOG" | head -n1 | tr 'a-f' 'A-F')"
[[ "$FP_HEX" =~ ^[0-9A-F]{64}$ ]] || { cat "$VERIFY_LOG" >&2; die "cannot read the signer SHA-256 from apksigner output"; }
FP_COLON="$(printf '%s' "$FP_HEX" | sed 's/../&:/g; s/:$//')"
[[ "$(sed -n 's/^Number of signers: //p' "$VERIFY_LOG" | head -n1)" == "1" ]] || die "expected exactly one signer in the APK"

LC_ALL=C "$BUILD_TOOLS/zipalign" -c 4 "$APK_SRC" || die "zipalign check failed"

BADGING="$TMP_DIR/badging.txt"
LC_ALL=C "$BUILD_TOOLS/aapt2" dump badging "$APK_SRC" > "$BADGING" 2>&1
grep -q "^package: name='$PACKAGE_NAME' versionCode='$VERSION_CODE' versionName='$VERSION'" "$BADGING" \
  || { grep '^package:' "$BADGING" >&2; die "unexpected package/version in APK"; }
grep -qE "^(minSdkVersion|sdkVersion):'24'$" "$BADGING" || { grep -E '^(minSdkVersion|sdkVersion)' "$BADGING" >&2; die "unexpected minSdkVersion"; }
grep -q "^targetSdkVersion:'36'$" "$BADGING" || { grep '^targetSdkVersion' "$BADGING" >&2; die "unexpected targetSdkVersion"; }
grep -q "^launchable-activity: name='$LAUNCHER_ACTIVITY'" "$BADGING" \
  || { grep '^launchable-activity' "$BADGING" >&2; die "launcher activity is not the AndroidX Browser Helper TWA launcher"; }
grep -q "^application-label:'$APP_LABEL'$" "$BADGING" || { grep '^application-label:' "$BADGING" >&2; die "unexpected application label"; }
grep -q "^application-icon-[0-9]*:'" "$BADGING" || die "APK has no application icons"

# The baked-in TWA start URL must be the origin we built for.
MANIFEST_XML="$TMP_DIR/axmltree.txt"
LC_ALL=C "$BUILD_TOOLS/aapt2" dump xmltree --file AndroidManifest.xml "$APK_SRC" > "$MANIFEST_XML" 2>&1
grep -Fq "Raw: \"$START_URL\"" "$MANIFEST_XML" \
  || die "AndroidManifest.xml does not contain the expected TWA start URL $START_URL"
awk '
  /com.google.androidbrowserhelper.trusted.LauncherActivity/ { seen = 1; next }
  seen && /android:exported\(0x01010010\)/ { exported = ($0 ~ /=true/); exit }
  END { exit(exported ? 0 : 1) }
' "$MANIFEST_XML" || die "LauncherActivity is not exported=true in the merged manifest (Android 12+ requirement)"

# --- certificate consistency ---------------------------------------------------
APK_CERT_SHA256="$("$BUILD_TOOLS/apksigner" verify --print-certs "$APK_SRC" 2>/dev/null | sed -n 's/^Signer #1 certificate SHA-256 digest: //p' | head -n1)"
[[ "$APK_CERT_SHA256" == "$(printf '%s' "$FP_HEX" | tr 'A-F' 'a-f')" ]] || die "APK signer digest changed between checks"

if [[ "$BUILD_TYPE" == release ]]; then
  KS_PASS="$(sed -n 's/^storePassword=//p' "$KEYSTORE_PROPS" | head -n1)"
  KS_ALIAS="$(sed -n 's/^keyAlias=//p' "$KEYSTORE_PROPS" | head -n1)"
  [[ -n "$KS_PASS" && -n "$KS_ALIAS" ]] || die "incomplete keystore.properties (storePassword/keyAlias)"
  KS_FP_HEX="$(
    LC_ALL=C PLATFORM_ANDROID_SIGNING_PASSWORD="$KS_PASS" "$JDK_DIR/bin/keytool" -list -v \
      -keystore "$KEYSTORE" -alias "$KS_ALIAS" \
      -storepass:env PLATFORM_ANDROID_SIGNING_PASSWORD 2>/dev/null |
      awk -F': ' '/SHA256:/{print $2; exit}' | tr -d ':' | tr 'a-f' 'A-F'
  )"
  unset KS_PASS
  [[ "$KS_FP_HEX" == "$FP_HEX" ]] \
    || die "APK signer ($FP_COLON) does not match the release keystore certificate; wrong key?"
  log "signature OK: APK signer == android/keystore certificate"
fi

# --- assetlinks.json -----------------------------------------------------------
make_expected_assetlinks() {
  cat <<EOF
[
  {
    "relation": ["delegate_permission/common.handle_all_urls"],
    "target": {
      "namespace": "android_app",
      "package_name": "$PACKAGE_NAME",
      "sha256_cert_fingerprints": [
        "$FP_COLON"
      ]
    }
  }
]
EOF
}

validate_assetlinks() { # file
  python3 - "$1" "$FP_COLON" <<'PY'
import json
import sys

path, fingerprint = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as fh:
    data = json.load(fh)
assert isinstance(data, list) and len(data) == 1, "assetlinks must be a one-statement JSON array"
statement = data[0]
assert statement.get("relation") == ["delegate_permission/common.handle_all_urls"], "unexpected relation"
target = statement.get("target", {})
assert target.get("namespace") == "android_app", "unexpected target namespace"
assert target.get("package_name") == "com.platform.pwa", "unexpected package_name"
fps = target.get("sha256_cert_fingerprints")
assert isinstance(fps, list) and fingerprint in fps, "sha256_cert_fingerprints does not contain the APK signer"
PY
}

if [[ "$BUILD_TYPE" == release ]]; then
  make_expected_assetlinks > "$TMP_DIR/expected-assetlinks.json"
  WEB_REBUILD=0

  if [[ "$UPDATE_ASSETLINKS" -eq 1 ]]; then
    # Explicit resync: rewrite if needed and always refresh client/dist below.
    if ! cmp -s "$TMP_DIR/expected-assetlinks.json" "$ASSETLINKS"; then
      mkdir -p "$(dirname "$ASSETLINKS")"
      ASSETLINKS_TMP="$ASSETLINKS.tmp.$$"
      cp "$TMP_DIR/expected-assetlinks.json" "$ASSETLINKS_TMP"
      chmod 644 "$ASSETLINKS_TMP"
      mv -f "$ASSETLINKS_TMP" "$ASSETLINKS"
      ASSETLINKS_TMP=""
      log "updated $ASSETLINKS from the APK signing certificate"
    fi
    WEB_REBUILD=1
  elif ! cmp -s "$TMP_DIR/expected-assetlinks.json" "$ASSETLINKS"; then
    die "$ASSETLINKS is missing or does not match the APK signer certificate ($FP_COLON).
  Re-run with --update-assetlinks to rewrite it and refresh client/dist."
  fi
  validate_assetlinks "$ASSETLINKS" || die "assetlinks.json failed structural validation"

  if [[ -f "$DIST_ASSETLINKS" ]] && ! cmp -s "$ASSETLINKS" "$DIST_ASSETLINKS"; then
    if [[ "$UPDATE_ASSETLINKS" -eq 1 ]]; then
      WEB_REBUILD=1
    else
      die "$DIST_ASSETLINKS is stale (run: cd client && pnpm build), or pass --update-assetlinks"
    fi
  fi

  if [[ "$WEB_REBUILD" -eq 1 ]]; then
    if [[ "$SKIP_WEB_BUILD" -eq 1 ]]; then
      log "warning: --skip-web-build set; run (cd client && pnpm build) before packaging the web release"
    elif command -v pnpm >/dev/null 2>&1; then
      log "refreshing client/dist with pnpm build"
      (cd "$CLIENT_DIR" && pnpm build)
    else
      log "warning: pnpm not found; run (cd client && pnpm build) before packaging the web release"
    fi
  fi

  if [[ -f "$DIST_ASSETLINKS" ]] && ! cmp -s "$ASSETLINKS" "$DIST_ASSETLINKS"; then
    die "$DIST_ASSETLINKS still differs from client/public/.well-known/assetlinks.json; run pnpm build"
  fi
  log "assetlinks OK: package=$PACKAGE_NAME fingerprint=$FP_COLON"
else
  log "debug build: skipping assetlinks check (debug signer is not the release signer; TWA will not verify)"
fi

# --- publish the APK -----------------------------------------------------------
mkdir -p "$OUT_DIR"
APK_TMP="$OUT_APK.tmp.$$"
cp "$APK_SRC" "$APK_TMP"
chmod 644 "$APK_TMP"
mv -f "$APK_TMP" "$OUT_APK"
APK_TMP=""

APK_SHA256="$(sha256sum "$OUT_APK" | awk '{print $1}')"
SHA_TMP="$OUT_APK.sha256.tmp.$$"
printf '%s  %s\n' "$APK_SHA256" "$(basename "$OUT_APK")" > "$SHA_TMP"
chmod 644 "$SHA_TMP"
mv -f "$SHA_TMP" "$OUT_APK.sha256"
SHA_TMP=""

APK_SIZE="$(stat -c '%s' "$OUT_APK")"
log "verification summary:"
grep -E '^Verifies$|^Verified using (v1|v2|v3) scheme|^Number of signers' "$VERIFY_LOG" | sed 's/^/  apksigner: /'
printf '  aapt2:     package=%s versionCode=%s versionName=%s minSdk=%s targetSdk=%s\n' \
  "$PACKAGE_NAME" "$VERSION_CODE" "$VERSION" "24" "36"
printf '  launcher:  %s (%s)\n' "$LAUNCHER_ACTIVITY" "$APP_LABEL"
printf '  start URL: %s\n' "$START_URL"
printf '  signer:    %s\n' "$FP_COLON"
if [[ "$BUILD_TYPE" == release ]]; then
  printf '  assetlinks: %s\n' "$ASSETLINKS"
else
  printf '  assetlinks: (skipped for debug build)\n'
fi
log "APK: $OUT_APK ($APK_SIZE bytes)"
log "SHA-256: $APK_SHA256"
log "done"
