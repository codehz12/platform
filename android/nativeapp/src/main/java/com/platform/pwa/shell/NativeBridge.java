package com.platform.pwa.shell;

import android.content.ClipData;
import android.content.ContentResolver;
import android.content.ContentValues;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.os.Environment;
import android.os.Handler;
import android.os.Looper;
import android.provider.MediaStore;
import android.provider.Settings;
import android.system.ErrnoException;
import android.system.Os;
import android.webkit.JavascriptInterface;

import java.io.Closeable;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.MalformedURLException;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.security.SecureRandom;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

/**
 * Save bridge exposed to the page as {@code window.PlatformNative}.
 *
 * <p>Only pages that received the per-load token through
 * {@code window.__platformNativeToken} can save. The bridge never accepts a
 * URI, path, URL, eval or arbitrary file operation: the destination is fixed
 * to Downloads (MediaStore on API 29+, app-specific external Downloads on
 * API 26-28). Methods run on the WebView JavaBridge thread; the save registry
 * is synchronized and bounded. Errors are returned as short {@code ERR:<code>}
 * strings and never contain host paths or stack traces.</p>
 */
public final class NativeBridge {

    public static final String JS_OBJECT_NAME = "PlatformNative";

    public static final String ERR_AUTH = "ERR:AUTH";
    public static final String ERR_INVALID = "ERR:INVALID";
    public static final String ERR_LIMIT = "ERR:LIMIT";
    public static final String ERR_TOO_LARGE = "ERR:TOO_LARGE";
    public static final String ERR_NO_SAVE = "ERR:NO_SAVE";
    public static final String ERR_STORAGE = "ERR:STORAGE";
    public static final String ERR_IO = "ERR:IO";
    public static final String ERR_UNAVAILABLE = "ERR:UNAVAILABLE";
    public static final String ERR_BUSY = UpdatePolicy.ERR_BUSY;
    public static final String ERR_NETWORK = UpdatePolicy.ERR_NETWORK;
    public static final String ERR_HASH = UpdatePolicy.ERR_HASH;
    public static final String ERR_VERSION = UpdatePolicy.ERR_VERSION;
    public static final String ERR_INSTALL = UpdatePolicy.ERR_INSTALL;
    private static final String OK = "ok";
    private static final String STARTED = "started";
    private static final int MODE_DIR = 0700;
    private static final int MODE_FILE = 0600;
    private static final int CONNECT_TIMEOUT_MS = 15_000;
    private static final int READ_TIMEOUT_MS = 30_000;
    private static final int COPY_BUFFER_BYTES = 64 * 1024;

    /** Process-wide: one update at a time survives activity recreation. */
    private static final Object UPDATE_LOCK = new Object();
    private static boolean updateRunning;
    private static String updateState = UpdatePolicy.STATE_IDLE;

    private final Context appContext;
    private final SecureRandom random = new SecureRandom();
    private final Map<String, Save> saves = new HashMap<>();
    private final TransferStore transfers;
    private final Handler mainHandler = new Handler(Looper.getMainLooper());
    private String pageToken;

    public NativeBridge(Context appContext) {
        this.appContext = appContext;
        // Main-process bridge owns in-progress staging; constructor recovery
        // removes stale .part files left by a crash and enforces retention.
        this.transfers = new TransferStore(
                new File(appContext.getFilesDir(), TransferPolicy.DIR_NAME), true);
    }

    // --- page-token lifecycle (host only, never exposed to JavaScript) --------

    /**
     * Called before a new main-frame page starts loading. Rotates/clears the
     * token and discards any partial files from the previous page.
     */
    public synchronized void invalidateForNavigation() {
        pageToken = null;
        cancelAllLocked();
        transfers.cancelAllInProgress();
    }

    /**
     * Issues the token for the main page after it finished loading. Repeated
     * calls without an intervening {@link #invalidateForNavigation()} return
     * the same token, so duplicate finish callbacks cannot rotate it.
     */
    public synchronized String issueToken() {
        if (pageToken == null) {
            pageToken = BridgePolicy.newToken(random);
        }
        return pageToken;
    }

