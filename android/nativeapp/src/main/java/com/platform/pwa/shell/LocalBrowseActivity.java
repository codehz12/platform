package com.platform.pwa.shell;

import android.annotation.SuppressLint;
import android.app.Activity;
import android.app.AlertDialog;
import android.app.DownloadManager;
import android.content.ActivityNotFoundException;
import android.content.ClipData;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ApplicationInfo;
import android.graphics.Bitmap;
import android.graphics.Color;
import android.graphics.Insets;
import android.net.Uri;
import android.net.http.SslError;
import android.os.Build;
import android.os.Bundle;
import android.os.Environment;
import android.text.InputType;
import android.view.Gravity;
import android.view.View;
import android.view.WindowInsets;
import android.view.inputmethod.EditorInfo;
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
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import java.io.File;
import java.util.ArrayList;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.regex.Pattern;

/**
 * Minimal local "send to web" browser used by the native shell.
 *
 * <p>Runs in the dedicated {@code :transfer} process with its own WebView
 * data directory and no JavaScript bridge. It is a plain http/https browser
 * (external sites are not intercepted) that additionally exposes staged
 * PWA files to {@code <input type=file>} through the read-only
 * {@link TransferFileProvider}. No URL, file name or cookie is logged.</p>
 */
public final class LocalBrowseActivity extends Activity {

    /** Reserved intent extra for an initial http/https URL (internal only). */
    public static final String EXTRA_URL = "url";

    private static final int REQUEST_FILE_CHOOSER = 1001;
    private static final int MAX_FILE_CHOOSER_RESULTS = 50;
    private static final int MAX_COOKIE_HEADER_CHARS = 32 * 1024;
    private static final int BACKGROUND_COLOR = Color.rgb(0x11, 0x18, 0x27);
    private static final String DATA_DIR_SUFFIX = "transfer";
    private static final Pattern PICKER_MIME = Pattern.compile(
            "[A-Za-z0-9!#$&^_.+*-]+/[A-Za-z0-9!#$&^_.+*-]+");

    /** setDataDirectorySuffix may be called once per process. */
    private static boolean dataDirectorySuffixSet;

