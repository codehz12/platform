package com.platform.pwa.shell;

import java.security.SecureRandom;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Set;

/**
 * Pure-Java rules for the native transfer staging area: ids, metadata index
 * format, newest-N retention and the content:// URI mapping used by the
 * read-only provider. No Android imports, so JVM tests cover these rules.
 */
public final class TransferPolicy {

    /** Staged files kept in files/transfer before the oldest are pruned. */
    public static final int MAX_STAGED_TRANSFERS = 20;
    /** In-progress staging sessions allowed at once. */
    public static final int MAX_CONCURRENT_TRANSFERS = 4;
    /** Per-file cap (2 GiB), matching the PWA/webtask file size ceiling. */
    public static final long MAX_TRANSFER_BYTES = 2L * 1024L * 1024L * 1024L;
    /** Bound on rows read from a possibly-corrupt index file. */
    public static final int MAX_INDEX_ENTRIES = 100;

    public static final String DIR_NAME = "transfer";
    public static final String INDEX_FILE = "index.tsv";
    public static final String BIN_SUFFIX = ".bin";
    public static final String PART_SUFFIX = ".bin.part";
    public static final String AUTHORITY = "com.platform.pwa.shell.files";
    public static final String STAGED_SEGMENT = "staged";

    public static final String OK = "ok";
    public static final String ERR_LIMIT = "ERR:LIMIT";
    public static final String ERR_TOO_LARGE = "ERR:TOO_LARGE";
    public static final String ERR_INVALID = "ERR:INVALID";
    public static final String ERR_IO = "ERR:IO";
    public static final String ERR_STORAGE = "ERR:STORAGE";
    public static final String ERR_NO_TRANSFER = "ERR:NO_TRANSFER";

    private TransferPolicy() {
    }

    /** One committed staged file. Name/mime are display-only values. */
    public static final class Entry {
        public final String id;
        public final String name;
        public final String mime;
        public final long size;
        public final long createdAt;

        public Entry(String id, String name, String mime, long size, long createdAt) {
            this.id = id;
            this.name = name;
            this.mime = mime;
            this.size = size;
            this.createdAt = createdAt;
        }
    }

    public static String newTransferId(SecureRandom random) {
        return BridgePolicy.newSaveId(random);
    }

    public static boolean isValidTransferId(String id) {
        return BridgePolicy.isValidSaveId(id);
    }

    /** Creates a sanitized metadata entry; the id/size/timestamp must be sane. */
    public static Entry newEntry(
            String id, String rawName, String rawMime, long size, long createdAt) {
        if (!isValidTransferId(id)) {
            throw new IllegalArgumentException("invalid transfer id");
        }
        if (size < 0 || size > MAX_TRANSFER_BYTES) {
            throw new IllegalArgumentException("invalid transfer size");
        }
        if (createdAt <= 0) {
            throw new IllegalArgumentException("invalid transfer timestamp");
        }
        return new Entry(
                id,
                BridgePolicy.sanitizeDisplayName(rawName),
                BridgePolicy.normalizeMimeType(rawMime),
                size,
                createdAt);
    }

    /** True while further bytes would stay within the per-file limit. */
    public static boolean canAppend(long currentBytes, long additionalBytes) {
        if (currentBytes < 0 || additionalBytes < 0 || currentBytes > MAX_TRANSFER_BYTES) {
            return false;
        }
        return additionalBytes <= MAX_TRANSFER_BYTES - currentBytes;
    }

    /**
     * Serializes the index as tab-separated lines, newest first:
     * {@code id<TAB>name<TAB>mime<TAB>size<TAB>createdAt}. Names are already
     * sanitized (no tabs/newlines) and mimes normalized.
     */
    public static String encodeIndex(List<Entry> entries) {
        StringBuilder out = new StringBuilder();
        if (entries == null) {
            return "";
        }
        for (Entry entry : entries) {
            if (entry == null || !isValidTransferId(entry.id)) {
                continue;
            }
            out.append(entry.id).append('\t')
                    .append(entry.name).append('\t')
                    .append(entry.mime).append('\t')
                    .append(entry.size).append('\t')
                    .append(entry.createdAt).append('\n');
        }
        return out.toString();
    }

