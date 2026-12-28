package com.platform.pwa.shell;

import java.net.URI;
import java.net.URISyntaxException;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Pure-Java navigation policy for the local transfer browser.
 *
 * <p>The local browser accepts arbitrary http/https destinations (it is a
 * browser, not the PWA shell), plus the initial {@code about:blank}. Every
 * other scheme is rejected. The address bar accepts a bare host name by
 * assuming https. No Android imports; JVM tests cover the same rules.</p>
 */
public final class LocalBrowsePolicy {

    public static final String ABOUT_BLANK = "about:blank";

    private static final Pattern PORT_OR_PATH = Pattern.compile(
            "[0-9]+(?:[/?#].*)?", Pattern.DOTALL);

    private LocalBrowsePolicy() {
    }

    /** True for http/https navigation and the initial blank page only. */
    public static boolean isAllowedNavigation(String url) {
        if (url == null) {
            return false;
        }
        if (ABOUT_BLANK.equalsIgnoreCase(url.trim())) {
            return true;
        }
        return UrlPolicy.isValidHttpUrl(url);
    }

    /**
     * Turns address-bar input into an http/https URL, or returns {@code null}
     * when the input is empty or uses another scheme. A bare host (including
     * {@code host:port}) is treated as https; anything that looks like a
     * non-http scheme (javascript:, file:, content:, data:, about:, ...) is
     * rejected rather than guessed at.
     */
    public static String normalizeEntryUrl(String raw) {
        if (raw == null) {
            return null;
        }
        String value = raw.trim();
        if (value.isEmpty()) {
            return null;
        }
        if (value.contains("://")) {
            return UrlPolicy.isValidHttpUrl(value) ? value : null;
        }
        int colon = value.indexOf(':');
        int slash = value.indexOf('/');
        int query = value.indexOf('?');
        int fragment = value.indexOf('#');
        int firstPath = firstPositive(slash, query, fragment);
        if (colon > 0 && (firstPath < 0 || colon < firstPath)) {
            String afterColon = value.substring(colon + 1);
            if (!PORT_OR_PATH.matcher(afterColon).matches()) {
                return null;
            }
        } else if (colon == 0) {
            return null;
        }
        String candidate = "https://" + value;
        return UrlPolicy.isValidHttpUrl(candidate) ? candidate : null;
    }

    private static int firstPositive(int... values) {
        int best = -1;
        for (int value : values) {
            if (value >= 0 && (best < 0 || value < best)) {
                best = value;
            }
        }
        return best;
    }

    /** Host shown in the address bar, or empty for the blank page. */
    public static String displayAddress(String url) {
        if (url == null) {
            return "";
        }
        if (!UrlPolicy.isValidHttpUrl(url)) {
            return "";
        }
        try {
            URI uri = new URI(url);
            String scheme = uri.getScheme().toLowerCase(Locale.ROOT);
            String host = uri.getHost();
            if (host == null) {
                return "";
            }
            int port = uri.getPort();
            String path = uri.getRawPath() == null ? "" : uri.getRawPath();
            String query = uri.getRawQuery() == null ? "" : "?" + uri.getRawQuery();
            String fragment = uri.getRawFragment() == null ? "" : "#" + uri.getRawFragment();
            return scheme + "://" + host + (port == -1 ? "" : ":" + port) + path + query + fragment;
        } catch (URISyntaxException e) {
            return "";
        }
    }
}
