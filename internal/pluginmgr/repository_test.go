package pluginmgr

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewValidatesOptionsAndRepoConfig(t *testing.T) {
	fetcher := newMemFetcher()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.RawStdEncoding.EncodeToString(pub)
	validRepo := RepoConfig{RepoID: "curated", IndexURL: "https://repo.test/index.json", PublicKeys: []string{key}}
	if _, err := New(Options{StateDir: "relative/state", Repos: []RepoConfig{validRepo}}); err == nil {
		t.Error("relative stateDir accepted")
	}
	if _, err := New(Options{StateDir: t.TempDir(), Repos: []RepoConfig{validRepo, validRepo}}); err == nil {
		t.Error("duplicate repo id accepted")
	}
	badRepos := []RepoConfig{
		{RepoID: "bad/id", IndexURL: "https://repo.test/index.json", PublicKeys: []string{key}},
		{RepoID: "ok", IndexURL: "http://repo.test/index.json", PublicKeys: []string{key}},
		{RepoID: "ok", IndexURL: "https://user:pass@repo.test/index.json", PublicKeys: []string{key}},
		{RepoID: "ok", IndexURL: "https://repo.test/index.json#frag", PublicKeys: []string{key}},
		{RepoID: "ok", IndexURL: "https://repo.test/index.json", PublicKeys: nil},
		{RepoID: "ok", IndexURL: "https://repo.test/index.json", PublicKeys: []string{"not-a-key"}},
	}
	for i, r := range badRepos {
		if _, err := New(Options{StateDir: t.TempDir(), Repos: []RepoConfig{r}}); err == nil {
			t.Errorf("bad repo config %d accepted: %+v", i, r)
		}
	}
	// All supported public key encodings.
	encodings := []string{
		base64.StdEncoding.EncodeToString(pub),
		base64.RawStdEncoding.EncodeToString(pub),
		base64.URLEncoding.EncodeToString(pub),
		base64.RawURLEncoding.EncodeToString(pub),
		hex.EncodeToString(pub),
	}
	for i, enc := range encodings {
		r := RepoConfig{RepoID: "ok", IndexURL: "https://repo.test/index.json", PublicKeys: []string{enc}}
		if _, err := New(Options{StateDir: t.TempDir(), Repos: []RepoConfig{r}, Fetch: fetcher}); err != nil {
			t.Errorf("key encoding %d rejected: %v", i, err)
		}
	}
	if _, err := New(Options{StateDir: t.TempDir(), Builtins: []BuiltinInfo{{ID: "pty", Version: "1.1.0", Capabilities: []string{"pty.v1"}}, {ID: "pty", Version: "1.1.0", Capabilities: []string{"x.v1"}}}}); err == nil {
		t.Error("duplicate builtin id accepted")
	}
	if _, err := New(Options{StateDir: t.TempDir(), Builtins: []BuiltinInfo{{ID: "pty", Version: "bad", Capabilities: []string{"pty.v1"}}}}); err == nil {
		t.Error("bad builtin version accepted")
	}
	if _, err := New(Options{StateDir: t.TempDir(), Builtins: []BuiltinInfo{{ID: "pty", Version: "1.0.0", Capabilities: []string{"bad"}}}}); err == nil {
		t.Error("bad builtin capability accepted")
	}
}