    /**
     * Parses an index defensively: malformed lines are skipped, ids are
     * de-duplicated, names/mimes are re-sanitized and the number of rows is
     * bounded. Round-trips values produced by {@link #encodeIndex(List)}.
     */
    public static List<Entry> parseIndex(String text) {
        List<Entry> entries = new ArrayList<>();
        if (text == null || text.isEmpty()) {
            return entries;
        }
        Set<String> seen = new HashSet<>();
        int start = 0;
        while (start < text.length() && entries.size() < MAX_INDEX_ENTRIES) {
            int newline = text.indexOf('\n', start);
            int end = newline < 0 ? text.length() : newline;
            String line = text.substring(start, end);
            start = newline < 0 ? text.length() : newline + 1;
            if (!line.isEmpty() && line.charAt(line.length() - 1) == '\r') {
                line = line.substring(0, line.length() - 1);
            }
            if (line.isEmpty()) {
                continue;
            }
            String[] parts = line.split("\t", -1);
            if (parts.length != 5) {
                continue;
            }
            String id = parts[0];
            if (!isValidTransferId(id) || !seen.add(id)) {
                continue;
            }
            long size;
            long createdAt;
            try {
                size = Long.parseLong(parts[3]);
                createdAt = Long.parseLong(parts[4]);
            } catch (NumberFormatException e) {
                seen.remove(id);
                continue;
            }
            if (size < 0 || size > MAX_TRANSFER_BYTES || createdAt <= 0) {
                seen.remove(id);
                continue;
            }
            entries.add(new Entry(
                    id,
                    BridgePolicy.sanitizeDisplayName(parts[1]),
                    BridgePolicy.normalizeMimeType(parts[2]),
                    size,
                    createdAt));
        }
        return entries;
    }

    /**
     * Returns at most {@code max} entries, newest {@code createdAt} first.
     * The sort is stable, so equal timestamps keep their existing order.
     */
    public static List<Entry> retainNewest(List<Entry> entries, int max) {
        if (entries == null || entries.isEmpty() || max <= 0) {
            return new ArrayList<>();
        }
        List<Entry> sorted = new ArrayList<>(entries.size());
        for (Entry entry : entries) {
            if (entry != null && isValidTransferId(entry.id)) {
                sorted.add(entry);
            }
        }
        Collections.sort(sorted, new Comparator<Entry>() {
            @Override
            public int compare(Entry left, Entry right) {
                return Long.compare(right.createdAt, left.createdAt);
            }
        });
        if (sorted.size() > max) {
            return new ArrayList<>(sorted.subList(0, max));
        }
        return sorted;
    }

    /** Builds the read-only content URI for a staged transfer id. */
    public static String transferUriForId(String id) {
        if (!isValidTransferId(id)) {
            return null;
        }
        return "content://" + AUTHORITY + "/" + STAGED_SEGMENT + "/" + id;
    }

    /**
     * Extracts the staged transfer id from a content URI. Only the exact
     * {@code content://<authority>/staged/<valid-id>} shape is accepted; any
     * extra segment, query, fragment or percent-encoding is rejected.
     */
    public static String transferIdFromUri(String uriString) {
        if (uriString == null) {
            return null;
        }
        String prefix = "content://" + AUTHORITY + "/" + STAGED_SEGMENT + "/";
        if (!uriString.startsWith(prefix)) {
            return null;
        }
        String rest = uriString.substring(prefix.length());
        if (rest.indexOf('/') >= 0 || rest.indexOf('?') >= 0 || rest.indexOf('#') >= 0) {
            return null;
        }
        return isValidTransferId(rest) ? rest : null;
    }

    /** Human-readable size for the file chooser labels (binary units). */
    public static String formatSize(long bytes) {
        if (bytes < 1024) {
            return bytes + " B";
        }
        double value = bytes;
        String[] units = {"KiB", "MiB", "GiB"};
        int unit = -1;
        do {
            value /= 1024.0;
            unit++;
        } while (value >= 1024.0 && unit < units.length - 1);
        return String.format(Locale.ROOT, "%.1f %s", value, units[unit]);
    }
}
