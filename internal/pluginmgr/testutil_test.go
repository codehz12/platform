package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type tarEntry struct {
	Name     string
	Mode     int64
	Typeflag byte
	Linkname string
	Data     []byte
}

func buildTarGzEntries(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typeflag := e.Typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.Name, Mode: e.Mode, Typeflag: typeflag, Linkname: e.Linkname}
		if typeflag == tar.TypeReg || typeflag == tar.TypeRegA {
			hdr.Size = int64(len(e.Data))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", e.Name, err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(e.Data); err != nil {
				t.Fatalf("tar write %s: %v", e.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type packageSpec struct {
	manifest map[string]any
	entries  []tarEntry
}

func newPackageSpec(id, version string, caps ...string) *packageSpec {
	if caps == nil {
		caps = []string{}
	}
	return &packageSpec{
		manifest: map[string]any{
			"manifestVersion": 1,
			"id":              id,
			"name":            "Test " + id,
			"version":         version,
			"serverApi":       ">=1 <2",
			"capabilities":    append([]string{}, caps...),
			"hostApi":         []string{"session.get"},
			"permissions":     map[string]any{},
			"runtime": map[string]any{
				"type":    "process",
				"command": "bin/plugin",
				"args":    []string{"--selftest"},
				"env":     map[string]string{"PLUGIN_TEST": "1"},
			},
		},
		entries: []tarEntry{{Name: "bin/plugin", Mode: 0o755, Data: []byte("#!/bin/sh\nexit 0\n")}},
	}
}

func (p *packageSpec) add(name string, mode int64, data []byte) *packageSpec {
	p.entries = append(p.entries, tarEntry{Name: name, Mode: mode, Data: data})
	return p
}

func (p *packageSpec) manifestBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(p.manifest)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (p *packageSpec) bytes(t *testing.T) []byte {
	t.Helper()
	entries := []tarEntry{{Name: "manifest.json", Mode: 0o644, Data: p.manifestBytes(t)}}
	entries = append(entries, p.entries...)
	return buildTarGzEntries(t, entries)
}

func (p *packageSpec) versionString() string {
	v, _ := p.manifest["version"].(string)
	return v
}

type memFetcher struct {
	mu       sync.Mutex
	data     map[string][]byte
	errs     map[string]error
	requests []string
	onFetch  func(url string)
}

func newMemFetcher() *memFetcher {
	return &memFetcher{data: map[string][]byte{}, errs: map[string]error{}}
}

func (f *memFetcher) set(url string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[url] = append([]byte(nil), data...)
}

func (f *memFetcher) setErr(url string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[url] = err
}

func (f *memFetcher) Fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	f.mu.Lock()
	f.requests = append(f.requests, url)
	onFetch := f.onFetch
	data, ok := f.data[url]
	err := f.errs[url]
	f.mu.Unlock()
	if onFetch != nil {
		onFetch(url)
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("not found")
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("too large")
	}
	return append([]byte(nil), data...), nil
}

func (f *memFetcher) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

type testRepo struct {
	id      string
	priv    ed25519.PrivateKey
	fetcher *memFetcher
	config  RepoConfig
}

func newTestRepo(t *testing.T, fetcher *memFetcher, id string) *testRepo {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	indexURL := "https://repo.test/" + id + "/index.json"
	cfg := RepoConfig{RepoID: id, IndexURL: indexURL, PublicKeys: []string{base64.RawStdEncoding.EncodeToString(pub)}}
	return &testRepo{id: id, priv: priv, fetcher: fetcher, config: cfg}
}

func (r *testRepo) publishDoc(t *testing.T, doc indexDoc) []byte {
	t.Helper()
	if doc.Schema == 0 {
		doc.Schema = 1
	}
	if doc.RepoID == "" {
		doc.RepoID = r.id
	}
	if doc.GeneratedAt == "" {
		doc.GeneratedAt = "2026-01-01T00:00:00Z"
	}
	if doc.ExpiresAt == "" {
		doc.ExpiresAt = "2099-01-01T00:00:00Z"
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(r.priv, raw)
	r.fetcher.set(r.config.IndexURL, raw)
	r.fetcher.set(r.config.IndexURL+".sig", sig)
	return raw
}

func packageURL(repoID, pluginID, version string) string {
	return fmt.Sprintf("https://repo.test/%s/pkg/%s-%s.tgz", repoID, pluginID, version)
}

func indexVersionForSpec(t *testing.T, fetcher *memFetcher, repo *testRepo, spec *packageSpec, mutate func(*indexVersion)) (indexVersion, []byte) {
	t.Helper()
	data := spec.bytes(t)
	url := packageURL(repo.id, fmt.Sprintf("%v", spec.manifest["id"]), spec.versionString())
	fetcher.set(url, data)
	m, _, err := ParseManifest(spec.manifestBytes(t))
	if err != nil {
		t.Fatalf("test spec manifest invalid: %v", err)
	}
	perms, err := canonicalPermissions(m.Permissions)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	iv := indexVersion{
		Version: m.Version, ServerAPI: m.ServerAPI,
		Capabilities: append([]string(nil), m.Capabilities...),
		HostAPI:      append([]string(nil), m.HostAPI...),
		Permissions:  append(json.RawMessage(nil), perms...),
		Package:      indexPackage{URL: url, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))},
	}
	if m.ClientExtension != nil {
		ext := *m.ClientExtension
		ext.Permissions = cloneRawMap(m.ClientExtension.Permissions)
		ext.HostAPI = append([]string(nil), m.ClientExtension.HostAPI...)
		iv.ClientExtension = &ext
	}
	if mutate != nil {
		mutate(&iv)
	}
	return iv, data
}

