package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"platform/internal/auth"
	"platform/internal/session"
)

// 注意：本文件不调用 t.Parallel。修改进程 umask 的测试是进程级副作用，
// 必须与其它测试串行。

func validState() session.StateFile {
	return session.StateFile{
		SchemaVersion: session.SchemaVersion,
		Session: session.Session{
			ID:            "session-1",
			CreatedAtMs:   1766000000000,
			SchemaVersion: session.SchemaVersion,
		},
	}
}

func stateWith(mutate func(*session.StateFile)) session.StateFile {
	s := validState()
	mutate(&s)
	return s
}

func validDevice() auth.Device {
	return auth.Device{
		DeviceID:    "dev-1",
		Name:        "tablet",
		PublicKey:   json.RawMessage(`{"kty":"EC","crv":"P-256","x":"a","y":"b"}`),
		CreatedAtMs: 1766000000000,
		LastSeenMs:  1766000000001,
	}
}

func mustMkdirAll(t *testing.T, path string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, perm); err != nil {
		t.Fatalf("MkdirAll(%s) = %v", path, err)
	}
}

func mustWriteFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("WriteFile(%s) = %v", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("Chmod(%s) = %v", path, err)
	}
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) = %v", path, err)
	}
	return data
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%s) = %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", path, got, want)
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) = %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("temporary file %q left behind in %s", entry.Name(), dir)
		}
	}
}

func withUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func newTestStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "run")
	return New(stateDir, runtimeDir), stateDir, runtimeDir
}

func TestLockAndUnlock(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "run")
	s := New(stateDir, runtimeDir)
	t.Cleanup(func() {
		_ = s.Unlock()
		_ = s.Close()
	})

	if err := s.Lock(); err != nil {
		t.Fatalf("Lock() = %v", err)
	}
	if err := s.Lock(); err != nil {
		t.Fatalf("second Lock() = %v, want idempotent nil", err)
	}
	assertPerm(t, stateDir, 0o700)
	assertPerm(t, runtimeDir, 0o700)
	lockPath := filepath.Join(runtimeDir, "lock")
	assertPerm(t, lockPath, 0o600)

	// 同一 stateDir/runtimeDir 的第二个 Store 必须失败。
	s2 := New(stateDir, runtimeDir)
	t.Cleanup(func() { _ = s2.Close() })
	err := s2.Lock()
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("competing Lock() = %v, want ErrLocked", err)
	}
	if !strings.Contains(err.Error(), "state directory already locked") {
		t.Errorf("competing Lock() error = %q, want explicit already-locked message", err)
	}

	// 同一 stateDir、不同 runtimeDir 也必须互斥（stateDir 自身加锁）。
	otherRun := filepath.Join(root, "run-other")
	s3 := New(stateDir, otherRun)
	if err := s3.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("same stateDir, other runtimeDir Lock() = %v, want ErrLocked", err)
	}
	_ = s3.Close()

	// 不同 stateDir、同一 runtimeDir 同样由 runtime 锁文件互斥。
	otherState := filepath.Join(root, "state-other")
	s4 := New(otherState, runtimeDir)
	if err := s4.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("other stateDir, same runtimeDir Lock() = %v, want ErrLocked", err)
	}
	_ = s4.Close()

	if err := s.Unlock(); err != nil {
		t.Fatalf("Unlock() = %v", err)
	}
	// 锁文件保留，不删除，避免 unlink/flock 竞态。
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file after Unlock = %v, want it to remain", err)
	}
	if err := s.Unlock(); err != nil {
		t.Fatalf("second Unlock() = %v, want idempotent nil", err)
	}

	if err := s2.Lock(); err != nil {
		t.Fatalf("Lock() after release = %v", err)
	}
	if err := s.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("Lock() while s2 holds = %v, want ErrLocked", err)
	}
	if err := s2.Unlock(); err != nil {
		t.Fatalf("s2.Unlock() = %v", err)
	}

	// Unlock 后同一 Store 可重新获取；Close 持锁时也释放。
	if err := s.Lock(); err != nil {
		t.Fatalf("re-Lock() = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() while locked = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close() = %v, want idempotent nil", err)
	}
	s5 := New(stateDir, runtimeDir)
	if err := s5.Lock(); err != nil {
		t.Fatalf("Lock() after Close = %v", err)
	}
	if err := s5.Unlock(); err != nil {
		t.Fatalf("s5.Unlock() = %v", err)
	}
	if err := s5.Close(); err != nil {
		t.Fatalf("s5.Close() = %v", err)
	}
}

func TestLockWithRuntimeDirSameAsStateDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "both")
	s := New(dir, dir)
	t.Cleanup(func() { _ = s.Close() })

	if err := s.Lock(); err != nil {
		t.Fatalf("Lock() = %v", err)
	}
	assertPerm(t, dir, 0o700)
	assertPerm(t, filepath.Join(dir, "lock"), 0o600)

	s2 := New(dir, dir)
	if err := s2.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("competing Lock() = %v, want ErrLocked", err)
	}
	_ = s2.Close()

	if err := s.Unlock(); err != nil {
		t.Fatalf("Unlock() = %v", err)
	}
	if err := s2.Lock(); err != nil {
		t.Fatalf("s2.Lock() after release = %v", err)
	}
	if err := s2.Unlock(); err != nil {
		t.Fatalf("s2.Unlock() = %v", err)
	}
}

