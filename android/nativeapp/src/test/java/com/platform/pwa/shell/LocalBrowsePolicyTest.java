package com.platform.pwa.shell;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public class LocalBrowsePolicyTest {

    @Test
    public void allowsOnlyHttpHttpsAndAboutBlankForNavigation() {
        assertTrue(LocalBrowsePolicy.isAllowedNavigation("https://example.com/a"));
        assertTrue(LocalBrowsePolicy.isAllowedNavigation("http://example.com/a"));
        assertTrue(LocalBrowsePolicy.isAllowedNavigation("about:blank"));
        assertFalse(LocalBrowsePolicy.isAllowedNavigation(null));
        String[] blocked = {
                "file:///data/data/x/files/a",
                "content://com.example.provider/a",
                "javascript:alert(1)",
                "data:text/html,<script>alert(1)</script>",
                "blob:https://example.com/1234",
                "about:config",
                "intent://example.com/#Intent;scheme=https;end",
                "mailto:user@example.com",
                "ftp://example.com/file",
                "https://user:pass@example.com/",
                "https:///missing-host",
                "",
                "not a url",
        };
        for (String value : blocked) {
            assertFalse("unexpectedly allowed: " + value,
                    LocalBrowsePolicy.isAllowedNavigation(value));
        }
    }

    @Test
    public void normalizesAddressBarInput() {
        assertEquals("https://example.com/a",
                LocalBrowsePolicy.normalizeEntryUrl("https://example.com/a"));
        assertEquals("http://example.com/a",
                LocalBrowsePolicy.normalizeEntryUrl("  http://example.com/a  "));
        assertEquals("https://example.com/path",
                LocalBrowsePolicy.normalizeEntryUrl("example.com/path"));
        assertEquals("https://example.com:8443/path",
                LocalBrowsePolicy.normalizeEntryUrl("example.com:8443/path"));
        assertEquals("https://localhost:8080",
                LocalBrowsePolicy.normalizeEntryUrl("localhost:8080"));
        assertEquals("https://127.0.0.1:3000/x",
                LocalBrowsePolicy.normalizeEntryUrl("127.0.0.1:3000/x"));
    }

    @Test
    public void rejectsNonHttpSchemesFromTheAddressBar() {
        String[] invalid = {
                null,
                "",
                "   ",
                "javascript:alert(1)",
                "file:///etc/passwd",
                "content://com.example.provider/x",
                "data:text/html,<script>alert(1)</script>",
                "blob:https://example.com/1234",
                "about:blank",
                "intent://example.com/#Intent;scheme=https;end",
                "mailto:user@example.com",
                "ftp://example.com/file",
                "http://",
                "https:///missing-host",
                "https://user:pass@example.com/",
                "user:pass@example.com",
                "example.com bad path",
        };
        for (String value : invalid) {
            assertNull("unexpectedly normalized: " + value,
                    LocalBrowsePolicy.normalizeEntryUrl(value));
        }
    }

    @Test
    public void displayAddressOnlyShowsHttpOrHttps() {
        assertEquals("https://example.com/a?x=1#frag",
                LocalBrowsePolicy.displayAddress("https://example.com/a?x=1#frag"));
        assertEquals("", LocalBrowsePolicy.displayAddress("about:blank"));
        assertEquals("", LocalBrowsePolicy.displayAddress("file:///etc/passwd"));
        assertEquals("", LocalBrowsePolicy.displayAddress(null));
    }
}
