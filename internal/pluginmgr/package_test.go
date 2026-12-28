package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func stageDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp(t.TempDir(), "stage-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func extractForTest(t *testing.T, data []byte, limits Limits) (string, error) {
	t.Helper()
	stage := stageDir(t)
	err := extractTarGz(context.Background(), stage, data, normalizeLimits(&limits))
	return stage, err
}

func requirePackageError(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s", wantCode)
	}
	if got := ErrorCode(err); got != wantCode {
		t.Fatalf("error code = %q (%v), want %q", got, err, wantCode)
	}
}

func gzipBytes(t *testing.T, rawTar []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(rawTar); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractAndValidateValidPackage(t *testing.T) {
	spec := newPackageSpec("ws.demo", "1.0.0", "demo.v1")
	spec.add("client/index.html", 0o644, []byte("<html>ok</html>"))
	spec.manifest["clientExtension"] = map[string]any{"mode": "web", "entry": "client/index.html"}
	spec.manifest["runtime"].(map[string]any)["workDir"] = "bin"
	data := spec.bytes(t)
	stage, err := extractForTest(t, data, DefaultLimits())
	if err != nil {
		t.Fatalf("extract valid package: %v", err)
	}
	m, err := readPackageManifest(stage)
	if err != nil {
		t.Fatalf("readPackageManifest: %v", err)
	}
	if m.ID != "ws.demo" || m.Runtime.Command != "bin/plugin" {
		t.Fatalf("manifest = %+v", m)
	}
	for _, tc := range []struct {
		rel  string
		mode os.FileMode
		dir  bool
	}{
		{"manifest.json", 0o644, false},
		{"bin/plugin", 0o755, false},
		{"client/index.html", 0o644, false},
		{"bin", 0o700, true},
		{"client", 0o700, true},
	} {
		info, err := os.Lstat(filepath.Join(stage, tc.rel))
		if err != nil {
			t.Fatalf("lstat %s: %v", tc.rel, err)
		}
		if tc.dir != info.IsDir() {
			t.Errorf("%s dir = %v, want %v", tc.rel, info.IsDir(), tc.dir)
		}
		if tc.mode != 0 && info.Mode().Perm() != tc.mode {
			t.Errorf("%s mode = %04o, want %04o", tc.rel, info.Mode().Perm(), tc.mode)
		}
	}
	// A leading ./ in tar names is accepted and normalized.
	spec2 := newPackageSpec("ws.demo2", "1.0.0", "demo2.v1")
	spec2.entries[0].Name = "./bin/plugin"
	man := spec2.manifestBytes(t)
	data2 := buildTarGzEntries(t, []tarEntry{
		{Name: "./manifest.json", Mode: 0o644, Data: man},
		{Name: "./bin/plugin", Mode: 0o755, Data: []byte("#!/bin/sh\n")},
	})
	stage2, err := extractForTest(t, data2, DefaultLimits())
	if err != nil {
		t.Fatalf("extract leading-dot package: %v", err)
	}
	if _, err := readPackageManifest(stage2); err != nil {
		t.Fatalf("read leading-dot package: %v", err)
	}
}

func TestExtractRejectsUnsafeTarEntries(t *testing.T) {
	manifest := newPackageSpec("ws.evil", "1.0.0", "evil.v1").manifestBytes(t)
	base := []tarEntry{{Name: "manifest.json", Mode: 0o644, Data: manifest}}
	cases := []struct {
		name    string
		entries []tarEntry
	}{
		{"absolute", append([]tarEntry{{Name: "/etc/passwd", Mode: 0o644, Data: []byte("x")}}, base...)},
		{"parent_traversal", append([]tarEntry{{Name: "../escape.txt", Mode: 0o644, Data: []byte("x")}}, base...)},
		{"nested_traversal", append([]tarEntry{{Name: "bin/../../escape", Mode: 0o755, Data: []byte("x")}}, base...)},
		{"inner_dotdot", append([]tarEntry{{Name: "bin/../manifest.json", Mode: 0o644, Data: []byte("x")}}, base...)},
		{"backslash", append([]tarEntry{{Name: `bin\..\escape`, Mode: 0o755, Data: []byte("x")}}, base...)},
		{"empty_component", append([]tarEntry{{Name: "bin//plugin", Mode: 0o755, Data: []byte("x")}}, base...)},
		{"outside_top", append(base, tarEntry{Name: "resources/data", Mode: 0o644, Data: []byte("x")})},
		{"outside_hidden", append(base, tarEntry{Name: ".hidden", Mode: 0o644, Data: []byte("x")})},
		{"bin_as_file", append(base, tarEntry{Name: "bin", Mode: 0o755, Data: []byte("x")})},
		{"manifest_dir", []tarEntry{{Name: "manifest.json", Mode: 0o755, Typeflag: tar.TypeDir}}},
		{"symlink", append(base, tarEntry{Name: "bin/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})},
		{"hardlink", append(base, tarEntry{Name: "bin/hard", Mode: 0o755, Typeflag: tar.TypeLink, Linkname: "bin/plugin"})},
		{"char_device", append(base, tarEntry{Name: "bin/dev", Mode: 0o600, Typeflag: tar.TypeChar})},
		{"block_device", append(base, tarEntry{Name: "bin/blk", Mode: 0o600, Typeflag: tar.TypeBlock})},
		{"fifo", append(base, tarEntry{Name: "bin/fifo", Mode: 0o600, Typeflag: tar.TypeFifo})},
		{"setuid", append(base, tarEntry{Name: "bin/plugin", Mode: 0o4755, Data: []byte("x")})},
		{"setgid", append(base, tarEntry{Name: "bin/plugin", Mode: 0o2755, Data: []byte("x")})},
		{"sticky", append(base, tarEntry{Name: "bin/plugin", Mode: 0o1755, Data: []byte("x")})},
		{"duplicate", append(append([]tarEntry{}, base...), tarEntry{Name: "manifest.json", Mode: 0o644, Data: []byte("{}")})},
		{"missing_manifest", []tarEntry{{Name: "bin/plugin", Mode: 0o755, Data: []byte("x")}}},
		{"manifest_as_symlink", []tarEntry{{Name: "manifest.json", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseDir := t.TempDir()
			stage := filepath.Join(baseDir, "stage")
			if err := os.Mkdir(stage, 0o700); err != nil {
				t.Fatal(err)
			}
			data := buildTarGzEntries(t, tc.entries)
			err := extractTarGz(context.Background(), stage, data, DefaultLimits())
			requirePackageError(t, err, CodeInvalidPackage)
			if _, statErr := os.Stat(filepath.Join(baseDir, "escape.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("extraction escaped staging directory")
			}
			if _, statErr := os.Stat("/etc/passwd"); statErr != nil {
				t.Fatalf("unexpected /etc/passwd problem: %v", statErr)
			}
		})
	}
}

func TestExtractRejectsLimitsAndMalformedArchives(t *testing.T) {
	manifest := newPackageSpec("ws.limits", "1.0.0", "limits.v1").manifestBytes(t)
	valid := buildTarGzEntries(t, []tarEntry{
		{Name: "manifest.json", Mode: 0o644, Data: manifest},
		{Name: "bin/plugin", Mode: 0o755, Data: []byte("#!/bin/sh\n")},
	})
	// Malformed gzip / tar.
	_, err := extractForTest(t, []byte("not a gzip stream"), DefaultLimits())
	requirePackageError(t, err, CodeInvalidPackage)
	_, err = extractForTest(t, gzipBytes(t, []byte("not a tar stream")), DefaultLimits())
	requirePackageError(t, err, CodeInvalidPackage)

	// Entry count limit (manifest + bin/plugin = 2; limit 1).
	lim := DefaultLimits()
	lim.MaxFiles = 1
	_, err = extractForTest(t, valid, lim)
	requirePackageError(t, err, CodeInvalidPackage)

	// Uncompressed content limit (manifest size alone > 10).
	lim = DefaultLimits()
	lim.MaxUncompressedBytes = 10
	_, err = extractForTest(t, valid, lim)
	requirePackageError(t, err, CodeInvalidPackage)

	// Path depth limit (bin/plugin has depth 2).
	lim = DefaultLimits()
	lim.MaxPathDepth = 1
	_, err = extractForTest(t, valid, lim)
	requirePackageError(t, err, CodeInvalidPackage)

	// Trailing decompressed bytes after the tar EOF blocks are rejected.
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	for _, e := range []tarEntry{
		{Name: "manifest.json", Mode: 0o644, Data: manifest},
		{Name: "bin/plugin", Mode: 0o755, Data: []byte("#!/bin/sh\n")},
	} {
		hdr := &tar.Header{Name: e.Name, Mode: e.Mode, Size: int64(len(e.Data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := gz.Write([]byte("trailing decompressed junk")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = extractForTest(t, raw.Bytes(), DefaultLimits())
	requirePackageError(t, err, CodeInvalidPackage)

	// Truncated gzip.
	_, err = extractForTest(t, valid[:len(valid)/2], DefaultLimits())
	requirePackageError(t, err, CodeInvalidPackage)

	// Context cancellation is surfaced as operation_canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stage := stageDir(t)
	err = extractTarGz(ctx, stage, valid, DefaultLimits())
	if !errors.Is(err, context.Canceled) && ErrorCode(err) != CodeOperationCanceled {
		t.Fatalf("canceled extract error = %v", err)
	}
}

func TestValidateExtractedManifestFiles(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*packageSpec)
		want   string
	}{
		{"missing_command", func(p *packageSpec) { p.entries = nil }, CodeInvalidManifest},
		{"command_not_executable", func(p *packageSpec) { p.entries[0].Mode = 0o644 }, CodeInvalidPackage},
		{"workdir_missing", func(p *packageSpec) { p.manifest["runtime"].(map[string]any)["workDir"] = "bin/missing" }, CodeInvalidManifest},
		{"cliententry_missing", func(p *packageSpec) {
			p.manifest["clientExtension"] = map[string]any{"mode": "web", "entry": "client/index.html"}
		}, CodeInvalidManifest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := newPackageSpec("ws.files", "1.0.0", "files.v1")
			tc.mutate(spec)
			_, err := extractForTest(t, spec.bytes(t), DefaultLimits())
			if err != nil {
				t.Fatalf("extract: %v", err)
			}
			stage := stageDir(t)
			// Re-extract into the actual stage used for validation.
			if err := extractTarGz(context.Background(), stage, spec.bytes(t), DefaultLimits()); err != nil {
				t.Fatalf("extract stage: %v", err)
			}
			_, err = readPackageManifest(stage)
			requirePackageError(t, err, tc.want)
		})
	}
	// Valid workDir under bin and client entry present are accepted.
	spec := newPackageSpec("ws.files2", "1.0.0", "files2.v1")
	spec.add("client/index.html", 0o644, []byte("<html></html>"))
	spec.manifest["runtime"].(map[string]any)["workDir"] = "bin"
	spec.manifest["clientExtension"] = map[string]any{"mode": "declarative", "entry": "client/index.html"}
	stage := stageDir(t)
	if err := extractTarGz(context.Background(), stage, spec.bytes(t), DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	if _, err := readPackageManifest(stage); err != nil {
		t.Fatalf("valid package files rejected: %v", err)
	}
}
