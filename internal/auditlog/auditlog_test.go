package auditlog

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func bufferLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func openTestLog(t *testing.T, path string, opts Options) (*Log, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	if opts.Logger == nil {
		opts.Logger = bufferLogger(&buf)
	}
	l, err := Open(path, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return l, &buf
}

func readFileLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	trimmed := strings.TrimSuffix(string(data), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func eventIDs(events []Event) []uint64 {
	out := make([]uint64, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.ID)
	}
	return out
}

func TestOpenAppendLoadAndShape(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "state", "audit.jsonl")
	l, _ := openTestLog(t, path, Options{})

	if got := fileModeOf(t, filepath.Dir(path)); got != 0o700 {
		t.Fatalf("audit dir mode = %o, want 700", got)
	}
	if got := fileModeOf(t, path); got != 0o600 {
		t.Fatalf("audit file mode = %o, want 600", got)
	}

	required := Event{Op: "pair", Source: "local", Ok: true}
	if err := l.Append(required); err != nil {
		t.Fatalf("Append required: %v", err)
	}
	if err := l.Append(Event{
		Op: "devices.rename", Source: "remote", DeviceID: "dev-1", Ok: false,
		Code: "auth.invalid_request", AccessMode: "owner", EffectiveRole: "owner",
		TargetDeviceID: "dev-2",
	}); err != nil {
		t.Fatalf("Append optional: %v", err)
	}
	if err := l.Append(Event{
		Op: "workspaces.update", Source: "local", DeviceID: "", Ok: true,
		TargetWorkspaceID: "ws-1", TargetPluginID: "plugin-x", TargetJobID: "job-1",
	}); err != nil {
		t.Fatalf("Append targets: %v", err)
	}

	list := l.List(0)
	if len(list) != 3 {
		t.Fatalf("List(0) = %d events, want 3", len(list))
	}
	wantIDs := []uint64{3, 2, 1}
	if got := eventIDs(list); !equalIDs(got, wantIDs) {
		t.Fatalf("List(0) ids = %v, want %v", got, wantIDs)
	}
	// Newest first even when appends fall in the same millisecond.
	for i := 1; i < len(list); i++ {
		if list[i-1].TsMs < list[i].TsMs {
			t.Fatalf("events not ordered by tsMs: %+v", list)
		}
	}
	if got := eventIDs(l.List(2)); !equalIDs(got, []uint64{3, 2}) {
		t.Fatalf("List(2) ids = %v", got)
	}

	lines := readFileLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("file lines = %d, want 3", len(lines))
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("line 0 json: %v", err)
	}
	requiredKeys := []string{"id", "tsMs", "op", "source", "deviceId", "ok", "code"}
	if len(first) != len(requiredKeys) {
		t.Fatalf("required event keys = %v, want exactly %v", first, requiredKeys)
	}
	for _, key := range requiredKeys {
		if _, ok := first[key]; !ok {
			t.Fatalf("required event missing %q: %v", key, first)
		}
	}
	if v, ok := first["deviceId"]; !ok || v != "" {
		t.Fatalf("empty deviceId must be serialized as empty string: %v", first)
	}
	if v, ok := first["code"]; !ok || v != "" {
		t.Fatalf("empty code must be serialized as empty string: %v", first)
	}
	var second map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("line 1 json: %v", err)
	}
	for _, key := range []string{"accessMode", "effectiveRole", "targetDeviceId"} {
		if _, ok := second[key]; !ok {
			t.Fatalf("optional event missing %q: %v", key, second)
		}
	}
	if _, ok := second["targetWorkspaceId"]; ok {
		t.Fatalf("empty optional field was serialized: %v", second)
	}

	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, buf := openTestLog(t, path, Options{})
	loaded := reopened.List(0)
	if got := eventIDs(loaded); !equalIDs(got, wantIDs) {
		t.Fatalf("reloaded ids = %v, want %v", got, wantIDs)
	}
	if loaded[0].TsMs != list[0].TsMs || loaded[0].Op != list[0].Op {
		t.Fatalf("reloaded event mismatch: %+v vs %+v", loaded[0], list[0])
	}
	if err := reopened.Append(Event{Op: "plugins.enable", Source: "local", Ok: true}); err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	after := reopened.List(0)
	if len(after) != 4 || after[0].ID != 4 {
		t.Fatalf("append after reopen = %v, want new id 4", eventIDs(after))
	}
	if strings.TrimSpace(buf.String()) != "" {
		t.Fatalf("unexpected warnings on clean load: %s", buf.String())
	}
}

func TestBoundedRollingByEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, _ := openTestLog(t, path, Options{MaxEvents: 3})
	for i := 0; i < 5; i++ {
		if err := l.Append(Event{
			Op: "plugins.install", Source: "local", Ok: true,
			TargetPluginID: "plugin-" + strings.Repeat("x", i+1),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	list := l.List(0)
	if len(list) != 3 {
		t.Fatalf("retained = %d, want 3", len(list))
	}
	if got := eventIDs(list); !equalIDs(got, []uint64{5, 4, 3}) {
		t.Fatalf("retained ids = %v, want [5 4 3]", got)
	}
	lines := readFileLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("file lines = %d, want 3", len(lines))
	}
	raw := strings.Join(lines, "\n")
	if strings.Contains(raw, "plugin-x\n") || strings.Contains(raw, "plugin-xx\n") {
		t.Fatalf("trimmed events still present in file: %s", raw)
	}
	for _, ev := range list {
		if len(ev.TargetPluginID) < 3 {
			t.Fatalf("expected newest plugin ids, got %+v", list)
		}
	}
	// No temporary files are left behind by the atomic trim rewrite.
	if temps, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".audit-*.tmp")); len(temps) != 0 {
		t.Fatalf("leftover temp files = %v", temps)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, _ := openTestLog(t, path, Options{MaxEvents: 3})
	if got := eventIDs(reopened.List(0)); !equalIDs(got, []uint64{5, 4, 3}) {
		t.Fatalf("reloaded ids = %v", got)
	}
	if err := reopened.Append(Event{Op: "plugins.install", Source: "local", Ok: true, TargetPluginID: "plugin-6"}); err != nil {
		t.Fatalf("append after reload: %v", err)
	}
	if got := eventIDs(reopened.List(0)); !equalIDs(got, []uint64{6, 5, 4}) {
		t.Fatalf("ids after reload append = %v, want [6 5 4]", got)
	}
}

func TestBoundedRollingByBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	sample := Event{
		ID: 999999, TsMs: 9999999999999, Op: "plugins.install", Source: "local",
		DeviceID: "dev-aaaaaaaa", Ok: true, TargetPluginID: strings.Repeat("p", 120),
	}
	sampleRaw, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	sampleLine := int64(len(sampleRaw) + 1)
	maxBytes := sampleLine*3 + sampleLine/2
	l, _ := openTestLog(t, path, Options{MaxEvents: 100, MaxBytes: maxBytes})
	for i := 0; i < 5; i++ {
		if err := l.Append(Event{
			Op: "plugins.install", Source: "local", DeviceID: "dev-aaaaaaaa", Ok: true,
			TargetPluginID: strings.Repeat("p", 120),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	list := l.List(0)
	if len(list) != 3 {
		t.Fatalf("retained = %d, want 3 under MaxBytes=%d", len(list), maxBytes)
	}
	if got := eventIDs(list); !equalIDs(got, []uint64{5, 4, 3}) {
		t.Fatalf("retained ids = %v, want [5 4 3]", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maxBytes {
		t.Fatalf("file size = %d, want <= %d", info.Size(), maxBytes)
	}

	// A single event larger than MaxBytes is still retained (at least the
	// newest record survives so the timeline does not become empty).
	tinyPath := filepath.Join(t.TempDir(), "tiny.jsonl")
	tiny, _ := openTestLog(t, tinyPath, Options{MaxBytes: 16})
	for i := 0; i < 3; i++ {
		if err := tiny.Append(Event{Op: "pair", Source: "local", Ok: true}); err != nil {
			t.Fatalf("tiny append %d: %v", i, err)
		}
	}
	if got := eventIDs(tiny.List(0)); !equalIDs(got, []uint64{3}) {
		t.Fatalf("tiny retained ids = %v, want [3]", got)
	}
}

func TestLoadSkipsBadLinesAndWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, _ := openTestLog(t, path, Options{})
	if err := l.Append(Event{Op: "pair", Source: "local", Ok: true}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Op: "devices.revoke", Source: "remote", DeviceID: "dev-1", Ok: true, TargetDeviceID: "dev-2"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	valid := readFileLines(t, path)
	if len(valid) != 2 {
		t.Fatalf("seed lines = %d", len(valid))
	}
	var content strings.Builder
	content.WriteString(valid[0])
	content.WriteString("\nnot-json-at-all\n")
	content.WriteString(`{"id":0,"tsMs":1,"op":"pair"}` + "\n")
	content.WriteString("\n")
	content.WriteString(valid[1])
	content.WriteString("\n")
	content.WriteString(`{"id":9,"tsMs":9}` + "\n")
	content.WriteString(`{"id":8,"tsMs":0,"op":"pair"}` + "\n")
	if err := os.WriteFile(path, []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	loaded, err := Open(path, Options{Logger: bufferLogger(&buf)})
	if err != nil {
		t.Fatalf("Open with bad lines: %v", err)
	}
	defer func() { _ = loaded.Close() }()
	list := loaded.List(0)
	if len(list) != 2 {
		t.Fatalf("loaded valid events = %d, want 2", len(list))
	}
	if got := eventIDs(list); !equalIDs(got, []uint64{2, 1}) {
		t.Fatalf("loaded ids = %v, want [2 1]", got)
	}
	warn := buf.String()
	if !strings.Contains(warn, "skipping invalid line") {
		t.Fatalf("expected bad-line warning, got: %s", warn)
	}
	if strings.Contains(warn, "not-json-at-all") {
		t.Fatalf("warning leaked raw line content: %s", warn)
	}
	if err := loaded.Append(Event{Op: "plugins.enable", Source: "local", Ok: true}); err != nil {
		t.Fatalf("Append after bad-line load: %v", err)
	}
	if got := eventIDs(loaded.List(0)); !equalIDs(got, []uint64{3, 2, 1}) {
		t.Fatalf("ids after append = %v, want [3 2 1]", got)
	}
}

func TestWriteFailureWarnsKeepsMemoryAndRecovers(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "state")
	path := filepath.Join(dir, "audit.jsonl")
	l, buf := openTestLog(t, path, Options{})
	if err := l.Append(Event{Op: "pair", Source: "local", Ok: true}); err != nil {
		t.Fatalf("first append: %v", err)
	}
	// Removing the directory makes the next append fail even when the test
	// runs as root (no permission bits involved).
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	err := l.Append(Event{Op: "plugins.install", Source: "local", Ok: false, Code: "unavailable"})
	if err == nil {
		t.Fatal("append with missing directory unexpectedly succeeded")
	}
	logged := buf.String()
	if !strings.Contains(logged, "audit log") || !strings.Contains(logged, "append failed") {
		t.Fatalf("expected write-failure warning, got: %s", logged)
	}
	// The failed event still appears in the in-memory timeline.
	list := l.List(0)
	if len(list) != 2 || list[0].ID != 2 || list[0].Ok || list[0].Code != "unavailable" {
		t.Fatalf("in-memory list after write failure = %+v", list)
	}
	// A later append rewrites the full retained history and repairs the file.
	if err := l.Append(Event{Op: "plugins.enable", Source: "local", Ok: true}); err != nil {
		t.Fatalf("append after failure: %v", err)
	}
	lines := readFileLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("recovered file lines = %d, want 3", len(lines))
	}
	if got := eventIDs(l.List(0)); !equalIDs(got, []uint64{3, 2, 1}) {
		t.Fatalf("ids after recovery = %v", got)
	}
}

func TestListOrderingLimitCopyAndConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, _ := openTestLog(t, path, Options{})
	timestamps := []int64{300, 100, 200, 200}
	for i, ts := range timestamps {
		if err := l.Append(Event{Op: "pair", Source: "local", Ok: true, TsMs: ts}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	// tsMs descending, then id descending: 300/id1, 200/id4, 200/id3, 100/id2.
	if got := eventIDs(l.List(0)); !equalIDs(got, []uint64{1, 4, 3, 2}) {
		t.Fatalf("order = %v, want [1 4 3 2]", got)
	}
	if got := eventIDs(l.List(2)); !equalIDs(got, []uint64{1, 4}) {
		t.Fatalf("limit 2 = %v, want [1 4]", got)
	}
	copied := l.List(0)
	copied[0].Op = "mutated"
	if l.List(0)[0].Op != "pair" {
		t.Fatal("List returned a slice aliasing internal state")
	}

	// Concurrent appends receive unique, monotonically assigned ids.
	concPath := filepath.Join(t.TempDir(), "concurrent.jsonl")
	cl, _ := openTestLog(t, concPath, Options{})
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- cl.Append(Event{Op: "plugins.enable", Source: "local", Ok: true, DeviceID: "dev", TargetPluginID: "p"})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent append: %v", err)
		}
	}
	got := cl.List(0)
	if len(got) != n {
		t.Fatalf("concurrent retained = %d, want %d", len(got), n)
	}
	seen := map[uint64]bool{}
	for _, ev := range got {
		if ev.ID == 0 || ev.ID > n || seen[ev.ID] {
			t.Fatalf("concurrent ids invalid/duplicate: %v", eventIDs(got))
		}
		seen[ev.ID] = true
	}
	if lines := readFileLines(t, concPath); len(lines) != n {
		t.Fatalf("concurrent file lines = %d, want %d", len(lines), n)
	}
}

func TestOpenErrorsAndShutdown(t *testing.T) {
	if _, err := Open("", Options{}); err == nil {
		t.Fatal("Open with empty path succeeded")
	}
	if _, err := Open(t.TempDir(), Options{}); err == nil {
		t.Fatal("Open on a directory succeeded")
	}
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(notDir, "audit.jsonl"), Options{}); err == nil {
		t.Fatal("Open below a non-directory succeeded")
	}

	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, _ := openTestLog(t, path, Options{})
	if err := l.Append(Event{Op: "pair", Source: "local", Ok: true}); err != nil {
		t.Fatal(err)
	}
	if err := l.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := l.Append(Event{Op: "pair", Source: "local", Ok: true}); err == nil {
		t.Fatal("Append after Close succeeded")
	}
	if len(l.List(0)) != 1 {
		t.Fatalf("List after Close = %d events, want 1", len(l.List(0)))
	}
}

func TestEventJSONNeverContainsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, _ := openTestLog(t, path, Options{})
	if err := l.Append(Event{
		Op: "devices.rename", Source: "remote", DeviceID: "dev-1", Ok: true,
		AccessMode: "owner", EffectiveRole: "owner",
		TargetDeviceID: "dev-2", TargetWorkspaceID: "ws-1", TargetPluginID: "plugin-1", TargetJobID: "job-1",
	}); err != nil {
		t.Fatal(err)
	}
	lines := readFileLines(t, path)
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("json: %v", err)
	}
	allowed := map[string]bool{
		"id": true, "tsMs": true, "op": true, "source": true, "deviceId": true, "ok": true, "code": true,
		"accessMode": true, "effectiveRole": true,
		"targetDeviceId": true, "targetWorkspaceId": true, "targetPluginId": true, "targetJobId": true,
	}
	if len(m) != len(allowed) {
		t.Fatalf("serialized keys = %v, want only the documented fields", m)
	}
	for key := range m {
		if !allowed[key] {
			t.Fatalf("unexpected serialized key %q", key)
		}
	}
}

func fileModeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func equalIDs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
