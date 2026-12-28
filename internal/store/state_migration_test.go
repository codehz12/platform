package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"platform/internal/session"
)

func writeRawState(t *testing.T, stateDir string, raw []byte) string {
	t.Helper()
	mustMkdirAll(t, stateDir, 0o700)
	path := filepath.Join(stateDir, "state.json")
	mustWriteFile(t, path, raw, 0o600)
	return path
}

func v1StateJSON(workspace string) string {
	return `{"schemaVersion":1,"session":{"sessionId":"s-old","workspaceRoot":` +
		`"` + workspace + `","createdAtMs":1766000000000,"schemaVersion":1}}`
}

func TestStateVersion(t *testing.T) {
	t.Run("missing directory or file wraps not found", func(t *testing.T) {
		s, stateDir, _ := newTestStore(t)
		if _, err := s.StateVersion(); !errors.Is(err, session.ErrStateNotFound) {
			t.Fatalf("StateVersion() missing dir error = %v, want ErrStateNotFound", err)
		}
		if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("StateVersion created stateDir: %v", err)
		}
		mustMkdirAll(t, stateDir, 0o700)
		if _, err := s.StateVersion(); !errors.Is(err, session.ErrStateNotFound) {
			t.Fatalf("StateVersion() missing file error = %v, want ErrStateNotFound", err)
		}
	})

	t.Run("reports top-level schema without validating body", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
			want int
		}{
			{"v1", `{"schemaVersion":1,"session":{"workspaceRoot":"/x"}}`, 1},
			{"v2", `{"schemaVersion":2,"session":{"sessionId":"s"}}`, 2},
			{"v0-empty", `{}`, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				stateDir := filepath.Join(root, "state")
				path := writeRawState(t, stateDir, []byte(tc.raw))
				s := New(stateDir, filepath.Join(root, "run"))
				got, err := s.StateVersion()
				if err != nil || got != tc.want {
					t.Fatalf("StateVersion() = (%d, %v), want (%d, nil)", got, err, tc.want)
				}
				if raw := readFileBytes(t, path); string(raw) != tc.raw {
					t.Fatalf("StateVersion modified state.json")
				}
			})
		}
	})

	t.Run("rejects corrupt files without NotFound sentinel", func(t *testing.T) {
		cases := []struct {
			name string
			raw  []byte
			want string
		}{
			{"invalid json", []byte(`{`), "json"},
			{"trailing", []byte(`{"schemaVersion":2} x`), "json"},
			{"non utf8", []byte{0xff, 0xfe}, "utf-8"},
			{"wrong type", []byte(`{"schemaVersion":"2"}`), "json"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				stateDir := filepath.Join(root, "state")
				path := writeRawState(t, stateDir, tc.raw)
				s := New(stateDir, filepath.Join(root, "run"))
				_, err := s.StateVersion()
				if err == nil || errors.Is(err, session.ErrStateNotFound) {
					t.Fatalf("StateVersion() error = %v, want non-NotFound error", err)
				}
				if !strings.Contains(strings.ToLower(err.Error()), tc.want) {
					t.Errorf("StateVersion() error = %q, want substring %q", err, tc.want)
				}
				if !bytes.Equal(readFileBytes(t, path), tc.raw) {
					t.Fatal("StateVersion modified corrupt file")
				}
			})
		}
	})

	t.Run("state.json directory is not NotFound", func(t *testing.T) {
		s, stateDir, _ := newTestStore(t)
		mustMkdirAll(t, filepath.Join(stateDir, "state.json"), 0o700)
		if _, err := s.StateVersion(); err == nil || errors.Is(err, session.ErrStateNotFound) {
			t.Fatalf("StateVersion() error = %v, want non-NotFound error", err)
		}
	})
}

