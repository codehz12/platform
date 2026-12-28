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

/**
 * Read-only content provider for the staged transfer files.
 *
 * <p>Only {@code content://com.platform.pwa.shell.files/staged/<id>} is
 * served, and only for an id present in the committed metadata index. The
 * provider never reveals a filesystem path, opens files read-only and
 * rejects writes. It is not exported; the local browser (same app UID,
 * {@code :transfer} process) reads the returned URI through its own
 * ContentResolver and the WebView file-chooser machinery.</p>
 */
public final class TransferFileProvider extends ContentProvider {

    public static final String AUTHORITY = TransferPolicy.AUTHORITY;

    private TransferStore store;

    @Override
    public boolean onCreate() {
        if (getContext() == null) {
            return false;
        }
        store = new TransferStore(
                new File(getContext().getFilesDir(), TransferPolicy.DIR_NAME), false);
        return true;
    }

    @Override
    public String getType(Uri uri) {
        TransferPolicy.Entry entry = find(uri);
        return entry == null ? null : entry.mime;
    }

    @Override
    public Cursor query(
            Uri uri,
            String[] projection,
            String selection,
            String[] selectionArgs,
            String sortOrder) {
        TransferPolicy.Entry entry = find(uri);
        if (entry == null) {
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
                row[i] = entry.name;
            } else if (MediaStore.MediaColumns.SIZE.equals(column)) {
                row[i] = entry.size;
            } else if (MediaStore.MediaColumns.MIME_TYPE.equals(column)) {
                row[i] = entry.mime;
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
        String id = TransferPolicy.transferIdFromUri(uri == null ? null : uri.toString());
        if (id == null) {
            throw new FileNotFoundException("unavailable");
        }
        if (store == null) {
            throw new FileNotFoundException("unavailable");
        }
        return store.openRead(id);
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

    private TransferPolicy.Entry find(Uri uri) {
        if (store == null || uri == null) {
            return null;
        }
        String id = TransferPolicy.transferIdFromUri(uri.toString());
        return id == null ? null : store.find(id);
    }
}
