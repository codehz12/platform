package com.platform.pwa.shell;

import android.content.ContentProvider;
import android.content.ContentValues;
import android.database.Cursor;
import android.database.MatrixCursor;
import android.net.Uri;
import android.os.ParcelFileDescriptor;
import android.provider.MediaStore;

import java.io.File;
import java.io.FileNotFoundException;
import java.io.IOException;

/**
 * Read-only provider for verified self-update APKs.
 *
 * <p>Only {@code content://com.platform.pwa.shell.updates/apk/<versionCode>}
 * is served, and only when the file
 * {@code filesDir/updates/<versionCode>.apk} exists. The provider is not
 * exported; the install-confirmation intent carries a temporary read grant for
 * the system installer. It never reveals a filesystem path, opens files
 * read-only and rejects writes.</p>
 */
public final class UpdateFileProvider extends ContentProvider {

    public static final String AUTHORITY = UpdatePolicy.AUTHORITY;

    @Override
    public boolean onCreate() {
        return getContext() != null;
    }

    @Override
    public String getType(Uri uri) {
        return versionCode(uri) > 0 ? UpdatePolicy.APK_MIME : null;
    }

    @Override
    public Cursor query(
            Uri uri,
            String[] projection,
            String selection,
            String[] selectionArgs,
            String sortOrder) {
        int versionCode = versionCode(uri);
        File file = updateFile(versionCode);
        if (file == null || !file.isFile()) {
            return null;
        }
        String[] columns = projection != null
                ? projection
                : new String[]{
                        MediaStore.MediaColumns.DISPLAY_NAME,
                        MediaStore.MediaColumns.SIZE,
                        MediaStore.MediaColumns.MIME_TYPE};
        MatrixCursor cursor = new MatrixCursor(columns, 1);
        Object[] row = new Object[columns.length];
        for (int i = 0; i < columns.length; i++) {
            String column = columns[i];
            if (MediaStore.MediaColumns.DISPLAY_NAME.equals(column)) {
                row[i] = file.getName();
            } else if (MediaStore.MediaColumns.SIZE.equals(column)) {
                row[i] = file.length();
            } else if (MediaStore.MediaColumns.MIME_TYPE.equals(column)) {
                row[i] = UpdatePolicy.APK_MIME;
            } else {
                // Unknown columns (including any path-like column) are null.
                row[i] = null;
            }
        }
        cursor.addRow(row);
        return cursor;
    }

    @Override
    public ParcelFileDescriptor openFile(Uri uri, String mode) throws FileNotFoundException {
        if (mode != null && !"r".equals(mode)) {
            throw new FileNotFoundException("read-only provider");
        }
        File file = updateFile(versionCode(uri));
        if (file == null) {
            throw new FileNotFoundException("unavailable");
        }
        try {
            return ParcelFileDescriptor.open(file, ParcelFileDescriptor.MODE_READ_ONLY);
        } catch (RuntimeException e) {
            throw new FileNotFoundException("unavailable");
        }
    }

    @Override
    public Uri insert(Uri uri, ContentValues values) {
        throw new UnsupportedOperationException("read-only provider");
    }

    @Override
    public int delete(Uri uri, String selection, String[] selectionArgs) {
        throw new UnsupportedOperationException("read-only provider");
    }

    @Override
    public int update(Uri uri, ContentValues values, String selection, String[] selectionArgs) {
        throw new UnsupportedOperationException("read-only provider");
    }

    private static int versionCode(Uri uri) {
        return UpdatePolicy.versionCodeFromUpdateUri(uri == null ? null : uri.toString());
    }

    /** Maps a validated URI to the fixed update file, or null. */
    private File updateFile(int versionCode) {
        if (versionCode <= 0 || getContext() == null) {
            return null;
        }
        File dir = new File(getContext().getFilesDir(), UpdatePolicy.DIR_NAME);
        File file = new File(dir, UpdatePolicy.apkFileName(versionCode));
        try {
            String base = dir.getCanonicalPath() + File.separator;
            if (!file.getCanonicalPath().startsWith(base)) {
                return null;
            }
        } catch (IOException e) {
            return null;
        }
        return file.isFile() ? file : null;
    }
}
