#!/usr/bin/env bash
# Publish the Android native update manifest (web/update.json) for a platform
# release set. This tooling only prepares static files and the release VERSION
# manifest: it never installs, restarts or reloads a service and never
# publishes to GitHub.
#
# Usage: scripts/publish-android-update.sh --release DIR --apk FILE [options]
#
# - Reads package/versionName/versionCode from the APK with aapt2 (build-tools
#   36.0.0 under <SDK>/build-tools; SDK defaults to .cache/android/sdk).
# - serverVersion comes from <release>/VERSION (`version=...`), not the APK.
# - Without --apk-url the APK is copied to <release>/web/android/<basename>
#   and apkUrl is the relative path `android/<basename>`.
# - With --apk-url the absolute https URL is recorded and no APK is copied.
# - Writes web/update.json atomically (0644), then atomically updates VERSION
#   with sorted SHA-256 entries for web/update.json and (relative mode)
#   web/android/<basename>. Other VERSION entries are preserved; bin/ is never
#   modified. Existing generated APKs are never overwritten with different
#   bytes.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
CALLER_PWD="$(pwd)"

CACHE="${PLATFORM_ANDROID_CACHE:-$ROOT/.cache/android}"
SDK_DIR="${PLATFORM_ANDROID_SDK:-$CACHE/sdk}"
BUILD_TOOLS="$SDK_DIR/build-tools/36.0.0"
AAPT2="$BUILD_TOOLS/aapt2"
PACKAGE_NAME="com.platform.pwa.shell"
# The PWA's strict update-manifest parser accepts only numeric semver-like
# version strings, up to 64 characters: 0.2.0, 0.2.0-rc.1, 1.0.0+build.5, ...
UPDATE_VERSION_PATTERN='^[0-9]+(\.[0-9]+)*([-+][0-9A-Za-z][0-9A-Za-z.-]*)*$'

RELEASE_ARG=""
APK_ARG=""
APK_URL_ARG=""
MIN_CODE_ARG=""
MANDATORY=0
NOTES=""
NOTES_SET=0

usage() {
  cat <<'EOF'
usage: publish-android-update.sh --release DIR --apk FILE [options]

Write <release>/web/update.json (schema 1) for the Android native shell.

required:
  --release DIR           release set containing web/ and VERSION
  --apk FILE              native APK (package com.platform.pwa.shell)

options:
  --apk-url URL           absolute https:// URL to put in the manifest instead
                          of copying the APK (for example a GitHub Release asset
                          URL); the path must end in .apk and no userinfo is
                          allowed
  --min-version-code N    minimum supported versionCode (default: the APK's
                          versionCode); must not exceed the APK versionCode
  --mandatory             mark this update as mandatory (default: false)
  --notes TEXT            optional release notes stored in the manifest
  -h, --help              show this help

Without --apk-url, the APK is copied to <release>/web/android/<basename> and
apkUrl is the relative path android/<basename>. An existing file at that path
is kept only when its SHA-256 matches; different bytes are refused so URLs and
old APKs are not silently replaced.

The manifest must also pass the client's strict parser: the release VERSION and
APK versionName must be numeric semver-like (0.2.0, 0.2.0-rc.1; <=64 chars),
the APK versionCode must be positive, apkUrl's path must end in .apk, and
--notes is limited to 4096 UTF-16 code units.

This script never starts, restarts or reloads platformd, never installs a
release and never uploads the APK or manifest to GitHub. It does update
<release>/VERSION for web/update.json and (relative mode) web/android/<basename>
so scripts/install-release.sh can verify the release; entries for other files
are preserved and bin/ is never modified.
EOF
}

