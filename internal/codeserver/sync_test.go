package codeserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Errorf("%s = %q, want %q", path, string(data), want)
	}
}

func assertNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists (err=%v), want absent", path, err)
	}
}

func assertNoTempEntries(t *testing.T, dir, prefix string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			t.Errorf("leftover temp entry %q in %s", entry.Name(), dir)
		}
	}
}

func TestSyncProfileCopiesWhitelistSnippetsAndRetainsTarget(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "desktop-user")
	targetData := filepath.Join(base, "cs-user-data")
	targetUser := filepath.Join(targetData, "User")

	writeTestFile(t, filepath.Join(src, "settings.json"), `{"from":"desktop"}`, 0o644)
	writeTestFile(t, filepath.Join(src, "keybindings.json"), `[{"key":"ctrl+k"}]`, 0o644)
	writeTestFile(t, filepath.Join(src, "launch.json"), `{"version":"0.2.0"}`, 0o644)
	// No tasks.json in the source: the existing target must be retained.
	writeTestFile(t, filepath.Join(src, "snippets", "go.json"), `{"go":"snippet"}`, 0o644)
	writeTestFile(t, filepath.Join(src, "snippets", "nested", "rust.json"), `{"rust":"snippet"}`, 0o644)

	// Things that must never be copied.
	writeTestFile(t, filepath.Join(src, "globalStorage", "state.vscdb"), "SECRET-GLOBAL", 0o600)
	writeTestFile(t, filepath.Join(src, "workspaceStorage", "ws", "state.vscdb"), "SECRET-WORKSPACE", 0o600)
	writeTestFile(t, filepath.Join(src, "state.vscdb"), "SECRET-STATE", 0o600)
	writeTestFile(t, filepath.Join(src, "state.vscdb.backup"), "SECRET-BACKUP", 0o600)
	writeTestFile(t, filepath.Join(src, "secrets.json"), "SECRET-TOKEN", 0o600)
	writeTestFile(t, filepath.Join(src, "History", "entry"), "SECRET-HISTORY", 0o600)
	writeTestFile(t, filepath.Join(src, "cache", "entry"), "SECRET-CACHE", 0o600)
	writeTestFile(t, filepath.Join(src, "profiles", "work", "settings.json"), `{"profile":"work"}`, 0o600)
	writeTestFile(t, filepath.Join(src, "not-whitelisted.json"), "SECRET-OTHER", 0o600)
	outsideSecret := filepath.Join(base, "outside-secret.json")
	writeTestFile(t, outsideSecret, "SECRET-LINKED", 0o600)
	linked := false
	if err := os.Symlink(outsideSecret, filepath.Join(src, "snippets", "linked.json")); err == nil {
		linked = true
	}

	// Existing target state that must be preserved.
	writeTestFile(t, filepath.Join(targetUser, "tasks.json"), `{"target":"tasks"}`, 0o600)
	writeTestFile(t, filepath.Join(targetUser, "settings.json"), `{"from":"old-target"}`, 0o600)
	writeTestFile(t, filepath.Join(targetUser, "other-target-file.json"), `{"keep":true}`, 0o600)
	writeTestFile(t, filepath.Join(targetUser, "snippets", "keep.json"), `{"keep":"snippet"}`, 0o600)
	for _, d := range []string{targetUser, filepath.Join(targetUser, "snippets")} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	res, err := SyncProfile(context.Background(), SyncOptions{
		SyncProfile:   true,
		ProfileSource: src,
		UserDataDir:   targetData,
	})
	if err != nil {
		t.Fatalf("SyncProfile: %v", err)
	}
	if res.ProfileFilesCopied != 3 || res.SnippetFilesCopied != 2 {
		t.Fatalf("SyncProfile result = %+v, want 3 profile files and 2 snippets", res)
	}

	assertFileContent(t, filepath.Join(targetUser, "settings.json"), `{"from":"desktop"}`)
	assertFileContent(t, filepath.Join(targetUser, "keybindings.json"), `[{"key":"ctrl+k"}]`)
	assertFileContent(t, filepath.Join(targetUser, "launch.json"), `{"version":"0.2.0"}`)
	assertFileContent(t, filepath.Join(targetUser, "tasks.json"), `{"target":"tasks"}`)
	assertFileContent(t, filepath.Join(targetUser, "other-target-file.json"), `{"keep":true}`)
	assertFileContent(t, filepath.Join(targetUser, "snippets", "go.json"), `{"go":"snippet"}`)
	assertFileContent(t, filepath.Join(targetUser, "snippets", "nested", "rust.json"), `{"rust":"snippet"}`)
	assertFileContent(t, filepath.Join(targetUser, "snippets", "keep.json"), `{"keep":"snippet"}`)

	for _, ignored := range []string{
		"globalStorage", "workspaceStorage", "state.vscdb", "state.vscdb.backup",
		"secrets.json", "History", "cache", "profiles", "not-whitelisted.json",
	} {
		assertNotExist(t, filepath.Join(targetUser, ignored))
	}
	if linked {
		assertNotExist(t, filepath.Join(targetUser, "snippets", "linked.json"))
	}

	// Target files/dirs are rewritten 0600/0700 even when they pre-existed.
	assertMode(t, filepath.Join(targetUser, "settings.json"), 0o600)
	assertMode(t, targetUser, 0o700)
	assertMode(t, filepath.Join(targetUser, "snippets"), 0o700)
	assertMode(t, filepath.Join(targetUser, "snippets", "nested"), 0o700)
	assertNoTempEntries(t, targetUser, ".platform-sync-")
	assertNoTempEntries(t, filepath.Join(targetUser, "snippets"), ".platform-sync-")
}

