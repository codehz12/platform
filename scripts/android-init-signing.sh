#!/usr/bin/env bash
# Create the dedicated release key used to sign the Platform TWA.
#
# The keystore + password file live under android/keystore/ (ignored by git,
# directory 0700, files 0600).  Losing or leaking them means future releases
# cannot be installed as an upgrade of this app; back both files up privately.
# The password is generated from /dev/urandom, never printed and never passed
# as a keytool command-line argument (it goes through the environment).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CACHE="${PLATFORM_ANDROID_CACHE:-$ROOT/.cache/android}"
JDK="${PLATFORM_ANDROID_JDK:-$CACHE/jdk}"
KEYTOOL="$JDK/bin/keytool"

KS_DIR="$ROOT/android/keystore"
KEYSTORE="$KS_DIR/platform-release.jks"
PROPS="$KS_DIR/keystore.properties"
ALIAS="platform-release"

die() { printf 'android-init-signing: %s\n' "$*" >&2; exit 1; }

if [[ ! -x "$KEYTOOL" ]]; then
  die "JDK not found at $JDK (run scripts/android-bootstrap.sh first)"
fi

if [[ -e "$KEYSTORE" || -e "$PROPS" ]]; then
  die "signing material already exists under $KS_DIR; refusing to overwrite it.
  If it is lost, an existing install cannot be upgraded: use the same keystore.
  To start over deliberately, move $KS_DIR aside first (and note that users
  would then have to uninstall the old app before installing the new APK)."
fi

umask 077
mkdir -p "$KS_DIR"
chmod 700 "$KS_DIR"

PASS="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
[[ ${#PASS} -eq 64 ]] || die "failed to generate a signing password"

LC_ALL=C PLATFORM_ANDROID_SIGNING_PASSWORD="$PASS" "$KEYTOOL" -genkeypair -v \
  -keystore "$KEYSTORE" \
  -storetype PKCS12 \
  -alias "$ALIAS" \
  -keyalg RSA \
  -keysize 4096 \
  -validity 10000 \
  -dname "CN=Platform PWA, OU=Platform, O=Platform, L=Unknown, ST=Unknown, C=CN" \
  -storepass:env PLATFORM_ANDROID_SIGNING_PASSWORD \
  -keypass:env PLATFORM_ANDROID_SIGNING_PASSWORD \
  -noprompt >/dev/null 2>&1 || die "keytool failed to create $KEYSTORE"

{
  printf 'storeFile=keystore/platform-release.jks\n'
  printf 'storePassword=%s\n' "$PASS"
  printf 'keyAlias=%s\n' "$ALIAS"
  printf 'keyPassword=%s\n' "$PASS"
} > "$PROPS"
unset PASS

chmod 600 "$KEYSTORE" "$PROPS"

FINGERPRINT="$(
  LC_ALL=C PLATFORM_ANDROID_SIGNING_PASSWORD="$(sed -n 's/^storePassword=//p' "$PROPS")" \
    "$KEYTOOL" -list -v -keystore "$KEYSTORE" -alias "$ALIAS" \
      -storepass:env PLATFORM_ANDROID_SIGNING_PASSWORD 2>/dev/null |
    awk -F': ' '/SHA256:/{print $2; exit}' | tr -d ':' | tr 'a-f' 'A-F'
)"
[[ ${#FINGERPRINT} -eq 64 ]] || die "could not read the certificate SHA-256 from $KEYSTORE"

printf 'Release keystore created:\n'
printf '  keystore:    %s\n' "$KEYSTORE"
printf '  credentials: %s\n' "$PROPS"
printf '  alias:       %s\n' "$ALIAS"
printf '  SHA-256:     %s\n' "$(printf '%s' "$FINGERPRINT" | sed 's/../&:/g;s/:$//')"
printf '\nBack up both files privately (they are git-ignored). Next:\n'
printf '  scripts/build-android.sh --update-assetlinks\n'
printf 'That signs the APK, writes the fingerprint into client/public/.well-known/assetlinks.json\n'
printf 'and refreshes the client build.\n'
