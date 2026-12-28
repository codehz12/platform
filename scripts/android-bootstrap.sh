#!/usr/bin/env bash
# Download and unpack the Android build toolchain into the repository's
# git-ignored cache (.cache/android) so nothing is installed into $HOME or
# /usr/local and no sudo is needed.
#
#   JDK          Temurin 17.0.21.1+2 (Tsinghua Adoptium mirror)
#   cmdline-tools 12.0 (build 11076708, Google)
#   Gradle       8.11.1 (Tencent mirror)
#   SDK packages platform-tools, platforms;android-36, build-tools;36.0.0
#
# Usage: scripts/android-bootstrap.sh
# Idempotent: existing components are skipped. The download URLs can be
# overridden with PLATFORM_JDK_URL, PLATFORM_CMDLINE_TOOLS_URL and
# PLATFORM_GRADLE_URL; SHA-256 checks are still enforced.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CACHE="${PLATFORM_ANDROID_CACHE:-$ROOT/.cache/android}"
DOWNLOADS="$CACHE/downloads"
JDK_DIR="$CACHE/jdk"
GRADLE_DIR="$CACHE/gradle-8.11.1"
SDK="${ANDROID_HOME:-$CACHE/sdk}"
ANDROID_USER_HOME_DIR="$CACHE/android-user-home"

JDK_URL="${PLATFORM_JDK_URL:-https://mirrors.tuna.tsinghua.edu.cn/Adoptium/17/jdk/x64/linux/OpenJDK17U-jdk_x64_linux_hotspot_17.0.21.1_2.tar.gz}"
JDK_SHA256="0b0ac5eab6db6abaec68c9913bcddb31321e5da411c45073d520d9c125e6f7b4"
CMDLINE_URL="${PLATFORM_CMDLINE_TOOLS_URL:-https://dl.google.com/android/repository/commandlinetools-linux-11076708_latest.zip}"
CMDLINE_SHA256="2d2d50857e4eb553af5a6dc3ad507a17adf43d115264b1afc116f95c92e5e258"
GRADLE_URL="${PLATFORM_GRADLE_URL:-https://mirrors.cloud.tencent.com/gradle/gradle-8.11.1-bin.zip}"
GRADLE_SHA256="f397b287023acdba1e9f6fc5ea72d22dd63669d59ed4a289a29b1a76eee151c6"

log() { printf '[android-bootstrap] %s\n' "$*"; }
die() { printf '[android-bootstrap] error: %s\n' "$*" >&2; exit 1; }

for tool in curl unzip tar sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || die "required host tool '$tool' is missing"
done

mkdir -p "$DOWNLOADS" "$CACHE" "$ANDROID_USER_HOME_DIR"
export ANDROID_USER_HOME="$ANDROID_USER_HOME_DIR"
export JAVA_HOME="$JDK_DIR"
export GRADLE_USER_HOME="$CACHE/gradle"

sha256_of() { sha256sum "$1" | awk '{print $1}'; }

download() { # url destination expected-sha256 label
  local url="$1" dest="$2" expected="$3" label="$4"
  if [[ -f "$dest" && "$(sha256_of "$dest")" == "$expected" ]]; then
    log "$label already downloaded"
    return
  fi
  log "downloading $label -> $dest"
  curl -fL --retry 3 --connect-timeout 20 -o "$dest.part" "$url"
  local actual
  actual="$(sha256_of "$dest.part")"
  if [[ "$actual" != "$expected" ]]; then
    rm -f "$dest.part"
    die "$label checksum mismatch: expected $expected, got $actual"
  fi
  mv -f "$dest.part" "$dest"
}

# --- JDK ---------------------------------------------------------------------
if [[ -x "$JDK_DIR/bin/java" ]]; then
  log "JDK already unpacked at $JDK_DIR"
else
  download "$JDK_URL" "$DOWNLOADS/jdk17.tar.gz" "$JDK_SHA256" "Temurin JDK 17.0.21.1+2"
  rm -rf "$CACHE/jdk.extract"
  mkdir -p "$CACHE/jdk.extract"
  tar -xzf "$DOWNLOADS/jdk17.tar.gz" -C "$CACHE/jdk.extract"
  extracted="$(find "$CACHE/jdk.extract" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
  [[ -n "$extracted" && -x "$extracted/bin/java" ]] || die "unexpected JDK archive layout"
  rm -rf "$JDK_DIR"
  mv "$extracted" "$JDK_DIR"
  rm -rf "$CACHE/jdk.extract"
  log "unpacked JDK to $JDK_DIR"
fi