die() {
  echo "publish-android-update: $*" >&2
  exit 1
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
    --release)
      need_value "$@"
      RELEASE_ARG="$2"
      shift 2
      ;;
    --release=*)
      RELEASE_ARG="${1#*=}"
      [[ -n "$RELEASE_ARG" ]] || die "--release requires a non-empty value"
      shift
      ;;
    --apk)
      need_value "$@"
      APK_ARG="$2"
      shift 2
      ;;
    --apk=*)
      APK_ARG="${1#*=}"
      [[ -n "$APK_ARG" ]] || die "--apk requires a non-empty value"
      shift
      ;;
    --apk-url)
      need_value "$@"
      APK_URL_ARG="$2"
      shift 2
      ;;
    --apk-url=*)
      APK_URL_ARG="${1#*=}"
      [[ -n "$APK_URL_ARG" ]] || die "--apk-url requires a non-empty value"
      shift
      ;;
    --min-version-code)
      need_value "$@"
      MIN_CODE_ARG="$2"
      shift 2
      ;;
    --min-version-code=*)
      MIN_CODE_ARG="${1#*=}"
      [[ -n "$MIN_CODE_ARG" ]] || die "--min-version-code requires a non-empty value"
      shift
      ;;
    --mandatory)
      MANDATORY=1
      shift
      ;;
    --notes)
      need_value "$@"
      NOTES="$2"
      NOTES_SET=1
      shift 2
      ;;
    --notes=*)
      NOTES="${1#*=}"
      [[ -n "$NOTES" ]] || die "--notes requires a non-empty value"
      NOTES_SET=1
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

[[ -n "$RELEASE_ARG" ]] || die "missing --release DIR (try --help)"
[[ -n "$APK_ARG" ]] || die "missing --apk FILE (try --help)"

RELEASE_DIR="$(abs_from_caller "$RELEASE_ARG")"
RELEASE_DIR="${RELEASE_DIR%/}"
APK="$(abs_from_caller "$APK_ARG")"
WEB_DIR="$RELEASE_DIR/web"
MANIFEST="$WEB_DIR/update.json"

[[ -n "$RELEASE_DIR" && "$RELEASE_DIR" != "/" ]] || die "refusing to use '$RELEASE_ARG' as the release directory"
[[ -d "$RELEASE_DIR" ]] || die "release directory not found: $RELEASE_DIR"
[[ -w "$RELEASE_DIR" ]] || die "release directory is not writable: $RELEASE_DIR"
[[ -f "$APK" && -r "$APK" ]] || die "APK is missing or not readable: $APK"
[[ -d "$WEB_DIR" ]] || die "release has no web/ directory: $RELEASE_DIR"
[[ -w "$WEB_DIR" ]] || die "release web/ directory is not writable: $WEB_DIR"
[[ -f "$RELEASE_DIR/VERSION" ]] || die "release has no VERSION file: $RELEASE_DIR"
[[ -w "$RELEASE_DIR/VERSION" ]] || die "release VERSION is not writable: $RELEASE_DIR/VERSION"
[[ -x "$AAPT2" ]] || die "aapt2 not found at $AAPT2 (set PLATFORM_ANDROID_SDK or run scripts/android-bootstrap.sh)"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum not found"
command -v python3 >/dev/null 2>&1 || die "python3 is required"
command -v mktemp >/dev/null 2>&1 || die "mktemp not found"
command -v cp >/dev/null 2>&1 || die "cp not found"
command -v mv >/dev/null 2>&1 || die "mv not found"

