package webtask

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"platform/internal/workspace"
)

func listJobsByID(t *testing.T, svc *Service) map[string]map[string]any {
	t.Helper()
	res := mustRequestOK(t, svc, "list", map[string]any{})
	jobs, ok := res["jobs"].([]map[string]any)
	if !ok {
		t.Fatalf("list jobs = %T, want []map[string]any", res["jobs"])
	}
	out := make(map[string]map[string]any, len(jobs))
	for _, j := range jobs {
		id, _ := j["jobId"].(string)
		out[id] = j
	}
	return out
}

func TestRetryFailedStartsNewJobAndKeepsOld(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
	const (
		payload     = "retried-payload-marker"
		secretToken = "retry-secret-token-marker"
	)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()
	url := srv.URL + "/file.bin?token=" + secretToken

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true, JobsPath: jobsPath,
		JobTTL: time.Hour, CleanupInterval: time.Hour, Logger: logger,
	})

	oldID := downloadJob(t, svc, url, workspace.LegacyWorkspaceID, "nested/retry.bin")
	oldStatus := waitTerminal(t, svc, oldID)
	if oldStatus["state"] != StateFailed || oldStatus["error"] != CodeNotDirect {
		t.Fatalf("initial job status = %v, want failed %s", oldStatus, CodeNotDirect)
	}
	oldList := listJobsByID(t, svc)
	if oldList[oldID]["retryable"] != true {
		t.Fatalf("failed job list entry not retryable: %v", oldList[oldID])
	}
	if _, leaked := oldList[oldID]["url"]; leaked {
		t.Fatalf("list leaked url: %v", oldList[oldID])
	}

	retryRes := mustRequestOK(t, svc, "retry", map[string]any{"jobId": oldID})
	newID, _ := retryRes["jobId"].(string)
	if newID == "" || newID == oldID {
		t.Fatalf("retry result = %v, want a new non-empty jobId", retryRes)
	}
	if len(retryRes) != 1 {
		t.Fatalf("retry result fields = %v, want only jobId", retryRes)
	}
	newStatus := waitTerminal(t, svc, newID)
	if newStatus["state"] != StateSucceeded || newStatus["error"] != "" ||
		newStatus["path"] != "nested/retry.bin" || newStatus["bytes"] != int64(len(payload)) ||
		newStatus["total"] != int64(len(payload)) {
		t.Fatalf("retried job status = %v", newStatus)
	}
	if len(newStatus) != 6 {
		t.Fatalf("status fields = %v, want exactly 6", newStatus)
	}
	data, err := os.ReadFile(filepath.Join(root, "nested", "retry.bin"))
	if err != nil {
		t.Fatalf("read retried target: %v", err)
	}
	if string(data) != payload {
		t.Fatalf("retried target content = %q", data)
	}

	// The old job remains as a failed record with the same path; the new job
	// reuses that path and is no longer retryable once it succeeded.
	oldAfter := statusOf(t, svc, oldID)
	if oldAfter["state"] != StateFailed || oldAfter["error"] != CodeNotDirect || oldAfter["path"] != "nested/retry.bin" {
		t.Fatalf("old job after retry = %v", oldAfter)
	}
	all := listJobsByID(t, svc)
	if len(all) != 2 {
		t.Fatalf("jobs after retry = %d, want 2 (old + new): %v", len(all), all)
	}
	if all[oldID]["retryable"] != true || all[oldID]["state"] != StateFailed ||
		all[newID]["retryable"] != false || all[newID]["state"] != StateSucceeded {
		t.Fatalf("list after retry old=%v new=%v", all[oldID], all[newID])
	}
	rawList, _ := json.Marshal(all)
	if strings.Contains(string(rawList), srv.URL) || strings.Contains(string(rawList), secretToken) {
		t.Fatalf("list leaked URL: %s", rawList)
	}

	// The new job's metadata is persisted, the old one is preserved, and the
	// jobs file never contains the URL or body.
	file := readJobsFile(t, jobsPath)
	if oldPersisted := findPersisted(t, file, oldID); oldPersisted.State != StateFailed || oldPersisted.Error != CodeNotDirect {
		t.Fatalf("persisted old job = %+v", oldPersisted)
	}
	newPersisted := findPersisted(t, file, newID)
	if newPersisted.State != StateSucceeded || newPersisted.Path != "nested/retry.bin" ||
		newPersisted.Bytes != int64(len(payload)) || newPersisted.FinishedAtMs <= 0 {
		t.Fatalf("persisted retried job = %+v", newPersisted)
	}
	assertPersistedShape(t, jobsPath)
	rawFile, _ := os.ReadFile(jobsPath)
	for _, forbidden := range []string{srv.URL, secretToken, payload} {
		if strings.Contains(string(rawFile), forbidden) {
			t.Fatalf("jobs file leaked %q: %s", forbidden, rawFile)
		}
	}

	// Shut down to quiesce the job goroutines before inspecting the log buffer.
	if err := svc.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	logText := logBuf.String()
	for _, forbidden := range []string{srv.URL, secretToken, payload} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("logs leaked %q: %s", forbidden, logText)
		}
	}
}