    public synchronized void shutdown() {
        pageToken = null;
        cancelAllLocked();
        transfers.cancelAllInProgress();
    }

    private boolean isAuthorizedLocked(String token) {
        return pageToken != null && BridgePolicy.isValidToken(pageToken, token);
    }

    // --- JavaScript bridge API -------------------------------------------------

    /**
     * Starts a save. Returns a random saveId on success or {@code ERR:<code>}.
     * The name is only a sanitized display name; no path is accepted.
     */
    @JavascriptInterface
    public synchronized String beginSave(String name, String mime, String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        if (saves.size() >= BridgePolicy.MAX_CONCURRENT_SAVES) {
            return ERR_LIMIT;
        }
        Save save = new Save();
        save.displayName = BridgePolicy.sanitizeDisplayName(name);
        save.mime = BridgePolicy.normalizeMimeType(mime);
        try {
            openSave(save);
            save.id = nextSaveIdLocked();
            saves.put(save.id, save);
            return save.id;
        } catch (SaveFailure e) {
            deleteSave(save);
            return e.code;
        } catch (SecurityException e) {
            deleteSave(save);
            return ERR_STORAGE;
        } catch (Exception e) {
            deleteSave(save);
            return ERR_IO;
        }
    }

    /** Appends one standard-Base64 chunk to an existing save. */
    @JavascriptInterface
    public synchronized String appendSave(String saveId, String base64Chunk, String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        if (saveId == null || !BridgePolicy.isValidSaveId(saveId)) {
            return ERR_INVALID;
        }
        Save save = saves.get(saveId);
        if (save == null) {
            return ERR_NO_SAVE;
        }
        if (base64Chunk == null) {
            return ERR_INVALID;
        }
        if (base64Chunk.length() > BridgePolicy.MAX_BASE64_CHUNK_CHARS) {
            return ERR_TOO_LARGE;
        }
        byte[] bytes;
        try {
            bytes = BridgePolicy.decodeBase64Chunk(base64Chunk);
        } catch (IllegalArgumentException e) {
            return ERR_INVALID;
        }
        if (save.bytes + (long) bytes.length > BridgePolicy.MAX_SAVE_BYTES) {
            return ERR_TOO_LARGE;
        }
        if (save.out == null) {
            return ERR_IO;
        }
        try {
            save.out.write(bytes);
            save.bytes += bytes.length;
            return OK;
        } catch (IOException e) {
            saves.remove(saveId);
            deleteSave(save);
            return ERR_IO;
        }
    }

    /**
     * Finishes the save and publishes it (clears MediaStore IS_PENDING on
     * API 29+). Removes the entry even when the final write fails.
     */
    @JavascriptInterface
    public synchronized String finishSave(String saveId, String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        if (saveId == null || !BridgePolicy.isValidSaveId(saveId)) {
            return ERR_INVALID;
        }
        Save save = saves.remove(saveId);
        if (save == null) {
            return ERR_NO_SAVE;
        }
        if (!finalizeSave(save)) {
            deleteSave(save);
            return ERR_IO;
        }
        return OK;
    }

    /** Cancels a save and deletes the partial destination. Returns void. */
    @JavascriptInterface
    public synchronized void cancelSave(String saveId, String token) {
        if (!isAuthorizedLocked(token)) {
            return;
        }
        if (saveId == null || !BridgePolicy.isValidSaveId(saveId)) {
            return;
        }
        Save save = saves.remove(saveId);
        if (save != null) {
            deleteSave(save);
        }
    }

    // --- Wave 14: staged transfer bridge (same per-page token as saves) -------

    /**
     * Starts staging a file under files/transfer. The name is only a
     * sanitized display name and the destination is fixed; the returned
     * random id is not a host path. Requires the main page token.
     */
    @JavascriptInterface
    public synchronized String beginTransfer(String name, String mime, String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        return transfers.begin(name, mime);
    }