# ---- release version (serverVersion) -----------------------------------------
VERSION_COUNT="$(grep -c '^version=' "$RELEASE_DIR/VERSION" || true)"
[[ "$VERSION_COUNT" == "1" ]] || die "VERSION must contain exactly one version= line"
SERVER_VERSION="$(sed -n 's/^version=//p' "$RELEASE_DIR/VERSION")"
if [[ ${#SERVER_VERSION} -gt 64 || ! "$SERVER_VERSION" =~ $UPDATE_VERSION_PATTERN ]]; then
  die "VERSION version '$SERVER_VERSION' cannot be represented in the client update manifest (use numeric semver-like versions such as 0.2.0 or 0.2.0-rc.1, max 64 chars)"
fi

if (( NOTES_SET )); then
  if ! python3 - "$NOTES" <<'PY'
import sys

notes = sys.argv[1]
if len(notes.encode("utf-16-le")) // 2 > 4096:
    raise SystemExit("notes exceed 4096 UTF-16 code units")
PY
  then
    die "--notes is too long (client limit: 4096 UTF-16 code units)"
  fi
fi

# ---- APK metadata (aapt2 badging) and SHA-256 --------------------------------
SHA256="$(sha256sum -- "$APK" | awk '{print $1}')"
[[ "$SHA256" =~ ^[0-9a-f]{64}$ ]] || die "could not compute SHA-256 for $APK"

if ! BADGING="$("$AAPT2" dump badging "$APK" 2>/dev/null)"; then
  die "aapt2 could not read APK: $APK"
fi
PACKAGE_COUNT="$(printf '%s\n' "$BADGING" | grep -c '^package: ' || true)"
[[ "$PACKAGE_COUNT" == "1" ]] || die "aapt2 output does not contain exactly one package line for $APK"
PACKAGE_LINE="$(printf '%s\n' "$BADGING" | grep '^package: ')"

PACKAGE="$(printf '%s\n' "$PACKAGE_LINE" | sed -n "s/^package: name='\([^']*\)'.*/\1/p")"
VERSION_CODE="$(printf '%s\n' "$PACKAGE_LINE" | sed -n "s/^.* versionCode='\([^']*\)'.*$/\1/p")"
VERSION_NAME="$(printf '%s\n' "$PACKAGE_LINE" | sed -n "s/^.* versionName='\([^']*\)'.*$/\1/p")"