    private WebView webView;
    private EditText urlInput;
    private TransferStore transfers;
    private ValueCallback<Uri[]> pendingFileChooser;
    private boolean pendingMultiple;
    private String[] pendingMimeTypes = new String[]{"*/*"};
    private AlertDialog chooserDialog;
    private Object backCallback;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);

        // Must be called before this process creates its first WebView. The
        // separate :transfer process plus a distinct data directory keeps
        // cookies/localStorage isolated from the PWA WebView.
        configureWebDataDirectory();
        if (isDebuggable()) {
            try {
                WebView.setWebContentsDebuggingEnabled(true);
            } catch (RuntimeException ignored) {
                // No provider: handled by the WebView creation failure below.
            }
        }

        transfers = new TransferStore(
                new File(getFilesDir(), TransferPolicy.DIR_NAME), false);

        WebView created = null;
        try {
            created = new WebView(this);
        } catch (RuntimeException | LinkageError e) {
            created = null;
        }
        if (created == null) {
            showFatal("Android System WebView is not available on this device.");
            registerBackCallback();
            return;
        }
        webView = created;
        configureWebView(webView);
        webView.setWebViewClient(new BrowseWebViewClient());
        webView.setWebChromeClient(new BrowseChromeClient());
        webView.setDownloadListener(new BrowseDownloadListener());

        LinearLayout root = buildUi(webView);
        applySystemBarInsets(root);
        setContentView(root);
        registerBackCallback();

        webView.loadUrl(resolveInitialUrl(getIntent()));
    }

    private static void configureWebDataDirectory() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P && !dataDirectorySuffixSet) {
            try {
                WebView.setDataDirectorySuffix(DATA_DIR_SUFFIX);
            } catch (RuntimeException ignored) {
                // Already set (or another WebView exists in this process); the
                // dedicated process still isolates this browser's storage.
            }
            dataDirectorySuffixSet = true;
        }
    }

    private String resolveInitialUrl(Intent intent) {
        if (intent != null) {
            try {
                String extra = intent.getStringExtra(EXTRA_URL);
                if (extra != null) {
                    String trimmed = extra.trim();
                    if (UrlPolicy.isValidHttpUrl(trimmed)) {
                        return trimmed;
                    }
                }
            } catch (RuntimeException ignored) {
                // Malformed extra: fall back to the blank page.
            }
        }
        return LocalBrowsePolicy.ABOUT_BLANK;
    }

    // --- minimal browser UI -----------------------------------------------------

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

    private LinearLayout buildUi(WebView view) {
        int padding = Math.round(6 * getResources().getDisplayMetrics().density);

        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(BACKGROUND_COLOR);

        LinearLayout urlRow = new LinearLayout(this);
        urlRow.setOrientation(LinearLayout.HORIZONTAL);
        urlRow.setGravity(Gravity.CENTER_VERTICAL);
        urlRow.setPadding(padding, padding, padding, padding);

        urlInput = new EditText(this);
        urlInput.setSingleLine(true);
        urlInput.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
        urlInput.setImeOptions(EditorInfo.IME_ACTION_GO);
        urlInput.setHint("https://...");
        urlInput.setTextColor(Color.WHITE);
        urlInput.setHintTextColor(Color.rgb(0x9c, 0xa3, 0xaf));
        urlInput.setOnEditorActionListener((v, actionId, event) -> {
            if (actionId == EditorInfo.IME_ACTION_GO || actionId == EditorInfo.IME_ACTION_DONE) {
                loadEnteredUrl();
                return true;
            }
            return false;
        });
        urlRow.addView(urlInput, new LinearLayout.LayoutParams(
                0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f));

        Button go = new Button(this);
        go.setText("Go");
        go.setOnClickListener(v -> loadEnteredUrl());
        urlRow.addView(go);
        root.addView(urlRow);

        LinearLayout navRow = new LinearLayout(this);
        navRow.setOrientation(LinearLayout.HORIZONTAL);
        navRow.setPadding(padding, 0, padding, padding);

        Button back = new Button(this);
        back.setText("Back");
        back.setOnClickListener(v -> handleBack());
        navRow.addView(back);

        Button reload = new Button(this);
        reload.setText("Reload");
        reload.setOnClickListener(v -> {
            WebView current = webView;
            if (current != null) {
                try {
                    current.reload();
                } catch (RuntimeException ignored) {
                    // Renderer gone; handled by onRenderProcessGone.
                }
            }
        });
        navRow.addView(reload);
        root.addView(navRow);

        root.addView(view, new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        return root;
    }

    private void loadEnteredUrl() {
        String raw = urlInput == null || urlInput.getText() == null
                ? null
                : urlInput.getText().toString();
        String normalized = LocalBrowsePolicy.normalizeEntryUrl(raw);
        if (normalized == null) {
            toast("Only http/https addresses are supported");
            return;
        }
        urlInput.setText(normalized);
        urlInput.setSelection(normalized.length());
        WebView view = webView;
        if (view == null) {
            return;
        }
        try {
            view.loadUrl(normalized);
        } catch (RuntimeException e) {
            toast("Page load failed");
        }
    }

    private void updateAddress(String url) {
        if (urlInput == null) {
            return;
        }
        if (url == null || LocalBrowsePolicy.ABOUT_BLANK.equalsIgnoreCase(url.trim())) {
            urlInput.setText("");
            return;
        }
        String address = LocalBrowsePolicy.displayAddress(url);
        if (!address.isEmpty()) {
            urlInput.setText(address);
            urlInput.setSelection(address.length());
        }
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

    private boolean isDebuggable() {
        return (getApplicationInfo().flags & ApplicationInfo.FLAG_DEBUGGABLE) != 0;
    }

    @SuppressLint("SetJavaScriptEnabled")
    @SuppressWarnings("deprecation")
    private void configureWebView(WebView view) {
        view.setBackgroundColor(BACKGROUND_COLOR);
        view.setOverScrollMode(View.OVER_SCROLL_NEVER);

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

    // --- lifecycle / back -------------------------------------------------------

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
            } catch (RuntimeException ignored) {
                // WebView already torn down.
            }
        }
    }

    @Override
    protected void onDestroy() {
        unregisterBackCallback();
        cleanupWebView();
        super.onDestroy();
    }

    private void cleanupWebView() {
        releasePendingFileChooser(null);
        dismissChooserDialog();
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

    @SuppressWarnings("deprecation")
    @Override
    public void onBackPressed() {
        if (cancelChooserDialog()) {
            return;
        }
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
        if (cancelChooserDialog()) {
            return;
        }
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

    private final class BrowseWebViewClient extends WebViewClient {

        @Override
        public boolean onRenderProcessGone(WebView view, RenderProcessGoneDetail detail) {
            if (view != webView) {
                return true;
            }
            cleanupWebView();
            toast("Web view stopped unexpectedly");
            finish();
            return true;
        }

        @Override
        public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
            if (request == null) {
                return true;
            }
            Uri uri = request.getUrl();
            String target = uri == null ? null : uri.toString();
            // Plain http/https (same-site and cross-site) is the browser's job;
            // only non-web schemes are rejected.
            return !LocalBrowsePolicy.isAllowedNavigation(target);
        }

        @Override
        public void onPageStarted(WebView view, String url, Bitmap favicon) {
            super.onPageStarted(view, url, favicon);
            if (view == webView) {
                updateAddress(url);
            }
        }

        @Override
        public void onPageFinished(WebView view, String url) {
            super.onPageFinished(view, url);
            if (view == webView) {
                updateAddress(url);
            }
        }

        @Override
        public void onReceivedError(
                WebView view, WebResourceRequest request, WebResourceError error) {
            if (request != null && request.isForMainFrame()) {
                toast("Page load failed");
            }
        }

        @Override
        public void onReceivedSslError(WebView view, SslErrorHandler handler, SslError error) {
            // Never proceed past a TLS failure.
            handler.cancel();
            toast("Secure connection failed");
        }
    }

    // --- file chooser (SAF + staged PWA files) ---------------------------------

    private final class BrowseChromeClient extends WebChromeClient {
        @Override
        public boolean onShowFileChooser(
                WebView view,
                ValueCallback<Uri[]> filePathCallback,
                FileChooserParams fileChooserParams) {
            // One chooser at a time: release the previous page callback, then
            // dismiss any chooser dialog that is still showing.
            releasePendingFileChooser(null);
            dismissChooserDialog();
            if (filePathCallback == null) {
                return false;
            }
            pendingFileChooser = filePathCallback;
            pendingMultiple = fileChooserParams != null
                    && fileChooserParams.getMode() == FileChooserParams.MODE_OPEN_MULTIPLE;
            pendingMimeTypes = mimeTypesFrom(fileChooserParams);

            List<TransferPolicy.Entry> staged;
            try {
                staged = transfers == null
                        ? new ArrayList<>()
                        : transfers.list();
            } catch (RuntimeException e) {
                staged = new ArrayList<>();
            }
            if (staged.isEmpty()) {
                if (launchSystemPicker()) {
                    return true;
                }
                releasePendingFileChooser(null);
                toast("No file picker available");
                return false;
            }
            showStagedChooser(staged);
            return true;
        }
    }

    private void showStagedChooser(List<TransferPolicy.Entry> staged) {
        final String[] items = new String[staged.size() + 1];
        items[0] = "本地文件";
        for (int i = 0; i < staged.size(); i++) {
            TransferPolicy.Entry entry = staged.get(i);
            items[i + 1] = "服务器文件: " + entry.name
                    + " (" + TransferPolicy.formatSize(entry.size) + ")";
        }
        final List<TransferPolicy.Entry> snapshot = new ArrayList<>(staged);
        AlertDialog dialog = new AlertDialog.Builder(this)
                .setTitle("选择文件")
                .setItems(items, (d, which) -> {
                    if (which == 0) {
                        // Local files keep the system multi-select picker.
                        if (!launchSystemPicker()) {
                            releasePendingFileChooser(null);
                            toast("No file picker available");
                        }
                        return;
                    }
                    int index = which - 1;
                    if (index < 0 || index >= snapshot.size()) {
                        releasePendingFileChooser(null);
                        return;
                    }
                    TransferPolicy.Entry entry = snapshot.get(index);
                    String uriString = TransferPolicy.transferUriForId(entry.id);
                    if (uriString == null) {
                        releasePendingFileChooser(null);
                        return;
                    }
                    Uri uri = Uri.parse(uriString);
                    try {
                        // The provider is not exported, but an explicit
                        // read grant keeps the WebView's content resolver
                        // path working on every supported API level.
                        grantUriPermission(
                                getPackageName(), uri, Intent.FLAG_GRANT_READ_URI_PERMISSION);
                    } catch (RuntimeException ignored) {
                        // Same-UID access still works without the grant.
                    }
                    // Staged/server files are single-select.
                    releasePendingFileChooser(new Uri[]{uri});
                })
                .setOnCancelListener(d -> releasePendingFileChooser(null))
                .create();
        dialog.setOnDismissListener(d -> {
            if (chooserDialog == dialog) {
                chooserDialog = null;
            }
        });
        chooserDialog = dialog;
        dialog.show();
    }

    private boolean cancelChooserDialog() {
        AlertDialog dialog = chooserDialog;
        if (dialog != null && dialog.isShowing()) {
            dialog.cancel();
            return true;
        }
        return false;
    }

    private void dismissChooserDialog() {
        AlertDialog dialog = chooserDialog;
        chooserDialog = null;
        if (dialog != null) {
            try {
                dialog.dismiss();
            } catch (RuntimeException ignored) {
                // Already dismissed.
            }
        }
    }

    private boolean launchSystemPicker() {
        Intent documentIntent = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        documentIntent.addCategory(Intent.CATEGORY_OPENABLE);
        configurePickerMime(documentIntent, pendingMimeTypes);
        if (pendingMultiple) {
            documentIntent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true);
        }
        try {
            startActivityForResult(documentIntent, REQUEST_FILE_CHOOSER);
            return true;
        } catch (ActivityNotFoundException e) {
            // Some devices lack a DocumentsUI handler; try GET_CONTENT.
            Intent contentIntent = new Intent(Intent.ACTION_GET_CONTENT);
            contentIntent.addCategory(Intent.CATEGORY_OPENABLE);
            configurePickerMime(contentIntent, pendingMimeTypes);
            if (pendingMultiple) {
                contentIntent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true);
            }
            try {
                startActivityForResult(contentIntent, REQUEST_FILE_CHOOSER);
                return true;
            } catch (ActivityNotFoundException | SecurityException fallbackError) {
                return false;
            }
        } catch (SecurityException e) {
            return false;
        }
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

    private final class BrowseDownloadListener implements DownloadListener {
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
                // blob:/data: downloads are not automatically fetched back to
                // the PWA; the local page keeps its normal browser behaviour.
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
