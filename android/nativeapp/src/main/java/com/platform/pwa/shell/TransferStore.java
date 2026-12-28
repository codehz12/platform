package com.platform.pwa.shell;

import android.os.ParcelFileDescriptor;
import android.system.ErrnoException;
import android.system.Os;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileNotFoundException;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.security.SecureRandom;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;

/**
 * App-private staging area for files the PWA sends to a local-browser page.
 *
 * <p>Layout under {@code filesDir/transfer/}: in-progress bytes live in
 * {@code <id>.bin.part} and committed bytes in {@code <id>.bin}; metadata is
 * the tab-separated {@code index.tsv}. Directory mode is 0700 and files are
 * 0600. A committed file is only offered through metadata; its display name
 * is never used as a path. Finished files persist until the newest-20
 * retention rule (or an explicit cancel) removes them; opening the local
 * browser never deletes anything. In-progress .part files are removed on
 * cancel, shutdown, navigation and at bridge startup (crash recovery).
 *
 * <p>Only the bridge (main process) constructs this store with recovery
 * enabled. The provider and LocalBrowseActivity use the read-only mode so
 * they never race the main process's active staging files.</p>
 */
public final class TransferStore {

    private static final int MAX_INDEX_BYTES = 256 * 1024;
    private static final int MODE_DIR = 0700;
    private static final int MODE_FILE = 0600;

    private final File dir;
    private final File indexFile;
    private final SecureRandom random = new SecureRandom();
    private final Map<String, Active> active = new HashMap<>();

    /**
     * @param dir private transfer directory (filesDir/transfer)
     * @param recoverOnInit true only for the main-process bridge: deletes
     *        orphan .part/index temp files, prunes the index and enforces
     *        the retention limit
     */
    public TransferStore(File dir, boolean recoverOnInit) {
        this.dir = dir;
        this.indexFile = new File(dir, TransferPolicy.INDEX_FILE);
        if (recoverOnInit) {
            recover();
        }
    }

    // --- bridge operations -----------------------------------------------------

    /** Starts a staging session; returns a random id or an ERR:* code. */
    public synchronized String begin(String name, String mime) {
        if (active.size() >= TransferPolicy.MAX_CONCURRENT_TRANSFERS) {
            return TransferPolicy.ERR_LIMIT;
        }
        if (!ensureDir()) {
            return TransferPolicy.ERR_STORAGE;
        }
        String displayName = BridgePolicy.sanitizeDisplayName(name);
        String normalizedMime = BridgePolicy.normalizeMimeType(mime);
        List<TransferPolicy.Entry> entries = readIndex();
        Set<String> taken = new HashSet<>();
        for (TransferPolicy.Entry entry : entries) {
            taken.add(entry.id);
        }
        for (int attempt = 0; attempt < 8; attempt++) {
            String id = TransferPolicy.newTransferId(random);
            if (!TransferPolicy.isValidTransferId(id)
                    || active.containsKey(id) || taken.contains(id)) {
                continue;
            }
            File part = partFile(id);
            if (part.exists() || binFile(id).exists()) {
                continue;
            }
            FileOutputStream out = null;
            try {
                out = new FileOutputStream(part, false);
                restrictPath(part.getAbsolutePath(), MODE_FILE);
                active.put(id, new Active(id, displayName, normalizedMime, part, out));
                return id;
            } catch (IOException | RuntimeException e) {
                closeQuietly(out);
                //noinspection ResultOfMethodCallIgnored
                part.delete();
                return TransferPolicy.ERR_STORAGE;
            }
        }
        return TransferPolicy.ERR_IO;
    }

    /** Appends decoded bytes to an in-progress session. */
    public synchronized String append(String id, byte[] bytes) {
        if (!TransferPolicy.isValidTransferId(id)) {
            return TransferPolicy.ERR_INVALID;
        }
        Active session = active.get(id);
        if (session == null) {
            return TransferPolicy.ERR_NO_TRANSFER;
        }
        if (bytes == null) {
            return TransferPolicy.ERR_INVALID;
        }
        if (!TransferPolicy.canAppend(session.bytes, bytes.length)) {
            return TransferPolicy.ERR_TOO_LARGE;
        }
        try {
            session.out.write(bytes);
            session.bytes += bytes.length;
            return TransferPolicy.OK;
        } catch (IOException e) {
            abort(session);
            return TransferPolicy.ERR_IO;
        }
    }

