package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFileForWebDirTest(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func makeDirForWebDirTest(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultWebDirReleaseLayout(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release-0.1.0")
	exe := filepath.Join(release, "bin", "platformd")
	writeFileForWebDirTest(t, exe)
	web := filepath.Join(release, "web")
	makeDirForWebDirTest(t, web)
	writeFileForWebDirTest(t, filepath.Join(web, "index.html"))

	got, ok := defaultWebDir(exe)
	if !ok || got != web {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (%q, true)", exe, got, ok, web)
	}
}

func TestDefaultWebDirCoLocatedLayout(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "platformd")
	writeFileForWebDirTest(t, exe)
	web := filepath.Join(root, "web")
	makeDirForWebDirTest(t, web)

	got, ok := defaultWebDir(exe)
	if !ok || got != web {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (%q, true)", exe, got, ok, web)
	}
}

func TestDefaultWebDirMissing(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "release-0.1.0", "bin", "platformd")
	writeFileForWebDirTest(t, exe)

	if got, ok := defaultWebDir(exe); ok || got != "" {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (\"\", false)", exe, got, ok)
	}
}

func TestDefaultWebDirEmptyExecutablePath(t *testing.T) {
	if got, ok := defaultWebDir(""); ok || got != "" {
		t.Fatalf("defaultWebDir(\"\") = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestDefaultWebDirRejectsFileNamedWeb(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "platformd")
	writeFileForWebDirTest(t, exe)
	writeFileForWebDirTest(t, filepath.Join(root, "web"))

	if got, ok := defaultWebDir(exe); ok || got != "" {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (\"\", false)", exe, got, ok)
	}
}

func TestDefaultWebDirRejectsUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root can read mode-000 directories")
	}
	root := t.TempDir()
	exe := filepath.Join(root, "platformd")
	writeFileForWebDirTest(t, exe)
	web := filepath.Join(root, "web")
	if err := os.Mkdir(web, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(web, 0o755) })

	if got, ok := defaultWebDir(exe); ok || got != "" {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (\"\", false) for unreadable web dir", exe, got, ok)
	}
}

func TestDefaultWebDirSymlinkedExecutableUsesRealRelease(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release-0.1.0")
	realExe := filepath.Join(release, "bin", "platformd")
	writeFileForWebDirTest(t, realExe)
	web := filepath.Join(release, "web")
	makeDirForWebDirTest(t, web)
	writeFileForWebDirTest(t, filepath.Join(web, "index.html"))

	// 模拟 ~/.local/bin/platformd -> current/bin/platformd：链接目录旁也有
	// 一个 web/，但必须优先解析到真实发布集，而不是误用链接旁目录。
	linkDir := filepath.Join(root, "local", "bin")
	makeDirForWebDirTest(t, linkDir)
	makeDirForWebDirTest(t, filepath.Join(root, "local", "web"))
	link := filepath.Join(linkDir, "platformd")
	if err := os.Symlink(realExe, link); err != nil {
		t.Fatal(err)
	}

	got, ok := defaultWebDir(link)
	if !ok || got != web {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (%q, true)", link, got, ok, web)
	}
}

func TestDefaultWebDirPrefersReleaseWebOverCoLocatedWeb(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	exe := filepath.Join(release, "bin", "platformd")
	writeFileForWebDirTest(t, exe)
	makeDirForWebDirTest(t, filepath.Join(release, "web"))
	makeDirForWebDirTest(t, filepath.Join(release, "bin", "web"))

	got, ok := defaultWebDir(exe)
	want := filepath.Join(release, "web")
	if !ok || got != want {
		t.Fatalf("defaultWebDir(%q) = (%q, %v), want (%q, true)", exe, got, ok, want)
	}
}
