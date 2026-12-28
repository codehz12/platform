package com.platform.pwa.shell;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

public class OriginPolicyTest {

    private static final String APP = "https://app.example.ts.net/";

    @Test
    public void canonicalizesHttpsOriginRoot() {
        assertEquals("https://app.example.ts.net/",
                OriginPolicy.canonicalizeStartUrl("https://app.example.ts.net"));
        assertEquals("https://app.example.ts.net/",
                OriginPolicy.canonicalizeStartUrl("  HTTPS://App.Example.TS.NET:443/  "));
        assertEquals("https://app.example.ts.net/",
                OriginPolicy.canonicalizeStartUrl("https://app.example.ts.net./"));
    }

    @Test
    public void rejectsNonCanonicalStartUrls() {
        String[] invalid = {
                null,
                "",
                "   ",
                "http://app.example.ts.net/",
                "https://app.example.ts.net/path",
                "https://app.example.ts.net/?x=1",
                "https://app.example.ts.net/#frag",
                "https://user@pass@app.example.ts.net/",
                "https://app.example.ts.net:8443/",
                "https://127.0.0.1/",
                "https://[::1]/",
                "https://localhost/",
                "https://app.local/",
                "https://not_a_host/",
                "javascript:alert(1)",
        };
        for (String value : invalid) {
            try {
                OriginPolicy.canonicalizeStartUrl(value);
                fail("accepted invalid start URL: " + value);
            } catch (IllegalArgumentException expected) {
                // Expected.
            }
        }
    }

    @Test
    public void sameOriginRequiresHttpsHostAndEffectivePort() {
        assertTrue(OriginPolicy.isSameOrigin("https://app.example.ts.net/", APP));
        assertTrue(OriginPolicy.isSameOrigin("https://app.example.ts.net", APP));
        assertTrue(OriginPolicy.isSameOrigin("https://app.example.ts.net:443/a/b?x=1#y", APP));
        assertTrue(OriginPolicy.isSameOrigin("https://APP.EXAMPLE.TS.NET/a", APP));
        assertTrue(OriginPolicy.isSameOrigin("https://app.example.ts.net/?x=1", APP));

        assertFalse(OriginPolicy.isSameOrigin("http://app.example.ts.net/", APP));
        assertFalse(OriginPolicy.isSameOrigin("https://app.example.ts.net:8443/", APP));
        assertFalse(OriginPolicy.isSameOrigin("https://sub.app.example.ts.net/", APP));
        assertFalse(OriginPolicy.isSameOrigin("https://app.example.ts.net.evil/", APP));
        assertFalse(OriginPolicy.isSameOrigin("https://app.example.ts.net./", APP));
        assertFalse(OriginPolicy.isSameOrigin("https://user@app.example.ts.net/", APP));
        assertFalse(OriginPolicy.isSameOrigin("https://evil.example/", APP));
        assertFalse(OriginPolicy.isSameOrigin(null, APP));
        assertFalse(OriginPolicy.isSameOrigin("not a url", APP));
    }

    @Test
    public void mainFrameAllowsOnlySameOriginInsideWebView() {
        assertEquals(OriginPolicy.Decision.ALLOW,
                OriginPolicy.classifyMainFrameNavigation(
                        "https://app.example.ts.net/workspace?tab=1#files", APP));
    }

    @Test
    public void mainFrameSendsExternalHttpAndHttpsToBrowser() {
        String[] external = {
                "https://code.example.ts.net:8444/",
                "https://dsh.example.ts.net:8443/",
                "http://app.example.ts.net/",
                "http://example.com/path",
                "https://example.com/",
                "https://example.com:8443/",
                "https://10.0.0.1/",
                "https://app.example.ts.net.evil.example/",
        };
        for (String value : external) {
            assertEquals("unexpected decision for " + value,
                    OriginPolicy.Decision.EXTERNAL_BROWSER,
                    OriginPolicy.classifyMainFrameNavigation(value, APP));
        }
    }

    @Test
    public void mainFrameRejectsDangerousAndUnknownSchemes() {
        String[] blocked = {
                "file:///data/data/com.platform.pwa.shell/files/x",
                "content://com.example.provider/x",
                "javascript:alert(document.cookie)",
                "data:text/html,<script>alert(1)</script>",
                "blob:https://app.example.ts.net/1234",
                "about:blank",
                "intent://example.com/#Intent;scheme=https;end",
                "mailto:user@example.com",
                "ftp://example.com/file",
                "ws://example.com/socket",
                "wss://example.com/socket",
                "https://user:pass@app.example.ts.net/",
                "https://user:pass@example.com/",
                "https:///missing-host",
                "//example.com/protocol-relative",
                "not a url",
                "",
                null,
        };
        for (String value : blocked) {
            assertEquals("unexpected decision for " + value,
                    OriginPolicy.Decision.BLOCK,
                    OriginPolicy.classifyMainFrameNavigation(value, APP));
        }
    }
}