    /**
     * Commits the .part as .bin, adds a sanitized metadata row and prunes
     * older staged files beyond the retention limit. The file becomes
     * visible to the local browser only after the index is written.
     */
    public synchronized String finish(String id) {
        if (!TransferPolicy.isValidTransferId(id)) {
            return TransferPolicy.ERR_INVALID;
        }
        Active session = active.remove(id);
        if (session == null) {
            return TransferPolicy.ERR_NO_TRANSFER;
        }
        if (!closeSession(session)) {
            //noinspection ResultOfMethodCallIgnored
            session.part.delete();
            return TransferPolicy.ERR_IO;
        }
        File bin = binFile(id);
        if (bin.exists() || !session.part.renameTo(bin)) {
            //noinspection ResultOfMethodCallIgnored
            session.part.delete();
            return TransferPolicy.ERR_IO;
        }
        restrictPath(bin.getAbsolutePath(), MODE_FILE);
        List<TransferPolicy.Entry> entries = readIndex();
        TransferPolicy.Entry entry;
        try {
            entry = TransferPolicy.newEntry(
                    id, session.name, session.mime, session.bytes, nextCreatedAt(entries));
        } catch (RuntimeException e) {
            //noinspection ResultOfMethodCallIgnored
            bin.delete();
            return TransferPolicy.ERR_INVALID;
        }
        entries.add(entry);
        List<TransferPolicy.Entry> retained =
                TransferPolicy.retainNewest(entries, TransferPolicy.MAX_STAGED_TRANSFERS);
        if (!writeIndex(retained)) {
            //noinspection ResultOfMethodCallIgnored
            bin.delete();
            return TransferPolicy.ERR_STORAGE;
        }
        Set<String> keep = new HashSet<>();
        for (TransferPolicy.Entry kept : retained) {
            keep.add(kept.id);
        }
        for (TransferPolicy.Entry existing : entries) {
            if (!keep.contains(existing.id)) {
                //noinspection ResultOfMethodCallIgnored
                binFile(existing.id).delete();
            }
        }
        return TransferPolicy.OK;
    }

    /**
     * Cancels an in-progress session and deletes its .part. If the id names
     * an already committed staged file, that file and its metadata are
     * removed (explicit cleanup; retention never runs implicitly here).
     */
    public synchronized void cancel(String id) {
        if (!TransferPolicy.isValidTransferId(id)) {
            return;
        }
        Active session = active.remove(id);
        if (session != null) {
            closeQuietly(session.out);
            session.out = null;
            //noinspection ResultOfMethodCallIgnored
            session.part.delete();
            return;
        }
        List<TransferPolicy.Entry> entries = readIndex();
        boolean found = false;
        for (int i = 0; i < entries.size(); i++) {
            if (entries.get(i).id.equals(id)) {
                entries.remove(i);
                found = true;
                break;
            }
        }
        if (!found) {
            return;
        }
        //noinspection ResultOfMethodCallIgnored
        binFile(id).delete();
        writeIndex(TransferPolicy.retainNewest(entries, TransferPolicy.MAX_STAGED_TRANSFERS));
    }

    /** Cancels every in-progress staging session (navigation/shutdown). */
    public synchronized void cancelAllInProgress() {
        if (active.isEmpty()) {
            return;
        }
        List<Active> snapshot = new ArrayList<>(active.values());
        active.clear();
        for (Active session : snapshot) {
            closeQuietly(session.out);
            session.out = null;
            //noinspection ResultOfMethodCallIgnored
            session.part.delete();
        }
    }

    // --- read access for the provider / local browser --------------------------

