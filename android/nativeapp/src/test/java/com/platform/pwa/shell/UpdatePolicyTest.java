package com.platform.pwa.shell;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import java.nio.charset.StandardCharsets;

import org.junit.Test;

public class UpdatePolicyTest {

    @Test
    public void acceptsOnlyAbsoluteHttpsApkUrls() {
        assertEquals("https://example.com/android/app.apk",
                UpdatePolicy.validateApkUrl("https://example.com/android/app.apk"));
        assertEquals("https://example.com/android/app.apk",
                UpdatePolicy.validateApkUrl("  https://example.com/android/app.apk  "));
        assertEquals("https://example.com/APP.APK",
                UpdatePolicy.validateApkUrl("https://example.com/APP.APK"));
        assertEquals("https://github.com/org/repo/releases/download/v1/app.apk?download=1",
                UpdatePolicy.validateApkUrl(
                        "https://github.com/org/repo/releases/download/v1/app.apk?download=1"));
        assertEquals("https://example.com:8443/app.apk",
                UpdatePolicy.validateApkUrl("https://example.com:8443/app.apk"));

        String[] invalid = {
                null,
                "",
                "   ",
                "http://example.com/app.apk",
                "ftp://example.com/app.apk",
                "javascript:alert(1)",
                "/app.apk",
                "app.apk",
                "//example.com/app.apk",
                "https://example.com/app.apk/",
                "https://example.com/download",
                "https://example.com/app.apk.exe",
                "https://user@example.com/app.apk",
                "https://user:pass@example.com/app.apk",
                "https://example.com@evil.example/app.apk",
                "https:///app.apk",
                "https://exa mple.com/app.apk",
        };
        for (String value : invalid) {
            assertInvalidApkUrl(value);
        }
    }

    @Test
    public void redirectsMustRemainAbsoluteHttpsWithoutUserinfo() {
        assertEquals(
                "https://objects.githubusercontent.com/github-production-release-asset?sig=abc",
                UpdatePolicy.validateRedirectUrl(
                        "https://objects.githubusercontent.com/github-production-release-asset?sig=abc"));
        assertEquals("https://example.com/download",
                UpdatePolicy.validateRedirectUrl("https://example.com/download"));

        String[] invalid = {
                null,
                "",
                "http://example.com/blob",
                "https://user@example.com/blob",
                "https://user:pass@example.com/blob",
                "javascript:alert(1)",
                "/download",
                "https:///blob",
        };
        for (String value : invalid) {
            try {
                UpdatePolicy.validateRedirectUrl(value);
                fail("accepted invalid redirect URL: " + value);
            } catch (IllegalArgumentException expected) {
                // Expected.
            }
        }
    }

    @Test
    public void sha256MustBeExactly64HexCharactersAndIsLowercased() {
        String lower = "0123456789abcdef".repeat(4);
        String upper = "0123456789ABCDEF".repeat(4);
        assertEquals(lower, UpdatePolicy.normalizeSha256(lower));
        assertEquals(lower, UpdatePolicy.normalizeSha256(upper));

        String[] invalid = {
                null,
                "",
                "a".repeat(63),
                "a".repeat(65),
                "g".repeat(64),
                " " + "a".repeat(64),
                "a".repeat(64) + " ",
                "0x" + "a".repeat(62),
                "a".repeat(32) + "-" + "a".repeat(31),
        };
        for (String value : invalid) {
            try {
                UpdatePolicy.normalizeSha256(value);
                fail("accepted invalid sha256: " + value);
            } catch (IllegalArgumentException expected) {
                // Expected.
            }
        }
    }