type fakeRuntime struct {
	mu       sync.Mutex
	calls    [][]RuntimeSpec
	failNext int
	failAll  bool
	onCall   func(ctx context.Context, specs []RuntimeSpec) error
}

func (r *fakeRuntime) Reconcile(ctx context.Context, specs []RuntimeSpec) error {
	r.mu.Lock()
	copySpecs := make([]RuntimeSpec, len(specs))
	for i := range specs {
		copySpecs[i] = cloneRuntimeSpec(specs[i])
	}
	r.calls = append(r.calls, copySpecs)
	fail := r.failAll || r.failNext > 0
	if r.failNext > 0 {
		r.failNext--
	}
	onCall := r.onCall
	r.mu.Unlock()
	if onCall != nil {
		if err := onCall(ctx, specs); err != nil {
			return err
		}
	}
	if fail {
		return errors.New("runtime reconcile failure")
	}
	return nil
}

func cloneRuntimeSpec(s RuntimeSpec) RuntimeSpec {
	out := s
	out.Args = append([]string(nil), s.Args...)
	out.Env = cloneStringMap(s.Env)
	out.Capabilities = append([]string(nil), s.Capabilities...)
	out.HostAPI = append([]string(nil), s.HostAPI...)
	return out
}

func (r *fakeRuntime) lastSpecs() []RuntimeSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		return nil
	}
	out := make([]RuntimeSpec, len(r.calls[len(r.calls)-1]))
	for i, s := range r.calls[len(r.calls)-1] {
		out[i] = cloneRuntimeSpec(s)
	}
	return out
}

func (r *fakeRuntime) failNextCalls(n int) {
	r.mu.Lock()
	r.failNext = n
	r.mu.Unlock()
}

func (r *fakeRuntime) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func newTestManager(t *testing.T, fetcher *memFetcher, repos []*testRepo, builtins []BuiltinInfo, runtime Runtime, configure func(*Options)) (*Manager, string) {
	t.Helper()
	stateDir := t.TempDir()
	opts := Options{StateDir: stateDir, Builtins: builtins, Runtime: runtime, Fetch: fetcher}
	for _, r := range repos {
		opts.Repos = append(opts.Repos, r.config)
	}
	if configure != nil {
		configure(&opts)
	}
	m, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := m.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	return m, stateDir
}

func installPlugin(t *testing.T, m *Manager, req InstallRequest) Operation {
	t.Helper()
	op, err := m.Install(context.Background(), req)
	if err != nil {
		t.Fatalf("Install accepted error: %v", err)
	}
	final, err := m.WaitOperation(context.Background(), op.ID)
	if err != nil {
		t.Fatalf("Install failed: %v (op=%+v)", err, final)
	}
	return final
}

func waitOp(t *testing.T, m *Manager, op Operation, err error) (Operation, error) {
	t.Helper()
	if err != nil {
		return op, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return m.WaitOperation(ctx, op.ID)
}

func opErrorCode(err error) string {
	return ErrorCode(err)
}

func testRuntimeWithPackage(t *testing.T, m *Manager) *fakeRuntime {
	t.Helper()
	return nil
}

var _ = base64.RawURLEncoding

func indexPluginForSpecs(t *testing.T, fetcher *memFetcher, repo *testRepo, id, name string, specs ...*packageSpec) indexPlugin {
	t.Helper()
	ip := indexPlugin{ID: id, Name: name, Summary: "test plugin"}
	for _, spec := range specs {
		iv, _ := indexVersionForSpec(t, fetcher, repo, spec, nil)
		ip.Versions = append(ip.Versions, iv)
	}
	return ip
}

func installRequest(repoID, pluginID, version string, enable *bool) InstallRequest {
	return InstallRequest{RepoID: repoID, PluginID: pluginID, Version: version, Enable: enable}
}

func expectOpCode(t *testing.T, m *Manager, op Operation, err error, want string) {
	t.Helper()
	final, waitErr := waitOp(t, m, op, err)
	if waitErr == nil {
		t.Fatalf("operation succeeded, want error %s (op=%+v)", want, final)
	}
	if got := ErrorCode(waitErr); got != want {
		t.Fatalf("operation error code = %q (%v), want %q (op=%+v)", got, waitErr, want, final)
	}
	if final.State != StateFailed || final.ErrorCode != want {
		t.Fatalf("failed operation snapshot = %+v, want code %s", final, want)
	}
}

func expectSyncCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", want)
	}
	if got := ErrorCode(err); got != want {
		t.Fatalf("sync error code = %q (%v), want %q", got, err, want)
	}
}
