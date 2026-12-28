package pluginmgr

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func packMaterializeSpec(t *testing.T, spec *packageSpec) string {
	t.Helper()
	root := t.TempDir()
	for _, e := range spec.entries {
		target := filepath.Join(root, filepath.FromSlash(e.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(e.Mode)
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(target, e.Data, mode); err != nil {
			t.Fatal(err)
		}
		// WriteFile applies the process umask; set the exact developer source mode.
		if err := os.Chmod(target, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), spec.manifestBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func packSpecForIndex(t *testing.T, id, name, version, description string, caps []string, perms map[string]any, ext map[string]any) *packageSpec {
	t.Helper()
	spec := newPackageSpec(id, version, caps...)
	spec.manifest["name"] = name
	spec.manifest["description"] = description
	if perms != nil {
		spec.manifest["permissions"] = perms
	}
	if ext != nil {
		spec.manifest["clientExtension"] = ext
	}
	return spec
}

func packBytesToDir(t *testing.T, spec *packageSpec, dir, filename string) ([]byte, PackageSummary) {
	t.Helper()
	var buf bytes.Buffer
	summary, err := PackPluginDir(packMaterializeSpec(t, spec), &buf)
	if err != nil {
		t.Fatalf("PackPluginDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, filename), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), summary
}

func TestPackPluginDirRoundTripAndDeterministic(t *testing.T) {
	spec := packSpecForIndex(t, "pack.alpha", "Alpha", "1.0.0", "Alpha plugin", []string{"alpha.v1"}, nil,
		map[string]any{"mode": "declarative", "entry": "client/extension.json", "hostApi": []string{"clipboard.write"}})
	spec.add("client/extension.json", 0o644, []byte(`{"schemaVersion":1}`))
	source := packMaterializeSpec(t, spec)
	var first bytes.Buffer
	summary, err := PackPluginDir(source, &first)
	if err != nil {
		t.Fatalf("PackPluginDir(first): %v", err)
	}
	if summary.PluginID != "pack.alpha" || summary.Version != "1.0.0" || summary.Name != "Alpha" || summary.Description != "Alpha plugin" {
		t.Fatalf("summary = %+v", summary)
	}
	if int64(first.Len()) != summary.Size || summary.Size <= 0 || len(summary.SHA256) != 64 {
		t.Fatalf("summary size/sha = %+v, actual bytes=%d", summary, first.Len())
	}
	// Source mtimes are normalized away: changing them must not change bytes.
	future := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(source, "bin", "plugin"), future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(source, "manifest.json"), future, future); err != nil {
		t.Fatal(err)
	}
	var second bytes.Buffer
	summary2, err := PackPluginDir(source, &second)
	if err != nil {
		t.Fatalf("PackPluginDir(second): %v", err)
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) {
		t.Fatalf("PackPluginDir is not deterministic: first %d bytes sha=%s, second %d bytes sha=%s",
			first.Len(), summary.SHA256, second.Len(), summary2.SHA256)
	}
	if summary != summary2 {
		t.Fatalf("summary changed: %+v vs %+v", summary, summary2)
	}

	stage := stageDir(t)
	if err := extractTarGz(context.Background(), stage, first.Bytes(), DefaultLimits()); err != nil {
		t.Fatalf("packed archive rejected by extractTarGz: %v", err)
	}
	manifest, err := readPackageManifest(stage)
	if err != nil {
		t.Fatalf("packed archive rejected by readPackageManifest: %v", err)
	}
	if manifest.ID != "pack.alpha" || manifest.Version != "1.0.0" || manifest.ClientExtension == nil ||
		manifest.ClientExtension.Mode != "declarative" || manifest.ClientExtension.Entry != "client/extension.json" {
		t.Fatalf("extracted manifest = %+v", manifest)
	}
	for rel, want := range map[string]os.FileMode{
		"bin/plugin":            0o755,
		"client/extension.json": 0o644,
		"manifest.json":         0o644,
	} {
		info, err := os.Lstat(filepath.Join(stage, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("lstat %s: %v", rel, err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %04o, want %04o", rel, info.Mode().Perm(), want)
		}
	}
}

func TestPackPluginDirRejectsUnsafeSource(t *testing.T) {
	t.Run("outside_top_level", func(t *testing.T) {
		source := packMaterializeSpec(t, newPackageSpec("pack.outside", "1.0.0", "outside.v1"))
		if err := os.WriteFile(filepath.Join(source, "extra.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		_, err := PackPluginDir(source, &out)
		requirePackageError(t, err, CodeInvalidPackage)
		if out.Len() != 0 {
			t.Fatalf("PackPluginDir wrote output on error: %d bytes", out.Len())
		}
	})
	t.Run("symlink_file", func(t *testing.T) {
		spec := newPackageSpec("pack.symlink", "1.0.0", "symlink.v1")
		source := packMaterializeSpec(t, spec)
		if err := os.MkdirAll(filepath.Join(source, "client"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/passwd", filepath.Join(source, "client", "leak.txt")); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		_, err := PackPluginDir(source, &out)
		requirePackageError(t, err, CodeInvalidPackage)
		if out.Len() != 0 {
			t.Fatalf("PackPluginDir wrote output on error")
		}
	})
	t.Run("symlink_command", func(t *testing.T) {
		source := packMaterializeSpec(t, newPackageSpec("pack.cmdsym", "1.0.0", "cmdsym.v1"))
		cmd := filepath.Join(source, "bin", "plugin")
		if err := os.Remove(cmd); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/bin/sh", cmd); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		_, err := PackPluginDir(source, &out)
		requirePackageError(t, err, CodeInvalidPackage)
	})
	t.Run("nonexecutable_command", func(t *testing.T) {
		source := packMaterializeSpec(t, newPackageSpec("pack.noexec", "1.0.0", "noexec.v1"))
		if err := os.Chmod(filepath.Join(source, "bin", "plugin"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		_, err := PackPluginDir(source, &out)
		requirePackageError(t, err, CodeInvalidPackage)
		if out.Len() != 0 {
			t.Fatalf("PackPluginDir wrote output on error")
		}
	})
	t.Run("missing_manifest", func(t *testing.T) {
		source := packMaterializeSpec(t, newPackageSpec("pack.nomanifest", "1.0.0", "nomanifest.v1"))
		if err := os.Remove(filepath.Join(source, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		_, err := PackPluginDir(source, &out)
		requirePackageError(t, err, CodeInvalidManifest)
	})
}

func TestSignIndexAndKeyParsing(t *testing.T) {
	pub, priv, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	pubText, err := EncodePublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privText, err := EncodePrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubRaw, err := base64.StdEncoding.DecodeString(pubText)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		t.Fatalf("encoded public key invalid: len=%d err=%v", len(pubRaw), err)
	}
	privRaw, err := base64.StdEncoding.DecodeString(privText)
	if err != nil || len(privRaw) != ed25519.SeedSize {
		t.Fatalf("encoded private key invalid: len=%d err=%v", len(privRaw), err)
	}
	parsedPub, err := ParsePublicKey(pubText)
	if err != nil || !bytes.Equal(parsedPub, pub) {
		t.Fatalf("ParsePublicKey mismatch: %v", err)
	}
	parsedHex, err := ParsePublicKey(hex.EncodeToString(pub))
	if err != nil || !bytes.Equal(parsedHex, pub) {
		t.Fatalf("ParsePublicKey hex mismatch: %v", err)
	}
	parsedPriv, err := ParsePrivateKey(privText + "\n")
	if err != nil || !bytes.Equal(parsedPriv, priv) {
		t.Fatalf("ParsePrivateKey mismatch: %v", err)
	}
	if _, err := ParsePrivateKey("not a key"); err == nil {
		t.Fatal("ParsePrivateKey accepted invalid text")
	}
	raw := []byte(`{"schema":1,"repoId":"curated"}`)
	sigs := make([][]byte, 0, 4)
	for _, key := range [][]byte{priv.Seed(), priv, []byte(privText + "\n"), []byte(privText)} {
		sig, err := SignIndex(raw, key)
		if err != nil {
			t.Fatalf("SignIndex(%d bytes): %v", len(key), err)
		}
		sigs = append(sigs, sig)
	}
	for i, sig := range sigs {
		if !bytes.Equal(sig, sigs[0]) {
			t.Fatalf("signature %d differs", i)
		}
		if !ed25519.Verify(pub, raw, sig) {
			t.Fatalf("signature %d does not verify", i)
		}
	}
	if _, err := SignIndex(raw, []byte("bad key")); err == nil {
		t.Fatal("SignIndex accepted invalid key")
	}
}

func TestBuildIndexFromPackagesAndManagerAvailable(t *testing.T) {
	fixed := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	packagesDir := t.TempDir()
	packages := make(map[string][]byte)
	specA10 := packSpecForIndex(t, "pack.alpha", "Alpha", "1.0.0", "Alpha v1", []string{"alpha.v1"}, nil,
		map[string]any{"mode": "declarative", "entry": "client/extension.json", "version": "1.0.0", "hostApi": []string{"clipboard.write"}})
	specA10.add("client/extension.json", 0o644, []byte(`{"schemaVersion":1}`))
	specA11 := packSpecForIndex(t, "pack.alpha", "Alpha", "1.1.0", "Alpha v11", []string{"alpha.v1"}, nil, nil)
	specB := packSpecForIndex(t, "pack.beta", "Beta", "2.0.0", "Beta plugin", []string{"beta.v1"},
		map[string]any{"network": []string{"none"}, "filesystem": []string{"workspace"}}, nil)
	for name, spec := range map[string]*packageSpec{
		"alpha-1.0.0.tgz": specA10,
		"alpha-1.1.0.tgz": specA11,
		"beta-2.0.0.tgz":  specB,
	} {
		data, _ := packBytesToDir(t, spec, packagesDir, name)
		packages[name] = data
	}
	opts := IndexOptions{GeneratedAt: fixed, ExpiresDays: 7}
	raw, err := BuildIndexFromPackages(packagesDir, "curated", opts)
	if err != nil {
		t.Fatalf("BuildIndexFromPackages: %v", err)
	}
	raw2, err := BuildIndexFromPackages(packagesDir, "curated", opts)
	if err != nil || !bytes.Equal(raw, raw2) {
		t.Fatalf("index build not deterministic: err=%v", err)
	}
	pub, priv, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := SignIndex(raw, priv)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, raw, sig) {
		t.Fatal("generated index signature does not verify")
	}

	var doc indexDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	if doc.Schema != 1 || doc.RepoID != "curated" ||
		doc.GeneratedAt != fixed.Format(time.RFC3339) ||
		doc.ExpiresAt != fixed.Add(7*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("index metadata = %+v", doc)
	}
	if len(doc.Plugins) != 2 || doc.Plugins[0].ID != "pack.alpha" || doc.Plugins[1].ID != "pack.beta" {
		t.Fatalf("index plugins = %+v", doc.Plugins)
	}
	alpha := doc.Plugins[0]
	if alpha.Name != "Alpha" || alpha.Summary != "Alpha v11" || len(alpha.Versions) != 2 {
		t.Fatalf("alpha entry = %+v", alpha)
	}
	if alpha.Versions[0].Version != "1.1.0" || alpha.Versions[1].Version != "1.0.0" {
		t.Fatalf("alpha versions order = %+v", alpha.Versions)
	}
	for _, v := range alpha.Versions {
		if v.Package.URL != "alpha-"+v.Version+".tgz" {
			t.Errorf("alpha %s package url = %q", v.Version, v.Package.URL)
		}
		if string(v.Permissions) != "{}" {
			t.Errorf("alpha %s permissions = %s, want {}", v.Version, v.Permissions)
		}
		if v.Package.Size != int64(len(packages[v.Package.URL])) || len(v.Package.SHA256) != 64 {
			t.Errorf("alpha %s package metadata = %+v", v.Version, v.Package)
		}
	}
	if alpha.Versions[1].ClientExtension == nil ||
		alpha.Versions[1].ClientExtension.Mode != "declarative" ||
		alpha.Versions[1].ClientExtension.Entry != "client/extension.json" ||
		alpha.Versions[1].ClientExtension.Version != "1.0.0" ||
		!reflect.DeepEqual(alpha.Versions[1].ClientExtension.HostAPI, []string{"clipboard.write"}) {
		t.Fatalf("alpha 1.0.0 clientExtension = %+v", alpha.Versions[1].ClientExtension)
	}
	beta := doc.Plugins[1]
	if beta.Name != "Beta" || beta.Summary != "Beta plugin" || len(beta.Versions) != 1 {
		t.Fatalf("beta entry = %+v", beta)
	}
	if string(beta.Versions[0].Permissions) != `{"filesystem":["workspace"],"network":["none"]}` {
		t.Fatalf("beta permissions = %s", beta.Versions[0].Permissions)
	}

	// The generated index must be accepted by pluginmgr's normal fetch/verify
	// path and the packed package must install through a real Manager.
	fetcher := newMemFetcher()
	tr := newTestRepo(t, fetcher, "curated")
	tr.priv = priv
	tr.config.PublicKeys = []string{base64.StdEncoding.EncodeToString(pub)}
	fetcher.set(tr.config.IndexURL, raw)
	fetcher.set(tr.config.IndexURL+".sig", sig)
	base, _ := url.Parse(tr.config.IndexURL)
	for name, data := range packages {
		ref, _ := url.Parse(name)
		fetcher.set(base.ResolveReference(ref).String(), data)
	}
	runtime := &fakeRuntime{}
	m, _ := newTestManager(t, fetcher, []*testRepo{tr}, nil, runtime, func(opts *Options) {
		opts.Now = func() time.Time { return fixed.Add(time.Hour) }
	})
	available, err := m.Available(context.Background(), "curated")
	if err != nil {
		t.Fatalf("Available on generated index: %v", err)
	}
	if len(available) != 2 || available[0].PluginID != "pack.alpha" || available[1].PluginID != "pack.beta" {
		t.Fatalf("Available = %+v", available)
	}
	if len(available[0].Versions) != 2 || available[0].Versions[0].Version != "1.1.0" ||
		string(available[0].Versions[0].Permissions) != "{}" ||
		available[0].Versions[1].ClientExtension == nil {
		t.Fatalf("Available alpha versions = %+v", available[0].Versions)
	}
	installPlugin(t, m, InstallRequest{RepoID: "curated", PluginID: "pack.alpha", Version: "1.1.0"})
	found := false
	for _, listed := range m.List() {
		if listed.PluginID == "pack.alpha" && !listed.Builtin && listed.Enabled && listed.ActiveVersion == "1.1.0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("installed plugin not active: %+v", m.List())
	}
}

func TestBuildIndexBaseURLValidation(t *testing.T) {
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	packagesDir := t.TempDir()
	packBytesToDir(t, packSpecForIndex(t, "pack.cdn", "CDN", "1.0.0", "CDN plugin", []string{"cdn.v1"}, nil, nil), packagesDir, "cdn-1.0.0.tgz")
	raw, err := BuildIndexFromPackages(packagesDir, "curated", IndexOptions{
		GeneratedAt: fixed, ExpiresDays: 1, BaseURL: "https://cdn.example.test/plugins",
	})
	if err != nil {
		t.Fatalf("BuildIndexFromPackages with base URL: %v", err)
	}
	var doc indexDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Plugins[0].Versions[0].Package.URL; got != "https://cdn.example.test/plugins/cdn-1.0.0.tgz" {
		t.Fatalf("base URL package URL = %q", got)
	}
	for _, bad := range []string{"http://cdn.example.test/plugins", "https://user@cdn.example.test/plugins", "https://cdn.example.test/plugins?x=1"} {
		if _, err := BuildIndexFromPackages(packagesDir, "curated", IndexOptions{
			GeneratedAt: fixed, ExpiresDays: 1, BaseURL: bad,
		}); err == nil {
			t.Errorf("BaseURL %q was accepted", bad)
		}
	}
}

func TestBuildIndexRejectsDuplicateAndInvalidPackages(t *testing.T) {
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	spec := packSpecForIndex(t, "pack.dup", "Dup", "1.0.0", "dup", []string{"dup.v1"}, nil, nil)
	t.Run("duplicate_id_version", func(t *testing.T) {
		dir := t.TempDir()
		data, _ := packBytesToDir(t, spec, dir, "one.tgz")
		if err := os.WriteFile(filepath.Join(dir, "two.tgz"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := BuildIndexFromPackages(dir, "curated", IndexOptions{GeneratedAt: fixed, ExpiresDays: 1})
		requirePackageError(t, err, CodeInvalidIndex)
	})
	t.Run("invalid_archive", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "bad.tgz"), []byte("not a package"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := BuildIndexFromPackages(dir, "curated", IndexOptions{GeneratedAt: fixed, ExpiresDays: 1})
		requirePackageError(t, err, CodeInvalidPackage)
	})
	t.Run("symlink_package", func(t *testing.T) {
		dir := t.TempDir()
		data, _ := packBytesToDir(t, spec, t.TempDir(), "source.tgz")
		realPath := filepath.Join(t.TempDir(), "real.tgz")
		if err := os.WriteFile(realPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realPath, filepath.Join(dir, "link.tgz")); err != nil {
			t.Fatal(err)
		}
		_, err := BuildIndexFromPackages(dir, "curated", IndexOptions{GeneratedAt: fixed, ExpiresDays: 1})
		requirePackageError(t, err, CodeInvalidPackage)
	})
	t.Run("invalid_expiration", func(t *testing.T) {
		_, err := BuildIndexFromPackages(t.TempDir(), "curated", IndexOptions{GeneratedAt: fixed, ExpiresDays: -1})
		requirePackageError(t, err, CodeInvalidIndex)
		_, err = BuildIndexFromPackages(t.TempDir(), "curated", IndexOptions{GeneratedAt: fixed, ExpiresAt: fixed.Add(-time.Hour)})
		requirePackageError(t, err, CodeInvalidIndex)
	})
}

func TestBuildIndexExpiredRejectedByManager(t *testing.T) {
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	packagesDir := t.TempDir()
	packBytesToDir(t, packSpecForIndex(t, "pack.exp", "Exp", "1.0.0", "exp", []string{"exp.v1"}, nil, nil), packagesDir, "exp-1.0.0.tgz")
	raw, err := BuildIndexFromPackages(packagesDir, "curated", IndexOptions{
		GeneratedAt: fixed, ExpiresAt: fixed.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := SignIndex(raw, priv)
	if err != nil {
		t.Fatal(err)
	}
	fetcher := newMemFetcher()
	tr := newTestRepo(t, fetcher, "curated")
	tr.priv = priv
	tr.config.PublicKeys = []string{base64.StdEncoding.EncodeToString(pub)}
	fetcher.set(tr.config.IndexURL, raw)
	fetcher.set(tr.config.IndexURL+".sig", sig)
	m, _ := newTestManager(t, fetcher, []*testRepo{tr}, nil, &fakeRuntime{}, func(opts *Options) {
		opts.Now = func() time.Time { return fixed.Add(2 * time.Hour) }
	})
	_, err = m.Available(context.Background(), "curated")
	requirePackageError(t, err, CodeIndexExpired)
}

func TestBuildIndexDefaultExpiresAndNow(t *testing.T) {
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	packBytesToDir(t, packSpecForIndex(t, "pack.default", "Default", "1.0.0", "default", []string{"default.v1"}, nil, nil), dir, "default-1.0.0.tgz")
	raw, err := BuildIndexFromPackages(dir, "curated", IndexOptions{Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatal(err)
	}
	var doc indexDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.GeneratedAt != fixed.Format(time.RFC3339) ||
		doc.ExpiresAt != fixed.Add(30*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("default validity = %+v", doc)
	}
	if !strings.Contains(string(raw), `"permissions":{}`) {
		t.Fatalf("empty permissions are not rendered as an object:\n%s", raw)
	}
}