func TestLockPermissionsUnderUmask(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	runtimeDir := filepath.Join(root, "run")

	// 去掉 owner 写位：若实现依赖 umask 而不显式 chmod，目录无法在内部建文件，
	// 文件也会留下非 0600 的权限。
	withUmask(t, 0o200)

	s := New(stateDir, runtimeDir)
	t.Cleanup(func() {
		_ = s.Unlock()
		_ = s.Close()
	})
	if err := s.Lock(); err != nil {
		t.Fatalf("Lock() = %v", err)
	}
	assertPerm(t, stateDir, 0o700)
	assertPerm(t, runtimeDir, 0o700)
	assertPerm(t, filepath.Join(runtimeDir, "lock"), 0o600)

	if err := s.SaveState(validState()); err != nil {
		t.Fatalf("SaveState() = %v", err)
	}
	assertPerm(t, filepath.Join(stateDir, "state.json"), 0o600)
	if err := s.SaveDevices([]auth.Device{validDevice()}); err != nil {
		t.Fatalf("SaveDevices() = %v", err)
	}
	assertPerm(t, filepath.Join(stateDir, "devices.json"), 0o600)
}

func TestLockRejectsBadDirectories(t *testing.T) {
	t.Run("relative stateDir", func(t *testing.T) {
		root := t.TempDir()
		s := New("relative/state", filepath.Join(root, "run"))
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "stateDir") {
			t.Fatalf("Lock() = %v, want error naming stateDir", err)
		}
	})

	t.Run("empty stateDir", func(t *testing.T) {
		root := t.TempDir()
		s := New("", filepath.Join(root, "run"))
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "stateDir") {
			t.Fatalf("Lock() = %v, want error naming stateDir", err)
		}
	})

	t.Run("relative runtimeDir", func(t *testing.T) {
		root := t.TempDir()
		s := New(filepath.Join(root, "state"), "run")
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "runtimeDir") {
			t.Fatalf("Lock() = %v, want error naming runtimeDir", err)
		}
	})

	t.Run("empty runtimeDir", func(t *testing.T) {
		root := t.TempDir()
		s := New(filepath.Join(root, "state"), "")
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "runtimeDir") {
			t.Fatalf("Lock() = %v, want error naming runtimeDir", err)
		}
	})

	t.Run("stateDir is a file", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, "state")
		mustWriteFile(t, statePath, []byte("not a directory"), 0o600)
		s := New(statePath, filepath.Join(root, "run"))
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Lock() = %v, want not-a-directory error", err)
		}
		if got := string(readFileBytes(t, statePath)); got != "not a directory" {
			t.Errorf("stateDir file was modified: %q", got)
		}
	})

	t.Run("runtimeDir is a file", func(t *testing.T) {
		root := t.TempDir()
		runPath := filepath.Join(root, "run")
		mustWriteFile(t, runPath, []byte("not a directory"), 0o600)
		s := New(filepath.Join(root, "state"), runPath)
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Lock() = %v, want not-a-directory error", err)
		}
		if got := string(readFileBytes(t, runPath)); got != "not a directory" {
			t.Errorf("runtimeDir file was modified: %q", got)
		}
	})

	t.Run("stateDir is a symlink", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		mustMkdirAll(t, realDir, 0o755)
		link := filepath.Join(root, "state")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatalf("Symlink() = %v", err)
		}
		s := New(link, filepath.Join(root, "run"))
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Lock() = %v, want symlink error", err)
		}
		assertPerm(t, realDir, 0o755) // 不跟随、不改权限
	})

	t.Run("runtimeDir is a symlink", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		mustMkdirAll(t, realDir, 0o755)
		link := filepath.Join(root, "run")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatalf("Symlink() = %v", err)
		}
		s := New(filepath.Join(root, "state"), link)
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Lock() = %v, want symlink error", err)
		}
		assertPerm(t, realDir, 0o755)
	})

	t.Run("lock file is a symlink", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		runtimeDir := filepath.Join(root, "run")
		mustMkdirAll(t, runtimeDir, 0o700)
		target := filepath.Join(root, "target")
		mustWriteFile(t, target, []byte("target"), 0o600)
		if err := os.Symlink(target, filepath.Join(runtimeDir, "lock")); err != nil {
			t.Fatalf("Symlink() = %v", err)
		}
		s := New(stateDir, runtimeDir)
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Lock() = %v, want symlink error", err)
		}
		if got := string(readFileBytes(t, target)); got != "target" {
			t.Errorf("symlink target was modified: %q", got)
		}
		// 失败必须释放已取得的 stateDir 目录锁。
		if err := os.Remove(filepath.Join(runtimeDir, "lock")); err != nil {
			t.Fatalf("Remove(lock symlink) = %v", err)
		}
		again := New(stateDir, runtimeDir)
		if err := again.Lock(); err != nil {
			t.Fatalf("Lock() after removing bad lock file = %v", err)
		}
		_ = again.Unlock()
		_ = again.Close()
	})

	t.Run("lock file is a directory", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		runtimeDir := filepath.Join(root, "run")
		lockPath := filepath.Join(runtimeDir, "lock")
		mustMkdirAll(t, lockPath, 0o700)
		s := New(stateDir, runtimeDir)
		if err := s.Lock(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("Lock() = %v, want not-regular-file error", err)
		}
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("Remove(lock dir) = %v", err)
		}
		again := New(stateDir, runtimeDir)
		if err := again.Lock(); err != nil {
			t.Fatalf("Lock() after removing bad lock dir = %v", err)
		}
		_ = again.Unlock()
		_ = again.Close()
	})
}