func TestAvailableSignatureAndIndexValidation(t *testing.T) {
	ctx := context.Background()
	fixedNow := func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	newFixture := func(t *testing.T, mutateIndex func(*indexDoc)) (*Manager, *testRepo, *memFetcher, indexDoc) {
		t.Helper()
		fetcher := newMemFetcher()
		repo := newTestRepo(t, fetcher, "curated")
		spec := newPackageSpec("dev.example.foo", "1.0.0", "foo.v1")
		iv, _ := indexVersionForSpec(t, fetcher, repo, spec, nil)
		doc := indexDoc{Plugins: []indexPlugin{{ID: "dev.example.foo", Name: "Foo", Summary: "test", Versions: []indexVersion{iv}}}}
		if mutateIndex != nil {
			mutateIndex(&doc)
		}
		repo.publishDoc(t, doc)
		m, _ := newTestManager(t, fetcher, []*testRepo{repo}, nil, nil, func(o *Options) { o.Now = fixedNow })
		return m, repo, fetcher, doc
	}

	m, _, _, _ := newFixture(t, nil)
	list, err := m.Available(ctx, "curated")
	if err != nil {
		t.Fatalf("Available: %v", err)
	}
	if len(list) != 1 || len(list[0].Versions) != 1 || list[0].RepoID != "curated" || list[0].Versions[0].Version != "1.0.0" ||
		!list[0].Versions[0].Compatible || len(list[0].Versions[0].Capabilities) != 1 {
		t.Fatalf("Available = %+v", list)
	}
	all, err := m.Available(ctx, "")
	if err != nil || len(all) != 1 {
		t.Fatalf("Available(all) = %+v, %v", all, err)
	}
	if _, err := m.Available(ctx, "missing"); ErrorCode(err) != CodeNotFound {
		t.Fatalf("unknown repo = %v", err)
	}
	// No package download happened.
	for _, req := range m.fetchFn.(*memFetcher).requested() {
		if strings.HasSuffix(req, ".tgz") {
			t.Fatalf("Available downloaded a package: %s", req)
		}
	}

	t.Run("tampered_index", func(t *testing.T) {
		m, repo, fetcher, _ := newFixture(t, nil)
		raw, _ := fetcher.data[repo.config.IndexURL]
		raw = append(append([]byte(nil), raw...), ' ')
		fetcher.set(repo.config.IndexURL, raw)
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeSignatureInvalid {
			t.Fatalf("error = %v, want signature_invalid", err)
		}
	})
	t.Run("tampered_signature", func(t *testing.T) {
		m, repo, fetcher, _ := newFixture(t, nil)
		fetcher.set(repo.config.IndexURL+".sig", make([]byte, 64))
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeSignatureInvalid {
			t.Fatalf("error = %v, want signature_invalid", err)
		}
	})
	t.Run("wrong_key", func(t *testing.T) {
		m, repo, fetcher, doc := newFixture(t, nil)
		_, other, _ := ed25519.GenerateKey(rand.Reader)
		raw, _ := jsonMarshal(doc)
		fetcher.set(repo.config.IndexURL, raw)
		fetcher.set(repo.config.IndexURL+".sig", ed25519.Sign(other, raw))
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeSignatureInvalid {
			t.Fatalf("error = %v, want signature_invalid", err)
		}
	})
	t.Run("signature_fetch_error", func(t *testing.T) {
		m, repo, fetcher, _ := newFixture(t, nil)
		fetcher.setErr(repo.config.IndexURL+".sig", fmt.Errorf("network down"))
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeSignatureInvalid {
			t.Fatalf("error = %v, want signature_invalid", err)
		}
	})
	t.Run("index_fetch_error", func(t *testing.T) {
		m, repo, fetcher, _ := newFixture(t, nil)
		fetcher.setErr(repo.config.IndexURL, fmt.Errorf("network down"))
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeDownloadFailed {
			t.Fatalf("error = %v, want download_failed", err)
		}
	})
	t.Run("malformed_signed_json", func(t *testing.T) {
		m, repo, fetcher, _ := newFixture(t, nil)
		raw := []byte("{not json")
		fetcher.set(repo.config.IndexURL, raw)
		fetcher.set(repo.config.IndexURL+".sig", ed25519.Sign(repo.priv, raw))
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeInvalidIndex {
			t.Fatalf("error = %v, want invalid_index", err)
		}
	})
	t.Run("repo_mismatch", func(t *testing.T) {
		m, _, _, _ := newFixture(t, func(d *indexDoc) { d.RepoID = "other" })
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeInvalidIndex {
			t.Fatalf("error = %v, want invalid_index", err)
		}
	})
	t.Run("schema", func(t *testing.T) {
		m, _, _, _ := newFixture(t, func(d *indexDoc) { d.Schema = 2 })
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeInvalidIndex {
			t.Fatalf("error = %v, want invalid_index", err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		m, _, _, _ := newFixture(t, func(d *indexDoc) {
			d.GeneratedAt = "2026-01-01T00:00:00Z"
			d.ExpiresAt = "2026-02-01T00:00:00Z"
		})
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeIndexExpired {
			t.Fatalf("error = %v, want index_expired", err)
		}
	})
	t.Run("malformed_window", func(t *testing.T) {
		m, _, _, _ := newFixture(t, func(d *indexDoc) {
			d.GeneratedAt = "2026-07-01T00:00:00Z"
			d.ExpiresAt = "2026-02-01T00:00:00Z"
		})
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeInvalidIndex {
			t.Fatalf("error = %v, want invalid_index", err)
		}
	})
	invalidMutations := []struct {
		name string
		fn   func(*indexVersion)
	}{
		{"short_sha", func(v *indexVersion) { v.Package.SHA256 = "abc" }},
		{"bad_version", func(v *indexVersion) { v.Version = "1.0" }},
		{"bad_server_api", func(v *indexVersion) { v.ServerAPI = ">=" }},
		{"bad_capability", func(v *indexVersion) { v.Capabilities = []string{"Bad"} }},
		{"reserved_capability", func(v *indexVersion) { v.Capabilities = []string{"platform.v1"} }},
		{"bad_hostapi", func(v *indexVersion) { v.HostAPI = []string{"*"} }},
		{"bad_permissions", func(v *indexVersion) { v.Permissions = []byte(`{"root":true}`) }},
		{"http_package", func(v *indexVersion) { v.Package.URL = "http://repo.test/x.tgz" }},
		{"userinfo_package", func(v *indexVersion) { v.Package.URL = "https://user:pass@repo.test/x.tgz" }},
		{"uppercase_sha", func(v *indexVersion) { v.Package.SHA256 = strings.ToUpper(v.Package.SHA256) }},
		{"zero_size", func(v *indexVersion) { v.Package.Size = 0 }},
		{"webview_extension", func(v *indexVersion) {
			v.ClientExtension = &ClientExtension{Mode: "webview", Entry: "client/index.html"}
		}},
	}
	for _, tc := range invalidMutations {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			m, _, _, _ := newFixture(t, func(d *indexDoc) {
				tc.fn(&d.Plugins[0].Versions[0])
			})
			_, err := m.Available(ctx, "curated")
			if ErrorCode(err) != CodeInvalidIndex {
				t.Fatalf("error = %v, want invalid_index", err)
			}
		})
	}
	t.Run("duplicate_version", func(t *testing.T) {
		m, _, _, _ := newFixture(t, func(d *indexDoc) {
			d.Plugins[0].Versions = append(d.Plugins[0].Versions, d.Plugins[0].Versions[0])
		})
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeInvalidIndex {
			t.Fatalf("error = %v, want invalid_index", err)
		}
	})
	t.Run("duplicate_plugin_id", func(t *testing.T) {
		m, _, _, _ := newFixture(t, func(d *indexDoc) {
			d.Plugins = append(d.Plugins, d.Plugins[0])
		})
		_, err := m.Available(ctx, "curated")
		if ErrorCode(err) != CodeInvalidIndex {
			t.Fatalf("error = %v, want invalid_index", err)
		}
	})
}

