package com.platform.pwa.shell;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;

import org.junit.Test;

public class ShareTargetPolicyTest {

    private static final String APP = "https://app.example.ts.net/";

    @Test
    public void extractsHttpAndHttpsUrls() {
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl("https://example.com/a"));
        assertEquals("http://example.com/a?x=1&y=2#frag",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "http://example.com/a?x=1&y=2#frag"));
        assertEquals("HTTPS://Example.COM/Path",
                ShareTargetPolicy.extractFirstHttpUrl("HTTPS://Example.COM/Path"));
    }

    @Test
    public void extractsFirstUrlFromSurroundingTextAndMultipleUrls() {
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "看看这个：https://example.com/a，然后打开"));
        assertEquals("http://example.com/one",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "first http://example.com/one and https://example.com/two"));
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl("<https://example.com/a>"));
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "javascript:alert(1) then https://example.com/a"));
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl("链接https://example.com/a复制打开"));
    }

    @Test
    public void trimsSentencePunctuationButKeepsBalancedParens() {
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl("See https://example.com/a."));
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl("(https://example.com/a),"));
        assertEquals("https://en.wikipedia.org/wiki/Foo_(bar)",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "https://en.wikipedia.org/wiki/Foo_(bar)"));
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "https://example.com/a; next"));
        assertEquals("https://example.com/a",
                ShareTargetPolicy.extractFirstHttpUrl(
                        "https://example.com/a!"));
    }

    @Test
    public void rejectsMissingMalformedAndNonHttpInputs() {
        String[] invalid = {
                null,
                "",
                "   ",
                "no url here",
                "file:///etc/passwd",
                "content://com.example.provider/x",
                "javascript:alert(1)",
                "data:text/html,<script>alert(1)</script>",
                "blob:not-an-http-url",
                "ftp://example.com/file",
                "mailto:user@example.com",
                "http://",
                "https:///missing-host",
                "https://user:pass@example.com/",
                "xhttps://example.com/hidden",
                "//example.com/protocol-relative",
        };
        for (String value : invalid) {
            assertNull("unexpected URL in: " + value,
                    ShareTargetPolicy.extractFirstHttpUrl(value));
        }
    }

    @Test
    public void buildsSameOriginFragmentWithEncodedSharedUrl() throws Exception {
        String shared = "https://example.com/a/b?x=1&y=2#frag";
        String built = ShareTargetPolicy.buildShareLoadUrl(APP, shared);
        assertTrue(built != null);
        assertTrue(built.startsWith("https://app.example.ts.net/#web-download="));
        assertTrue(OriginPolicy.isSameOrigin(built, APP));
        assertTrue("shared URL must not be the loaded top-level origin",
                built.startsWith(APP));
        String encoded = built.substring(
                built.indexOf(ShareTargetPolicy.FRAGMENT_KEY)
                        + ShareTargetPolicy.FRAGMENT_KEY.length());
        assertEquals(shared, URLDecoder.decode(encoded, "UTF-8"));
        assertFalse("raw scheme delimiter must be encoded",
                encoded.contains("://"));
        assertFalse(encoded.contains("&"));
        assertFalse(encoded.contains("#"));
    }

    @Test
    public void buildRejectsInvalidStartOrSharedValues() {
        assertNull(ShareTargetPolicy.buildShareLoadUrl(null, "https://example.com/"));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(
                "http://app.example.ts.net/", "https://example.com/"));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(
                "https://app.example.ts.net/path", "https://example.com/"));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(APP, null));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(APP, "javascript:alert(1)"));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(APP, "file:///etc/passwd"));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(
                APP, "https://user:pass@example.com/"));
        assertNull(ShareTargetPolicy.buildShareLoadUrl(APP, ""));
    }

    @Test
    public void shareLoadUrlNormalizesStartOriginOnly() {
        String built = ShareTargetPolicy.buildShareLoadUrl(
                "  HTTPS://App.Example.TS.NET:443/  ", "https://example.com/x");
        assertTrue(built != null);
        assertTrue(built.startsWith("https://app.example.ts.net/#web-download="));
        assertTrue(OriginPolicy.isSameOrigin(built, APP));
    }

    @Test
    public void percentEncodingUsesUtf8AndRfc3986Unreserved() {
        assertEquals("%E4%B8%AD%E6%96%87", ShareTargetPolicy.percentEncode("中文"));
        assertEquals("a%20b%2Bc%3Fq%3D1", ShareTargetPolicy.percentEncode("a b+c?q=1"));
        assertEquals("AZaz09-._~", ShareTargetPolicy.percentEncode("AZaz09-._~"));

        String shared = "https://example.com/a+b?q=%E4%B8%AD";
        String built = ShareTargetPolicy.buildShareLoadUrl(APP, shared);
        assertTrue(built != null);
        String encoded = built.substring(built.indexOf("#web-download=") + 14);
        assertTrue(encoded.contains("%2B"));
        assertEquals("%2520", ShareTargetPolicy.percentEncode("%20"));
        try {
            assertEquals(shared, URLDecoder.decode(encoded, StandardCharsets.UTF_8.name()));
        } catch (Exception e) {
            throw new AssertionError(e);
        }
    }
}
