package main

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"platform/internal/dsh"
)

func writeTestCredential(t *testing.T) string {
	t.Helper()
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i + 1)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".credentials.yaml")
	body := "records:\n  client-connection/browser-session:\n    kind: grant\n    payload:\n      version: 1\n      secret: " + base64.RawURLEncoding.EncodeToString(secret) + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStartAdapterRetriesAttachUntilDSHIsReachable(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Fail the first health attempt; subsequent manifest/root probes succeed.
		if requests.Add(1) <= 1 {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	oldInterval := attachRetryInterval
	attachRetryInterval = 5 * time.Millisecond
	t.Cleanup(func() { attachRetryInterval = oldInterval })

	plugin, err := newPlugin(dsh.Options{
		Attach:     srv.URL,
		SecretFile: writeTestCredential(t),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	adapter, err := plugin.startAdapter(ctx)
	if err != nil {
		t.Fatalf("startAdapter: %v", err)
	}
	defer func() { _ = adapter.Stop(context.Background()) }()
	if !adapter.Ready() {
		t.Fatal("adapter is not ready after retry")
	}
	if requests.Load() < 2 {
		t.Fatalf("expected at least two health requests, got %d", requests.Load())
	}
}

func TestStartAdapterAttachDoesNotRetryAfterStop(t *testing.T) {
	plugin, err := newPlugin(dsh.Options{
		Attach:     "http://127.0.0.1:1",
		SecretFile: writeTestCredential(t),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	plugin.stopping.Store(true)
	if _, err := plugin.startAdapter(context.Background()); err == nil {
		t.Fatal("expected start failure when stopping")
	}
}