[[ -n "$PACKAGE" ]] || die "could not read package name from APK"
[[ "$PACKAGE" == "$PACKAGE_NAME" ]] || die "APK package is '$PACKAGE'; expected '$PACKAGE_NAME'"
[[ -n "$VERSION_NAME" ]] || die "could not read versionName from APK"
if [[ ${#VERSION_NAME} -gt 64 || ! "$VERSION_NAME" =~ $UPDATE_VERSION_PATTERN ]]; then
  die "APK versionName '$VERSION_NAME' cannot be represented in the client update manifest (use numeric semver-like versions such as 0.2.0, max 64 chars)"
fi
[[ "$VERSION_CODE" =~ ^[0-9]{1,10}$ ]] || die "could not read a numeric versionCode from APK (got '$VERSION_CODE')"
VERSION_CODE_INT=$((10#$VERSION_CODE))
(( VERSION_CODE_INT > 0 )) || die "APK versionCode must be positive (got $VERSION_CODE_INT)"

if [[ -n "$MIN_CODE_ARG" ]]; then
  [[ "$MIN_CODE_ARG" =~ ^[0-9]{1,10}$ ]] ||
    die "--min-version-code must be a non-negative integer: $MIN_CODE_ARG"
  MIN_CODE_INT=$((10#$MIN_CODE_ARG))
else
  MIN_CODE_INT=$VERSION_CODE_INT
fi
(( VERSION_CODE_INT >= MIN_CODE_INT )) ||
  die "APK versionCode $VERSION_CODE_INT is lower than --min-version-code $MIN_CODE_INT"

# ---- apkUrl: absolute https URL or release-relative copy ---------------------
APK_BASENAME="$(basename -- "$APK")"
if [[ -n "$APK_URL_ARG" ]]; then
  if ! python3 - "$APK_URL_ARG" <<'PY'
import sys
from urllib.parse import urlsplit

raw = sys.argv[1]
if len(raw) > 4096:
    raise SystemExit("--apk-url is longer than 4096 characters")
if any(ch.isspace() or ord(ch) < 0x20 or ord(ch) == 0x7f for ch in raw):
    raise SystemExit("--apk-url must not contain whitespace or control characters")
if "\\" in raw:
    raise SystemExit("--apk-url must not contain a backslash")
if not raw.lower().startswith("https://"):
    raise SystemExit("--apk-url must be an absolute https:// URL")
try:
    parsed = urlsplit(raw)
except ValueError as exc:
    raise SystemExit("--apk-url is not a valid URL: %s" % exc)
if parsed.scheme.lower() != "https" or not parsed.netloc or not parsed.hostname:
    raise SystemExit("--apk-url must include a host")
if parsed.username is not None or parsed.password is not None:
    raise SystemExit("--apk-url must not contain userinfo (user:pass@)")
try:
    parsed.port
except ValueError as exc:
    raise SystemExit("--apk-url has an invalid port: %s" % exc)
if not parsed.path.lower().endswith(".apk"):
    raise SystemExit("--apk-url path must end in .apk")
PY
  then
    die "invalid --apk-url (must be an absolute https:// URL without userinfo whose path ends in .apk)"
  fi
  APK_URL="$APK_URL_ARG"
else
  [[ "$APK_BASENAME" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] ||
    die "APK basename '$APK_BASENAME' cannot be used in a relative apkUrl; rename it or pass --apk-url"
  [[ "${APK_BASENAME,,}" == *.apk ]] ||
    die "APK basename '$APK_BASENAME' must end in .apk for a relative apkUrl; rename it or pass --apk-url"
  APK_URL="android/$APK_BASENAME"
fi

# ---- staging cleanup ---------------------------------------------------------
APK_TMP=""
MANIFEST_TMP=""
VERSION_TMP=""
REL_APK_PATH=""
cleanup() {
  local rc=$?
  if [[ -n "$APK_TMP" && -e "$APK_TMP" ]]; then
    rm -f -- "$APK_TMP" || true
  fi
  if [[ -n "$MANIFEST_TMP" && -e "$MANIFEST_TMP" ]]; then
    rm -f -- "$MANIFEST_TMP" || true
  fi
  if [[ -n "$VERSION_TMP" && -e "$VERSION_TMP" ]]; then
    rm -f -- "$VERSION_TMP" || true
  fi
  return "$rc"
}
trap cleanup EXIT

# Rebuild VERSION with generated entries for web/update.json and, in relative
# mode, the copied APK. Existing non-entry lines and entries for other files are
# preserved; the entry block is sorted by path (LC_ALL=C), matching
# build-release.sh. The caller swaps the result into place atomically.
generate_version_manifest() {
  local source="$1" dest="$2" manifest_sha="$3" apk_sha="$4" rel_apk_path="$5"
  {
    sed -n '/^[0-9a-f]\{64\}  /!p' "$source"
    {
      sed -n '/^[0-9a-f]\{64\}  /p' "$source" | awk -v manifest_path="web/update.json" -v apk_path="$rel_apk_path" '
        {
          path = substr($0, 67)
          if (path == manifest_path || (apk_path != "" && path == apk_path)) next
          print
        }
      '
      printf '%s  %s\n' "$manifest_sha" "web/update.json"
      if [[ -n "$rel_apk_path" ]]; then
        printf '%s  %s\n' "$apk_sha" "$rel_apk_path"
      fi
    } | LC_ALL=C sort -k 2
  } > "$dest"
}

# ---- relative APK: copy before the manifest so it never points at a missing file
APK_DEST=""
APK_ACTION="not copied (absolute --apk-url)"
if [[ -z "$APK_URL_ARG" ]]; then
  ANDROID_DIR="$WEB_DIR/android"
  APK_DEST="$ANDROID_DIR/$APK_BASENAME"
  REL_APK_PATH="web/android/$APK_BASENAME"
  [[ ! -e "$ANDROID_DIR" || -d "$ANDROID_DIR" ]] || die "release web/android exists and is not a directory: $ANDROID_DIR"
  mkdir -p -- "$ANDROID_DIR" || die "cannot create $ANDROID_DIR"
  if [[ -e "$APK_DEST" || -L "$APK_DEST" ]]; then
    [[ -f "$APK_DEST" && ! -L "$APK_DEST" ]] || die "refusing to replace non-regular file: $APK_DEST"
    EXISTING_SHA="$(sha256sum -- "$APK_DEST" | awk '{print $1}')"
    if [[ "$EXISTING_SHA" != "$SHA256" ]]; then
      die "refusing to overwrite $APK_DEST with different content (use a versioned APK filename or --apk-url)"
    fi
    APK_ACTION="already present (identical SHA-256)"
  else
    APK_TMP="$(mktemp "$ANDROID_DIR/.${APK_BASENAME}.tmp.XXXXXX")"
    cp -- "$APK" "$APK_TMP"
    chmod 0644 "$APK_TMP"
    mv -f -- "$APK_TMP" "$APK_DEST"
    APK_TMP=""
    APK_ACTION="copied"
  fi
fi

# ---- manifest: validate the destination, then atomic replace ------------------
[[ ! -e "$MANIFEST" || -f "$MANIFEST" ]] || die "refusing to replace non-regular file: $MANIFEST"
MANIFEST_TMP="$(mktemp "$WEB_DIR/.update.json.tmp.XXXXXX")"
python3 - "$MANIFEST_TMP" "$SERVER_VERSION" "$PACKAGE" "$VERSION_NAME" "$VERSION_CODE_INT" \
  "$MIN_CODE_INT" "$MANDATORY" "$APK_URL" "$SHA256" "$NOTES_SET" "$NOTES" <<'PY'
import json
import sys

(
    path,
    server_version,
    package,
    latest_version_name,
    latest_version_code,
    min_supported_version_code,
    mandatory,
    apk_url,
    sha256,
    notes_set,
    notes,
) = sys.argv[1:12]

android = {
    "package": package,
    "latestVersionName": latest_version_name,
    "latestVersionCode": int(latest_version_code),
    "minSupportedVersionCode": int(min_supported_version_code),
    "mandatory": mandatory == "1",
    "apkUrl": apk_url,
    "sha256": sha256,
}
if notes_set == "1":
    android["notes"] = notes

manifest = {
    "schema": 1,
    "serverVersion": server_version,
    "androidNative": android,
}
with open(path, "w", encoding="utf-8") as fh:
    json.dump(manifest, fh, ensure_ascii=False, indent=2)
    fh.write("\n")
PY
chmod 0644 "$MANIFEST_TMP"

# ---- VERSION manifest: stage it before touching the live files ----------------
MANIFEST_SHA="$(sha256sum -- "$MANIFEST_TMP" | awk '{print $1}')"
[[ "$MANIFEST_SHA" =~ ^[0-9a-f]{64}$ ]] || die "could not compute SHA-256 for staged $MANIFEST_TMP"
VERSION_TMP="$(mktemp "$RELEASE_DIR/.VERSION.tmp.XXXXXX")"
generate_version_manifest "$RELEASE_DIR/VERSION" "$VERSION_TMP" "$MANIFEST_SHA" "$SHA256" "$REL_APK_PATH"
chmod 0644 "$VERSION_TMP"

# Both generated files are staged and valid; publish the manifest first so the
# new VERSION never references an update.json that is not present yet.
mv -f -- "$MANIFEST_TMP" "$MANIFEST"
MANIFEST_TMP=""
mv -f -- "$VERSION_TMP" "$RELEASE_DIR/VERSION"
VERSION_TMP=""

# ---- summary -----------------------------------------------------------------
if (( MANDATORY )); then MANDATORY_TEXT="true"; else MANDATORY_TEXT="false"; fi
echo
echo "published Android native update manifest"
echo "  release        : $RELEASE_DIR"
echo "  serverVersion  : $SERVER_VERSION"
echo "  package        : $PACKAGE"
echo "  latestVersion  : $VERSION_NAME (versionCode $VERSION_CODE_INT)"
echo "  minSupported   : $MIN_CODE_INT"
echo "  mandatory      : $MANDATORY_TEXT"
echo "  apkUrl         : $APK_URL"
echo "  sha256         : $SHA256"
echo "  manifest       : $MANIFEST"
echo "  apk            : ${APK_DEST:-$APK} ($APK_ACTION)"
if (( NOTES_SET )); then
  echo "  notes          : $NOTES"
fi
if [[ -n "$REL_APK_PATH" ]]; then
  echo "  VERSION        : updated (web/update.json, $REL_APK_PATH)"
else
  echo "  VERSION        : updated (web/update.json)"
fi
echo "  bin/           : not modified"
