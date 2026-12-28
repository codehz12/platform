package com.platform.pwa.shell;

import java.net.URI;
import java.net.URISyntaxException;

/**
 * Pure-Java http/https URL validation shared by the share target and the
 * local transfer browser. No Android imports, so the JVM unit tests exercise
 * the same rules the activities execute.
 */
public final class UrlPolicy {

    /** Bound on a single URL accepted from a share intent or the address bar. */
    public static final int MAX_URL_CHARS = 8 * 1024;

    private UrlPolicy() {
    }

    /**
     * Returns true for an absolute {@code http://} or {@code https://} URL
     * with a host and no embedded credentials. Every other scheme (file,
     * content, javascript, data, blob, intent, ...) is rejected.
     */
    public static boolean isValidHttpUrl(String url) {
        if (url == null || url.isEmpty() || url.length() > MAX_URL_CHARS) {
            return false;
        }
        URI uri;
        try {
            uri = new URI(url);
        } catch (URISyntaxException e) {
            return false;
        }
        String scheme = uri.getScheme();
        if (!"http".equalsIgnoreCase(scheme) && !"https".equalsIgnoreCase(scheme)) {
            return false;
        }
        if (uri.getRawUserInfo() != null) {
            return false;
        }
        String host = uri.getHost();
        if (host == null || host.isEmpty()) {
            return false;
        }
        int port = uri.getPort();
        return port == -1 || (port > 0 && port <= 65535);
    }
}