    /** Committed staged files, newest first, with missing files filtered out. */
    public synchronized List<TransferPolicy.Entry> list() {
        List<TransferPolicy.Entry> entries = readIndex();
        List<TransferPolicy.Entry> present = new ArrayList<>();
        for (TransferPolicy.Entry entry : entries) {
            if (binFile(entry.id).isFile()) {
                present.add(entry);
            }
        }
        return TransferPolicy.retainNewest(present, TransferPolicy.MAX_STAGED_TRANSFERS);
    }

    public synchronized TransferPolicy.Entry find(String id) {
        if (!TransferPolicy.isValidTransferId(id)) {
            return null;
        }
        List<TransferPolicy.Entry> entries = readIndex();
        for (TransferPolicy.Entry entry : entries) {
            if (entry.id.equals(id)) {
                return binFile(entry.id).isFile() ? entry : null;
            }
        }
        return null;
    }

    /** Opens a committed staged file read-only; never exposes its path. */
    public synchronized ParcelFileDescriptor openRead(String id) throws FileNotFoundException {
        if (find(id) == null) {
            throw new FileNotFoundException("unavailable");
        }
        File bin = binFile(id);
        ensureUnderDir(bin);
        try {
            return ParcelFileDescriptor.open(bin, ParcelFileDescriptor.MODE_READ_ONLY);
        } catch (RuntimeException e) {
            throw new FileNotFoundException("unavailable");
        }
    }

    // --- internals -------------------------------------------------------------

    private static final class Active {
        final String id;
        final String name;
        final String mime;
        final File part;
        FileOutputStream out;
        long bytes;

        Active(String id, String name, String mime, File part, FileOutputStream out) {
            this.id = id;
            this.name = name;
            this.mime = mime;
            this.part = part;
            this.out = out;
        }
    }

    private void abort(Active session) {
        active.remove(session.id);
        closeQuietly(session.out);
        session.out = null;
        //noinspection ResultOfMethodCallIgnored
        session.part.delete();
    }

    private static boolean closeSession(Active session) {
        if (session.out == null) {
            return true;
        }
        try {
            session.out.flush();
            session.out.close();
            session.out = null;
            return true;
        } catch (IOException e) {
            closeQuietly(session.out);
            session.out = null;
            return false;
        }
    }

    private static void closeQuietly(FileOutputStream out) {
        if (out == null) {
            return;
        }
        try {
            out.close();
        } catch (IOException ignored) {
            // The caller deletes the partial file.
        }
    }

    private long nextCreatedAt(List<TransferPolicy.Entry> entries) {
        long now = System.currentTimeMillis();
        for (TransferPolicy.Entry entry : entries) {
            if (entry.createdAt >= now) {
                now = entry.createdAt + 1;
            }
        }
        return now;
    }

    private File partFile(String id) {
        return new File(dir, id + TransferPolicy.PART_SUFFIX);
    }

    private File binFile(String id) {
        return new File(dir, id + TransferPolicy.BIN_SUFFIX);
    }

    private boolean ensureDir() {
        if (dir == null) {
            return false;
        }
        if (!dir.isDirectory() && !dir.mkdirs()) {
            return false;
        }
        restrictPath(dir.getAbsolutePath(), MODE_DIR);
        return dir.isDirectory();
    }

    private void ensureUnderDir(File file) throws FileNotFoundException {
        try {
            String canonicalDir = dir.getCanonicalPath() + File.separator;
            String canonicalFile = file.getCanonicalPath();
            if (!canonicalFile.startsWith(canonicalDir)) {
                throw new FileNotFoundException("unavailable");
            }
        } catch (IOException e) {
            throw new FileNotFoundException("unavailable");
        }
    }

    private static void restrictPath(String path, int mode) {
        try {
            Os.chmod(path, mode);
        } catch (ErrnoException | RuntimeException ignored) {
            // Best-effort hardening; app-private storage is still UID-only.
        }
    }

    private List<TransferPolicy.Entry> readIndex() {
        if (indexFile == null || !indexFile.isFile()) {
            return new ArrayList<>();
        }
        byte[] data = readBounded(indexFile, MAX_INDEX_BYTES);
        if (data == null) {
            return new ArrayList<>();
        }
        return TransferPolicy.parseIndex(new String(data, StandardCharsets.UTF_8));
    }