func TestSyncProfileMissingSourceFileRetainsTarget(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "desktop-user")
	targetData := filepath.Join(base, "cs-user-data")
	targetUser := filepath.Join(targetData, "User")
	writeTestFile(t, filepath.Join(src, "settings.json"), "desktop", 0o644)
	writeTestFile(t, filepath.Join(targetUser, "tasks.json"), "target-tasks", 0o600)
	writeTestFile(t, filepath.Join(targetUser, "snippets", "keep.json"), "target-snippet", 0o600)

	if _, err := SyncProfile(context.Background(), SyncOptions{SyncProfile: true, ProfileSource: src, UserDataDir: targetData}); err != nil {
		t.Fatalf("SyncProfile: %v", err)
	}
	assertFileContent(t, filepath.Join(targetUser, "tasks.json"), "target-tasks")
	assertFileContent(t, filepath.Join(targetUser, "snippets", "keep.json"), "target-snippet")
}

func TestSyncProfileMissingSourceDirFailsWithoutTouchingTarget(t *testing.T) {
	base := t.TempDir()
	targetData := filepath.Join(base, "cs-user-data")
	targetUser := filepath.Join(targetData, "User")
	writeTestFile(t, filepath.Join(targetUser, "settings.json"), "target-settings", 0o600)

	_, err := SyncProfile(context.Background(), SyncOptions{
		SyncProfile:   true,
		ProfileSource: filepath.Join(base, "missing-source"),
		UserDataDir:   targetData,
	})
	if err == nil {
		t.Fatal("SyncProfile accepted a missing profile source directory")
	}
	assertFileContent(t, filepath.Join(targetUser, "settings.json"), "target-settings")
}

func TestSyncProfileRejectsOverlappingSourceAndTarget(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "profile")
	writeTestFile(t, filepath.Join(src, "settings.json"), "desktop", 0o644)
	_, err := SyncProfile(context.Background(), SyncOptions{SyncProfile: true, ProfileSource: src, UserDataDir: src})
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("SyncProfile error = %v, want overlap rejection", err)
	}
	assertFileContent(t, filepath.Join(src, "settings.json"), "desktop")
	if _, err := os.Stat(filepath.Join(src, "User")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("overlapping sync created a target User directory (err=%v)", err)
	}
}

func TestSyncProfileRejectsSymlinkAliasOfTarget(t *testing.T) {
	base := t.TempDir()
	targetData := filepath.Join(base, "cs-user-data")
	if err := os.MkdirAll(targetData, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "profile-alias")
	if err := os.Symlink(targetData, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := SyncProfile(context.Background(), SyncOptions{SyncProfile: true, ProfileSource: alias, UserDataDir: targetData})
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("SyncProfile error = %v, want overlap rejection", err)
	}
	assertNotExist(t, filepath.Join(targetData, "User"))
}

func TestSyncProfileNoOpWhenDisabled(t *testing.T) {
	base := t.TempDir()
	targetData := filepath.Join(base, "cs-user-data")
	extensionsDir := filepath.Join(base, "cs-ext")
	res, err := SyncProfile(context.Background(), SyncOptions{
		ProfileSource:    filepath.Join(base, "missing-profile"),
		ExtensionsSource: filepath.Join(base, "missing-extensions"),
		UserDataDir:      targetData,
		ExtensionsDir:    extensionsDir,
	})
	if err != nil {
		t.Fatalf("disabled sync returned error: %v", err)
	}
	if res != (SyncResult{}) {
		t.Fatalf("disabled sync result = %+v, want zero", res)
	}
	assertNotExist(t, targetData)
	assertNotExist(t, extensionsDir)
}

