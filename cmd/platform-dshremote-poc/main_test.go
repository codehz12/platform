package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testCreds(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".credentials.yaml")
	content := "version: 1\nrecords:\n  client-connection/browser-session:\n    kind: grant\n    payload:\n      version: 1\n      secret: AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	return path
}

func testListServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session/list" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		raw := `{"type":"server-response","rpcId":"1","result":{"ok":true,"value":{"items":[{"sessionId":"s2","updatedAt":200,"running":true,"blank":false,"agentAvailable":true,"projections":{"values":{"title":"two"}}},{"sessionId":"s1","updatedAt":100,"running":false,"blank":true,"agentAvailable":false,"projections":{"values":{}}}]}}}`
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(raw))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunListFromConfigAndFlags(t *testing.T) {
	srv := testListServer(t)
	cred := testCreds(t)
	cfgPath := filepath.Join(t.TempDir(), "platform.toml")
	cfg := "pwa.origin = \"https://node.example\"\n[dsh]\nattach = " + `"` + srv.URL + `"` + "\nsecret_file = " + `"` + cred + `"` + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	for _, args := range [][]string{
		{"--config", cfgPath, "list", "--limit", "1"},
		{"--attach", srv.URL, "--secret-file", cred, "list", "--limit", "1"},
	} {
		var out, errOut bytes.Buffer
		code := run(context.Background(), args, os.Getenv, &out, &errOut)
		if code != 0 {
			t.Fatalf("run(%v) = %d, stderr=%s", args, code, errOut.String())
		}
		var parsed struct {
			Total    int `json:"total"`
			Sessions []struct {
				SessionID string `json:"sessionId"`
			} `json:"sessions"`
		}
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("stdout is not JSON: %v: %s", err, out.String())
		}
		if parsed.Total != 2 || len(parsed.Sessions) != 1 || parsed.Sessions[0].SessionID != "s2" {
			t.Fatalf("stdout result = %+v", parsed)
		}
		if strings.Contains(out.String(), "secret") || strings.Contains(out.String(), "dsh-auth-") {
			t.Fatalf("stdout leaked credential material: %s", out.String())
		}
		if errOut.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", errOut.String())
		}
	}
}

func TestParseFollowArgsAllowsFlagsAfterPositional(t *testing.T) {
	for _, tc := range []struct {
		args []string
		id   string
		max  int
		bad  bool
	}{
		{[]string{"session-1", "--max-messages", "2"}, "session-1", 2, false},
		{[]string{"--max-messages=3", "session-1"}, "session-1", 3, false},
		{[]string{"session-1"}, "session-1", 20, false},
		{[]string{"session-1", "session-2"}, "", 0, true},
		{[]string{"--max-messages"}, "", 0, true},
		{[]string{"--max-messages", "x", "session-1"}, "", 0, true},
		{[]string{"--nope", "session-1"}, "", 0, true},
	} {
		id, max, err := parseFollowArgs(tc.args)
		if tc.bad {
			if err == nil {
				t.Errorf("parseFollowArgs(%v) succeeded", tc.args)
			}
			continue
		}
		if err != nil || id != tc.id || max != tc.max {
			t.Errorf("parseFollowArgs(%v) = %q,%d,%v; want %q,%d", tc.args, id, max, err, tc.id, tc.max)
		}
	}
}

func TestRunUsageAndErrorsDoNotLeakSecrets(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"list"}, os.Getenv, &out, &errOut)
	if code == 0 {
		t.Fatal("list without attach/secret succeeded")
	}
	if strings.Contains(errOut.String(), "dsh-auth-") {
		t.Fatalf("stderr leaked cookie: %s", errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run(context.Background(), []string{"--attach", "http://127.0.0.1:1", "--secret-file", testCreds(t), "list", "--limit", "0"}, os.Getenv, &out, &errOut)
	if code != 2 || !strings.Contains(errOut.String(), "between 1 and") {
		t.Fatalf("invalid limit: code=%d stderr=%s", code, errOut.String())
	}
}