    /** Appends one standard-Base64 chunk to an in-progress staged file. */
    @JavascriptInterface
    public synchronized String appendTransfer(String id, String base64Chunk, String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        if (id == null || !TransferPolicy.isValidTransferId(id)) {
            return ERR_INVALID;
        }
        if (base64Chunk == null) {
            return ERR_INVALID;
        }
        if (base64Chunk.length() > BridgePolicy.MAX_BASE64_CHUNK_CHARS) {
            return ERR_TOO_LARGE;
        }
        byte[] bytes;
        try {
            bytes = BridgePolicy.decodeBase64Chunk(base64Chunk);
        } catch (IllegalArgumentException e) {
            return ERR_INVALID;
        }
        return transfers.append(id, bytes);
    }

    /** Commits metadata under the newest-20 retention rule. */
    @JavascriptInterface
    public synchronized String finishTransfer(String id, String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        if (id == null || !TransferPolicy.isValidTransferId(id)) {
            return ERR_INVALID;
        }
        return transfers.finish(id);
    }

    /** Cancels in-progress staging (or removes a committed staged file). */
    @JavascriptInterface
    public synchronized void cancelTransfer(String id, String token) {
        if (!isAuthorizedLocked(token)) {
            return;
        }
        if (id == null || !TransferPolicy.isValidTransferId(id)) {
            return;
        }
        transfers.cancel(id);
    }

    /**
     * Opens the minimal local transfer browser. The page cannot pass a URL,
     * file or path through this method; the activity starts on about:blank.
     */
    @JavascriptInterface
    public synchronized String openTransferBrowser(String token) {
        if (!isAuthorizedLocked(token)) {
            return ERR_AUTH;
        }
        try {
            Intent intent = new Intent(appContext, LocalBrowseActivity.class);
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            appContext.startActivity(intent);
            return OK;
        } catch (RuntimeException e) {
            // No URL/token/path in the error.
            return ERR_UNAVAILABLE;
        }
    }

    // --- Wave 15: verified self-update -----------------------------------------

    /**
     * Starts a background download of a newer APK and, after verification,
     * opens the system install confirmation. Token, URL/SHA/version input and
     * unknown-source permission are checked before any work starts; the
     * download and verification run on a daemon thread so the WebView bridge
     * thread is never blocked. Progress and failures are exposed through
     * {@link #getUpdateState(String)}. Returns {@code started} or a bounded
     * {@code ERR:CODE}; no host path, URL or token is returned or logged.
     */
    @JavascriptInterface
    public String downloadAndInstallUpdate(
            String apkUrl, String sha256, int versionCode, String token) {
        synchronized (this) {
            if (!isAuthorizedLocked(token)) {
                return ERR_AUTH;
            }
        }
        final String url;
        final String expectedSha;
        try {
            url = UpdatePolicy.validateApkUrl(apkUrl);
            expectedSha = UpdatePolicy.normalizeSha256(sha256);
        } catch (IllegalArgumentException e) {
            return ERR_INVALID;
        }
        if (versionCode <= 0) {
            return ERR_INVALID;
        }
        if (!UpdatePolicy.isNewerVersion(versionCode, installedVersionCode())) {
            return ERR_VERSION;
        }
        synchronized (UPDATE_LOCK) {
            if (updateRunning) {
                return ERR_BUSY;
            }
        }
        if (!canInstallPackages()) {
            // Let the user grant unknown-source installs, then retry. No APK is
            // downloaded and no install is attempted without the permission.
            launchUnknownSourcesSettings();
            synchronized (UPDATE_LOCK) {
                if (!updateRunning) {
                    updateState = UpdatePolicy.errorState(ERR_INSTALL);
                }
            }
            return ERR_INSTALL;
        }
        synchronized (UPDATE_LOCK) {
            if (updateRunning) {
                return ERR_BUSY;
            }
            updateRunning = true;
            updateState = UpdatePolicy.STATE_DOWNLOADING;
        }
        try {
            Thread worker = new Thread(
                    () -> runUpdate(url, expectedSha, versionCode),
                    "platform-update");
            worker.setDaemon(true);
            worker.start();
        } catch (RuntimeException | OutOfMemoryError e) {
            finishUpdate(ERR_NETWORK);
            return ERR_NETWORK;
        }
        return STARTED;
    }

