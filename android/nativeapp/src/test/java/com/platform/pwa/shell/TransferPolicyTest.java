package com.platform.pwa.shell;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import java.security.SecureRandom;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import org.junit.Test;

public class TransferPolicyTest {

    private static String id(int index) {
        return String.format("transfer%04dxxxxxxx", index);
    }

    private static TransferPolicy.Entry entry(int index, long createdAt) {
        return TransferPolicy.newEntry(
                id(index), "file-" + index + ".txt", "text/plain", index, createdAt);
    }

    @Test
    public void idsAreRandomValidAndBounded() {
        SecureRandom random = new SecureRandom();
        String first = TransferPolicy.newTransferId(random);
        String second = TransferPolicy.newTransferId(random);
        assertTrue(TransferPolicy.isValidTransferId(first));
        assertTrue(TransferPolicy.isValidTransferId(second));
        assertNotEquals(first, second);
        assertFalse(TransferPolicy.isValidTransferId("short"));
        assertFalse(TransferPolicy.isValidTransferId("../" + first));
        assertFalse(TransferPolicy.isValidTransferId(first + "/"));
        assertFalse(TransferPolicy.isValidTransferId(null));
    }

    @Test
    public void entriesSanitizeDisplayNamesAndMimeTypes() {
        TransferPolicy.Entry entry = TransferPolicy.newEntry(
                id(1), "../../evil?.txt", "IMAGE/PNG; charset=x", 10, 100);
        assertEquals(id(1), entry.id);
        assertEquals("evil_.txt", entry.name);
        assertEquals("image/png", entry.mime);
        assertEquals(10, entry.size);
        assertEquals(100, entry.createdAt);

        assertEquals("download", TransferPolicy.newEntry(
                id(1), "/", "not-a-mime", 0, 1).name);
        assertEquals(BridgePolicy.DEFAULT_MIME, TransferPolicy.newEntry(
                id(1), "file.txt", "not-a-mime", 0, 1).mime);
        assertEquals(BridgePolicy.MAX_DISPLAY_NAME_CHARS,
                TransferPolicy.newEntry(
                        id(1), "a".repeat(300), "text/plain", 0, 1).name.length());

        try {
            TransferPolicy.newEntry("short", "a.txt", "text/plain", 0, 1);
            fail("accepted an invalid id");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
        try {
            TransferPolicy.newEntry(id(1), "a.txt", "text/plain",
                    TransferPolicy.MAX_TRANSFER_BYTES + 1, 1);
            fail("accepted a size over the limit");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
        try {
            TransferPolicy.newEntry(id(1), "a.txt", "text/plain", -1, 1);
            fail("accepted a negative size");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
        try {
            TransferPolicy.newEntry(id(1), "a.txt", "text/plain", 0, 0);
            fail("accepted an invalid timestamp");
        } catch (IllegalArgumentException expected) {
            // Expected.
        }
    }

    @Test
    public void perFileLimitIsTwoGiB() {
        assertEquals(2L * 1024L * 1024L * 1024L, TransferPolicy.MAX_TRANSFER_BYTES);
        assertTrue(TransferPolicy.canAppend(0, TransferPolicy.MAX_TRANSFER_BYTES));
        assertTrue(TransferPolicy.canAppend(TransferPolicy.MAX_TRANSFER_BYTES, 0));
        assertTrue(TransferPolicy.canAppend(TransferPolicy.MAX_TRANSFER_BYTES - 1, 1));
        assertFalse(TransferPolicy.canAppend(TransferPolicy.MAX_TRANSFER_BYTES, 1));
        assertFalse(TransferPolicy.canAppend(0, TransferPolicy.MAX_TRANSFER_BYTES + 1));
        assertFalse(TransferPolicy.canAppend(-1, 1));
        assertFalse(TransferPolicy.canAppend(0, -1));
        assertFalse(TransferPolicy.canAppend(TransferPolicy.MAX_TRANSFER_BYTES + 1, 0));
    }

    @Test
    public void retainsOnlyNewestEntriesInNewestFirstOrder() {
        List<TransferPolicy.Entry> entries = new ArrayList<>();
        for (int i = 1; i <= 25; i++) {
            entries.add(entry(i, i * 1000L));
        }
        List<TransferPolicy.Entry> retained =
                TransferPolicy.retainNewest(entries, TransferPolicy.MAX_STAGED_TRANSFERS);
        assertEquals(20, retained.size());
        assertEquals(id(25), retained.get(0).id);
        assertEquals(id(6), retained.get(19).id);
        for (int i = 1; i < retained.size(); i++) {
            assertTrue(retained.get(i - 1).createdAt >= retained.get(i).createdAt);
        }
        assertEquals(25, entries.size());
        assertEquals(3, TransferPolicy.retainNewest(entries, 3).size());
        assertTrue(TransferPolicy.retainNewest(entries, 0).isEmpty());
        assertTrue(TransferPolicy.retainNewest(null, 20).isEmpty());
    }

    @Test
    public void retainsEqualTimestampsInExistingOrder() {
        List<TransferPolicy.Entry> entries = Arrays.asList(
                entry(1, 100),
                entry(2, 100),
                entry(3, 50));
        List<TransferPolicy.Entry> retained = TransferPolicy.retainNewest(entries, 2);
        assertEquals(2, retained.size());
        assertEquals(id(1), retained.get(0).id);
        assertEquals(id(2), retained.get(1).id);
    }

    @Test
    public void indexRoundTripsAndSanitizesRows() {
        List<TransferPolicy.Entry> entries = Arrays.asList(
                TransferPolicy.newEntry(id(3), "report.txt", "text/plain", 123, 3000),
                TransferPolicy.newEntry(id(2), "照片.jpg", "image/jpeg", 456, 2000),
                TransferPolicy.newEntry(id(1), "archive.zip", "application/zip", 789, 1000));
        String encoded = TransferPolicy.encodeIndex(entries);
        List<TransferPolicy.Entry> parsed = TransferPolicy.parseIndex(encoded);
        assertEquals(3, parsed.size());
        for (int i = 0; i < entries.size(); i++) {
            assertEquals(entries.get(i).id, parsed.get(i).id);
            assertEquals(entries.get(i).name, parsed.get(i).name);
            assertEquals(entries.get(i).mime, parsed.get(i).mime);
            assertEquals(entries.get(i).size, parsed.get(i).size);
            assertEquals(entries.get(i).createdAt, parsed.get(i).createdAt);
        }
    }

    @Test
    public void indexParsingSkipsMalformedLinesAndDuplicates() {
        String text = "garbage\n"
                + id(1) + "\tfirst.txt\ttext/plain\t10\t100\r\n"
                + id(1) + "\tduplicate.txt\ttext/plain\t11\t101\n"
                + id(2) + "\t../evil?.txt\tIMAGE/PNG\tnot-a-number\t102\n"
                + id(3) + "\tthird.txt\ttext/plain\t-1\t103\n"
                + id(4) + "\tfourth.txt\ttext/plain\t12\t0\n"
                + id(5) + "\tmissing-fields\ttext/plain\n"
                + id(6) + "\tbad-mime\tnot-a-mime\t13\t106\n"
                + id(7) + "\ttoo-big\ttext/plain\t" + (TransferPolicy.MAX_TRANSFER_BYTES + 1)
                + "\t107\n";
        List<TransferPolicy.Entry> parsed = TransferPolicy.parseIndex(text);
        assertEquals(2, parsed.size());
        assertEquals(id(1), parsed.get(0).id);
        assertEquals("first.txt", parsed.get(0).name);
        assertEquals(id(6), parsed.get(1).id);
        assertEquals(BridgePolicy.DEFAULT_MIME, parsed.get(1).mime);
        assertEquals(13, parsed.get(1).size);
        assertTrue(TransferPolicy.parseIndex(null).isEmpty());
        assertTrue(TransferPolicy.parseIndex("").isEmpty());
    }

    @Test
    public void indexParsingIsBounded() {
        StringBuilder text = new StringBuilder();
        for (int i = 1; i <= 150; i++) {
            text.append(id(i)).append('\t')
                    .append("file").append(i).append(".txt").append('\t')
                    .append("text/plain\t").append(i).append('\t').append(i).append('\n');
        }
        List<TransferPolicy.Entry> parsed = TransferPolicy.parseIndex(text.toString());
        assertEquals(TransferPolicy.MAX_INDEX_ENTRIES, parsed.size());
    }

    @Test
    public void mapsStagedIdsToContentUrisOnly() {
        String validId = "abcdefghijklmnopqrstuv";
        String uri = TransferPolicy.transferUriForId(validId);
        assertEquals("content://com.platform.pwa.shell.files/staged/" + validId, uri);
        assertEquals(validId, TransferPolicy.transferIdFromUri(uri));
        assertNull(TransferPolicy.transferUriForId("../etc/passwd"));
        assertNull(TransferPolicy.transferUriForId(null));
        assertNull(TransferPolicy.transferIdFromUri(null));
        assertNull(TransferPolicy.transferIdFromUri(
                "content://other.example/staged/" + validId));
        assertNull(TransferPolicy.transferIdFromUri(
                "content://com.platform.pwa.shell.files/staged/" + validId + "/extra"));
        assertNull(TransferPolicy.transferIdFromUri(
                "content://com.platform.pwa.shell.files/staged/" + validId + "?x=1"));
        assertNull(TransferPolicy.transferIdFromUri(
                "content://com.platform.pwa.shell.files/staged/" + validId + "#frag"));
        assertNull(TransferPolicy.transferIdFromUri(
                "content://com.platform.pwa.shell.files/staged/%2e%2e%2f" + validId));
        assertNull(TransferPolicy.transferIdFromUri(
                "content://com.platform.pwa.shell.files/staged/"));
    }

    @Test
    public void formatsSizesForTheChooser() {
        assertEquals("0 B", TransferPolicy.formatSize(0));
        assertEquals("1023 B", TransferPolicy.formatSize(1023));
        assertEquals("1.0 KiB", TransferPolicy.formatSize(1024));
        assertEquals("1.5 KiB", TransferPolicy.formatSize(1536));
        assertEquals("2.0 GiB", TransferPolicy.formatSize(2L * 1024L * 1024L * 1024L));
        assertNotNull(TransferPolicy.formatSize(123456789L));
    }
}
