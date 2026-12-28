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
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"platform/internal/config"
	"platform/internal/hostapi"
	"platform/internal/pluginhost"
	"platform/pkg/pluginkit"
)

// TestHelperExternalEchoPlugin is the helper-process entry for the integration
// test below. The plugin manager test binary is copied into a signed package as
// bin/plugin and re-executed by the real pluginhost Supervisor.
func TestHelperExternalEchoPlugin(t *testing.T) {
	var rest []string
	for i, a := range os.Args {
		if a == "--" {
			rest = os.Args[i+1:]
			break
		}
	}
	if len(rest) == 0 {
		t.Skip("external plugin helper process only")
	}
	fs := flag.NewFlagSet("echo-helper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var socket, dataDir string
	fs.StringVar(&socket, "socket", "", "")
	fs.StringVar(&dataDir, "data-dir", "", "")
	if err := fs.Parse(rest); err != nil || fs.NArg() != 0 || socket == "" || dataDir == "" {
		t.Skip("external plugin helper process only")
	}
	if err := pluginkit.Serve(context.Background(), socket, dataDir, echoPlugin{}); err != nil {
		t.Fatalf("pluginkit.Serve: %v", err)
	}
}

type echoPlugin struct{}

func (echoPlugin) PluginID() string                           { return "dev.example.echo" }
func (echoPlugin) Version() string                            { return "1.0.0" }
func (echoPlugin) Capabilities() []string                     { return []string{"echo.v1"} }
func (echoPlugin) Init(context.Context, pluginkit.Host) error { return nil }
func (echoPlugin) HandleRequest(_ context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	return pluginkit.Result{Result: map[string]any{"echo": req.Params["message"], "op": req.Op}}, nil
}
func (echoPlugin) Apply(context.Context, pluginkit.ApplyFrame) error { return nil }
func (echoPlugin) Shutdown(context.Context) error                    { return nil }

type integrationRuntime struct {
	host *pluginhost.Manager
}

func (r integrationRuntime) Reconcile(ctx context.Context, specs []RuntimeSpec) error {
	out := make([]pluginhost.Spec, 0, len(specs))
	for _, s := range specs {
		out = append(out, pluginhost.Spec{
			ID: s.ID, Version: s.Version, Command: s.Command,
			Args: append([]string(nil), s.Args...), Env: s.Env, WorkDir: s.WorkDir,
			Capabilities: append([]string(nil), s.Capabilities...),
			HostAPI:      append([]string(nil), s.HostAPI...),
			Builtin:      false, Source: "plugin-store",
		})
	}
	return r.host.Reconcile(ctx, out)
}

func packageTestBinary(t *testing.T, manifest []byte) ([]byte, int64, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name string, mode int64, data []byte) {
		h := &tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: "bin/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	write("manifest.json", 0o644, manifest)
	write("bin/plugin", 0o755, bin)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	pkg := buf.Bytes()
	sum := sha256.Sum256(pkg)
	return pkg, int64(len(pkg)), fmt.Sprintf("%x", sum[:])
}

func TestInstallEnableDisableUsesRealPluginhostProcess(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	runDir := filepath.Join(base, "run")
	for _, dir := range []string{stateDir, runDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	manifestBytes, err := json.Marshal(map[string]any{
		"manifestVersion": 1,
		"id":              "dev.example.echo",
		"name":            "Echo",
		"version":         "1.0.0",
		"serverApi":       ">=1 <2",
		"capabilities":    []string{"echo.v1"},
		"runtime": map[string]any{
			"type": "process", "command": "bin/plugin",
			"args": []string{"-test.run=^TestHelperExternalEchoPlugin$", "--"},
		},
		"permissions": map[string]any{},
		"hostApi":     []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	pkg, pkgSize, pkgSHA := packageTestBinary(t, manifestBytes)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	indexBytes, err := json.Marshal(map[string]any{
		"schema":      1,
		"repoId":      "curated",
		"generatedAt": now.Add(-time.Minute).Format(time.RFC3339),
		"expiresAt":   now.Add(time.Hour).Format(time.RFC3339),
		"plugins": []any{map[string]any{
			"id": "dev.example.echo", "name": "Echo",
			"versions": []any{map[string]any{
				"version": "1.0.0", "serverApi": ">=1 <2",
				"capabilities": []string{"echo.v1"}, "hostApi": []string{},
				"permissions": map[string]any{},
				"package": map[string]any{
					"url": "https://plugins.example.test/echo-1.0.0.tgz", "sha256": pkgSHA, "size": pkgSize,
				},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, indexBytes)
	fetch := FetchFunc(func(_ context.Context, rawURL string, _ int64) ([]byte, error) {
		switch {
		case strings.HasSuffix(rawURL, "index.json.sig"):
			return append([]byte(nil), sig...), nil
		case strings.HasSuffix(rawURL, "index.json"):
			return append([]byte(nil), indexBytes...), nil
		case strings.HasSuffix(rawURL, "echo-1.0.0.tgz"):
			return append([]byte(nil), pkg...), nil
		default:
			return nil, fmt.Errorf("unexpected URL")
		}
	})

	cfg := config.Default()
	cfg.Plugins = map[string]config.PluginSpec{}
	cfg.StateDir = stateDir
	cfg.RuntimeDir = runDir
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hostAPI := hostapi.NewServer(nil, nil, nil)
	plugins := pluginhost.NewManager(cfg, hostAPI, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := plugins.Start(ctx); err != nil {
		t.Fatalf("pluginhost.Start: %v", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = plugins.Stop(sctx)
	}()

	repos := []RepoConfig{{RepoID: "curated", IndexURL: "https://plugins.example.test/index.json", PublicKeys: []string{base64.StdEncoding.EncodeToString(pub)}}}
	pm, err := New(Options{
		StateDir: stateDir,
		Repos:    repos,
		Runtime:  integrationRuntime{host: plugins},
		Fetch:    fetch,
	})
	if err != nil {
		t.Fatalf("pluginmgr.New: %v", err)
	}
	if err := pm.Init(ctx); err != nil {
		t.Fatalf("pluginmgr.Init: %v", err)
	}
	defer func() { _ = pm.Close(context.Background()) }()

	op, err := pm.Install(ctx, InstallRequest{RepoID: "curated", PluginID: "dev.example.echo", Version: "1.0.0"})
	if err != nil {
		t.Fatalf("Install start: %v", err)
	}
	final, err := pm.WaitOperation(ctx, op.ID)
	if err != nil || final.State != StateSucceeded {
		t.Fatalf("Install operation = %+v, %v", final, err)
	}
	if provider, ok := plugins.Provider("echo.v1"); !ok || provider != "dev.example.echo" {
		t.Fatalf("Provider(echo.v1) = %q, %v", provider, ok)
	}
	res, err := plugins.Call(ctx, "dev.example.echo", pluginhost.PluginRequest{
		SessionID: "s-1", Capability: "echo.v1", Op: "ping", Params: map[string]any{"message": "hello"},
	})
	if err != nil || res.Error != nil || res.Result["echo"] != "hello" {
		t.Fatalf("external plugin call = %+v, error=%v", res, err)
	}

	disableOp, err := pm.Disable(ctx, DisableRequest{PluginID: "dev.example.echo"})
	if err != nil {
		t.Fatalf("Disable start: %v", err)
	}
	if _, err := pm.WaitOperation(ctx, disableOp.ID); err != nil {
		t.Fatalf("Disable operation: %v", err)
	}
	if _, ok := plugins.Provider("echo.v1"); ok {
		t.Fatal("disabled external plugin still provides echo.v1")
	}

	enableOp, err := pm.Enable(ctx, EnableRequest{PluginID: "dev.example.echo"})
	if err != nil {
		t.Fatalf("Enable start: %v", err)
	}
	if _, err := pm.WaitOperation(ctx, enableOp.ID); err != nil {
		t.Fatalf("Enable operation: %v", err)
	}
	if provider, ok := plugins.Provider("echo.v1"); !ok || provider != "dev.example.echo" {
		t.Fatalf("Provider after enable = %q, %v", provider, ok)
	}
}
