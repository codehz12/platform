package com.platform.pwa.shell;

import java.net.URI;
import java.net.URISyntaxException;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Pure-Java rules for the Wave 15 Android self-update: APK URL / SHA-256 /
 * version policy, bounded update states and the APK naming / read-only
 * content URI mapping used by {@link UpdateFileProvider}.
 *
 * <p>No Android imports, so JVM tests cover the exact rules the bridge and
 * provider execute. The bridge never exposes host paths, URLs or tokens.</p>
 */
public final class UpdatePolicy {

    public static final String DIR_NAME = "updates";
    public static final String AUTHORITY = "com.platform.pwa.shell.updates";
    public static final String APK_SEGMENT = "apk";
    public static final String APK_SUFFIX = ".apk";
    public static final String PART_SUFFIX = ".apk.part";
    public static final String APK_MIME = "application/vnd.android.package-archive";

    /** Hard cap for one downloaded update APK (200 MiB). */
    public static final long MAX_APK_BYTES = 200L * 1024L * 1024L;
    public static final int SHA256_HEX_LENGTH = 64;
    public static final int MAX_REDIRECTS = 5;

    public static final String STATE_IDLE = "idle";
    public static final String STATE_DOWNLOADING = "downloading";
    public static final String STATE_READY = "ready";
    public static final String STATE_ERROR_PREFIX = "error:";

    public static final String ERR_AUTH = "ERR:AUTH";
    public static final String ERR_INVALID = "ERR:INVALID";
    public static final String ERR_BUSY = "ERR:BUSY";
    public static final String ERR_NETWORK = "ERR:NETWORK";
    public static final String ERR_HASH = "ERR:HASH";
    public static final String ERR_VERSION = "ERR:VERSION";
    public static final String ERR_INSTALL = "ERR:INSTALL";

    private static final Pattern SHA256_HEX = Pattern.compile("[0-9a-fA-F]{64}");
    private static final Pattern ERROR_CODE = Pattern.compile("[A-Z]{1,24}");
    private static final Pattern VERSION_NUMBER = Pattern.compile("[1-9][0-9]{0,9}");

    private UpdatePolicy() {
    }

    /**
     * Validates an update APK URL: absolute HTTPS URL with a host, no
     * userinfo, and a path whose final segment ends in {@code .apk}. A query
     * string is allowed (signed release-asset URLs); the returned value is the
     * trimmed URL. Invalid input raises {@link IllegalArgumentException}.
     */
    public static String validateApkUrl(String raw) {
        String value = raw == null ? null : raw.trim();
        if (value == null || value.isEmpty()) {
            throw new IllegalArgumentException("missing APK URL");
        }
        URI uri = parse(value);
        validateHttpsBase(uri);
        String path = uri.getRawPath();
        if (path == null
                || path.length() <= APK_SUFFIX.length()
                || !path.toLowerCase(Locale.ROOT).endsWith(APK_SUFFIX)) {
            throw new IllegalArgumentException("APK URL must point at an .apk file");
        }
        return uri.toString();
    }

    /**
     * Validates a redirect target. Redirects may leave the original host
     * (GitHub release assets redirect to a storage host), so only the base
     * HTTPS/host/no-userinfo rules apply; the initial URL already required an
     * {@code .apk} path.
     */
    public static String validateRedirectUrl(String raw) {
        String value = raw == null ? null : raw.trim();
        if (value == null || value.isEmpty()) {
            throw new IllegalArgumentException("missing redirect URL");
        }
        URI uri = parse(value);
        validateHttpsBase(uri);
        return uri.toString();
    }

    private static URI parse(String value) {
        try {
            return new URI(value);
        } catch (URISyntaxException e) {
            throw new IllegalArgumentException("invalid URL");
        }
    }

    private static void validateHttpsBase(URI uri) {
        if (!uri.isAbsolute() || !"https".equalsIgnoreCase(uri.getScheme())) {
            throw new IllegalArgumentException("URL must be absolute https");
        }
        if (uri.getRawUserInfo() != null) {
            throw new IllegalArgumentException("URL must not contain userinfo");
        }
        String host = uri.getHost();
        if (host == null || host.isEmpty()) {
            throw new IllegalArgumentException("URL must contain a host");
        }
    }

    /**
     * Requires exactly 64 hexadecimal characters (no whitespace) and returns
     * the canonical lowercase digest.
     */
    public static String normalizeSha256(String raw) {
        if (raw == null
                || raw.length() != SHA256_HEX_LENGTH
                || !SHA256_HEX.matcher(raw).matches()) {
            throw new IllegalArgumentException("invalid sha256");
        }
        return raw.toLowerCase(Locale.ROOT);
    }

