package com.platform.pwa.shell;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import java.nio.charset.StandardCharsets;
import java.security.SecureRandom;
import java.util.Base64;

import org.junit.Test;

public class BridgePolicyTest {

    private final SecureRandom random = new SecureRandom();

    @Test
    public void tokensAreRandomUrlSafeAndConstantTimeCompared() {
        String first = BridgePolicy.newToken(random);
        String second = BridgePolicy.newToken(random);

        assertTrue(first.matches("[A-Za-z0-9_-]{43}"));
        assertTrue(second.matches("[A-Za-z0-9_-]{43}"));
        assertNotEquals(first, second);

        assertTrue(BridgePolicy.isValidToken(first, first));
        assertFalse(BridgePolicy.isValidToken(first, second));
        assertFalse(BridgePolicy.isValidToken(first, first + "x"));
        assertFalse(BridgePolicy.isValidToken(null, first));
        assertFalse(BridgePolicy.isValidToken(first, null));
        assertFalse(BridgePolicy.isValidToken("", ""));
        assertFalse(BridgePolicy.isValidToken(first, ""));
        assertFalse(BridgePolicy.isValidToken(first, "x".repeat(BridgePolicy.MAX_TOKEN_LENGTH + 1)));
    }

    @Test
    public void saveIdsAreRandomAndStrictlyValidated() {
        String first = BridgePolicy.newSaveId(random);
        String second = BridgePolicy.newSaveId(random);

        assertTrue(first.matches("[A-Za-z0-9_-]{22}"));
        assertNotEquals(first, second);
        assertTrue(BridgePolicy.isValidSaveId(first));
        assertTrue(BridgePolicy.isValidSaveId("abcdefghijklmnop"));
        assertFalse(BridgePolicy.isValidSaveId(null));
        assertFalse(BridgePolicy.isValidSaveId(""));
        assertFalse(BridgePolicy.isValidSaveId("short"));
        assertFalse(BridgePolicy.isValidSaveId("abcdefghijklmnop/"));
        assertFalse(BridgePolicy.isValidSaveId("abcdefghijklmnop?"));
        assertFalse(BridgePolicy.isValidSaveId("a".repeat(65)));
    }

    @Test
    public void base64ChunksDecodeAsStandardAlphabetAndAreBounded() {
        byte[] hello = "hello".getBytes(StandardCharsets.UTF_8);
        assertArrayEquals(hello,
                BridgePolicy.decodeBase64Chunk(Base64.getEncoder().encodeToString(hello)));
        assertArrayEquals(new byte[0], BridgePolicy.decodeBase64Chunk(""));

        String[] invalid = {
                "!!!!",
                "aGVs bG8=",
                "aGVs\nbG8=",
                "-_-_",
                "a",
        };
        for (String value : invalid) {
            try {
                BridgePolicy.decodeBase64Chunk(value);
                fail("accepted invalid base64: " + value);
            } catch (IllegalArgumentException expected) {
                // Expected.
            }
        }
        try {
            BridgePolicy.decodeBase64Chunk(null);
            fail("accepted null chunk");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }

        // A chunk exactly at both limits must decode successfully.
        byte[] maximum = new byte[BridgePolicy.MAX_CHUNK_BYTES];
        String encodedMaximum = Base64.getEncoder().encodeToString(maximum);
        assertEquals(BridgePolicy.MAX_BASE64_CHUNK_CHARS, encodedMaximum.length());
        assertEquals(BridgePolicy.MAX_CHUNK_BYTES,
                BridgePolicy.decodeBase64Chunk(encodedMaximum).length);

        try {
            BridgePolicy.decodeBase64Chunk(encodedMaximum + "=");
            fail("accepted chunk over the base64 length limit");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
    }

    @Test
    public void displayNamesAreSanitizedAndNeverPaths() {
        assertEquals("evil.txt", BridgePolicy.sanitizeDisplayName("../evil.txt"));
        assertEquals("evil.txt", BridgePolicy.sanitizeDisplayName("..\\..\\evil.txt"));
        assertEquals("evil.txt", BridgePolicy.sanitizeDisplayName("/etc/passwd/../evil.txt"));
        assertEquals("c.txt", BridgePolicy.sanitizeDisplayName("a/b/c.txt"));
        assertEquals("foo_bar_.txt", BridgePolicy.sanitizeDisplayName("foo:bar?.txt"));
        assertEquals("a_b_c", BridgePolicy.sanitizeDisplayName("a|b<c"));
        assertEquals("ab", BridgePolicy.sanitizeDisplayName("a\u0000\nb"));
        assertEquals("hello world.txt", BridgePolicy.sanitizeDisplayName("  hello   world.txt  "));
        assertEquals("report.txt", BridgePolicy.sanitizeDisplayName(".report.txt"));
        assertEquals("download", BridgePolicy.sanitizeDisplayName(null));
        assertEquals("download", BridgePolicy.sanitizeDisplayName(""));
        assertEquals("download", BridgePolicy.sanitizeDisplayName("..."));
        assertEquals("download", BridgePolicy.sanitizeDisplayName(".."));
        assertEquals("download", BridgePolicy.sanitizeDisplayName("/"));
        assertEquals("download", BridgePolicy.sanitizeDisplayName("\\"));

        String longName = "a".repeat(200) + ".txt";
        String bounded = BridgePolicy.sanitizeDisplayName(longName);
        assertEquals(BridgePolicy.MAX_DISPLAY_NAME_CHARS, bounded.length());

        String emoji = "\uD83D\uDE00".repeat(130);
        String boundedEmoji = BridgePolicy.sanitizeDisplayName(emoji);
        assertEquals(BridgePolicy.MAX_DISPLAY_NAME_CHARS,
                boundedEmoji.codePointCount(0, boundedEmoji.length()));
    }

    @Test
    public void mimeTypesAreNormalizedOrFallBack() {
        assertEquals("image/png", BridgePolicy.normalizeMimeType("IMAGE/PNG"));
        assertEquals("text/plain", BridgePolicy.normalizeMimeType("text/plain; charset=utf-8"));
        assertEquals("application/pdf", BridgePolicy.normalizeMimeType(" application/pdf "));
        assertEquals(BridgePolicy.DEFAULT_MIME, BridgePolicy.normalizeMimeType(null));
        assertEquals(BridgePolicy.DEFAULT_MIME, BridgePolicy.normalizeMimeType(""));
        assertEquals(BridgePolicy.DEFAULT_MIME, BridgePolicy.normalizeMimeType("not-a-mime"));
        assertEquals(BridgePolicy.DEFAULT_MIME, BridgePolicy.normalizeMimeType("*/*"));
        assertEquals(BridgePolicy.DEFAULT_MIME,
                BridgePolicy.normalizeMimeType("image/png\r\nX-Evil: 1"));
        assertEquals(BridgePolicy.DEFAULT_MIME,
                BridgePolicy.normalizeMimeType("a".repeat(120) + "/b"));
    }
}
