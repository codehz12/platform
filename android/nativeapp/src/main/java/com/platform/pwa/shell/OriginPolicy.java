package com.platform.pwa.shell;

import java.net.URI;
import java.net.URISyntaxException;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Pure-Java URL/origin policy for the native shell.
 *
 * <p>The WebView may only navigate its main frame to the baked-in HTTPS origin.
 * Other http/https links are handed to the system browser; every other
 * top-level scheme is rejected. Keeping this class free of Android imports
 * lets the JVM unit tests exercise the exact rules used at runtime.</p>
 */
public final class OriginPolicy {

    public enum Decision {
        /** Load inside the WebView. */
        ALLOW,
        /** Open with Intent.ACTION_VIEW in the system browser. */
        EXTERNAL_BROWSER,
        /** Cancel the navigation. */
        BLOCK
    }

    private static final Pattern DNS_NAME = Pattern.compile(
            "^(?=.{1,253}$)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\\.)+"
                    + "[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$");
    private static final Pattern NUMERIC_HOST = Pattern.compile("^[0-9.]+$");

    private OriginPolicy() {
    }

    /**
     * Validates and canonicalizes the configured start URL to
     * {@code https://<lowercase-host>/}.
     *
     * @throws IllegalArgumentException when the value is not a canonical HTTPS
     *         root origin on a public DNS name
     */
    public static String canonicalizeStartUrl(String raw) {
        if (raw == null) {
            throw new IllegalArgumentException("missing start URL");
        }
        String value = raw.trim();
        if (value.isEmpty()) {
            throw new IllegalArgumentException("empty start URL");
        }
        URI uri;
        try {
            uri = new URI(value);
        } catch (URISyntaxException e) {
            throw new IllegalArgumentException("invalid start URL");
        }
        if (!"https".equalsIgnoreCase(uri.getScheme())) {
            throw new IllegalArgumentException("start URL must use https");
        }
        if (uri.getRawUserInfo() != null) {
            throw new IllegalArgumentException("start URL must not contain userinfo");
        }
        if (uri.getRawQuery() != null || uri.getRawFragment() != null) {
            throw new IllegalArgumentException("start URL must not contain a query or fragment");
        }
        String path = uri.getRawPath();
        if (path != null && !path.isEmpty() && !"/".equals(path)) {
            throw new IllegalArgumentException("start URL must point at the origin root");
        }
        if (uri.getPort() != -1 && uri.getPort() != 443) {
            throw new IllegalArgumentException("start URL must use the default HTTPS port");
        }
        String host = uri.getHost();
        if (host == null) {
            throw new IllegalArgumentException("start URL has no hostname");
        }
        host = host.toLowerCase(Locale.ROOT);
        if (host.endsWith(".")) {
            host = host.substring(0, host.length() - 1);
        }
        if (!DNS_NAME.matcher(host).matches() || NUMERIC_HOST.matcher(host).matches()) {
            throw new IllegalArgumentException("start URL must use a public DNS name");
        }
        if ("localhost".equals(host) || host.endsWith(".local") || host.endsWith(".localhost")) {
            throw new IllegalArgumentException("start URL must not be localhost/.local");
        }
        return "https://" + host + "/";
    }

    /**
     * Returns true when {@code url} is an HTTPS URL on exactly the configured
     * origin (same scheme, host and effective port).
     */
    public static boolean isSameOrigin(String url, String appOrigin) {
        URI candidate = parseOrNull(url);
        URI origin = parseOrNull(appOrigin);
        if (candidate == null || origin == null) {
            return false;
        }
        if (!"https".equalsIgnoreCase(candidate.getScheme())
                || !"https".equalsIgnoreCase(origin.getScheme())) {
            return false;
        }
        if (candidate.getRawUserInfo() != null || origin.getRawUserInfo() != null) {
            return false;
        }
        String candidateHost = candidate.getHost();
        String originHost = origin.getHost();
        if (candidateHost == null || originHost == null
                || !candidateHost.equalsIgnoreCase(originHost)) {
            return false;
        }
        return effectivePort(candidate) == effectivePort(origin);
    }

    /**
     * Classifies a top-level navigation. Only the configured origin stays in
     * the WebView; external http/https opens in the system browser; every other
     * scheme (file/content/javascript/data/blob/about/intent/...) is rejected.
     */
    public static Decision classifyMainFrameNavigation(String url, String appOrigin) {
        if (url == null) {
            return Decision.BLOCK;
        }
        if (isSameOrigin(url, appOrigin)) {
            return Decision.ALLOW;
        }
        URI uri = parseOrNull(url);
        if (uri == null) {
            return Decision.BLOCK;
        }
        String scheme = uri.getScheme();
        if (scheme == null) {
            return Decision.BLOCK;
        }
        scheme = scheme.toLowerCase(Locale.ROOT);
        if (!"http".equals(scheme) && !"https".equals(scheme)) {
            return Decision.BLOCK;
        }
        if (uri.getRawUserInfo() != null) {
            return Decision.BLOCK;
        }
        String host = uri.getHost();
        if (host == null || host.isEmpty()) {
            return Decision.BLOCK;
        }
        return Decision.EXTERNAL_BROWSER;
    }

    private static int effectivePort(URI uri) {
        int port = uri.getPort();
        return port == -1 ? 443 : port;
    }

    private static URI parseOrNull(String value) {
        if (value == null) {
            return null;
        }
        try {
            return new URI(value);
        } catch (URISyntaxException e) {
            return null;
        }
    }
}