func TestRetryParamsNotFoundAndNonRetryableStates(t *testing.T) {
	root := t.TempDir()
	var slowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("ok-body"))
		case "/slow":
			if slowHits.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				flusher := w.(http.Flusher)
				chunk := bytes.Repeat([]byte("x"), 1024)
				for {
					select {
					case <-r.Context().Done():
						return
					default:
					}
					if _, err := w.Write(chunk); err != nil {
						return
					}
					flusher.Flush()
					time.Sleep(2 * time.Millisecond)
				}
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("slow-retried-body"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobTTL: time.Hour, CleanupInterval: time.Hour,
	})

	// Strict params: nil, missing, empty, non-string and unknown fields.
	for _, params := range []map[string]any{
		nil,
		{},
		{"jobId": ""},
		{"jobId": 7},
		{"jobId": "job-1", "extra": true},
	} {
		_, err := request(t, svc, "retry", params)
		requireErrorCode(t, err, CodeInvalidRequest)
	}
	_, err := request(t, svc, "retry", map[string]any{"jobId": "missing-job"})
	requireErrorCode(t, err, CodeNotFound)

	// Succeeded jobs are never retryable.
	okID := downloadJob(t, svc, srv.URL+"/ok", workspace.LegacyWorkspaceID, "ok.bin")
	if st := waitTerminal(t, svc, okID); st["state"] != StateSucceeded {
		t.Fatalf("ok job status = %v", st)
	}
	_, err = request(t, svc, "retry", map[string]any{"jobId": okID})
	requireErrorCode(t, err, CodeNotRetryable)
	if jobs := listJobsByID(t, svc); jobs[okID]["retryable"] != false {
		t.Fatalf("succeeded job retryable = %v", jobs[okID]["retryable"])
	}

	// Running jobs are not retryable; the running record stays untouched.
	slowID := downloadJob(t, svc, srv.URL+"/slow", workspace.LegacyWorkspaceID, "slow.bin")
	waitForBytes(t, svc, slowID)
	_, err = request(t, svc, "retry", map[string]any{"jobId": slowID})
	requireErrorCode(t, err, CodeNotRetryable)
	if st := statusOf(t, svc, slowID); st["state"] != StateRunning {
		t.Fatalf("running job changed after rejected retry: %v", st)
	}
	if jobs := listJobsByID(t, svc); jobs[slowID]["retryable"] != false {
		t.Fatalf("running job retryable = %v", jobs[slowID]["retryable"])
	}

	// Canceled jobs are retryable; the retry reuses the URL/path with a new id.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cancelRes, err := svc.Handle(ctx, "cancel", map[string]any{"jobId": slowID})
	if err != nil || cancelRes["state"] != StateCanceled {
		t.Fatalf("cancel = %v, %v", cancelRes, err)
	}
	if jobs := listJobsByID(t, svc); jobs[slowID]["retryable"] != true {
		t.Fatalf("canceled job retryable = %v", jobs[slowID]["retryable"])
	}
	retryRes := mustRequestOK(t, svc, "retry", map[string]any{"jobId": slowID})
	retryID, _ := retryRes["jobId"].(string)
	if retryID == "" || retryID == slowID {
		t.Fatalf("canceled retry result = %v", retryRes)
	}
	if st := waitTerminal(t, svc, retryID); st["state"] != StateSucceeded || st["path"] != "slow.bin" {
		t.Fatalf("canceled retry status = %v", st)
	}
	data, err := os.ReadFile(filepath.Join(root, "slow.bin"))
	if err != nil || string(data) != "slow-retried-body" {
		t.Fatalf("canceled retry target = %q, %v", data, err)
	}
	if st := statusOf(t, svc, slowID); st["state"] != StateCanceled {
		t.Fatalf("canceled job changed after retry: %v", st)
	}
}