    private boolean writeIndex(List<TransferPolicy.Entry> entries) {
        if (!ensureDir()) {
            return false;
        }
        File tmp = new File(dir, TransferPolicy.INDEX_FILE + ".tmp");
        byte[] data = TransferPolicy.encodeIndex(entries).getBytes(StandardCharsets.UTF_8);
        FileOutputStream out = null;
        try {
            out = new FileOutputStream(tmp, false);
            out.write(data);
            out.flush();
            try {
                out.getFD().sync();
            } catch (IOException ignored) {
                // The rename below still publishes a complete buffer.
            }
            out.close();
            out = null;
            restrictPath(tmp.getAbsolutePath(), MODE_FILE);
            if (tmp.renameTo(indexFile)) {
                restrictPath(indexFile.getAbsolutePath(), MODE_FILE);
                return true;
            }
            if (indexFile.exists() && !indexFile.delete()) {
                //noinspection ResultOfMethodCallIgnored
                tmp.delete();
                return false;
            }
            if (tmp.renameTo(indexFile)) {
                restrictPath(indexFile.getAbsolutePath(), MODE_FILE);
                return true;
            }
            //noinspection ResultOfMethodCallIgnored
            tmp.delete();
            return false;
        } catch (IOException | RuntimeException e) {
            closeQuietly(out);
            //noinspection ResultOfMethodCallIgnored
            tmp.delete();
            return false;
        }
    }

    private static byte[] readBounded(File file, int maxBytes) {
        FileInputStream in = null;
        try {
            in = new FileInputStream(file);
            ByteArrayOutputStream out = new ByteArrayOutputStream();
            byte[] buffer = new byte[8 * 1024];
            int remaining = maxBytes;
            while (remaining > 0) {
                int read = in.read(buffer, 0, Math.min(buffer.length, remaining));
                if (read < 0) {
                    break;
                }
                out.write(buffer, 0, read);
                remaining -= read;
            }
            return out.toByteArray();
        } catch (IOException e) {
            return null;
        } finally {
            if (in != null) {
                try {
                    in.close();
                } catch (IOException ignored) {
                    // Nothing left to read.
                }
            }
        }
    }

    /**
     * Main-process startup recovery: remove stale .part/index temp files,
     * drop metadata whose .bin is missing, delete orphan .bin files, enforce
     * the newest-20 limit and rewrite the index.
     */
    private void recover() {
        if (!ensureDir()) {
            return;
        }
        String indexTmp = TransferPolicy.INDEX_FILE + ".tmp";
        File[] files = dir.listFiles();
        if (files != null) {
            for (File file : files) {
                String name = file.getName();
                if (name.endsWith(TransferPolicy.PART_SUFFIX) || name.equals(indexTmp)) {
                    //noinspection ResultOfMethodCallIgnored
                    file.delete();
                }
            }
        }
        List<TransferPolicy.Entry> kept = new ArrayList<>();
        for (TransferPolicy.Entry entry : readIndex()) {
            if (binFile(entry.id).isFile()) {
                kept.add(entry);
            }
        }
        List<TransferPolicy.Entry> retained =
                TransferPolicy.retainNewest(kept, TransferPolicy.MAX_STAGED_TRANSFERS);
        Set<String> retainIds = new HashSet<>();
        for (TransferPolicy.Entry entry : retained) {
            retainIds.add(entry.id);
        }
        files = dir.listFiles();
        if (files != null) {
            for (File file : files) {
                String name = file.getName();
                if (!name.endsWith(TransferPolicy.BIN_SUFFIX)) {
                    continue;
                }
                String id = name.substring(0, name.length() - TransferPolicy.BIN_SUFFIX.length());
                if (!retainIds.contains(id)) {
                    //noinspection ResultOfMethodCallIgnored
                    file.delete();
                }
            }
        }
        writeIndex(retained);
    }
}