func TestSyncExtensionsCopiesMissingAndSkips(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "desktop-extensions")
	target := filepath.Join(base, "cs-extensions")

	writeTestFile(t, filepath.Join(src, "ext-a", "package.json"), `{"name":"ext-a"}`, 0o644)
	writeTestFile(t, filepath.Join(src, "ext-a", "bin", "tool"), "#!/bin/sh\nexit 0\n", 0o755)
	writeTestFile(t, filepath.Join(src, "ext-a", "nested", "file.txt"), "nested", 0o644)
	if err := os.MkdirAll(filepath.Join(src, "ext-a", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(src, "ext-b", "package.json"), `{"name":"ext-b"}`, 0o644)
	writeTestFile(t, filepath.Join(src, "ext-existing", "marker"), "desktop-version", 0o644)
	writeTestFile(t, filepath.Join(src, ".obsolete"), "[]", 0o644)
	writeTestFile(t, filepath.Join(src, ".hidden-ext", "package.json"), `{"name":"hidden"}`, 0o644)
	writeTestFile(t, filepath.Join(src, "not-a-directory.txt"), "file", 0o644)
	writeTestFile(t, filepath.Join(target, "ext-existing", "marker"), "target-version", 0o600)
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := SyncProfile(context.Background(), SyncOptions{
		SyncExtensions:   true,
		ExtensionsSource: src,
		ExtensionsDir:    target,
	})
	if err != nil {
		t.Fatalf("SyncProfile: %v", err)
	}
	if res.ExtensionsCopied != 2 || res.ExtensionsSkipped < 3 || res.ExtensionsFailed != 0 {
		t.Fatalf("SyncProfile result = %+v, want 2 copied, skipped hidden/non-dir/existing", res)
	}
	assertFileContent(t, filepath.Join(target, "ext-a", "package.json"), `{"name":"ext-a"}`)
	assertFileContent(t, filepath.Join(target, "ext-a", "nested", "file.txt"), "nested")
	assertFileContent(t, filepath.Join(target, "ext-b", "package.json"), `{"name":"ext-b"}`)
	assertFileContent(t, filepath.Join(target, "ext-existing", "marker"), "target-version")
	info, err := os.Stat(filepath.Join(target, "ext-a", "empty"))
	if err != nil || !info.IsDir() {
		t.Fatalf("empty extension directory not copied: info=%v err=%v", info, err)
	}
	toolInfo, err := os.Stat(filepath.Join(target, "ext-a", "bin", "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if toolInfo.Mode().Perm()&0o111 == 0 {
		t.Errorf("executable bit not preserved: mode=%04o", toolInfo.Mode().Perm())
	}
	for _, ignored := range []string{".obsolete", ".hidden-ext", "not-a-directory.txt"} {
		assertNotExist(t, filepath.Join(target, ignored))
	}
	assertMode(t, target, 0o700)
	assertNoTempEntries(t, target, ".partial-")
}

func TestSyncExtensionsCleansPartialOnFailureAndContinues(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores source permission bits; cannot force a read failure")
	}
	base := t.TempDir()
	src := filepath.Join(base, "desktop-extensions")
	target := filepath.Join(base, "cs-extensions")
	writeTestFile(t, filepath.Join(src, "ext-a", "package.json"), `{"name":"ext-a"}`, 0o644)
	blocked := filepath.Join(src, "ext-fail", "blocked.txt")
	writeTestFile(t, blocked, "cannot-read", 0o600)
	if err := os.Chmod(filepath.Join(src, "ext-fail"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o600) })

	res, err := SyncProfile(context.Background(), SyncOptions{
		SyncExtensions:   true,
		ExtensionsSource: src,
		ExtensionsDir:    target,
	})
	if err == nil {
		t.Fatal("SyncProfile succeeded despite an unreadable extension file")
	}
	if res.ExtensionsFailed != 1 || res.ExtensionsCopied != 1 {
		t.Fatalf("SyncProfile result = %+v, want 1 copied and 1 failed", res)
	}
	assertNotExist(t, filepath.Join(target, "ext-fail"))
	assertNoTempEntries(t, target, ".partial-")
	// A failed extension must not stop later/sibling extensions from syncing.
	assertFileContent(t, filepath.Join(target, "ext-a", "package.json"), `{"name":"ext-a"}`)
}

func TestSyncExtensionsNoOpWhenDisabled(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "cs-extensions")
	src := filepath.Join(base, "desktop-extensions")
	writeTestFile(t, filepath.Join(src, "ext-a", "package.json"), `{"name":"ext-a"}`, 0o644)
	res, err := SyncProfile(context.Background(), SyncOptions{
		SyncProfile:      false,
		SyncExtensions:   false,
		ProfileSource:    src,
		ExtensionsSource: src,
		UserDataDir:      filepath.Join(base, "cs-user-data"),
		ExtensionsDir:    target,
	})
	if err != nil || res != (SyncResult{}) {
		t.Fatalf("disabled extensions sync: result=%+v err=%v", res, err)
	}
	assertNotExist(t, target)
}