func TestRetryTargetExistsPreservesOldJob(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	id := downloadJob(t, svc, srv.URL+"/file.bin", workspace.LegacyWorkspaceID, "existing.bin")
	if st := waitTerminal(t, svc, id); st["state"] != StateFailed {
		t.Fatalf("failed job status = %v", st)
	}
	if err := os.WriteFile(filepath.Join(root, "existing.bin"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := request(t, svc, "retry", map[string]any{"jobId": id})
	requireErrorCode(t, err, CodeExists)
	if jobs := listJobsByID(t, svc); len(jobs) != 1 || jobs[id]["state"] != StateFailed || jobs[id]["retryable"] != true {
		t.Fatalf("jobs after target-exists retry = %v", jobs)
	}
	data, err := os.ReadFile(filepath.Join(root, "existing.bin"))
	if err != nil || string(data) != "keep" {
		t.Fatalf("existing target content = %q, %v", data, err)
	}
}

func TestRetryNotAvailableAfterRestart(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
	const secretToken = "restart-secret-token-marker"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	svc1 := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true, JobsPath: jobsPath,
		JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	jobID := downloadJob(t, svc1, srv.URL+"/file.bin?token="+secretToken, workspace.LegacyWorkspaceID, "restart.bin")
	if st := waitTerminal(t, svc1, jobID); st["state"] != StateFailed || st["error"] != CodeNotDirect {
		t.Fatalf("first-run status = %v", st)
	}
	if jobs := listJobsByID(t, svc1); jobs[jobID]["retryable"] != true {
		t.Fatalf("first-run retryable = %v", jobs[jobID]["retryable"])
	}
	if err := svc1.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown svc1: %v", err)
	}
	rawFile, _ := os.ReadFile(jobsPath)
	for _, forbidden := range []string{srv.URL, secretToken} {
		if strings.Contains(string(rawFile), forbidden) {
			t.Fatalf("jobs file leaked %q: %s", forbidden, rawFile)
		}
	}

	// A fresh process has the failed record but not the URL/workspace memory,
	// so retryable=false and retry must not start another download.
	svc2 := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true, JobsPath: jobsPath,
		JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	if st := statusOf(t, svc2, jobID); st["state"] != StateFailed || st["error"] != CodeNotDirect {
		t.Fatalf("restart status = %v", st)
	}
	restarted := listJobsByID(t, svc2)
	if restarted[jobID]["retryable"] != false {
		t.Fatalf("restart retryable = %v, want false", restarted[jobID]["retryable"])
	}
	beforeHits := hits.Load()
	_, err := request(t, svc2, "retry", map[string]any{"jobId": jobID})
	requireErrorCode(t, err, CodeNotRetryable)
	if after := listJobsByID(t, svc2); len(after) != 1 || after[jobID]["state"] != StateFailed {
		t.Fatalf("restart retry created or changed jobs: %v", after)
	}
	if got := hits.Load(); got != beforeHits {
		t.Fatalf("restart retry issued %d HTTP requests", got-beforeHits)
	}
}