func TestCheckAbsoluteDirRejectsUnsafeValues(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{"empty", ""},
		{"relative", "state"},
		{"root", "/"},
		{"nul", "/tmp/state\x00evil"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := checkAbsoluteDir(tc.path, "stateDir"); err == nil {
				t.Fatalf("checkAbsoluteDir(%q) = nil error", tc.path)
			}
		})
	}
	if got, err := checkAbsoluteDir("/tmp/state/", "stateDir"); err != nil || got != "/tmp/state" {
		t.Fatalf("checkAbsoluteDir(clean) = %q, %v", got, err)
	}
}

func TestLoadStateFirstRun(t *testing.T) {
	s, stateDir, _ := newTestStore(t)

	if _, err := s.LoadState(); !errors.Is(err, session.ErrStateNotFound) {
		t.Fatalf("LoadState() on missing directory = %v, want session.ErrStateNotFound", err)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadState created stateDir: stat err = %v", err)
	}

	mustMkdirAll(t, stateDir, 0o700)
	if _, err := s.LoadState(); !errors.Is(err, session.ErrStateNotFound) {
		t.Fatalf("LoadState() with missing state.json = %v, want session.ErrStateNotFound", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadState created state.json: stat err = %v", err)
	}

	// state.json 是目录时是“损坏/不可读”，不能伪装成 NotFound。
	if err := os.Mkdir(filepath.Join(stateDir, "state.json"), 0o700); err != nil {
		t.Fatalf("Mkdir(state.json) = %v", err)
	}
	if _, err := s.LoadState(); err == nil || errors.Is(err, session.ErrStateNotFound) {
		t.Fatalf("LoadState() with dir state.json = %v, want non-NotFound error", err)
	}
}

func TestLoadStateRejectsCorruptFiles(t *testing.T) {
	valid := `{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":2}}`
	cases := []struct {
		name    string
		content []byte
		want    string
	}{
		{"invalid json", []byte(`{`), "json"},
		{"trailing garbage", []byte(valid + ` garbage`), "json"},
		{"non utf8", []byte{0xff, 0xfe, 0x7b, 0x7d}, "utf-8"},
		{"top-level null", []byte(`null`), "state schemaversion"},
		{"top-level array", []byte(`[]`), "json"},
		{"top schema missing", []byte(`{"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":2}}`), "state schemaversion"},
		{"top schema zero", []byte(`{"schemaVersion":0,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":2}}`), "state schemaversion"},
		{"top schema legacy 1", []byte(`{"schemaVersion":1,"session":{"sessionId":"s1","workspaceRoot":"/workspace","createdAtMs":1,"schemaVersion":1}}`), "state schemaversion"},
		{"top schema unknown", []byte(`{"schemaVersion":3,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":2}}`), "state schemaversion"},
		{"top schema wrong type", []byte(`{"schemaVersion":"2","session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":2}}`), "json"},
		{"session schema missing", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":1}}`), "session schemaversion"},
		{"session schema zero", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":0}}`), "session schemaversion"},
		{"session schema legacy 1", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":1}}`), "session schemaversion"},
		{"session schema unknown", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":3}}`), "session schemaversion"},
		{"layers disagree", []byte(`{"schemaVersion":3,"session":{"sessionId":"s1","createdAtMs":1,"schemaVersion":2}}`), "state schemaversion"},
		{"missing session", []byte(`{"schemaVersion":2}`), "session schemaversion"},
		{"session null", []byte(`{"schemaVersion":2,"session":null}`), "session schemaversion"},
		{"session wrong type", []byte(`{"schemaVersion":2,"session":"oops"}`), "json"},
		{"missing sessionId", []byte(`{"schemaVersion":2,"session":{"createdAtMs":1,"schemaVersion":2}}`), "sessionid"},
		{"blank sessionId", []byte(`{"schemaVersion":2,"session":{"sessionId":"  ","createdAtMs":1,"schemaVersion":2}}`), "sessionid"},
		{"missing createdAtMs", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","schemaVersion":2}}`), "createdatms"},
		{"zero createdAtMs", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":0,"schemaVersion":2}}`), "createdatms"},
		{"negative createdAtMs", []byte(`{"schemaVersion":2,"session":{"sessionId":"s1","createdAtMs":-1,"schemaVersion":2}}`), "createdatms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			mustMkdirAll(t, stateDir, 0o700)
			path := filepath.Join(stateDir, "state.json")
			mustWriteFile(t, path, tc.content, 0o600)

			s := New(stateDir, filepath.Join(root, "run"))
			_, err := s.LoadState()
			if err == nil {
				t.Fatal("LoadState() = nil error, want rejected corrupt state")
			}
			if errors.Is(err, session.ErrStateNotFound) {
				t.Fatalf("LoadState() = %v, must not wrap ErrStateNotFound for corrupt file", err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Errorf("LoadState() error = %q, want substring %q", err, tc.want)
			}
			if got := readFileBytes(t, path); !bytes.Equal(got, tc.content) {
				t.Errorf("LoadState modified state.json: got %q, want %q", got, tc.content)
			}
		})
	}
}

func TestLoadStateAcceptsValidAndIgnoresUnknownFields(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	mustMkdirAll(t, stateDir, 0o700)
	content := []byte(`{
  "schemaVersion": 2,
  "futureTopLevel": {"enabled": true},
  "session": {
    "sessionId": "s1",
    "createdAtMs": 1766000000000,
    "schemaVersion": 2,
    "futureSessionField": [1, 2, 3]
  }
}`)
	mustWriteFile(t, filepath.Join(stateDir, "state.json"), content, 0o600)

	s := New(stateDir, filepath.Join(root, "run"))
	got, err := s.LoadState()
	if err != nil {
		t.Fatalf("LoadState() = %v", err)
	}
	want := session.StateFile{
		SchemaVersion: 2,
		Session: session.Session{
			ID:            "s1",
			CreatedAtMs:   1766000000000,
			SchemaVersion: 2,
		},
	}
	if got != want {
		t.Errorf("LoadState() = %+v, want %+v", got, want)
	}
}

func TestSaveAndLoadStateRoundTrip(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "nested", "state")
	s := New(stateDir, filepath.Join(root, "run"))
	want := validState()

	if err := s.SaveState(want); err != nil {
		t.Fatalf("SaveState() = %v", err)
	}
	assertPerm(t, stateDir, 0o700)
	assertPerm(t, filepath.Join(stateDir, "state.json"), 0o600)
	assertNoTempFiles(t, stateDir)

	got, err := s.LoadState()
	if err != nil {
		t.Fatalf("LoadState() = %v", err)
	}
	if got != want {
		t.Errorf("LoadState() = %+v, want %+v", got, want)
	}
	gotSession, err := s.LoadSession()
	if err != nil {
		t.Fatalf("LoadSession() = %v", err)
	}
	if gotSession != want.Session {
		t.Errorf("LoadSession() = %+v, want %+v", gotSession, want.Session)
	}

	// 文件里顶层和 session 内的 schemaVersion 都是 2。
	var raw struct {
		SchemaVersion int `json:"schemaVersion"`
		Session       struct {
			SchemaVersion int `json:"schemaVersion"`
		} `json:"session"`
	}
	if err := json.Unmarshal(readFileBytes(t, filepath.Join(stateDir, "state.json")), &raw); err != nil {
		t.Fatalf("decode saved state: %v", err)
	}
	if raw.SchemaVersion != session.SchemaVersion || raw.Session.SchemaVersion != session.SchemaVersion {
		t.Errorf("saved schema versions = top %d / session %d, want %d", raw.SchemaVersion, raw.Session.SchemaVersion, session.SchemaVersion)
	}

	// 已有目录权限过宽时写路径应收紧为 0700。
	if err := os.Chmod(stateDir, 0o755); err != nil {
		t.Fatalf("Chmod(stateDir) = %v", err)
	}
	if err := s.SaveState(want); err != nil {
		t.Fatalf("SaveState() after chmod = %v", err)
	}
	assertPerm(t, stateDir, 0o700)
}

func TestSaveStateRejectsInvalidAndPreservesOldFile(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))
	if err := s.SaveState(validState()); err != nil {
		t.Fatalf("SaveState(valid) = %v", err)
	}
	path := filepath.Join(stateDir, "state.json")
	original := readFileBytes(t, path)

	cases := []struct {
		name  string
		state session.StateFile
	}{
		{"top schema zero", stateWith(func(s *session.StateFile) { s.SchemaVersion = 0 })},
		{"top schema unknown", stateWith(func(s *session.StateFile) { s.SchemaVersion = 3 })},
		{"top schema legacy", stateWith(func(s *session.StateFile) { s.SchemaVersion = 1 })},
		{"session schema zero", stateWith(func(s *session.StateFile) { s.Session.SchemaVersion = 0 })},
		{"session schema unknown", stateWith(func(s *session.StateFile) { s.Session.SchemaVersion = 3 })},
		{"session schema legacy", stateWith(func(s *session.StateFile) { s.Session.SchemaVersion = 1 })},
		{"layers disagree", stateWith(func(s *session.StateFile) {
			s.SchemaVersion = 3
			s.Session.SchemaVersion = 2
		})},
		{"empty sessionId", stateWith(func(s *session.StateFile) { s.Session.ID = "" })},
		{"zero createdAtMs", stateWith(func(s *session.StateFile) { s.Session.CreatedAtMs = 0 })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.SaveState(tc.state); err == nil {
				t.Fatal("SaveState() = nil error, want validation failure")
			}
			if got := readFileBytes(t, path); !bytes.Equal(got, original) {
				t.Errorf("invalid SaveState modified old state.json")
			}
			assertNoTempFiles(t, stateDir)
		})
	}
}

func TestSaveStateAtomicFailureCleansUp(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))

	// 让 rename 的覆盖目标成为目录，从而在临时文件写完后失败。
	target := filepath.Join(stateDir, "state.json")
	mustMkdirAll(t, target, 0o700)
	sentinel := filepath.Join(target, "keep")
	mustWriteFile(t, sentinel, []byte("keep"), 0o600)

	if err := s.SaveState(validState()); err == nil {
		t.Fatal("SaveState() = nil error, want rename failure")
	}
	if got := string(readFileBytes(t, sentinel)); got != "keep" {
		t.Errorf("existing entry changed: %q", got)
	}
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		t.Errorf("target state.json changed: info=%v err=%v", info, err)
	}
	assertNoTempFiles(t, stateDir)
}