    @Test
    public void sha256HashingMatchesKnownVectors() {
        assertEquals(
                "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
                UpdatePolicy.sha256Hex(new byte[0]));
        assertEquals(
                "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
                UpdatePolicy.sha256Hex("abc".getBytes(StandardCharsets.UTF_8)));
        assertEquals("00ff", UpdatePolicy.toHex(new byte[]{0x00, (byte) 0xff}));
        assertEquals("", UpdatePolicy.toHex(null));
        try {
            UpdatePolicy.sha256Hex(null);
            fail("accepted null data");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
    }

    @Test
    public void onlyPositiveVersionCodesNewerThanInstalledAreAccepted() {
        assertTrue(UpdatePolicy.isNewerVersion(101, 100));
        assertTrue(UpdatePolicy.isNewerVersion(1, 0));
        assertTrue(UpdatePolicy.isNewerVersion(Integer.MAX_VALUE, 100));
        assertTrue(UpdatePolicy.isNewerVersion(2_000_000_000, 1_999_999_999L));

        assertFalse(UpdatePolicy.isNewerVersion(100, 100));
        assertFalse(UpdatePolicy.isNewerVersion(99, 100));
        assertFalse(UpdatePolicy.isNewerVersion(0, 0));
        assertFalse(UpdatePolicy.isNewerVersion(-1, 0));
        assertFalse(UpdatePolicy.isNewerVersion(101, -1));
        assertFalse(UpdatePolicy.isNewerVersion(Integer.MAX_VALUE, 3_000_000_000L));
    }

    @Test
    public void apkSizeIsCappedAt200MiB() {
        assertEquals(200L * 1024L * 1024L, UpdatePolicy.MAX_APK_BYTES);
        assertTrue(UpdatePolicy.isWithinMaxApkBytes(0));
        assertTrue(UpdatePolicy.isWithinMaxApkBytes(UpdatePolicy.MAX_APK_BYTES));
        assertFalse(UpdatePolicy.isWithinMaxApkBytes(UpdatePolicy.MAX_APK_BYTES + 1));
        assertFalse(UpdatePolicy.isWithinMaxApkBytes(-1));

        assertTrue(UpdatePolicy.canAppend(0, UpdatePolicy.MAX_APK_BYTES));
        assertTrue(UpdatePolicy.canAppend(UpdatePolicy.MAX_APK_BYTES, 0));
        assertTrue(UpdatePolicy.canAppend(UpdatePolicy.MAX_APK_BYTES - 1, 1));
        assertFalse(UpdatePolicy.canAppend(UpdatePolicy.MAX_APK_BYTES, 1));
        assertFalse(UpdatePolicy.canAppend(0, UpdatePolicy.MAX_APK_BYTES + 1));
        assertFalse(UpdatePolicy.canAppend(-1, 1));
        assertFalse(UpdatePolicy.canAppend(0, -1));
        assertFalse(UpdatePolicy.canAppend(UpdatePolicy.MAX_APK_BYTES + 1, 0));
    }

    @Test
    public void apkFileNamesAndUpdateUrisAreStrict() {
        assertEquals("100.apk", UpdatePolicy.apkFileName(100));
        assertEquals("100.apk.part", UpdatePolicy.partFileName(100));
        assertEquals(100, UpdatePolicy.versionCodeFromApkName("100.apk"));
        assertEquals(Integer.MAX_VALUE,
                UpdatePolicy.versionCodeFromApkName(
                        UpdatePolicy.apkFileName(Integer.MAX_VALUE)));

        assertEquals("content://com.platform.pwa.shell.updates/apk/100",
                UpdatePolicy.updateUriForVersionCode(100));
        assertEquals(100,
                UpdatePolicy.versionCodeFromUpdateUri(
                        UpdatePolicy.updateUriForVersionCode(100)));
        assertNull(UpdatePolicy.updateUriForVersionCode(0));
        assertNull(UpdatePolicy.updateUriForVersionCode(-1));

        for (String name : new String[]{
                null, "", "100", "100.apk.part", "0100.apk", "0.apk", "-1.apk",
                "100.APK", " 100.apk", "100.apk ", "100.txt", "100/apk"}) {
            assertEquals("invalid APK name: " + name,
                    -1, UpdatePolicy.versionCodeFromApkName(name));
        }

        String prefix = "content://com.platform.pwa.shell.updates/apk/";
        String[] invalidUris = {
                null,
                "",
                "http://com.platform.pwa.shell.updates/apk/100",
                "content://com.platform.pwa.shell.files/apk/100",
                "content://com.platform.pwa.shell.updates/files/100",
                prefix + "0",
                prefix + "0100",
                prefix + "-1",
                prefix + "abc",
                prefix + "100/extra",
                prefix + "100?x=1",
                prefix + "100#frag",
                prefix + "100%2f",
                prefix,
        };
        for (String uri : invalidUris) {
            assertEquals("invalid update URI: " + uri,
                    -1, UpdatePolicy.versionCodeFromUpdateUri(uri));
        }

        try {
            UpdatePolicy.apkFileName(0);
            fail("accepted versionCode 0");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
        try {
            UpdatePolicy.partFileName(-1);
            fail("accepted negative versionCode");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
    }

    @Test
    public void errorStatesStayBoundedForPolling() {
        assertEquals("idle", UpdatePolicy.STATE_IDLE);
        assertEquals("downloading", UpdatePolicy.STATE_DOWNLOADING);
        assertEquals("ready", UpdatePolicy.STATE_READY);

        assertEquals("error:HASH", UpdatePolicy.errorState(UpdatePolicy.ERR_HASH));
        assertEquals("error:NETWORK", UpdatePolicy.errorState(UpdatePolicy.ERR_NETWORK));
        assertEquals("error:VERSION", UpdatePolicy.errorState(UpdatePolicy.ERR_VERSION));
        assertEquals("error:INSTALL", UpdatePolicy.errorState(UpdatePolicy.ERR_INSTALL));
        assertEquals("error:BUSY", UpdatePolicy.errorState(UpdatePolicy.ERR_BUSY));
        assertEquals("error:AUTH", UpdatePolicy.errorState(UpdatePolicy.ERR_AUTH));
        assertEquals("error:INVALID", UpdatePolicy.errorState(UpdatePolicy.ERR_INVALID));
        assertEquals("error:NETWORK", UpdatePolicy.errorState("ERR:NETWORK"));

        assertEquals("error:INVALID", UpdatePolicy.errorState(null));
        assertEquals("error:INVALID", UpdatePolicy.errorState(""));
        assertEquals("error:INVALID", UpdatePolicy.errorState("ERR:"));
        assertEquals("error:INVALID", UpdatePolicy.errorState("ERR:hash"));
        assertEquals("error:INVALID", UpdatePolicy.errorState("ERR:HASH!"));
        assertEquals("error:INVALID", UpdatePolicy.errorState("ERR:WAY_TOO_LONG_CODE"));
        assertEquals("error:INVALID", UpdatePolicy.errorState("error:HASH"));
    }

    private static void assertInvalidApkUrl(String value) {
        try {
            UpdatePolicy.validateApkUrl(value);
            fail("accepted invalid APK URL: " + value);
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
    }
}