func TestLoadStateV1(t *testing.T) {
	t.Run("valid v1 with clean absolute existing directory", func(t *testing.T) {
		root := t.TempDir()
		ws := filepath.Join(root, "workspace")
		mustMkdirAll(t, ws, 0o700)
		stateDir := filepath.Join(root, "state")
		// Extra unknown fields are ignored; the root must already be clean.
		raw := `{"schemaVersion":1,"future":true,"session":{"sessionId":"s-old",` +
			`"workspaceRoot":"` + ws + `",` +
			`"createdAtMs":1766000000000,"schemaVersion":1,"extra":1}}`
		path := writeRawState(t, stateDir, []byte(raw))

		s := New(stateDir, filepath.Join(root, "run"))
		got, err := s.LoadStateV1()
		if err != nil {
			t.Fatalf("LoadStateV1() = %v", err)
		}
		if got.SchemaVersion != 1 || got.Session.SchemaVersion != 1 ||
			got.Session.ID != "s-old" || got.Session.CreatedAtMs != 1766000000000 ||
			got.Session.WorkspaceRoot != ws {
			t.Fatalf("LoadStateV1() = %+v", got)
		}
		if string(readFileBytes(t, path)) != raw {
			t.Fatal("LoadStateV1 modified state.json")
		}
		entries, err := os.ReadDir(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "state.json" {
			t.Fatalf("LoadStateV1 created files: %v", entries)
		}
	})

	t.Run("missing state wraps ErrStateNotFound", func(t *testing.T) {
		s, stateDir, _ := newTestStore(t)
		if _, err := s.LoadStateV1(); !errors.Is(err, session.ErrStateNotFound) {
			t.Fatalf("LoadStateV1() error = %v, want ErrStateNotFound", err)
		}
		if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("LoadStateV1 created stateDir")
		}
	})

	t.Run("rejects corrupt or invalid v1 state", func(t *testing.T) {
		root := t.TempDir()
		ws := filepath.Join(root, "workspace")
		mustMkdirAll(t, ws, 0o700)
		filePath := filepath.Join(root, "workspace-file")
		mustWriteFile(t, filePath, []byte("x"), 0o600)
		missing := filepath.Join(root, "missing-workspace")
		base := func(rootPath string) string {
			return `{"schemaVersion":1,"session":{"sessionId":"s1","workspaceRoot":"` + rootPath +
				`","createdAtMs":1,"schemaVersion":1}}`
		}
		cases := []struct {
			name    string
			content []byte
			want    string
		}{
			{"invalid json", []byte(`{`), "json"},
			{"trailing garbage", []byte(base(ws) + ` x`), "json"},
			{"non utf8", []byte{0xff, 0xfe}, "utf-8"},
			{"top schema 2", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","workspaceRoot":"` + ws + `","createdAtMs":1,"schemaVersion":2}}`), "schemaversion"},
			{"top schema zero", []byte(`{"schemaVersion":0,"session":{"sessionId":"s1","workspaceRoot":"` + ws + `","createdAtMs":1,"schemaVersion":1}}`), "schemaversion"},
			{"inner schema 2", []byte(`{"schemaVersion":1,"session":{"sessionId":"s1","workspaceRoot":"` + ws + `","createdAtMs":1,"schemaVersion":2}}`), "schemaversion"},
			{"missing session id", []byte(`{"schemaVersion":1,"session":{"sessionId":" ","workspaceRoot":"` + ws + `","createdAtMs":1,"schemaVersion":1}}`), "sessionid"},
			{"zero created", []byte(`{"schemaVersion":1,"session":{"sessionId":"s1","workspaceRoot":"` + ws + `","createdAtMs":0,"schemaVersion":1}}`), "createdatms"},
			{"negative created", []byte(`{"schemaVersion":1,"session":{"sessionId":"s1","workspaceRoot":"` + ws + `","createdAtMs":-1,"schemaVersion":1}}`), "createdatms"},
			{"missing workspaceRoot", []byte(`{"schemaVersion":1,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":1}}`), "workspaceroot"},
			{"relative workspaceRoot", []byte(base("relative/workspace")), "workspaceroot"},
			{"unclean workspaceRoot", []byte(base(ws + string(os.PathSeparator) + ".")), "workspaceroot"},
			{"trailing slash workspaceRoot", []byte(base(ws + string(os.PathSeparator))), "workspaceroot"},
			{"nul workspaceRoot", []byte(base(`/work\u0000space`)), "workspaceroot"},
			{"missing workspaceRoot dir", []byte(base(missing)), "workspaceroot"},
			{"workspaceRoot is a file", []byte(base(filePath)), "workspaceroot"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stateDir := filepath.Join(t.TempDir(), "state")
				path := writeRawState(t, stateDir, tc.content)
				s := New(stateDir, filepath.Join(root, "run"))
				_, err := s.LoadStateV1()
				if err == nil {
					t.Fatal("LoadStateV1() = nil error, want rejection")
				}
				if errors.Is(err, session.ErrStateNotFound) {
					t.Fatalf("LoadStateV1() = %v, must not wrap ErrStateNotFound", err)
				}
				if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
					t.Errorf("LoadStateV1() error = %q, want substring %q", err, tc.want)
				}
				if !bytes.Equal(readFileBytes(t, path), tc.content) {
					t.Fatal("LoadStateV1 modified rejected state.json")
				}
				entries, _ := os.ReadDir(stateDir)
				if len(entries) != 1 {
					t.Fatalf("LoadStateV1 created extra files: %v", entries)
				}
			})
		}
	})
}