func TestSaveAndLoadSession(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))
	want := validState().Session

	if err := s.SaveSession(want); err != nil {
		t.Fatalf("SaveSession() = %v", err)
	}
	state, err := s.LoadState()
	if err != nil {
		t.Fatalf("LoadState() = %v", err)
	}
	if state.SchemaVersion != session.SchemaVersion {
		t.Errorf("top-level schemaVersion = %d, want %d", state.SchemaVersion, session.SchemaVersion)
	}
	if state.Session != want {
		t.Errorf("session = %+v, want %+v", state.Session, want)
	}
	got, err := s.LoadSession()
	if err != nil {
		t.Fatalf("LoadSession() = %v", err)
	}
	if got != want {
		t.Errorf("LoadSession() = %+v, want %+v", got, want)
	}

	path := filepath.Join(stateDir, "state.json")
	original := readFileBytes(t, path)

	bad := []struct {
		name string
		sess session.Session
	}{
		{"schema zero", func() session.Session { x := want; x.SchemaVersion = 0; return x }()},
		{"schema legacy", func() session.Session { x := want; x.SchemaVersion = 1; return x }()},
		{"schema unknown", func() session.Session { x := want; x.SchemaVersion = 3; return x }()},
		{"empty sessionId", func() session.Session { x := want; x.ID = ""; return x }()},
		{"zero createdAtMs", func() session.Session { x := want; x.CreatedAtMs = 0; return x }()},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.SaveSession(tc.sess); err == nil {
				t.Fatal("SaveSession() = nil error, want validation failure")
			}
			if got := readFileBytes(t, path); !bytes.Equal(got, original) {
				t.Errorf("invalid SaveSession modified state.json")
			}
			assertNoTempFiles(t, stateDir)
		})
	}

	missing := New(filepath.Join(root, "missing"), filepath.Join(root, "run"))
	if _, err := missing.LoadSession(); !errors.Is(err, session.ErrStateNotFound) {
		t.Fatalf("LoadSession() on missing state = %v, want ErrStateNotFound", err)
	}
}

