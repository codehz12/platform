package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCLIPluginSource(t *testing.T, root, pluginID, name, version, description string) string {
	t.Helper()
	src := filepath.Join(root, "src-"+version)
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"manifestVersion": 1,
		"id":              pluginID,
		"name":            name,
		"version":         version,
		"description":     description,
		"serverApi":       ">=1 <2",
		"capabilities":    []string{"cli.v1"},
		"runtime": map[string]any{
			"type":    "process",
			"command": "bin/plugin",
			"args":    []string{},
		},
		"permissions": map[string]any{},
		"hostApi":     []string{},
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "manifest.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdPath := filepath.Join(src, "bin", "plugin")
	if err := os.WriteFile(cmdPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cmdPath, 0o755); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestCLIKeygenPackIndexSmoke(t *testing.T) {
	root := t.TempDir()
	keysDir := filepath.Join(root, "keys")
	var out, errOut bytes.Buffer
	if err := run([]string{"keygen", "--out", keysDir}, &out, &errOut); err != nil {
		t.Fatalf("keygen: %v (stderr=%s)", err, errOut.String())
	}
	keyPath := filepath.Join(keysDir, "repo.key")
	pubPath := filepath.Join(keysDir, "repo.pub")
	privInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat repo.key: %v", err)
	}
	pubInfo, err := os.Stat(pubPath)
	if err != nil {
		t.Fatalf("stat repo.pub: %v", err)
	}
	if privInfo.Mode().Perm() != 0o600 {
		t.Fatalf("repo.key mode = %04o, want 0600", privInfo.Mode().Perm())
	}
	if pubInfo.Mode().Perm() != 0o644 {
		t.Fatalf("repo.pub mode = %04o, want 0644", pubInfo.Mode().Perm())
	}
	privText, _ := os.ReadFile(keyPath)
	pubText, _ := os.ReadFile(pubPath)
	privSeed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(privText)))
	if err != nil || len(privSeed) != ed25519.SeedSize {
		t.Fatalf("repo.key invalid base64 seed: len=%d err=%v", len(privSeed), err)
	}
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(pubText)))
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		t.Fatalf("repo.pub invalid base64 key: len=%d err=%v", len(pubRaw), err)
	}
	if !strings.Contains(out.String(), "public key: "+strings.TrimSpace(string(pubText))) {
		t.Fatalf("keygen output lacks public key:\n%s", out.String())
	}
	// keygen refuses to overwrite existing keys.
	before, _ := os.ReadFile(keyPath)
	out.Reset()
	if err := run([]string{"keygen", "--out", keysDir}, &out, &errOut); err == nil {
		t.Fatal("keygen overwrote an existing keypair")
	}
	after, _ := os.ReadFile(keyPath)
	if !bytes.Equal(before, after) {
		t.Fatal("keygen changed existing repo.key on refusal")
	}

	src10 := writeCLIPluginSource(t, root, "dev.example.cli", "CLI Demo", "1.0.0", "CLI demo v1")
	src11 := writeCLIPluginSource(t, root, "dev.example.cli", "CLI Demo", "1.1.0", "CLI demo v11")
	packagesDir := filepath.Join(root, "packages")
	for _, tc := range []struct {
		src  string
		name string
	}{
		{src10, "demo-1.0.0.tgz"},
		{src11, "demo-1.1.0.tgz"},
	} {
		out.Reset()
		if err := run([]string{"pack", "--source", tc.src, "--out", filepath.Join(packagesDir, tc.name)}, &out, &errOut); err != nil {
			t.Fatalf("pack %s: %v (stderr=%s)", tc.name, err, errOut.String())
		}
		data, err := os.ReadFile(filepath.Join(packagesDir, tc.name))
		if err != nil {
			t.Fatalf("read packed %s: %v", tc.name, err)
		}
		sum := sha256.Sum256(data)
		if !strings.Contains(out.String(), "sha256: "+hex.EncodeToString(sum[:])) ||
			!strings.Contains(out.String(), "size: "+itoa(len(data))) {
			t.Fatalf("pack output lacks sha256/size:\n%s", out.String())
		}
	}
	// A failed pack must not leave a target or partial file behind.
	missingOut := filepath.Join(root, "missing", "nope.tgz")
	if err := run([]string{"pack", "--source", filepath.Join(root, "missing-src"), "--out", missingOut}, &out, &errOut); err == nil {
		t.Fatal("pack accepted a missing source")
	}
	if _, err := os.Lstat(missingOut); !os.IsNotExist(err) {
		t.Fatalf("pack left partial output: %v", err)
	}

	indexDir := filepath.Join(root, "repo")
	out.Reset()
	args := []string{
		"index",
		"--packages", packagesDir,
		"--repo-id", "curated",
		"--key", keyPath,
		"--out", indexDir,
		"--generated-at", "2026-01-01T00:00:00Z",
		"--expires-days", "14",
	}
	if err := run(args, &out, &errOut); err != nil {
		t.Fatalf("index: %v (stderr=%s)", err, errOut.String())
	}
	indexPath := filepath.Join(indexDir, "index.json")
	sigPath := filepath.Join(indexDir, "index.json.sig")
	for _, path := range []string{indexPath, sigPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("%s mode = %04o, want 0644", path, info.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read index.json: %v", err)
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatalf("read index.json.sig: %v", err)
	}
	if len(sig) != ed25519.SignatureSize {
		t.Fatalf("signature length = %d, want %d", len(sig), ed25519.SignatureSize)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubRaw), raw, sig) {
		t.Fatal("CLI-generated index signature does not verify with repo.pub")
	}
	var doc struct {
		Schema      int    `json:"schema"`
		RepoID      string `json:"repoId"`
		GeneratedAt string `json:"generatedAt"`
		ExpiresAt   string `json:"expiresAt"`
		Plugins     []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Summary  string `json:"summary"`
			Versions []struct {
				Version     string          `json:"version"`
				Permissions json.RawMessage `json:"permissions"`
				Package     struct {
					URL string `json:"url"`
				} `json:"package"`
			} `json:"versions"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	if doc.Schema != 1 || doc.RepoID != "curated" ||
		doc.GeneratedAt != "2026-01-01T00:00:00Z" ||
		doc.ExpiresAt != "2026-01-15T00:00:00Z" ||
		len(doc.Plugins) != 1 || doc.Plugins[0].ID != "dev.example.cli" ||
		doc.Plugins[0].Name != "CLI Demo" || doc.Plugins[0].Summary != "CLI demo v11" ||
		len(doc.Plugins[0].Versions) != 2 {
		t.Fatalf("index content = %+v", doc)
	}
	if doc.Plugins[0].Versions[0].Version != "1.1.0" || doc.Plugins[0].Versions[1].Version != "1.0.0" {
		t.Fatalf("index version order = %+v", doc.Plugins[0].Versions)
	}
	for _, v := range doc.Plugins[0].Versions {
		if v.Package.URL != "demo-"+v.Version+".tgz" {
			t.Errorf("package URL for %s = %q", v.Version, v.Package.URL)
		}
		if string(v.Permissions) != "{}" {
			t.Errorf("permissions for %s = %s, want {}", v.Version, v.Permissions)
		}
	}
	if !strings.Contains(out.String(), "plugins: 1") || !strings.Contains(out.String(), "versions: 2") {
		t.Fatalf("index output lacks metadata:\n%s", out.String())
	}
	// --out defaults to the packages directory.
	out.Reset()
	defaultArgs := []string{
		"index", "--packages", packagesDir, "--repo-id", "curated", "--key", keyPath,
		"--generated-at", "2026-01-01T00:00:00Z", "--expires-days", "1",
	}
	if err := run(defaultArgs, &out, &errOut); err != nil {
		t.Fatalf("index default --out: %v (stderr=%s)", err, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(packagesDir, "index.json")); err != nil {
		t.Fatalf("default index.json not written to packages dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(packagesDir, "index.json.sig")); err != nil {
		t.Fatalf("default index.json.sig not written to packages dir: %v", err)
	}
	// Invalid key contents are rejected.
	badKey := filepath.Join(root, "bad.key")
	if err := os.WriteFile(badKey, []byte("not-a-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"index", "--packages", packagesDir, "--repo-id", "curated", "--key", badKey, "--out", filepath.Join(root, "badrepo")}, &out, &errOut); err == nil {
		t.Fatal("index accepted an invalid private key")
	}
}

func TestCLIHelpAndUnknownCommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"--help"}, &out, &errOut); err != nil {
		t.Fatalf("--help: %v", err)
	}
	if !strings.Contains(out.String(), "platform-plugin") || !strings.Contains(out.String(), "keygen") {
		t.Fatalf("help output missing commands:\n%s", out.String())
	}
	out.Reset()
	if err := run([]string{"unknown"}, &out, &errOut); err == nil {
		t.Fatal("unknown command accepted")
	}
	// Subcommand help exits without running the command.
	out.Reset()
	if err := run([]string{"pack", "--help"}, &out, &errOut); err != nil {
		t.Fatalf("pack --help: %v", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [32]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