func backupNames(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "state.json.v1.bak.") {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestBackupStateV1(t *testing.T) {
	newEnv := func(t *testing.T) (s *Store, stateDir, ws, raw, path string) {
		t.Helper()
		root := t.TempDir()
		ws = filepath.Join(root, "workspace")
		mustMkdirAll(t, ws, 0o700)
		stateDir = filepath.Join(root, "state")
		raw = "  " + v1StateJSON(ws) + "\n"
		path = writeRawState(t, stateDir, []byte(raw))
		return New(stateDir, filepath.Join(root, "run")), stateDir, ws, raw, path
	}

	t.Run("copies exact raw bytes with UTC timestamp and unique suffixes", func(t *testing.T) {
		s, stateDir, _, raw, path := newEnv(t)
		// Non-UTC input must format in UTC: 18:11:12+08:00 -> 10:11:12Z.
		now := time.Date(2026, 12, 19, 18, 11, 12, 0, time.FixedZone("CST", 8*3600))
		first, err := s.BackupStateV1(now)
		if err != nil {
			t.Fatalf("BackupStateV1() = %v", err)
		}
		wantFirst := filepath.Join(stateDir, "state.json.v1.bak.20261219T101112Z")
		if first != wantFirst {
			t.Fatalf("backup path = %q, want %q", first, wantFirst)
		}
		if got := readFileBytes(t, first); string(got) != raw {
			t.Fatalf("backup bytes = %q, want exact %q", got, raw)
		}
		assertPerm(t, first, 0o600)
		if string(readFileBytes(t, path)) != raw {
			t.Fatal("BackupStateV1 modified original state.json")
		}
		assertNoTempFiles(t, stateDir)

		// Same timestamp again -> .1, then .2; earlier backups unchanged.
		second, err := s.BackupStateV1(now)
		if err != nil {
			t.Fatalf("second BackupStateV1() = %v", err)
		}
		if second != wantFirst+".1" {
			t.Fatalf("second backup path = %q, want %q", second, wantFirst+".1")
		}
		third, err := s.BackupStateV1(now)
		if err != nil {
			t.Fatalf("third BackupStateV1() = %v", err)
		}
		if third != wantFirst+".2" {
			t.Fatalf("third backup path = %q, want %q", third, wantFirst+".2")
		}
		for _, p := range []string{first, second, third} {
			if got := readFileBytes(t, p); string(got) != raw {
				t.Errorf("backup %s bytes changed", p)
			}
			assertPerm(t, p, 0o600)
		}
		if got := backupNames(t, stateDir); len(got) != 3 {
			t.Errorf("backup names = %v, want 3", got)
		}
	})

	t.Run("copies raw bytes even when not valid UTF-8 or JSON", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		raw := []byte{0xff, 0xfe, 'r', 'a', 'w', 0x00, '\n'}
		path := writeRawState(t, stateDir, raw)
		s := New(stateDir, filepath.Join(root, "run"))
		got, err := s.BackupStateV1(time.Date(2026, 12, 19, 10, 11, 12, 0, time.UTC))
		if err != nil {
			t.Fatalf("BackupStateV1() raw = %v", err)
		}
		if !bytes.Equal(readFileBytes(t, got), raw) {
			t.Fatalf("raw backup bytes = %q, want %q", readFileBytes(t, got), raw)
		}
		if !bytes.Equal(readFileBytes(t, path), raw) {
			t.Fatal("raw source changed")
		}
	})

	t.Run("does not overwrite existing backup at target", func(t *testing.T) {
		s, stateDir, _, raw, path := newEnv(t)
		now := time.Date(2026, 12, 19, 10, 11, 12, 0, time.UTC)
		existing := filepath.Join(stateDir, "state.json.v1.bak.20261219T101112Z")
		mustWriteFile(t, existing, []byte("existing-backup"), 0o600)
		got, err := s.BackupStateV1(now)
		if err != nil {
			t.Fatalf("BackupStateV1() = %v", err)
		}
		if got != existing+".1" {
			t.Fatalf("backup path = %q, want %q", got, existing+".1")
		}
		if string(readFileBytes(t, existing)) != "existing-backup" {
			t.Fatal("existing backup was overwritten")
		}
		if string(readFileBytes(t, got)) != raw {
			t.Fatal("new backup bytes mismatch")
		}
		if string(readFileBytes(t, path)) != raw {
			t.Fatal("original state changed")
		}
	})

	t.Run("missing or unreadable state fails without creating backups", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		s := New(stateDir, filepath.Join(root, "run"))
		now := time.Date(2026, 12, 19, 10, 11, 12, 0, time.UTC)
		if _, err := s.BackupStateV1(now); !errors.Is(err, session.ErrStateNotFound) {
			t.Fatalf("missing state backup error = %v, want ErrStateNotFound", err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "state.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("backup created state.json")
		}

		// A symlink at state.json is not a regular state file: backup fails
		// without following or replacing it and without changing the target.
		mustMkdirAll(t, stateDir, 0o700)
		outside := filepath.Join(root, "outside")
		mustWriteFile(t, outside, []byte("do-not-touch"), 0o600)
		if err := os.Symlink(outside, filepath.Join(stateDir, "state.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BackupStateV1(now); err == nil {
			t.Fatal("symlink state backup = nil error, want failure")
		}
		if string(readFileBytes(t, outside)) != "do-not-touch" {
			t.Fatal("symlink target changed")
		}
		if backups := backupNames(t, stateDir); len(backups) != 0 {
			t.Fatalf("backups created for unreadable state: %v", backups)
		}
	})

	t.Run("backup creation failure leaves original untouched", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permission failure")
		}
		s, stateDir, _, raw, path := newEnv(t)
		if err := os.Chmod(stateDir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(stateDir, 0o700) }()
		if _, err := s.BackupStateV1(time.Date(2026, 12, 19, 10, 11, 12, 0, time.UTC)); err == nil {
			t.Fatal("BackupStateV1() = nil error, want backup permission failure")
		}
		if err := os.Chmod(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if string(readFileBytes(t, path)) != raw {
			t.Fatal("failed backup modified original state.json")
		}
		if backups := backupNames(t, stateDir); len(backups) != 0 {
			t.Fatalf("failed backup left files: %v", backups)
		}
		assertNoTempFiles(t, stateDir)
	})
}
