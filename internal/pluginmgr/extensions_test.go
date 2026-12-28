package pluginmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func extensionPackageSpec(id, version, mode, clientAPI, hostAPI, entry, name string, files map[string]string) *packageSpec {
	spec := newPackageSpec(id, version, strings.ReplaceAll(id, ".", "-")+".v1")
	if name != "" {
		spec.manifest["name"] = name
	}
	ext := map[string]any{
		"mode":  mode,
		"entry": entry,
	}
	if clientAPI != "" {
		ext["clientApi"] = clientAPI
	}
	if hostAPI != "" {
		ext["hostApi"] = []string{hostAPI}
	}
	spec.manifest["clientExtension"] = ext
	for rel, content := range files {
		spec.add(rel, 0o644, []byte(content))
	}
	return spec
}

func TestExtensionsDiscoveryFiltersAndPath(t *testing.T) {
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	webSpec := extensionPackageSpec(
		"dev.example.web", "1.0.0", "web", ">=1 <2", "session.get", "client/index.html", "Web Extension",
		map[string]string{
			"client/index.html":       "<html>web</html>",
			"client/app.js":           "console.log(1)",
			"client/nested/data.json": `{"ok":true}`,
		},
	)
	declSpec := extensionPackageSpec(
		"dev.example.decl", "1.0.0", "declarative", "", "", "client/view.json", "Declarative Extension",
		map[string]string{"client/view.json": `{"view":"list"}`},
	)
	plainSpec := newPackageSpec("dev.example.plain", "1.0.0", "plain.v1")
	futureSpec := extensionPackageSpec(
		"dev.example.future", "1.0.0", "web", ">=2 <3", "", "client/index.html", "Future Extension",
		map[string]string{"client/index.html": "<html>future</html>"},
	)
	ips := []indexPlugin{
		indexPluginForSpecs(t, fetcher, repo, "dev.example.web", "Web Extension", webSpec),
		indexPluginForSpecs(t, fetcher, repo, "dev.example.decl", "Declarative Extension", declSpec),
		indexPluginForSpecs(t, fetcher, repo, "dev.example.plain", "Plain", plainSpec),
		indexPluginForSpecs(t, fetcher, repo, "dev.example.future", "Future Extension", futureSpec),
	}
	repo.publishDoc(t, indexDoc{Plugins: ips})
	rt := &fakeRuntime{}
	builtins := []BuiltinInfo{{ID: "pty", Version: "1.1.0", Capabilities: []string{"pty.v1"}}}
	m, _ := newTestManager(t, fetcher, []*testRepo{repo}, builtins, rt, nil)

	for _, id := range []string{"dev.example.decl", "dev.example.web", "dev.example.plain", "dev.example.future"} {
		installPlugin(t, m, installRequest("curated", id, "1.0.0", nil))
	}

	exts := m.Extensions()
	if len(exts) != 2 {
		t.Fatalf("Extensions = %+v, want declarative+web only", exts)
	}
	if exts[0].ExtensionID != "dev.example.decl" || exts[1].ExtensionID != "dev.example.web" {
		t.Fatalf("extension order = %+v", exts)
	}
	decl, web := exts[0], exts[1]
	if decl.PluginID != decl.ExtensionID || decl.Name != "Declarative Extension" ||
		decl.Version != "1.0.0" || decl.Mode != "declarative" || decl.Entry != "client/view.json" ||
		decl.ResourceVersion == "" || decl.ClientAPI != "" || len(decl.ClientHostAPI) != 0 {
		t.Fatalf("declarative extension = %+v", decl)
	}
	if web.Name != "Web Extension" || web.Mode != "web" || web.Entry != "client/index.html" ||
		web.ResourceVersion == "" || web.ClientAPI != ">=1 <2" ||
		len(web.ClientHostAPI) != 1 || web.ClientHostAPI[0] != "session.get" ||
		len(web.Capabilities) != 1 || web.Capabilities[0] != "dev-example-web.v1" {
		t.Fatalf("web extension = %+v", web)
	}
	if want := "/extensions/dev.example.web/1.0.0/" + web.ResourceVersion + "/client/index.html"; web.ResourcePath != want {
		t.Fatalf("resourcePath = %q, want %q", web.ResourcePath, want)
	}
	// The resource version equals the active package digest exposed by List.
	for _, lp := range m.List() {
		if lp.PluginID == "dev.example.web" {
			if lp.ActiveVersion != "1.0.0" || len(lp.Versions) != 1 || lp.Versions[0].SHA256 != web.ResourceVersion ||
				lp.Versions[0].SHA256 == "" {
				t.Fatalf("listed web version = %+v, ext=%+v", lp, web)
			}
		}
	}
	// No host path or package path leaks in the discovery JSON.
	raw, err := json.Marshal(exts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "plugin-store") || strings.Contains(string(raw), "packages/") || strings.Contains(string(raw), "/tmp/") {
		t.Fatalf("Extensions leaked a host path: %s", raw)
	}

	// Disabling removes the extension immediately; enabling restores it.
	op, err := m.Disable(context.Background(), DisableRequest{PluginID: "dev.example.web"})
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, err := m.WaitOperation(context.Background(), op.ID); err != nil {
		t.Fatalf("Disable wait: %v", err)
	}
	if exts = m.Extensions(); len(exts) != 1 || exts[0].ExtensionID != "dev.example.decl" {
		t.Fatalf("Extensions after disable = %+v", exts)
	}
	op, err = m.Enable(context.Background(), EnableRequest{PluginID: "dev.example.web"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if _, err := m.WaitOperation(context.Background(), op.ID); err != nil {
		t.Fatalf("Enable wait: %v", err)
	}
	if exts = m.Extensions(); len(exts) != 2 {
		t.Fatalf("Extensions after re-enable = %+v", exts)
	}
}

func TestExtensionClientCompatibilityAndPathEscaping(t *testing.T) {
	if !extensionClientCompatible(&ClientExtension{Mode: "web"}) || !extensionClientCompatible(&ClientExtension{Mode: "declarative"}) {
		t.Fatal("empty clientApi must be compatible")
	}
	if !extensionClientCompatible(&ClientExtension{Mode: "web", ClientAPI: ">=1 <2"}) ||
		!extensionClientCompatible(&ClientExtension{Mode: "web", ClientAPI: "1"}) {
		t.Fatal("clientApi 1 ranges must be compatible")
	}
	if extensionClientCompatible(&ClientExtension{Mode: "web", ClientAPI: ">=2 <3"}) ||
		extensionClientCompatible(&ClientExtension{Mode: "web", ClientAPI: "not-a-range"}) ||
		extensionClientCompatible(&ClientExtension{Mode: "webview", ClientAPI: ">=1 <2"}) ||
		extensionClientCompatible(nil) {
		t.Fatal("incompatible/unknown extension mode or clientApi accepted")
	}

	path := extensionResourcePath("dev example?x", "1.0.0+build", "abc123", "client/a b/c#d.js")
	want := "/extensions/" + url.PathEscape("dev example?x") + "/" + url.PathEscape("1.0.0+build") +
		"/abc123/client/" + url.PathEscape("a b") + "/" + url.PathEscape("c#d.js")
	if path != want {
		t.Fatalf("extensionResourcePath = %q, want %q", path, want)
	}
	if strings.Contains(path, " ") || strings.Contains(path, "?") {
		t.Fatalf("resource path left unescaped characters: %q", path)
	}
}

func TestReadExtensionResourceSuccessMimesAndFailures(t *testing.T) {
	fetcher := newMemFetcher()
	repo := newTestRepo(t, fetcher, "curated")
	files := map[string]string{
		"client/index.html":      "<html>ok</html>",
		"client/app.js":          "console.log('ok')",
		"client/style.css":       "body{}",
		"client/data.json":       `{"n":1}`,
		"client/nested/read.txt": "hello",
		"client/icon.svg":        "<svg></svg>",
		"client/logo.png":        "png-bytes",
		"client/blob.bin":        "binary",
	}
	spec := extensionPackageSpec("dev.example.web", "1.0.0", "web", ">=1 <2", "session.get", "client/index.html", "Web Extension", files)
	index := indexPluginForSpecs(t, fetcher, repo, "dev.example.web", "Web Extension", spec)
	repo.publishDoc(t, indexDoc{Plugins: []indexPlugin{index}})
	rt := &fakeRuntime{}
	m, stateDir := newTestManager(t, fetcher, []*testRepo{repo}, nil, rt, nil)
	installPlugin(t, m, installRequest("curated", "dev.example.web", "1.0.0", nil))

	exts := m.Extensions()
	if len(exts) != 1 {
		t.Fatalf("Extensions = %+v", exts)
	}
	ext := exts[0]
	id, version, rv := ext.ExtensionID, ext.Version, ext.ResourceVersion
	if id != "dev.example.web" || version != "1.0.0" || rv == "" {
		t.Fatalf("extension descriptor = %+v", ext)
	}

	mimes := map[string]string{
		"client/index.html":      "text/html",
		"client/app.js":          "text/javascript",
		"client/style.css":       "text/css",
		"client/data.json":       "application/json",
		"client/nested/read.txt": "text/plain",
		"client/icon.svg":        "image/svg+xml",
		"client/logo.png":        "image/png",
		"client/blob.bin":        "application/octet-stream",
	}
	for rel, wantMIME := range mimes {
		data, mime, err := m.ReadExtensionResource(id, version, rv, rel)
		if err != nil {
			t.Fatalf("ReadExtensionResource(%q): %v", rel, err)
		}
		if string(data) != files[rel] {
			t.Fatalf("resource %q data = %q, want %q", rel, data, files[rel])
		}
		if mime != wantMIME {
			t.Fatalf("resource %q MIME = %q, want %q", rel, mime, wantMIME)
		}
	}

	// Add non-package-shaped entries after install: directory, symlink and an
	// over-limit regular file must all be rejected by the Lstat/size checks.
	pkgDir := filepath.Join(stateDir, "plugin-store", "packages", "dev.example.web", "1.0.0")
	if err := os.MkdirAll(filepath.Join(pkgDir, "client", "emptydir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(pkgDir, "client", "index.html"), filepath.Join(pkgDir, "client", "link.html")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "client", "huge.txt"), bytes.Repeat([]byte("x"), maxExtensionResourceBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}

	badPaths := []string{
		"", "client", "client/", "client/index.html/", "client//index.html", "client/./index.html",
		"client/../manifest.json", "../client/index.html", "/client/index.html", "client\\index.html",
		"client\x00index.html", "manifest.json", "bin/plugin", "client/emptydir",
		"client/link.html", "client/huge.txt",
	}
	for _, rel := range badPaths {
		if _, _, err := m.ReadExtensionResource(id, version, rv, rel); err == nil {
			t.Fatalf("ReadExtensionResource accepted bad path %q", rel)
		} else {
			assertNoExtensionPathLeak(t, err, stateDir, pkgDir)
			if got := ErrorCode(err); got != CodeNotFound {
				t.Fatalf("bad path %q error code = %q, want %q (%v)", rel, got, CodeNotFound, err)
			}
		}
	}

	// Wrong version / digest / plugin / a plugin without an extension fail.
	for _, tc := range []struct {
		name, id, version, rv, rel string
	}{
		{"wrong_plugin", "dev.example.other", version, rv, "client/index.html"},
		{"wrong_version", id, "2.0.0", rv, "client/index.html"},
		{"wrong_digest", id, version, "deadbeef", "client/index.html"},
	} {
		if _, _, err := m.ReadExtensionResource(tc.id, tc.version, tc.rv, tc.rel); err == nil {
			t.Fatalf("%s accepted", tc.name)
		} else {
			assertNoExtensionPathLeak(t, err, stateDir, pkgDir)
			if ErrorCode(err) != CodeNotFound {
				t.Fatalf("%s code = %q", tc.name, ErrorCode(err))
			}
		}
	}

	// Disabling the extension makes its resources unavailable immediately.
	op, err := m.Disable(context.Background(), DisableRequest{PluginID: id})
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, err := m.WaitOperation(context.Background(), op.ID); err != nil {
		t.Fatalf("Disable wait: %v", err)
	}
	if _, _, err := m.ReadExtensionResource(id, version, rv, "client/index.html"); err == nil {
		t.Fatal("disabled extension resource was readable")
	} else {
		assertNoExtensionPathLeak(t, err, stateDir, pkgDir)
	}
	if exts := m.Extensions(); len(exts) != 0 {
		t.Fatalf("Extensions after disable = %+v", exts)
	}
}

func assertNoExtensionPathLeak(t *testing.T, err error, needles ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, needle := range needles {
		if needle != "" && strings.Contains(err.Error(), needle) {
			t.Fatalf("extension error leaked host path %q: %v", needle, err)
		}
	}
	msg := err.Error()
	if strings.Contains(msg, "plugin-store") || strings.Contains(msg, "packages/") || strings.Contains(msg, string(filepath.Separator)+"client") {
		t.Fatalf("extension error is not caller-safe: %v", err)
	}
}

func TestExtensionsAndResourcesUnavailableBeforeInit(t *testing.T) {
	var nilM *Manager
	if got := nilM.Extensions(); got == nil || len(got) != 0 {
		t.Fatalf("nil manager Extensions = %#v, want non-nil empty", got)
	}
	if _, _, err := nilM.ReadExtensionResource("x", "1.0.0", "sha", "client/index.html"); err == nil {
		t.Fatal("nil manager returned a resource")
	}
	m, err := New(Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = m.Close(context.Background()) }()
	if got := m.Extensions(); got == nil || len(got) != 0 {
		t.Fatalf("uninitialized Extensions = %#v, want non-nil empty", got)
	}
	if _, _, err := m.ReadExtensionResource("dev.example.web", "1.0.0", "sha", "client/index.html"); err == nil || ErrorCode(err) != CodeNotFound {
		t.Fatalf("uninitialized Read error = %v, want plugin.not_found", err)
	}
}