    /**
     * True only for a positive upgrade versionCode that is strictly greater
     * than the installed versionCode (a negative installed value means the
     * installed version could not be read and rejects every update).
     */
    public static boolean isNewerVersion(int requested, long installed) {
        return requested > 0 && installed >= 0 && (long) requested > installed;
    }

    /** True while a single bounded size is at or below the 200 MiB cap. */
    public static boolean isWithinMaxApkBytes(long bytes) {
        return bytes >= 0 && bytes <= MAX_APK_BYTES;
    }

    /** True while appending {@code additionalBytes} would stay within the cap. */
    public static boolean canAppend(long currentBytes, long additionalBytes) {
        if (currentBytes < 0 || additionalBytes < 0 || currentBytes > MAX_APK_BYTES) {
            return false;
        }
        return additionalBytes <= MAX_APK_BYTES - currentBytes;
    }

    /** File name for a verified update APK; versionCode must be positive. */
    public static String apkFileName(int versionCode) {
        if (versionCode <= 0) {
            throw new IllegalArgumentException("invalid versionCode");
        }
        return versionCode + APK_SUFFIX;
    }

    /** In-progress temp name for an update APK; versionCode must be positive. */
    public static String partFileName(int versionCode) {
        if (versionCode <= 0) {
            throw new IllegalArgumentException("invalid versionCode");
        }
        return versionCode + PART_SUFFIX;
    }

    /**
     * Content URI served by {@link UpdateFileProvider} for a verified APK.
     * Returns null for invalid versionCodes.
     */
    public static String updateUriForVersionCode(int versionCode) {
        if (versionCode <= 0) {
            return null;
        }
        return "content://" + AUTHORITY + "/" + APK_SEGMENT + "/" + versionCode;
    }

    /**
     * Extracts the versionCode from the exact
     * {@code content://<authority>/apk/<positive-canonical-int>} shape. Extra
     * segments, query, fragment, percent-encoding or leading zeroes are
     * rejected.
     */
    public static int versionCodeFromUpdateUri(String uriString) {
        if (uriString == null) {
            return -1;
        }
        String prefix = "content://" + AUTHORITY + "/" + APK_SEGMENT + "/";
        if (!uriString.startsWith(prefix)) {
            return -1;
        }
        String rest = uriString.substring(prefix.length());
        if (rest.indexOf('/') >= 0 || rest.indexOf('?') >= 0
                || rest.indexOf('#') >= 0 || rest.indexOf('%') >= 0) {
            return -1;
        }
        return parseVersionNumber(rest);
    }

    /** Extracts the versionCode from a generated {@code <n>.apk} file name. */
    public static int versionCodeFromApkName(String name) {
        if (name == null || !name.endsWith(APK_SUFFIX)) {
            return -1;
        }
        String number = name.substring(0, name.length() - APK_SUFFIX.length());
        return parseVersionNumber(number);
    }

    private static int parseVersionNumber(String value) {
        if (value == null || !VERSION_NUMBER.matcher(value).matches()) {
            return -1;
        }
        try {
            return Integer.parseInt(value);
        } catch (NumberFormatException e) {
            return -1;
        }
    }

    /** Lowercase hexadecimal SHA-256 of {@code data}. */
    public static String sha256Hex(byte[] data) {
        if (data == null) {
            throw new IllegalArgumentException("missing data");
        }
        try {
            return toHex(MessageDigest.getInstance("SHA-256").digest(data));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 unavailable");
        }
    }

    /** Lowercase hexadecimal encoding of a digest. */
    public static String toHex(byte[] bytes) {
        if (bytes == null) {
            return "";
        }
        char[] chars = new char[bytes.length * 2];
        final char[] digits = "0123456789abcdef".toCharArray();
        for (int i = 0; i < bytes.length; i++) {
            int value = bytes[i] & 0xff;
            chars[i * 2] = digits[value >>> 4];
            chars[i * 2 + 1] = digits[value & 0x0f];
        }
        return new String(chars);
    }

    /**
     * Maps a bounded {@code ERR:CODE} value to the pollable state string
     * {@code error:CODE}. Unknown shapes collapse to {@code error:INVALID}, so
     * the state space stays bounded.
     */
    public static String errorState(String errorCode) {
        if (errorCode == null) {
            return STATE_ERROR_PREFIX + "INVALID";
        }
        String code = errorCode.startsWith("ERR:")
                ? errorCode.substring(4)
                : errorCode;
        if (!ERROR_CODE.matcher(code).matches()) {
            return STATE_ERROR_PREFIX + "INVALID";
        }
        return STATE_ERROR_PREFIX + code;
    }
}