func TestLoadDevicesFirstRun(t *testing.T) {
	s, stateDir, _ := newTestStore(t)

	if _, err := s.LoadDevices(); !errors.Is(err, auth.ErrDevicesNotFound) {
		t.Fatalf("LoadDevices() on missing directory = %v, want auth.ErrDevicesNotFound", err)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadDevices created stateDir: stat err = %v", err)
	}

	mustMkdirAll(t, stateDir, 0o700)
	if _, err := s.LoadDevices(); !errors.Is(err, auth.ErrDevicesNotFound) {
		t.Fatalf("LoadDevices() with missing file = %v, want auth.ErrDevicesNotFound", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "devices.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadDevices created devices.json: stat err = %v", err)
	}

	// devices.json 是目录时是损坏/不可读，不能伪装成 NotFound。
	if err := os.Mkdir(filepath.Join(stateDir, "devices.json"), 0o700); err != nil {
		t.Fatalf("Mkdir(devices.json) = %v", err)
	}
	if _, err := s.LoadDevices(); err == nil || errors.Is(err, auth.ErrDevicesNotFound) {
		t.Fatalf("LoadDevices() with dir devices.json = %v, want non-NotFound error", err)
	}
}

func TestLoadDevicesRejectsCorruptFiles(t *testing.T) {
	valid := `[{"deviceId":"dev-1","name":"tablet","publicKey":{"kty":"EC","crv":"P-256","x":"a","y":"b"},"createdAtMs":1766000000000,"lastSeenMs":1766000000001,"revokedAtMs":1766000000002}]`
	cases := []struct {
		name    string
		content []byte
		want    string
	}{
		{"invalid json", []byte(`[`), "json"},
		{"trailing garbage", []byte(valid + `x`), "json"},
		{"non utf8", []byte{0xff, 0xfe, 0x7b, 0x7d}, "utf-8"},
		{"top-level null", []byte(`null`), "json array"},
		{"top-level object", []byte(`{}`), "json array"},
		{"top-level string", []byte(`"devices"`), "json array"},
		{"top-level number", []byte(`42`), "json array"},
		{"empty file", []byte("  \n"), "json array"},
		{"element not object", []byte(`[1]`), "json"},
		{"null element", []byte(`[null]`), "deviceid"},
		{"missing deviceId", []byte(`[{"publicKey":{"kty":"EC"},"createdAtMs":1}]`), "deviceid"},
		{"empty deviceId", []byte(`[{"deviceId":"","publicKey":{"kty":"EC"},"createdAtMs":1}]`), "deviceid"},
		{"blank deviceId", []byte(`[{"deviceId":"  ","publicKey":{"kty":"EC"},"createdAtMs":1}]`), "deviceid"},
		{"missing publicKey", []byte(`[{"deviceId":"d","createdAtMs":1}]`), "publickey"},
		{"null publicKey", []byte(`[{"deviceId":"d","publicKey":null,"createdAtMs":1}]`), "publickey"},
		{"empty object publicKey", []byte(`[{"deviceId":"d","publicKey":{},"createdAtMs":1}]`), "publickey"},
		{"array publicKey", []byte(`[{"deviceId":"d","publicKey":[],"createdAtMs":1}]`), "publickey"},
		{"string publicKey", []byte(`[{"deviceId":"d","publicKey":"x","createdAtMs":1}]`), "publickey"},
		{"number publicKey", []byte(`[{"deviceId":"d","publicKey":1,"createdAtMs":1}]`), "publickey"},
		{"missing createdAtMs", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"}}]`), "createdatms"},
		{"zero createdAtMs", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":0}]`), "createdatms"},
		{"negative createdAtMs", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":-1}]`), "createdatms"},
		{"negative lastSeenMs", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":1,"lastSeenMs":-1}]`), "lastseenms"},
		{"negative revokedAtMs", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":1,"revokedAtMs":-1}]`), "revokedatms"},
		{"duplicate deviceId", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":1},{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":2}]`), "duplicate"},
		{"unknown role", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":1,"role":"owner"}]`), "role"},
		{"wrong case role", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":1,"role":"Admin"}]`), "role"},
		{"whitespace role", []byte(`[{"deviceId":"d","publicKey":{"kty":"EC"},"createdAtMs":1,"role":" admin"}]`), "role"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			mustMkdirAll(t, stateDir, 0o700)
			path := filepath.Join(stateDir, "devices.json")
			mustWriteFile(t, path, tc.content, 0o600)

			s := New(stateDir, filepath.Join(root, "run"))
			_, err := s.LoadDevices()
			if err == nil {
				t.Fatal("LoadDevices() = nil error, want rejected corrupt devices")
			}
			if errors.Is(err, auth.ErrDevicesNotFound) {
				t.Fatalf("LoadDevices() = %v, must not wrap ErrDevicesNotFound for corrupt file", err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Errorf("LoadDevices() error = %q, want substring %q", err, tc.want)
			}
			if got := readFileBytes(t, path); !bytes.Equal(got, tc.content) {
				t.Errorf("LoadDevices modified devices.json: got %q, want %q", got, tc.content)
			}
		})
	}
}

func sameJSONValue(a, b json.RawMessage) bool {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func assertDevicesEqual(t *testing.T, got, want []auth.Device) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len(devices) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.DeviceID != w.DeviceID ||
			g.Name != w.Name ||
			g.CreatedAtMs != w.CreatedAtMs ||
			g.LastSeenMs != w.LastSeenMs ||
			g.RevokedAtMs != w.RevokedAtMs ||
			g.Role != w.Role ||
			!sameJSONValue(g.PublicKey, w.PublicKey) {
			t.Errorf("device[%d] = %+v publicKey=%s, want %+v publicKey=%s", i, g, g.PublicKey, w, w.PublicKey)
		}
	}
}

func TestDevicesRoundTrip(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "nested", "state")
	s := New(stateDir, filepath.Join(root, "run"))
	path := filepath.Join(stateDir, "devices.json")

	// nil 切片必须落成 []，不能是 null。
	if err := s.SaveDevices(nil); err != nil {
		t.Fatalf("SaveDevices(nil) = %v", err)
	}
	assertPerm(t, stateDir, 0o700)
	assertPerm(t, path, 0o600)
	assertNoTempFiles(t, stateDir)
	if got := strings.TrimSpace(string(readFileBytes(t, path))); got != "[]" {
		t.Errorf("SaveDevices(nil) wrote %q, want []", got)
	}
	empty, err := s.LoadDevices()
	if err != nil {
		t.Fatalf("LoadDevices(empty) = %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("LoadDevices(empty) = %#v, want non-nil empty slice", empty)
	}

	if err := s.SaveDevices([]auth.Device{}); err != nil {
		t.Fatalf("SaveDevices(empty) = %v", err)
	}
	if got := strings.TrimSpace(string(readFileBytes(t, path))); got != "[]" {
		t.Errorf("SaveDevices(empty) wrote %q, want []", got)
	}

	active := validDevice()
	active.Role = auth.RoleOperator
	revoked := auth.Device{
		DeviceID:    "dev-2",
		Name:        "old phone",
		PublicKey:   json.RawMessage(`{"kty":"EC","crv":"P-256","x":"c","y":"d"}`),
		CreatedAtMs: 1766000000002,
		LastSeenMs:  1766000000003,
		RevokedAtMs: 1766000000004,
		Role:        auth.RoleAdmin,
	}
	want := []auth.Device{active, revoked}
	if err := s.SaveDevices(want); err != nil {
		t.Fatalf("SaveDevices() = %v", err)
	}
	assertNoTempFiles(t, stateDir)

	got, err := s.LoadDevices()
	if err != nil {
		t.Fatalf("LoadDevices() = %v", err)
	}
	assertDevicesEqual(t, got, want)
	if got[1].RevokedAtMs != revoked.RevokedAtMs {
		t.Errorf("revokedAtMs = %d, want %d", got[1].RevokedAtMs, revoked.RevokedAtMs)
	}
	if got[1].LastSeenMs != revoked.LastSeenMs {
		t.Errorf("lastSeenMs = %d, want %d", got[1].LastSeenMs, revoked.LastSeenMs)
	}
}

func TestSaveDevicesRejectsInvalidAndPreservesOldFile(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))
	if err := s.SaveDevices([]auth.Device{validDevice()}); err != nil {
		t.Fatalf("SaveDevices(valid) = %v", err)
	}
	path := filepath.Join(stateDir, "devices.json")
	original := readFileBytes(t, path)

	bad := []struct {
		name    string
		devices []auth.Device
	}{
		{"missing deviceId", []auth.Device{{PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 1}}},
		{"missing publicKey", []auth.Device{{DeviceID: "d", CreatedAtMs: 1}}},
		{"array publicKey", []auth.Device{{DeviceID: "d", PublicKey: json.RawMessage(`[]`), CreatedAtMs: 1}}},
		{"zero createdAtMs", []auth.Device{{DeviceID: "d", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 0}}},
		{"negative revokedAtMs", []auth.Device{{DeviceID: "d", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 1, RevokedAtMs: -1}}},
		{"unknown role", []auth.Device{{DeviceID: "d", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 1, Role: auth.Role("owner")}}},
		{"role wrong case", []auth.Device{{DeviceID: "d", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 1, Role: auth.Role("Admin")}}},
		{"duplicate deviceId", []auth.Device{
			{DeviceID: "d", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 1},
			{DeviceID: "d", PublicKey: json.RawMessage(`{"kty":"EC"}`), CreatedAtMs: 2},
		}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.SaveDevices(tc.devices); err == nil {
				t.Fatal("SaveDevices() = nil error, want validation failure")
			}
			if got := readFileBytes(t, path); !bytes.Equal(got, original) {
				t.Errorf("invalid SaveDevices modified old devices.json")
			}
			assertNoTempFiles(t, stateDir)
		})
	}
}