    /**
     * Returns a bounded update state ({@code idle}, {@code downloading},
     * {@code ready} or {@code error:CODE}) for the current page token. A wrong
     * token returns {@code ERR:AUTH}. Never exposes paths, URLs or the token.
     */
    @JavascriptInterface
    public String getUpdateState(String token) {
        synchronized (this) {
            if (!isAuthorizedLocked(token)) {
                return ERR_AUTH;
            }
        }
        synchronized (UPDATE_LOCK) {
            return updateState;
        }
    }

    private boolean canInstallPackages() {
        try {
            return appContext.getPackageManager().canRequestPackageInstalls();
        } catch (RuntimeException e) {
            return false;
        }
    }

    private void launchUnknownSourcesSettings() {
        mainHandler.post(this::launchUnknownSourcesSettingsOnMain);
    }

    private void launchUnknownSourcesSettingsOnMain() {
        try {
            Intent intent = new Intent(
                    Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                    Uri.parse("package:" + appContext.getPackageName()));
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            appContext.startActivity(intent);
        } catch (RuntimeException ignored) {
            // No settings handler; the bounded ERR:INSTALL is still reported.
        }
    }

    private long installedVersionCode() {
        try {
            PackageInfo info = appContext.getPackageManager()
                    .getPackageInfo(appContext.getPackageName(), 0);
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                return info.getLongVersionCode();
            }
            return legacyVersionCode(info);
        } catch (PackageManager.NameNotFoundException | RuntimeException e) {
            return -1;
        }
    }

    @SuppressWarnings("deprecation")
    private static long legacyVersionCode(PackageInfo info) {
        return info.versionCode;
    }

    /** Sets the terminal state and releases the single-flight guard. */
    private static void finishUpdate(String errorCode) {
        synchronized (UPDATE_LOCK) {
            updateRunning = false;
            updateState = errorCode == null
                    ? UpdatePolicy.STATE_READY
                    : UpdatePolicy.errorState(errorCode);
        }
    }

    /**
     * Background worker: download to
     * {@code files/updates/<versionCode>.apk.part}, enforce the byte cap,
     * verify SHA-256 and the archive package/versionCode, atomically publish
     * the verified file, then hand the install confirmation to the main thread.
     * Signature equality with the installed app is enforced by the system
     * installer, not here.
     */
    private void runUpdate(String apkUrl, String expectedSha, int versionCode) {
        File dir = new File(appContext.getFilesDir(), UpdatePolicy.DIR_NAME);
        File part = new File(dir, UpdatePolicy.partFileName(versionCode));
        File target = new File(dir, UpdatePolicy.apkFileName(versionCode));
        try {
            if (!prepareUpdateDir(dir)) {
                finishUpdate(ERR_INSTALL);
                return;
            }
            deleteStaleParts(dir);
            FileOutputStream out = null;
            try {
                out = new FileOutputStream(part, false);
                restrictPath(part.getAbsolutePath(), MODE_FILE);
                downloadToFile(apkUrl, expectedSha, out);
                out.flush();
                try {
                    out.getFD().sync();
                } catch (IOException ignored) {
                    // The rename below still publishes the complete buffer.
                }
            } finally {
                closeQuietly(out);
            }
            restrictPath(part.getAbsolutePath(), MODE_FILE);
            String verifyFailure = verifyApkArchive(part, versionCode);
            if (verifyFailure != null) {
                finishUpdate(verifyFailure);
                return;
            }
            if (!publishVerifiedApk(part, target, dir)) {
                finishUpdate(ERR_INSTALL);
                return;
            }
            pruneOtherApks(dir, versionCode, target);
            if (!mainHandler.post(() -> launchInstaller(target, versionCode))) {
                finishUpdate(ERR_INSTALL);
            }
        } catch (UpdateFailure f) {
            finishUpdate(f.code);
        } catch (IOException e) {
            // Local write/fsync failure; network failures use UpdateFailure.
            finishUpdate(ERR_INSTALL);
        } catch (Throwable t) {
            // Never leave the single-flight guard stuck after an unexpected
            // worker failure. The state stays bounded and no detail is leaked.
            finishUpdate(ERR_INVALID);
        } finally {
            // After a successful rename this is a no-op; otherwise it removes
            // the partial download.
            deleteQuietly(part);
        }
    }

    private static boolean prepareUpdateDir(File dir) {
        if (dir == null) {
            return false;
        }
        if (!dir.isDirectory() && !dir.mkdirs()) {
            return false;
        }
        restrictPath(dir.getAbsolutePath(), MODE_DIR);
        return dir.isDirectory();
    }

    private static void deleteStaleParts(File dir) {
        File[] files = dir.listFiles();
        if (files == null) {
            return;
        }
        for (File file : files) {
            if (file != null && file.getName().endsWith(UpdatePolicy.PART_SUFFIX)) {
                deleteQuietly(file);
            }
        }
    }

    private static void pruneOtherApks(File dir, int keepVersion, File keep) {
        File[] files = dir.listFiles();
        if (files == null) {
            return;
        }
        for (File file : files) {
            if (file == null || file.getName().equals(keep.getName())) {
                continue;
            }
            int version = UpdatePolicy.versionCodeFromApkName(file.getName());
            if (version > 0 && version != keepVersion) {
                deleteQuietly(file);
            }
        }
    }

    private static boolean publishVerifiedApk(File part, File target, File dir) {
        if (!isInside(dir, part) || !isInside(dir, target)) {
            return false;
        }
        try {
            if (part.renameTo(target)) {
                restrictPath(target.getAbsolutePath(), MODE_FILE);
                return true;
            }
            if (target.exists() && target.delete() && part.renameTo(target)) {
                restrictPath(target.getAbsolutePath(), MODE_FILE);
                return true;
            }
            return false;
        } catch (RuntimeException e) {
            return false;
        }
    }

    private static boolean isInside(File dir, File file) {
        try {
            String base = dir.getCanonicalPath() + File.separator;
            return file.getCanonicalPath().startsWith(base);
        } catch (IOException e) {
            return false;
        }
    }

    /**
     * Downloads over HTTPS, following at most {@link UpdatePolicy#MAX_REDIRECTS}
     * HTTPS-only redirects, with connect/read timeouts. Both the declared
     * Content-Length and the streamed byte count are capped at
     * {@link UpdatePolicy#MAX_APK_BYTES}; the SHA-256 is computed while
     * streaming. No URL/path is logged.
     */
    private void downloadToFile(String apkUrl, String expectedSha, OutputStream out)
            throws UpdateFailure, IOException {
        HttpURLConnection connection = null;
        InputStream in = null;
        try {
            connection = openHttpsConnection(apkUrl);
            long declared = connection.getContentLengthLong();
            if (declared > UpdatePolicy.MAX_APK_BYTES) {
                throw new UpdateFailure(ERR_NETWORK);
            }
            MessageDigest digest = newSha256();
            byte[] buffer = new byte[COPY_BUFFER_BYTES];
            long total = 0;
            try {
                in = connection.getInputStream();
            } catch (IOException e) {
                throw new UpdateFailure(ERR_NETWORK);
            }
            while (true) {
                int read;
                try {
                    read = in.read(buffer);
                } catch (IOException e) {
                    throw new UpdateFailure(ERR_NETWORK);
                }
                if (read < 0) {
                    break;
                }
                if (read == 0) {
                    continue;
                }
                if (!UpdatePolicy.canAppend(total, read)) {
                    throw new UpdateFailure(ERR_NETWORK);
                }
                // A write failure is local; the caller maps IOException to
                // ERR:INSTALL rather than blaming the network.
                out.write(buffer, 0, read);
                digest.update(buffer, 0, read);
                total += read;
            }
            String actual = UpdatePolicy.toHex(digest.digest());
            if (!MessageDigest.isEqual(
                    actual.getBytes(StandardCharsets.US_ASCII),
                    expectedSha.getBytes(StandardCharsets.US_ASCII))) {
                throw new UpdateFailure(ERR_HASH);
            }
            out.flush();
        } finally {
            closeQuietly(in);
            if (connection != null) {
                connection.disconnect();
            }
        }
    }

    private static MessageDigest newSha256() throws UpdateFailure {
        try {
            return MessageDigest.getInstance("SHA-256");
        } catch (NoSuchAlgorithmException e) {
            throw new UpdateFailure(ERR_HASH);
        }
    }

    private HttpURLConnection openHttpsConnection(String initialUrl) throws UpdateFailure {
        String current = initialUrl;
        for (int redirects = 0; ; redirects++) {
            HttpURLConnection connection = null;
            try {
                URL url = new URL(current);
                connection = (HttpURLConnection) url.openConnection();
                connection.setInstanceFollowRedirects(false);
                connection.setConnectTimeout(CONNECT_TIMEOUT_MS);
                connection.setReadTimeout(READ_TIMEOUT_MS);
                connection.setUseCaches(false);
                connection.setRequestMethod("GET");
                connection.setRequestProperty(
                        "Accept",
                        UpdatePolicy.APK_MIME
                                + ", application/octet-stream;q=0.9, */*;q=0.1");
                connection.setRequestProperty("Accept-Encoding", "identity");
                int code = connection.getResponseCode();
                if (code == HttpURLConnection.HTTP_OK) {
                    if (!"https".equalsIgnoreCase(connection.getURL().getProtocol())) {
                        throw new UpdateFailure(ERR_NETWORK);
                    }
                    return connection;
                }
                if (code == 301 || code == 302 || code == 303
                        || code == 307 || code == 308) {
                    String location = connection.getHeaderField("Location");
                    connection.disconnect();
                    connection = null;
                    if (location == null || location.isEmpty()
                            || redirects >= UpdatePolicy.MAX_REDIRECTS) {
                        throw new UpdateFailure(ERR_NETWORK);
                    }
                    String resolved;
                    try {
                        resolved = new URL(new URL(current), location).toString();
                    } catch (MalformedURLException e) {
                        throw new UpdateFailure(ERR_NETWORK);
                    }
                    try {
                        current = UpdatePolicy.validateRedirectUrl(resolved);
                    } catch (IllegalArgumentException e) {
                        // Redirects must stay absolute HTTPS with a host and no
                        // userinfo; http:// or malformed targets abort.
                        throw new UpdateFailure(ERR_NETWORK);
                    }
                    continue;
                }
                throw new UpdateFailure(ERR_NETWORK);
            } catch (UpdateFailure f) {
                if (connection != null) {
                    connection.disconnect();
                }
                throw f;
            } catch (IOException | RuntimeException e) {
                if (connection != null) {
                    connection.disconnect();
                }
                throw new UpdateFailure(ERR_NETWORK);
            }
        }
    }

    /**
     * Checks the archive's package name and versionCode against this installed
     * app. Signing-certificate equality is enforced by the system installer at
     * install time. Returns null on success or a bounded error code.
     */
    private String verifyApkArchive(File file, int versionCode) {
        try {
            PackageInfo archive = appContext.getPackageManager()
                    .getPackageArchiveInfo(file.getAbsolutePath(), 0);
            if (archive == null || archive.packageName == null) {
                return ERR_INVALID;
            }
            if (!appContext.getPackageName().equals(archive.packageName)) {
                return ERR_VERSION;
            }
            long archiveVersion = Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                    ? archive.getLongVersionCode()
                    : legacyVersionCode(archive);
            if (archiveVersion != versionCode) {
                return ERR_VERSION;
            }
            if (!UpdatePolicy.isNewerVersion(versionCode, installedVersionCode())) {
                return ERR_VERSION;
            }
            return null;
        } catch (RuntimeException e) {
            return ERR_INVALID;
        }
    }

    /** Runs on the main thread: launches the system install confirmation. */
    private void launchInstaller(File apk, int versionCode) {
        String failure = null;
        try {
            if (!canInstallPackages()) {
                launchUnknownSourcesSettingsOnMain();
                failure = ERR_INSTALL;
                return;
            }
            String uriString = UpdatePolicy.updateUriForVersionCode(versionCode);
            if (uriString == null || !apk.isFile()) {
                failure = ERR_INSTALL;
                return;
            }
            Uri uri = Uri.parse(uriString);
            Intent intent = new Intent(Intent.ACTION_VIEW);
            intent.setDataAndType(uri, UpdatePolicy.APK_MIME);
            intent.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION
                    | Intent.FLAG_ACTIVITY_NEW_TASK);
            // A ClipData grant makes the temporary read access reliable for
            // the resolved system installer activity.
            intent.setClipData(ClipData.newRawUri("apk", uri));
            appContext.startActivity(intent);
        } catch (RuntimeException e) {
            failure = ERR_INSTALL;
        } finally {
            finishUpdate(failure);
        }
    }

    private static void restrictPath(String path, int mode) {
        try {
            Os.chmod(path, mode);
        } catch (ErrnoException | RuntimeException ignored) {
            // Best-effort hardening; app-private storage is still UID-only.
        }
    }

    private static void deleteQuietly(File file) {
        if (file == null) {
            return;
        }
        try {
            //noinspection ResultOfMethodCallIgnored
            file.delete();
        } catch (RuntimeException ignored) {
            // Best-effort cleanup.
        }
    }

    private static final class UpdateFailure extends Exception {
        final String code;

        UpdateFailure(String code) {
            super(code);
            this.code = code;
        }
    }

    // --- save registry ---------------------------------------------------------

    private String nextSaveIdLocked() throws SaveFailure {
        for (int i = 0; i < 8; i++) {
            String id = BridgePolicy.newSaveId(random);
            if (!saves.containsKey(id)) {
                return id;
            }
        }
        throw new SaveFailure(ERR_IO);
    }

    private void openSave(Save save) throws SaveFailure {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            Api29MediaStore.create(appContext, save);
        } else {
            openLegacySave(save);
        }
    }

    /**
     * API 26-28: app-specific external Downloads
     * (Android/data/com.platform.pwa.shell/files/Download), no storage
     * permission required. This fallback is documented in the design note.
     */
    private void openLegacySave(Save save) throws SaveFailure {
        File dir = appContext.getExternalFilesDir(Environment.DIRECTORY_DOWNLOADS);
        if (dir == null) {
            throw new SaveFailure(ERR_STORAGE);
        }
        if (!dir.isDirectory() && !dir.mkdirs()) {
            throw new SaveFailure(ERR_STORAGE);
        }
        try {
            File target = createUniqueFile(dir, save.displayName);
            save.file = target;
            save.out = new FileOutputStream(target, false);
        } catch (IOException e) {
            throw new SaveFailure(ERR_STORAGE);
        }
    }

    private static File createUniqueFile(File dir, String displayName) throws IOException {
        String base = displayName;
        String extension = "";
        int dot = displayName.lastIndexOf('.');
        if (dot > 0 && dot < displayName.length() - 1) {
            base = displayName.substring(0, dot);
            extension = displayName.substring(dot);
        }
        String canonicalDir = dir.getCanonicalPath();
        for (int i = 0; i < 1000; i++) {
            String candidate = i == 0
                    ? displayName
                    : base + " (" + i + ")" + extension;
            File file = new File(dir, candidate);
            String canonicalFile = file.getCanonicalPath();
            if (!canonicalFile.startsWith(canonicalDir + File.separator)) {
                throw new IOException("refusing destination outside downloads directory");
            }
            if (file.createNewFile()) {
                return file;
            }
        }
        throw new IOException("no free download name");
    }

    private boolean finalizeSave(Save save) {
        try {
            if (save.out != null) {
                save.out.flush();
                save.out.close();
                save.out = null;
            }
            if (save.uri != null) {
                return Api29MediaStore.publish(appContext, save.uri);
            }
            return true;
        } catch (Exception e) {
            return false;
        }
    }

    private void cancelAllLocked() {
        if (saves.isEmpty()) {
            return;
        }
        List<Save> snapshot = new ArrayList<>(saves.values());
        saves.clear();
        for (Save save : snapshot) {
            deleteSave(save);
        }
    }

    private void deleteSave(Save save) {
        if (save == null) {
            return;
        }
        closeQuietly(save.out);
        save.out = null;
        if (save.uri != null) {
            Api29MediaStore.delete(appContext, save.uri);
            save.uri = null;
        }
        if (save.file != null) {
            try {
                //noinspection ResultOfMethodCallIgnored
                save.file.delete();
            } catch (Exception ignored) {
                // Best-effort cleanup; the error is already bounded.
            }
            save.file = null;
        }
    }

    private static void closeQuietly(Closeable closeable) {
        if (closeable == null) {
            return;
        }
        try {
            closeable.close();
        } catch (IOException ignored) {
            // Partial file is deleted by the caller.
        }
    }

    private static final class Save {
        String id;
        String displayName;
        String mime;
        OutputStream out;
        Uri uri;
        File file;
        long bytes;
    }

    private static final class SaveFailure extends Exception {
        final String code;

        SaveFailure(String code) {
            super(code);
            this.code = code;
        }
    }

    /**
     * Isolates API 29+ MediaStore references in a nested class so API 26-28
     * devices never need to resolve the Downloads collection classes.
     */
    private static final class Api29MediaStore {

        static void create(Context context, Save save) throws SaveFailure {
            ContentResolver resolver = context.getContentResolver();
            ContentValues values = new ContentValues();
            values.put(MediaStore.MediaColumns.DISPLAY_NAME, save.displayName);
            values.put(MediaStore.MediaColumns.MIME_TYPE, save.mime);
            values.put(
                    MediaStore.MediaColumns.RELATIVE_PATH,
                    Environment.DIRECTORY_DOWNLOADS + "/");
            values.put(MediaStore.MediaColumns.IS_PENDING, 1);
            Uri uri;
            try {
                uri = resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, values);
            } catch (Exception e) {
                throw new SaveFailure(ERR_STORAGE);
            }
            if (uri == null) {
                throw new SaveFailure(ERR_STORAGE);
            }
            OutputStream out;
            try {
                out = resolver.openOutputStream(uri, "w");
            } catch (Exception e) {
                quietDelete(resolver, uri);
                throw new SaveFailure(ERR_STORAGE);
            }
            if (out == null) {
                quietDelete(resolver, uri);
                throw new SaveFailure(ERR_STORAGE);
            }
            save.uri = uri;
            save.out = out;
        }

        static boolean publish(Context context, Uri uri) {
            ContentValues values = new ContentValues();
            values.put(MediaStore.MediaColumns.IS_PENDING, 0);
            try {
                return context.getContentResolver().update(uri, values, null, null) > 0;
            } catch (Exception e) {
                return false;
            }
        }

        static void delete(Context context, Uri uri) {
            try {
                quietDelete(context.getContentResolver(), uri);
            } catch (Exception ignored) {
                // Best-effort cleanup.
            }
        }

        private static void quietDelete(ContentResolver resolver, Uri uri) {
            try {
                resolver.delete(uri, null, null);
            } catch (Exception ignored) {
                // Best-effort cleanup.
            }
        }
    }
}
