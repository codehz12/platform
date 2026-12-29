package com.platform.pwa.shell;

import android.Manifest;
import android.annotation.SuppressLint;
import android.app.Activity;
import android.app.DownloadManager;
import android.content.ActivityNotFoundException;
import android.content.ClipData;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ActivityInfo;
import android.content.pm.ApplicationInfo;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.graphics.Bitmap;
import android.graphics.Color;
import android.graphics.Insets;
import android.net.Uri;
import android.net.http.SslError;
import android.os.Build;
import android.os.Bundle;
import android.os.Environment;
import android.view.Gravity;
import android.view.View;
import android.view.WindowInsets;
import android.webkit.CookieManager;
import android.webkit.DownloadListener;
import android.webkit.MimeTypeMap;
import android.webkit.RenderProcessGoneDetail;
import android.webkit.SslErrorHandler;
import android.webkit.URLUtil;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceError;
import android.webkit.WebResourceRequest;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.FrameLayout;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.LinkedHashSet;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Native WebView hybrid shell for the Platform PWA.
 *
 * <p>Loads only the HTTPS origin baked into the manifest, keeps the WebView
 * locked down, delegates file selection to SAF, HTTP(S) downloads to
 * DownloadManager and PWA Blob saves to the token-gated {@link NativeBridge}.
 * A shared http/https URL (ACTION_SEND text/plain) is appended to the PWA
 * start URL as the encoded {@code #web-download=} fragment; the WebView
 * itself still navigates only to the baked-in origin.</p>
 */
public final class MainActivity extends Activity {

    private static final String START_URL_META = "com.platform.pwa.shell.START_URL";
    private static final int REQUEST_FILE_CHOOSER = 1001;
    private static final int REQUEST_NOTIFICATIONS = 1002;
    private static final int MAX_FILE_CHOOSER_RESULTS = 50;
    private static final int MAX_COOKIE_HEADER_CHARS = 32 * 1024;
    private static final int BACKGROUND_COLOR = Color.rgb(0x11, 0x18, 0x27);
    private static final Pattern PICKER_MIME = Pattern.compile(
            "[A-Za-z0-9!#$&^_.+*-]+/[A-Za-z0-9!#$&^_.+*-]+");

    private WebView webView;
    private NativeBridge nativeBridge;
    private ValueCallback<Uri[]> pendingFileChooser;
    private String startUrl;
    private boolean pageLoadFailed;
    private boolean notificationPermissionRequested;
    private Object backCallback;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);

        // Remote debugging is compiled into the WebView, so enable it only for
        // debuggable builds. Release builds keep the default (disabled).
        if (isDebuggable()) {
            try {
                WebView.setWebContentsDebuggingEnabled(true);
            } catch (RuntimeException ignored) {
                // No provider: handled below.
            }
        }

        String configuredStartUrl = readStartUrl();
        if (configuredStartUrl == null) {
            showFatal("This build has no valid start URL. "
                    + "Rebuild with -PnativeStartUrl=https://<host>/.");
            registerBackCallback();
            return;
        }
        startUrl = configuredStartUrl;

        WebView created = null;
        try {
            created = new WebView(this);
        } catch (RuntimeException | LinkageError e) {
            // Missing/disabled WebView provider, or a provider that cannot
            // initialize. Do not fall back to an insecure URL or another engine.
            created = null;
        }
        if (created == null) {
            showFatal("Android System WebView is not available on this device. "
                    + "Install or enable it, or use the Platform TWA app.");
            registerBackCallback();
            return;
        }

        webView = created;
        configureWebView(webView);
        nativeBridge = new NativeBridge(getApplicationContext());
        webView.addJavascriptInterface(nativeBridge, NativeBridge.JS_OBJECT_NAME);
        webView.setWebViewClient(new ShellWebViewClient());
        webView.setWebChromeClient(new ShellChromeClient());
        webView.setDownloadListener(new ShellDownloadListener());
        // Android 15+ enforces edge-to-edge for targetSdk 35/36. Wrap the
        // WebView and inset the wrapper by the system bars, display cutout and
        // IME so the PWA never draws underneath the status/navigation bars or
        // keyboard on phones, tablets, foldables and split-screen windows.
        FrameLayout root = new FrameLayout(this);
        root.setBackgroundColor(BACKGROUND_COLOR);
        root.addView(webView, new FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.MATCH_PARENT));
        applySystemBarInsets(root);
        setContentView(root);
        registerBackCallback();
        // A share intent received at launch is consumed once. Recreations
        // (savedInstanceState != null) keep the plain start URL so a process
        // death cannot silently replay an old download request.
        String initialUrl = startUrl;
        if (savedInstanceState == null) {
            String sharedLoadUrl = shareLoadUrlFrom(getIntent());
            if (sharedLoadUrl != null) {
                initialUrl = sharedLoadUrl;
            }
        }
        webView.loadUrl(initialUrl);
        startKeepAlive();
    }

    private void startKeepAlive() {
        if (!notificationPermissionRequested
                && Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)
                        != PackageManager.PERMISSION_GRANTED) {
            notificationPermissionRequested = true;
            requestPermissions(
                    new String[]{Manifest.permission.POST_NOTIFICATIONS},
                    REQUEST_NOTIFICATIONS);
        }
        PlatformKeepAliveService.start(this);
    }

    // --- Share Target URL (ACTION_SEND text/plain) ------------------------------

    @Override
    protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        setIntent(intent);
        handleNewIntent(intent);
    }

    private void handleNewIntent(Intent intent) {
        String target = shareLoadUrlFrom(intent);
        WebView view = webView;
        if (target == null || view == null) {
            // Non-share intents and shares without an http/https URL keep the
            // current page (a fresh launch already uses the normal start URL).
            return;
        }
        String current;
        try {
            current = view.getUrl();
        } catch (RuntimeException e) {
            current = null;
        }
        if (target.equals(current)) {
            // Same pending fragment: avoid a duplicate load loop.
            return;
        }
        try {
            view.loadUrl(target);
        } catch (RuntimeException e) {
            toast("Unable to open shared link");
        }
    }

    /**
     * Returns the same-origin load URL for an ACTION_SEND text/plain intent,
     * or null when the intent is not a share or contains no valid http/https
     * URL. Only the first URL in EXTRA_TEXT is used; its value is percent-
     * encoded into the fragment of the validated start origin.
     */
    private String shareLoadUrlFrom(Intent intent) {
        if (intent == null || !Intent.ACTION_SEND.equals(intent.getAction())) {
            return null;
        }
        CharSequence shared;
        try {
            shared = intent.getCharSequenceExtra(Intent.EXTRA_TEXT);
        } catch (RuntimeException e) {
            return null;
        }
        if (shared == null) {
            return null;
        }
        String sharedUrl = ShareTargetPolicy.extractFirstHttpUrl(shared.toString());
        if (sharedUrl == null) {
            return null;
        }
        return ShareTargetPolicy.buildShareLoadUrl(startUrl, sharedUrl);
    }

    @SuppressWarnings("deprecation")
    private void applySystemBarInsets(View root) {
        root.setOnApplyWindowInsetsListener((view, insets) -> {
            int left;
            int top;
            int right;
            int bottom;
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                Insets bars = insets.getInsets(
                        WindowInsets.Type.systemBars()
                                | WindowInsets.Type.displayCutout()
                                | WindowInsets.Type.ime());
                left = bars.left;
                top = bars.top;
                right = bars.right;
                bottom = bars.bottom;
            } else {
                left = insets.getSystemWindowInsetLeft();
                top = insets.getSystemWindowInsetTop();
                right = insets.getSystemWindowInsetRight();
                bottom = insets.getSystemWindowInsetBottom();
            }
            view.setPadding(left, top, right, bottom);
            return insets;
        });
        root.requestApplyInsets();
    }

    private boolean isDebuggable() {
        return (getApplicationInfo().flags & ApplicationInfo.FLAG_DEBUGGABLE) != 0;
    }

    /**
     * Builds the token-free {@code window.__platformNativeClientInfo} script
     * injected into the main PWA origin. versionCode is a JSON number (long):
     * API 28+ uses getLongVersionCode(), API 26-27 the legacy versionCode.
     * Returns null when package info cannot be read (the hint is optional).
     */
    private String clientInfoScript() {
        try {
            PackageInfo info = getPackageManager().getPackageInfo(getPackageName(), 0);
            long versionCode = Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                    ? info.getLongVersionCode()
                    : legacyVersionCode(info);
            JSONObject clientInfo = new JSONObject();
            clientInfo.put("package", getPackageName());
            clientInfo.put("versionName", info.versionName == null ? "" : info.versionName);
            clientInfo.put("versionCode", versionCode);
            return "window.__platformNativeClientInfo=" + clientInfo + ";";
        } catch (PackageManager.NameNotFoundException | JSONException | RuntimeException e) {
            return null;
        }
    }

    @SuppressWarnings("deprecation")
    private static long legacyVersionCode(PackageInfo info) {
        return info.versionCode;
    }

    @SuppressWarnings("deprecation")
    private String readStartUrl() {
        try {
            ActivityInfo info = getPackageManager()
                    .getActivityInfo(getComponentName(), PackageManager.GET_META_DATA);
            Bundle metaData = info.metaData;
            String raw = metaData == null ? null : metaData.getString(START_URL_META);
            if (raw == null) {
                return null;
            }
            // Re-validate the build-time value at runtime.
            return OriginPolicy.canonicalizeStartUrl(raw);
        } catch (PackageManager.NameNotFoundException | RuntimeException e) {
            return null;
        }
    }

    @SuppressLint("SetJavaScriptEnabled")
    @SuppressWarnings("deprecation")
    private void configureWebView(WebView view) {
        view.setBackgroundColor(BACKGROUND_COLOR);
        view.setOverScrollMode(android.view.View.OVER_SCROLL_NEVER);

        WebSettings settings = view.getSettings();
        settings.setJavaScriptEnabled(true);
        settings.setDomStorageEnabled(true);
        settings.setDatabaseEnabled(true);
        settings.setAllowFileAccess(false);
        settings.setAllowContentAccess(false);
        settings.setAllowFileAccessFromFileURLs(false);
        settings.setAllowUniversalAccessFromFileURLs(false);
        settings.setMixedContentMode(WebSettings.MIXED_CONTENT_NEVER_ALLOW);
        settings.setSafeBrowsingEnabled(true);
        settings.setMediaPlaybackRequiresUserGesture(true);
        settings.setSupportMultipleWindows(false);
        settings.setJavaScriptCanOpenWindowsAutomatically(false);
    }

    private void showFatal(String message) {
        TextView text = new TextView(this);
        text.setText(message);
        text.setTextColor(Color.WHITE);
        text.setTextSize(16f);
        text.setGravity(Gravity.CENTER);
        int padding = Math.round(24 * getResources().getDisplayMetrics().density);
        text.setPadding(padding, padding, padding, padding);
        text.setBackgroundColor(BACKGROUND_COLOR);
        setContentView(text);
    }

    // --- lifecycle -------------------------------------------------------------

    @Override
    protected void onPause() {
        super.onPause();
        WebView view = webView;
        if (view != null) {
            try {
                view.onPause();
            } catch (RuntimeException ignored) {
                // WebView already torn down.
            }
        }
    }

    @Override
    protected void onResume() {
        super.onResume();
        WebView view = webView;
        if (view != null) {
            try {
                view.onResume();
                view.evaluateJavascript(
                        "window.__platformOnForeground && window.__platformOnForeground()",
                        null);
            } catch (RuntimeException ignored) {
                // WebView already torn down or the page has not mounted its bridge.
            }
        }
        // If the user paused keep-alive from the notification while in another
        // app, resuming Platform restores the default foreground-service state.
        startKeepAlive();
    }

    @Override
    protected void onDestroy() {
        releasePendingFileChooser(null);
        unregisterBackCallback();
        cleanupWebView();
        if (isFinishing()) {
            PlatformKeepAliveService.stop(this);
        }
        super.onDestroy();
    }

    @Override
    public void onRequestPermissionsResult(
            int requestCode, String[] permissions, int[] grantResults) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        if (requestCode == REQUEST_NOTIFICATIONS
                && (grantResults.length == 0
                        || grantResults[0] != PackageManager.PERMISSION_GRANTED)) {
            Toast.makeText(
                    this,
                    "未授予通知权限，后台保活通知可能不可见",
                    Toast.LENGTH_SHORT).show();
        }
    }

    private void cleanupWebView() {
        releasePendingFileChooser(null);
        WebView view = webView;
        webView = null;
        if (view == null) {
            return;
        }
        try {
            view.stopLoading();
        } catch (RuntimeException ignored) {
            // Best-effort teardown.
        }
        try {
            view.setWebChromeClient(null);
            view.setWebViewClient(null);
            view.setDownloadListener(null);
        } catch (RuntimeException ignored) {
            // Best-effort teardown.
        }
        try {
            view.removeJavascriptInterface(NativeBridge.JS_OBJECT_NAME);
        } catch (RuntimeException ignored) {
            // Best-effort teardown.
        }
        NativeBridge bridge = nativeBridge;
        nativeBridge = null;
        if (bridge != null) {
            bridge.shutdown();
        }
        try {
            view.onPause();
        } catch (RuntimeException ignored) {
            // Best-effort teardown.
        }
        try {
            view.removeAllViews();
        } catch (RuntimeException ignored) {
            // Best-effort teardown.
        }
        try {
            view.destroy();
        } catch (RuntimeException ignored) {
            // Best-effort teardown.
        }
    }

    // --- back handling ----------------------------------------------------------

    @SuppressWarnings("deprecation")
    @Override
    public void onBackPressed() {
        if (navigateBackIfPossible()) {
            return;
        }
        super.onBackPressed();
    }

    private boolean navigateBackIfPossible() {
        WebView view = webView;
        if (view != null) {
            try {
                if (view.canGoBack()) {
                    view.goBack();
                    return true;
                }
            } catch (RuntimeException ignored) {
                // Fall through to finish.
            }
        }
        return false;
    }

    private void handleBack() {
        if (!navigateBackIfPossible()) {
            finish();
        }
    }

    private void registerBackCallback() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            backCallback = BackApi33.register(this, this::handleBack);
        }
    }

    private void unregisterBackCallback() {
        if (backCallback != null && Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            BackApi33.unregister(this, backCallback);
            backCallback = null;
        }
    }

    /** Keeps API 33+ back classes out of the API 26-32 code paths. */
    private static final class BackApi33 {
        static Object register(Activity activity, Runnable action) {
            android.window.OnBackInvokedCallback callback = action::run;
            activity.getOnBackInvokedDispatcher().registerOnBackInvokedCallback(
                    android.window.OnBackInvokedDispatcher.PRIORITY_DEFAULT, callback);
            return callback;
        }

        static void unregister(Activity activity, Object callback) {
            if (callback instanceof android.window.OnBackInvokedCallback) {
                activity.getOnBackInvokedDispatcher().unregisterOnBackInvokedCallback(
                        (android.window.OnBackInvokedCallback) callback);
            }
        }
    }

    // --- WebView navigation / errors -------------------------------------------

    private final class ShellWebViewClient extends WebViewClient {

        @Override
        public boolean onRenderProcessGone(WebView view, RenderProcessGoneDetail detail) {
            if (view != webView) {
                return true;
            }
            // A crashed renderer leaves this WebView unusable. Tear it down so the
            // app does not continue with a dead view, and show a static message.
            cleanupWebView();
            showFatal("WebView stopped unexpectedly. Reopen Platform Native.");
            return true;
        }

        @Override
        public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
            if (request == null) {
                return true;
            }
            if (!request.isForMainFrame()) {
                // Never intercept iframes: app-origin frames (DSH/code-server)
                // must load untouched, and file/content access is disabled in
                // WebSettings. External http(s) iframes remain the WebView's
                // decision (mixed content is already blocked).
                return false;
            }
            Uri uri = request.getUrl();
            String target = uri == null ? null : uri.toString();
            OriginPolicy.Decision decision =
                    OriginPolicy.classifyMainFrameNavigation(target, startUrl);
            if (decision == OriginPolicy.Decision.ALLOW) {
                return false;
            }
            if (decision == OriginPolicy.Decision.EXTERNAL_BROWSER) {
                openInBrowser(target);
                return true;
            }
            return true;
        }

        @Override
        public void onPageStarted(WebView view, String url, Bitmap favicon) {
            super.onPageStarted(view, url, favicon);
            if (view != webView) {
                return;
            }
            pageLoadFailed = false;
            NativeBridge bridge = nativeBridge;
            if (bridge != null) {
                bridge.invalidateForNavigation();
            }
        }

        @Override
        public void onPageFinished(WebView view, String url) {
            super.onPageFinished(view, url);
            if (view != webView) {
                return;
            }
            String current = view.getUrl();
            NativeBridge bridge = nativeBridge;
            if (bridge == null) {
                return;
            }
            if (pageLoadFailed || !OriginPolicy.isSameOrigin(current, startUrl)) {
                bridge.invalidateForNavigation();
                return;
            }
            String token = bridge.issueToken();
            String script = "window.__platformNativeToken=" + JSONObject.quote(token) + ";";
            try {
                view.evaluateJavascript(script, null);
            } catch (RuntimeException e) {
                bridge.invalidateForNavigation();
            }
            // Token-free client info for the PWA's update check. Notification of
            // the native app's package/version only; a failed injection is
            // harmless and must not invalidate the page token above.
            String clientInfoScript = clientInfoScript();
            if (clientInfoScript != null) {
                try {
                    view.evaluateJavascript(clientInfoScript, null);
                } catch (RuntimeException ignored) {
                    // Optional hint; the page can still fall back to normal
                    // PWA behavior without native APK updates.
                }
            }
        }

        @Override
        public void onReceivedError(
                WebView view, WebResourceRequest request, WebResourceError error) {
            if (request != null && request.isForMainFrame()) {
                pageLoadFailed = true;
                NativeBridge bridge = nativeBridge;
                if (bridge != null) {
                    bridge.invalidateForNavigation();
                }
            }
        }

        @Override
        public void onReceivedSslError(WebView view, SslErrorHandler handler, SslError error) {
            // Never call handler.proceed(); a TLS failure cancels the load.
            handler.cancel();
            pageLoadFailed = true;
            NativeBridge bridge = nativeBridge;
            if (bridge != null) {
                bridge.invalidateForNavigation();
            }
            toast("Secure connection failed");
        }
    }

    private void openInBrowser(String url) {
        try {
            Intent intent = new Intent(Intent.ACTION_VIEW, Uri.parse(url));
            intent.addCategory(Intent.CATEGORY_BROWSABLE);
            startActivity(intent);
        } catch (ActivityNotFoundException | SecurityException | IllegalArgumentException e) {
            toast("No browser available");
        }
    }

    // --- file chooser (SAF) -----------------------------------------------------

    private final class ShellChromeClient extends WebChromeClient {
        @Override
        public boolean onShowFileChooser(
                WebView view,
                ValueCallback<Uri[]> filePathCallback,
                FileChooserParams fileChooserParams) {
            // Only one chooser may be pending. Release the old callback before
            // starting a new one so the web page is never left waiting.
            releasePendingFileChooser(null);
            if (filePathCallback == null) {
                return false;
            }

            boolean multiple = fileChooserParams != null
                    && fileChooserParams.getMode() == FileChooserParams.MODE_OPEN_MULTIPLE;
            String[] mimeTypes = mimeTypesFrom(fileChooserParams);

            Intent documentIntent = new Intent(Intent.ACTION_OPEN_DOCUMENT);
            documentIntent.addCategory(Intent.CATEGORY_OPENABLE);
            configurePickerMime(documentIntent, mimeTypes);
            if (multiple) {
                documentIntent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true);
            }

            pendingFileChooser = filePathCallback;
            try {
                startActivityForResult(documentIntent, REQUEST_FILE_CHOOSER);
                return true;
            } catch (ActivityNotFoundException e) {
                // Some devices lack a DocumentsUI handler; try GET_CONTENT.
                Intent contentIntent = new Intent(Intent.ACTION_GET_CONTENT);
                contentIntent.addCategory(Intent.CATEGORY_OPENABLE);
                configurePickerMime(contentIntent, mimeTypes);
                if (multiple) {
                    contentIntent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true);
                }
                try {
                    startActivityForResult(contentIntent, REQUEST_FILE_CHOOSER);
                    return true;
                } catch (ActivityNotFoundException | SecurityException fallbackError) {
                    releasePendingFileChooser(null);
                    toast("No file picker available");
                    return false;
                }
            } catch (SecurityException e) {
                releasePendingFileChooser(null);
                toast("No file picker available");
                return false;
            }
        }
    }

    private static void configurePickerMime(Intent intent, String[] mimeTypes) {
        if (mimeTypes.length == 1) {
            intent.setType(mimeTypes[0]);
        } else {
            intent.setType("*/*");
            intent.putExtra(Intent.EXTRA_MIME_TYPES, mimeTypes);
        }
    }

    private static String[] mimeTypesFrom(WebChromeClient.FileChooserParams params) {
        LinkedHashSet<String> mimes = new LinkedHashSet<>();
        if (params != null) {
            String[] acceptTypes = params.getAcceptTypes();
            if (acceptTypes != null) {
                for (String raw : acceptTypes) {
                    if (raw == null) {
                        continue;
                    }
                    String value = raw.trim();
                    if (value.isEmpty()) {
                        continue;
                    }
                    if ("*/*".equals(value)) {
                        return new String[]{"*/*"};
                    }
                    if (value.indexOf('/') >= 0) {
                        if (PICKER_MIME.matcher(value).matches()) {
                            mimes.add(value.toLowerCase(Locale.ROOT));
                        }
                    } else {
                        String extension = value.startsWith(".") ? value.substring(1) : value;
                        String mime = MimeTypeMap.getSingleton()
                                .getMimeTypeFromExtension(extension.toLowerCase(Locale.ROOT));
                        if (mime != null) {
                            mimes.add(mime.toLowerCase(Locale.ROOT));
                        }
                    }
                }
            }
        }
        if (mimes.isEmpty()) {
            return new String[]{"*/*"};
        }
        return mimes.toArray(new String[0]);
    }

    private void releasePendingFileChooser(Uri[] result) {
        ValueCallback<Uri[]> callback = pendingFileChooser;
        pendingFileChooser = null;
        if (callback != null) {
            callback.onReceiveValue(result);
        }
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        if (requestCode == REQUEST_FILE_CHOOSER) {
            releasePendingFileChooser(collectFileChooserResult(resultCode, data));
            return;
        }
        super.onActivityResult(requestCode, resultCode, data);
    }

    private static Uri[] collectFileChooserResult(int resultCode, Intent data) {
        if (resultCode != Activity.RESULT_OK || data == null) {
            return null;
        }
        LinkedHashSet<Uri> results = new LinkedHashSet<>();
        addContentUri(results, data.getData());
        ClipData clipData = data.getClipData();
        if (clipData != null) {
            for (int i = 0; i < clipData.getItemCount()
                    && results.size() < MAX_FILE_CHOOSER_RESULTS; i++) {
                ClipData.Item item = clipData.getItemAt(i);
                if (item != null) {
                    addContentUri(results, item.getUri());
                }
            }
        }
        return results.isEmpty() ? null : results.toArray(new Uri[0]);
    }

    private static void addContentUri(LinkedHashSet<Uri> results, Uri uri) {
        if (uri == null || results.size() >= MAX_FILE_CHOOSER_RESULTS) {
            return;
        }
        String scheme = uri.getScheme();
        if ("content".equalsIgnoreCase(scheme)) {
            results.add(uri);
        }
    }

    // --- HTTP(S) downloads via DownloadManager ---------------------------------

    private final class ShellDownloadListener implements DownloadListener {
        @Override
        public void onDownloadStart(
                String url,
                String userAgent,
                String contentDisposition,
                String mimetype,
                long contentLength) {
            Uri uri;
            try {
                uri = Uri.parse(url);
            } catch (RuntimeException e) {
                toast("Download failed");
                return;
            }
            String scheme = uri.getScheme();
            if (scheme == null
                    || (!"http".equalsIgnoreCase(scheme) && !"https".equalsIgnoreCase(scheme))) {
                // blob:/data: website downloads are not handled here; the
                // PWA's Blob saves use the PlatformNative bridge instead.
                toast("Unsupported download link");
                return;
            }
            String host = uri.getHost();
            if (host == null || host.isEmpty()) {
                toast("Download failed");
                return;
            }

            String fileName = BridgePolicy.sanitizeDisplayName(
                    URLUtil.guessFileName(url, contentDisposition, mimetype));
            try {
                DownloadManager manager =
                        (DownloadManager) getSystemService(Context.DOWNLOAD_SERVICE);
                if (manager == null) {
                    toast("Download manager unavailable");
                    return;
                }
                DownloadManager.Request request = new DownloadManager.Request(uri);
                request.setTitle(fileName);
                request.setNotificationVisibility(
                        DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED);
                request.setDestinationInExternalPublicDir(
                        Environment.DIRECTORY_DOWNLOADS, fileName);
                String cookie = safeCookieHeader(url);
                if (!cookie.isEmpty()) {
                    request.addRequestHeader("Cookie", cookie);
                }
                manager.enqueue(request);
                toast("Download started");
            } catch (RuntimeException e) {
                // Includes SecurityException/IllegalArgumentException; never
                // log the URL, cookie or host path.
                toast("Download failed");
            }
        }
    }

    /** CookieManager value for the download URL, stripped of CR/LF/controls. */
    private static String safeCookieHeader(String url) {
        try {
            String cookie = CookieManager.getInstance().getCookie(url);
            if (cookie == null || cookie.isEmpty() || cookie.length() > MAX_COOKIE_HEADER_CHARS) {
                return "";
            }
            StringBuilder cleaned = new StringBuilder(cookie.length());
            for (int i = 0; i < cookie.length(); i++) {
                char c = cookie.charAt(i);
                if (c == '\r' || c == '\n' || c < 0x20 || c == 0x7f) {
                    continue;
                }
                cleaned.append(c);
            }
            return cleaned.toString();
        } catch (RuntimeException e) {
            return "";
        }
    }

    private void toast(String message) {
        Toast.makeText(this, message, Toast.LENGTH_SHORT).show();
    }
}