# --- cmdline-tools -----------------------------------------------------------
if [[ -x "$SDK/cmdline-tools/latest/bin/sdkmanager" ]]; then
  log "Android cmdline-tools already unpacked under $SDK/cmdline-tools/latest"
else
  download "$CMDLINE_URL" "$DOWNLOADS/cmdline-tools.zip" "$CMDLINE_SHA256" "Android cmdline-tools 12.0"
  rm -rf "$CACHE/cmdline-tools.extract"
  mkdir -p "$CACHE/cmdline-tools.extract"
  unzip -q "$DOWNLOADS/cmdline-tools.zip" -d "$CACHE/cmdline-tools.extract"
  [[ -d "$CACHE/cmdline-tools.extract/cmdline-tools" ]] || die "unexpected cmdline-tools archive layout"
  mkdir -p "$SDK/cmdline-tools"
  rm -rf "$SDK/cmdline-tools/latest"
  mv "$CACHE/cmdline-tools.extract/cmdline-tools" "$SDK/cmdline-tools/latest"
  rm -rf "$CACHE/cmdline-tools.extract"
  log "unpacked cmdline-tools to $SDK/cmdline-tools/latest"
fi

# --- Gradle ------------------------------------------------------------------
if [[ -x "$GRADLE_DIR/bin/gradle" ]]; then
  log "Gradle 8.11.1 already unpacked at $GRADLE_DIR"
else
  download "$GRADLE_URL" "$DOWNLOADS/gradle-8.11.1-bin.zip" "$GRADLE_SHA256" "Gradle 8.11.1"
  rm -rf "$CACHE/gradle.extract"
  mkdir -p "$CACHE/gradle.extract"
  unzip -q "$DOWNLOADS/gradle-8.11.1-bin.zip" -d "$CACHE/gradle.extract"
  rm -rf "$GRADLE_DIR"
  mv "$CACHE/gradle.extract/gradle-8.11.1" "$GRADLE_DIR"
  rm -rf "$CACHE/gradle.extract"
  log "unpacked Gradle to $GRADLE_DIR"
fi

# --- Android SDK packages ----------------------------------------------------
# The repository path contains a space ("new project"), and the sdkmanager
# wrapper script eval-splits -Dcom.android.sdklib.toolsdir=$APP_HOME, so it
# cannot work from this checkout. Invoke the SDK manager's Java entry point
# directly with properly quoted arguments instead.
sdk_manager() {
  local app_home="$SDK/cmdline-tools/latest"
  "$JDK_DIR/bin/java" \
    "-Dcom.android.sdklib.toolsdir=$app_home" \
    -classpath "$app_home/lib/sdkmanager-classpath.jar" \
    com.android.sdklib.tool.sdkmanager.SdkManagerCli \
    --sdk_root="$SDK" "$@"
}

need_sdk=0
[[ -x "$SDK/platform-tools/adb" ]] || need_sdk=1
[[ -d "$SDK/platforms/android-36" ]] || need_sdk=1
[[ -x "$SDK/build-tools/36.0.0/aapt2" ]] || need_sdk=1
if [[ "$need_sdk" -eq 0 ]]; then
  log "Android SDK packages already installed"
else
  log "installing Android SDK packages (platform-tools, platforms;android-36, build-tools;36.0.0)"
  # Licenses are stored in the SDK/licenses directory; accept non-interactively.
  yes | "$JDK_DIR/bin/java" \
    "-Dcom.android.sdklib.toolsdir=$SDK/cmdline-tools/latest" \
    -classpath "$SDK/cmdline-tools/latest/lib/sdkmanager-classpath.jar" \
    com.android.sdklib.tool.sdkmanager.SdkManagerCli \
    --sdk_root="$SDK" --licenses >/dev/null 2>&1 || true
  sdk_manager --install "platform-tools" "platforms;android-36" "build-tools;36.0.0"
fi

[[ -x "$JDK_DIR/bin/java" ]] || die "JDK is not usable"
[[ -x "$GRADLE_DIR/bin/gradle" ]] || die "Gradle is not usable"
[[ -x "$SDK/build-tools/36.0.0/aapt2" ]] || die "build-tools;36.0.0 is not installed"
[[ -x "$SDK/build-tools/36.0.0/apksigner" ]] || die "apksigner is not installed"
[[ -x "$SDK/platform-tools/adb" ]] || die "platform-tools is not installed"

log "toolchain ready under $CACHE:"
"$JDK_DIR/bin/java" -version 2>&1 | head -n 1 | sed 's/^/  /'
"$GRADLE_DIR/bin/gradle" --version 2>/dev/null | awk '/^Gradle /{print "  " $0; exit}'
printf '  Android SDK: %s\n' "$SDK"