func TestHTTPFetcherBoundsAndURLPolicy(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, "hello")
		case "/large":
			_, _ = io.WriteString(w, "0123456789")
		case "/status":
			w.WriteHeader(http.StatusInternalServerError)
		case "/redirect":
			http.Redirect(w, r, "http://example.invalid/x", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	f := &HTTPFetcher{Client: srv.Client(), Timeout: 2 * time.Second, MaxRedirects: 2}
	ctx := context.Background()
	if data, err := f.Fetch(ctx, srv.URL+"/ok", 10); err != nil || string(data) != "hello" {
		t.Fatalf("ok fetch = %q, %v", data, err)
	}
	if _, err := f.Fetch(ctx, srv.URL+"/ok", 4); err == nil {
		t.Fatal("oversized response accepted")
	}
	if _, err := f.Fetch(ctx, srv.URL+"/large", 5); err == nil {
		t.Fatal("large response accepted")
	}
	if _, err := f.Fetch(ctx, srv.URL+"/status", 10); err == nil {
		t.Fatal("HTTP 500 accepted")
	}
	if _, err := f.Fetch(ctx, srv.URL+"/redirect", 10); err == nil {
		t.Fatal("redirect to http accepted")
	}
	for _, u := range []string{"http://example.com/x", "https://user:pass@example.com/x", "https://example.com/x#frag", "not-a-url"} {
		if _, err := f.Fetch(ctx, u, 10); err == nil {
			t.Errorf("bad URL %q accepted", u)
		}
	}
	// A canceled context fails promptly.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.Fetch(cctx, srv.URL+"/ok", 10); err == nil {
		t.Fatal("canceled context accepted")
	}
}

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}