func TestSaveDevicesAtomicFailureCleansUp(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))

	target := filepath.Join(stateDir, "devices.json")
	mustMkdirAll(t, target, 0o700)
	sentinel := filepath.Join(target, "keep")
	mustWriteFile(t, sentinel, []byte("keep"), 0o600)

	if err := s.SaveDevices([]auth.Device{validDevice()}); err == nil {
		t.Fatal("SaveDevices() = nil error, want rename failure")
	}
	if got := string(readFileBytes(t, sentinel)); got != "keep" {
		t.Errorf("existing entry changed: %q", got)
	}
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		t.Errorf("target devices.json changed: info=%v err=%v", info, err)
	}
	assertNoTempFiles(t, stateDir)
}

func TestPreparePluginDir(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))

	dir, err := s.PreparePluginDir("pty")
	if err != nil {
		t.Fatalf("PreparePluginDir() = %v", err)
	}
	want := filepath.Join(stateDir, "plugins", "pty")
	if dir != want {
		t.Errorf("PreparePluginDir() = %q, want %q", dir, want)
	}
	if !filepath.IsAbs(dir) {
		t.Errorf("PreparePluginDir() = %q, want absolute path", dir)
	}
	assertPerm(t, stateDir, 0o700)
	assertPerm(t, filepath.Join(stateDir, "plugins"), 0o700)
	assertPerm(t, dir, 0o700)

	// 旧内容（文件与嵌套目录）必须被清空；目标位置原为普通文件也要清掉。
	oldFile := filepath.Join(dir, "old.txt")
	mustWriteFile(t, oldFile, []byte("old"), 0o600)
	mustMkdirAll(t, filepath.Join(dir, "nested"), 0o700)
	mustWriteFile(t, filepath.Join(dir, "nested", "deep.txt"), []byte("deep"), 0o600)

	sibling := filepath.Join(stateDir, "plugins", "fs")
	mustMkdirAll(t, sibling, 0o700)
	keep := filepath.Join(sibling, "keep.txt")
	mustWriteFile(t, keep, []byte("keep"), 0o600)

	dir2, err := s.PreparePluginDir("pty")
	if err != nil {
		t.Fatalf("second PreparePluginDir() = %v", err)
	}
	if dir2 != dir {
		t.Errorf("second PreparePluginDir() = %q, want %q", dir2, dir)
	}
	if _, err := os.Stat(oldFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old file remains after PreparePluginDir: stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "nested")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old nested dir remains after PreparePluginDir: stat err = %v", err)
	}
	if got := string(readFileBytes(t, keep)); got != "keep" {
		t.Errorf("sibling plugin dir was modified: %q", got)
	}

	// 目标位置原为普通文件：准备后应是 0700 目录。
	filePlugin := filepath.Join(stateDir, "plugins", "filestale")
	mustWriteFile(t, filePlugin, []byte("stale"), 0o600)
	if _, err := s.PreparePluginDir("filestale"); err != nil {
		t.Fatalf("PreparePluginDir(stale file) = %v", err)
	}
	info, err := os.Lstat(filePlugin)
	if err != nil {
		t.Fatalf("Lstat(prepared dir) = %v", err)
	}
	if !info.IsDir() {
		t.Errorf("prepared plugin path is not a directory: mode=%v", info.Mode())
	}
	assertPerm(t, filePlugin, 0o700)
}

