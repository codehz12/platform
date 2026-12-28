package webtask

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"platform/internal/workspace"
)

func TestListReturnsRetainedJobsSortedWithFields(t *testing.T) {
	svc := newTestService(t, Options{JobTTL: time.Hour, CleanupInterval: time.Hour})
	now := time.Now()
	oldCreated := now.Add(-3 * time.Hour)
	midCreated := now.Add(-90 * time.Minute)
	newCreated := now.Add(-1 * time.Hour)
	oldFinished := now.Add(-30 * time.Minute)
	midFinished := now.Add(-40 * time.Minute)

	svc.mu.Lock()
	svc.jobs = map[string]*job{
		"job-old": {
			id: "job-old", path: "dir/old.bin", state: StateSucceeded,
			url: "https://example.test/old", workspaceID: "ws-legacy",
			bytes: 10, total: 10, createdAt: oldCreated, finishedAt: oldFinished,
		},
		"job-new": {
			id: "job-new", path: "dir/new.bin", state: StateRunning,
			url: "https://example.test/new", workspaceID: "ws-legacy",
			bytes: 3, total: 100, createdAt: newCreated,
		},
		"job-mid": {
			id: "job-mid", path: "dir/mid.bin", state: StateFailed,
			url: "https://example.test/mid", workspaceID: "ws-legacy",
			bytes: 5, total: 9, errCode: CodeNetwork, createdAt: midCreated, finishedAt: midFinished,
		},
		"job-expired": {
			id: "job-expired", path: "dir/expired.bin", state: StateSucceeded,
			bytes: 1, total: 1, createdAt: now.Add(-3 * time.Hour), finishedAt: now.Add(-2 * time.Hour),
		},
	}
	svc.mu.Unlock()

	for _, params := range []map[string]any{nil, {}} {
		res := mustRequestOK(t, svc, "list", params)
		jobs, ok := res["jobs"].([]map[string]any)
		if !ok {
			t.Fatalf("jobs = %T, want []map[string]any", res["jobs"])
		}
		if len(jobs) != 3 {
			t.Fatalf("jobs = %d, want 3 retained (running + TTL): %v", len(jobs), jobs)
		}
		wantOrder := []string{"job-new", "job-mid", "job-old"}
		for i, wantID := range wantOrder {
			if jobs[i]["jobId"] != wantID {
				t.Fatalf("jobs order = %v, want %v", jobs, wantOrder)
			}
		}
		for _, j := range jobs {
			if len(j) != 9 {
				t.Fatalf("job fields = %v, want exactly 9", j)
			}
			for _, key := range []string{"jobId", "state", "bytes", "total", "path", "error", "createdAtMs", "finishedAtMs", "retryable"} {
				if _, ok := j[key]; !ok {
					t.Fatalf("job missing %q: %v", key, j)
				}
			}
			for _, secretKey := range []string{"url", "content", "cookie", "authorization"} {
				if _, ok := j[secretKey]; ok {
					t.Fatalf("job leaked %q: %v", secretKey, j)
				}
			}
		}
		if jobs[0]["state"] != StateRunning || jobs[0]["bytes"] != int64(3) || jobs[0]["total"] != int64(100) ||
			jobs[0]["path"] != "dir/new.bin" || jobs[0]["error"] != "" ||
			jobs[0]["createdAtMs"] != newCreated.UnixMilli() || jobs[0]["finishedAtMs"] != int64(0) ||
			jobs[0]["retryable"] != false {
			t.Fatalf("active job = %v", jobs[0])
		}
		if jobs[1]["state"] != StateFailed || jobs[1]["error"] != CodeNetwork ||
			jobs[1]["createdAtMs"] != midCreated.UnixMilli() || jobs[1]["finishedAtMs"] != midFinished.UnixMilli() ||
			jobs[1]["retryable"] != true {
			t.Fatalf("failed job = %v", jobs[1])
		}
		if jobs[2]["state"] != StateSucceeded || jobs[2]["createdAtMs"] != oldCreated.UnixMilli() ||
			jobs[2]["finishedAtMs"] != oldFinished.UnixMilli() || jobs[2]["retryable"] != false {
			t.Fatalf("finished job = %v", jobs[2])
		}
	}

	// Any parameter makes list invalid; valid list calls must not have pruned or
	// mutated anything else.
	for _, params := range []map[string]any{
		{"extra": true},
		{"url": "http://example.com/a"},
		{"jobId": "job-new"},
	} {
		_, err := request(t, svc, "list", params)
		requireErrorCode(t, err, CodeInvalidRequest)
	}
}

func TestListOmitsURLAndContent(t *testing.T) {
	root := t.TempDir()
	const payload = "secret-body-marker"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	svc := newTestService(t, Options{Workspaces: testRegistry(t, root), AllowPrivate: true})
	jobID := downloadJob(t, svc, srv.URL+"/secret.bin", workspace.LegacyWorkspaceID, "out/secret.bin")
	final := waitTerminal(t, svc, jobID)
	if final["state"] != StateSucceeded || final["error"] != "" {
		t.Fatalf("final status = %v", final)
	}

	res := mustRequestOK(t, svc, "list", map[string]any{})
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), srv.URL) || strings.Contains(string(raw), payload) {
		t.Fatalf("list leaked URL or content: %s", raw)
	}
	jobs, ok := res["jobs"].([]map[string]any)
	if !ok || len(jobs) != 1 {
		t.Fatalf("jobs = %v, want one job", res["jobs"])
	}
	j := jobs[0]
	if j["jobId"] != jobID || j["state"] != StateSucceeded || j["path"] != "out/secret.bin" ||
		j["error"] != "" || j["bytes"] != int64(len(payload)) || j["total"] != int64(len(payload)) ||
		j["retryable"] != false {
		t.Fatalf("job = %v", j)
	}
	if createdAtMs, ok := j["createdAtMs"].(int64); !ok || createdAtMs <= 0 {
		t.Fatalf("createdAtMs = %v", j["createdAtMs"])
	}
	if finishedAtMs, ok := j["finishedAtMs"].(int64); !ok || finishedAtMs <= 0 {
		t.Fatalf("finishedAtMs = %v", j["finishedAtMs"])
	}
}
