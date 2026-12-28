package com.platform.pwa.shell;

import java.nio.charset.StandardCharsets;

/**
 * Pure-Java rules for the Android Share Target URL:
 *
 * <pre>
 *   https://&lt;pwa-origin&gt;/#web-download=&lt;url-encoded-url&gt;
 * </pre>
 *
 * <p>The first http/https URL is extracted from shared text (surrounding
 * words, punctuation and non-ASCII text are ignored). Only the configured
 * PWA origin is ever loaded; the shared URL travels in the fragment, which is
 * never sent to the server. No Android imports: the JVM tests cover the same
 * code the activity executes.</p>
 */
public final class ShareTargetPolicy {

    public static final String FRAGMENT_KEY = "#web-download=";

    /** Bound on the shared text scanned for a URL. */
    private static final int MAX_SCAN_CHARS = 256 * 1024;

    private ShareTargetPolicy() {
    }

    /**
     * Extracts the first valid http/https URL from {@code text}, or returns
     * {@code null} when the text is missing or contains no such URL.
     *
     * <p>The URL token is an ASCII RFC 3986 run starting at the first
     * {@code http://} or {@code https://} token, so adjacent non-ASCII text
     * ends the URL. Trailing sentence punctuation and unmatched closing
     * brackets are trimmed; balanced parentheses stay part of the URL.</p>
     */
    public static String extractFirstHttpUrl(String text) {
        if (text == null || text.isEmpty()) {
            return null;
        }
        int limit = Math.min(text.length(), MAX_SCAN_CHARS);
        int cursor = 0;
        while (cursor < limit) {
            int schemeAt = indexOfScheme(text, cursor, limit);
            if (schemeAt < 0) {
                return null;
            }
            if (schemeAt > 0) {
                char previous = text.charAt(schemeAt - 1);
                // ASCII scheme/word characters only: "xhttps://" is skipped,
                // but adjacent Chinese text ("链接https://...") is not.
                if ((previous >= 'a' && previous <= 'z')
                        || (previous >= 'A' && previous <= 'Z')
                        || (previous >= '0' && previous <= '9')
                        || previous == '+' || previous == '-' || previous == '.') {
                    cursor = schemeAt + 1;
                    continue;
                }
            }
            int end = schemeAt;
            while (end < limit && isUrlChar(text.charAt(end))) {
                end++;
            }
            if (end - schemeAt <= UrlPolicy.MAX_URL_CHARS) {
                String candidate = trimTrailing(text.substring(schemeAt, end));
                if (UrlPolicy.isValidHttpUrl(candidate)) {
                    return candidate;
                }
            }
            cursor = Math.max(end, schemeAt + 1);
        }
        return null;
    }

    /**
     * Builds the same-origin load URL for a shared http/https URL. Returns
     * {@code null} when either value is invalid; the caller then keeps the
     * normal PWA start URL. The result always starts with the canonical
     * start origin and carries the shared URL only in the percent-encoded
     * fragment.
     */
    public static String buildShareLoadUrl(String startUrl, String sharedUrl) {
        String canonicalStart;
        try {
            canonicalStart = OriginPolicy.canonicalizeStartUrl(startUrl);
        } catch (IllegalArgumentException e) {
            return null;
        }
        if (!UrlPolicy.isValidHttpUrl(sharedUrl)) {
            return null;
        }
        return canonicalStart + FRAGMENT_KEY + percentEncode(sharedUrl);
    }

    private static int indexOfScheme(String text, int from, int limit) {
        for (int i = from; i + 7 <= limit; i++) {
            if (text.regionMatches(true, i, "https://", 0, 8)) {
                return i;
            }
            if (text.regionMatches(true, i, "http://", 0, 7)) {
                return i;
            }
        }
        return -1;
    }

    private static boolean isUrlChar(char c) {
        if (c >= 'a' && c <= 'z') {
            return true;
        }
        if (c >= 'A' && c <= 'Z') {
            return true;
        }
        if (c >= '0' && c <= '9') {
            return true;
        }
        switch (c) {
            case '-':
            case '.':
            case '_':
            case '~':
            case ':':
            case '/':
            case '?':
            case '#':
            case '[':
            case ']':
            case '@':
            case '!':
            case '$':
            case '&':
            case '\'':
            case '(':
            case ')':
            case '*':
            case '+':
            case ',':
            case ';':
            case '=':
            case '%':
                return true;
            default:
                return false;
        }
    }

    private static String trimTrailing(String value) {
        int end = value.length();
        while (end > 0) {
            char c = value.charAt(end - 1);
            if (c == '.' || c == ',' || c == ';' || c == ':' || c == '!' || c == '?') {
                end--;
                continue;
            }
            if (c == ')' || c == ']' || c == '}') {
                char open = c == ')' ? '(' : (c == ']' ? '[' : '{');
                int opens = 0;
                int closes = 0;
                for (int i = 0; i < end; i++) {
                    char current = value.charAt(i);
                    if (current == open) {
                        opens++;
                    } else if (current == c) {
                        closes++;
                    }
                }
                if (closes > opens) {
                    end--;
                    continue;
                }
            }
            break;
        }
        return value.substring(0, end);
    }

    /**
     * Percent-encodes everything except RFC 3986 unreserved characters, using
     * UTF-8 and uppercase hex. A {@code +} is encoded as {@code %2B} so both
     * {@code URLSearchParams} and {@code decodeURIComponent} decode the value.
     */
    static String percentEncode(String value) {
        byte[] bytes = value.getBytes(StandardCharsets.UTF_8);
        StringBuilder out = new StringBuilder(bytes.length * 3);
        for (byte raw : bytes) {
            int b = raw & 0xff;
            char c = (char) b;
            if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
                    || (c >= '0' && c <= '9') || c == '-' || c == '.'
                    || c == '_' || c == '~') {
                out.append(c);
            } else {
                out.append('%');
                out.append(HEX[(b >>> 4) & 0x0f]);
                out.append(HEX[b & 0x0f]);
            }
        }
        return out.toString();
    }

    private static final char[] HEX = "0123456789ABCDEF".toCharArray();
}