func TestPreparePluginDirRejectsUnsafeIDs(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))

	ids := []string{
		"",
		".",
		"..",
		"a/b",
		"../escape",
		"/abs",
		`a\b`,
		"a\x00b",
		"a/../b",
		"a//b",
	}
	for i, id := range ids {
		t.Run(fmt.Sprintf("unsafe_%d", i), func(t *testing.T) {
			if _, err := s.PreparePluginDir(id); err == nil {
				t.Fatalf("PreparePluginDir(%q) = nil error, want rejection", id)
			} else if !strings.Contains(strings.ToLower(err.Error()), "plugin") {
				t.Errorf("PreparePluginDir(%q) error = %q, want plugin-related message", id, err)
			}
		})
	}
	// 校验在 I/O 之前：不应创建任何目录，也不应逃逸到 stateDir 外。
	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unsafe pluginId created stateDir: stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unsafe pluginId escaped plugins dir: stat err = %v", err)
	}
}

func TestPreparePluginDirSymlinkAndNonDirSafety(t *testing.T) {
	t.Run("stateDir is a symlink", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		mustMkdirAll(t, realDir, 0o755)
		link := filepath.Join(root, "state")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatalf("Symlink() = %v", err)
		}
		s := New(link, filepath.Join(root, "run"))
		if _, err := s.PreparePluginDir("pty"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("PreparePluginDir() = %v, want symlink error", err)
		}
		if _, err := os.Stat(filepath.Join(realDir, "plugins")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("followed stateDir symlink: stat err = %v", err)
		}
		assertPerm(t, realDir, 0o755)
	})

	t.Run("plugins dir is a symlink", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		mustMkdirAll(t, stateDir, 0o700)
		external := filepath.Join(root, "external")
		mustMkdirAll(t, external, 0o700)
		if err := os.Symlink(external, filepath.Join(stateDir, "plugins")); err != nil {
			t.Fatalf("Symlink() = %v", err)
		}
		s := New(stateDir, filepath.Join(root, "run"))
		if _, err := s.PreparePluginDir("pty"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("PreparePluginDir() = %v, want symlink error", err)
		}
		if _, err := os.Stat(filepath.Join(external, "pty")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("followed plugins symlink: stat err = %v", err)
		}
	})

	t.Run("plugin target is a symlink", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		mustMkdirAll(t, pluginsDir, 0o700)
		external := filepath.Join(root, "external")
		mustMkdirAll(t, external, 0o700)
		link := filepath.Join(pluginsDir, "pty")
		if err := os.Symlink(external, link); err != nil {
			t.Fatalf("Symlink() = %v", err)
		}
		s := New(stateDir, filepath.Join(root, "run"))
		if _, err := s.PreparePluginDir("pty"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("PreparePluginDir() = %v, want symlink error", err)
		}
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("plugin symlink was removed or changed: info=%v err=%v", info, err)
		}
		if _, err := os.Stat(filepath.Join(external, "old")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("followed plugin target symlink: stat err = %v", err)
		}
	})

	t.Run("plugins path is a file", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		mustMkdirAll(t, stateDir, 0o700)
		pluginsPath := filepath.Join(stateDir, "plugins")
		mustWriteFile(t, pluginsPath, []byte("file"), 0o600)
		s := New(stateDir, filepath.Join(root, "run"))
		if _, err := s.PreparePluginDir("pty"); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("PreparePluginDir() = %v, want not-a-directory error", err)
		}
		if got := string(readFileBytes(t, pluginsPath)); got != "file" {
			t.Errorf("plugins file was modified: %q", got)
		}
	})

	t.Run("stateDir is a file", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, "state")
		mustWriteFile(t, statePath, []byte("file"), 0o600)
		s := New(statePath, filepath.Join(root, "run"))
		if _, err := s.PreparePluginDir("pty"); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("PreparePluginDir() = %v, want not-a-directory error", err)
		}
	})
}

func TestPreparePluginDirPermissionsUnderUmask(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	withUmask(t, 0o200)

	s := New(stateDir, filepath.Join(root, "run"))
	dir, err := s.PreparePluginDir("pty")
	if err != nil {
		t.Fatalf("PreparePluginDir() = %v", err)
	}
	assertPerm(t, stateDir, 0o700)
	assertPerm(t, filepath.Join(stateDir, "plugins"), 0o700)
	assertPerm(t, dir, 0o700)
}

func TestDeviceRolesRoundTripAndLegacyMissing(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	s := New(stateDir, filepath.Join(root, "run"))

	legacy := validDevice()
	operator := validDevice()
	operator.DeviceID = "dev-op"
	operator.Role = auth.RoleOperator
	admin := validDevice()
	admin.DeviceID = "dev-admin"
	admin.Role = auth.RoleAdmin
	want := []auth.Device{legacy, operator, admin}
	if err := s.SaveDevices(want); err != nil {
		t.Fatalf("SaveDevices roles = %v", err)
	}
	raw := readFileBytes(t, filepath.Join(stateDir, "devices.json"))
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("decode devices.json: %v", err)
	}
	if _, ok := entries[0]["role"]; ok {
		t.Errorf("legacy record with no role should omit role, got %s", entries[0]["role"])
	}
	if string(entries[1]["role"]) != `"operator"` || string(entries[2]["role"]) != `"admin"` {
		t.Errorf("persisted roles = %s / %s, want \"operator\" / \"admin\"", entries[1]["role"], entries[2]["role"])
	}
	got, err := s.LoadDevices()
	if err != nil {
		t.Fatalf("LoadDevices roles = %v", err)
	}
	assertDevicesEqual(t, got, want)

	// A raw P0 devices.json without role loads cleanly; the store preserves the
	// absent field (semantic operator normalization happens in internal/auth).
	legacyRaw := `[{"deviceId":"dev-old","publicKey":{"kty":"EC","crv":"P-256","x":"a","y":"b"},"createdAtMs":1000}]`
	if err := os.WriteFile(filepath.Join(stateDir, "devices.json"), []byte(legacyRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.LoadDevices()
	if err != nil {
		t.Fatalf("LoadDevices legacy missing role = %v", err)
	}
	if len(loaded) != 1 || loaded[0].Role != "" {
		t.Fatalf("legacy raw load = %+v, want empty raw role", loaded)
	}
	if after := readFileBytes(t, filepath.Join(stateDir, "devices.json")); string(after) != legacyRaw {
		t.Errorf("LoadDevices rewrote legacy devices.json")
	}
}
