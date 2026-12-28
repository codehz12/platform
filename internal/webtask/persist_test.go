package webtask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"platform/internal/workspace"
)

func readJobsFile(t *testing.T, path string) jobsFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read jobs file: %v", err)
	}
	var file jobsFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("decode jobs file: %v", err)
	}
	if file.Version != jobsFileVersion {
		t.Fatalf("jobs file version = %d, want %d", file.Version, jobsFileVersion)
	}
	return file
}

func writeJobsFile(t *testing.T, path string, file jobsFile) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func findPersisted(t *testing.T, file jobsFile, jobID string) persistedJob {
	t.Helper()
	for _, p := range file.Jobs {
		if p.JobID == jobID {
			return p
		}
	}
	t.Fatalf("persisted job %q not found in %+v", jobID, file.Jobs)
	return persistedJob{}
}

func assertPersistedShape(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("jobs file is not a JSON object: %v", err)
	}
	if len(top) != 2 || top["version"] == nil || top["jobs"] == nil {
		t.Fatalf("jobs file top-level fields = %v, want only version/jobs", top)
	}
	var jobs []map[string]json.RawMessage
	if err := json.Unmarshal(top["jobs"], &jobs); err != nil {
		t.Fatalf("jobs is not an array: %v", err)
	}
	allowed := map[string]bool{
		"jobId": true, "path": true, "state": true, "bytes": true,
		"total": true, "error": true, "createdAtMs": true, "finishedAtMs": true,
	}
	for i, j := range jobs {
		if len(j) != len(allowed) {
			t.Fatalf("job %d fields = %v, want exactly the metadata fields", i, j)
		}
		for key := range j {
			if !allowed[key] {
				t.Fatalf("job %d has unexpected persisted field %q", i, key)
			}
		}
	}
}

func TestPersistenceCreateTerminalAndNoURL(t *testing.T) {
	root := t.TempDir()
	base := t.TempDir()
	jobsPath := filepath.Join(base, "webtask", "jobs.json")
	body := []byte("secret-body-marker")
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body[:1])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-releaseCh:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(body[1:])
	}))
	defer srv.Close()
	defer release()

	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	jobID := downloadJob(t, svc, srv.URL+"/secret.bin", workspace.LegacyWorkspaceID, "nested/out.bin")

	// Creation is persisted synchronously before download returns.
	file := readJobsFile(t, jobsPath)
	if len(file.Jobs) != 1 {
		t.Fatalf("persisted jobs after create = %+v, want 1", file.Jobs)
	}
	created := file.Jobs[0]
	if created.JobID != jobID || created.Path != "nested/out.bin" || created.State != StateQueued ||
		created.Bytes != 0 || created.Total != 0 || created.Error != "" ||
		created.CreatedAtMs <= 0 || created.FinishedAtMs != 0 {
		t.Fatalf("persisted queued job = %+v", created)
	}
	assertPersistedShape(t, jobsPath)
	if got := statMode(t, filepath.Dir(jobsPath)); got != 0o700 {
		t.Fatalf("jobs dir mode = %o, want 700", got)
	}
	if got := statMode(t, jobsPath); got != 0o600 {
		t.Fatalf("jobs file mode = %o, want 600", got)
	}
	raw, _ := os.ReadFile(jobsPath)
	for _, forbidden := range []string{srv.URL, "secret-body-marker", "Cookie", "Authorization"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("jobs file leaked %q: %s", forbidden, raw)
		}
	}

	release()
	status := waitTerminal(t, svc, jobID)
	if status["state"] != StateSucceeded || status["error"] != "" ||
		status["bytes"] != int64(len(body)) || status["total"] != int64(len(body)) {
		t.Fatalf("terminal status = %+v", status)
	}
	// waitTerminal observes the terminal state only after the terminal record
	// was persisted, so an immediate read must already show succeeded.
	file = readJobsFile(t, jobsPath)
	terminal := findPersisted(t, file, jobID)
	if terminal.State != StateSucceeded || terminal.Error != "" ||
		terminal.Bytes != int64(len(body)) || terminal.Total != int64(len(body)) ||
		terminal.CreatedAtMs != created.CreatedAtMs || terminal.FinishedAtMs <= 0 {
		t.Fatalf("persisted terminal job = %+v", terminal)
	}
	assertPersistedShape(t, jobsPath)
	raw, _ = os.ReadFile(jobsPath)
	if strings.Contains(string(raw), srv.URL) || strings.Contains(string(raw), string(body)) {
		t.Fatalf("terminal jobs file leaked URL/content: %s", raw)
	}

	// list retains its Wave 11 fields plus retryable (false for succeeded) and
	// matches persisted values; status keeps its original six fields.
	res := mustRequestOK(t, svc, "list", map[string]any{})
	jobs, ok := res["jobs"].([]map[string]any)
	if !ok || len(jobs) != 1 {
		t.Fatalf("list = %v, want one job", res["jobs"])
	}
	entry := jobs[0]
	if len(entry) != 9 || entry["jobId"] != jobID || entry["state"] != StateSucceeded ||
		entry["path"] != "nested/out.bin" || entry["bytes"] != int64(len(body)) ||
		entry["total"] != int64(len(body)) || entry["error"] != "" ||
		entry["createdAtMs"] != terminal.CreatedAtMs || entry["finishedAtMs"] != terminal.FinishedAtMs ||
		entry["retryable"] != false {
		t.Fatalf("list entry = %v", entry)
	}
	if len(status) != 6 {
		t.Fatalf("terminal status fields = %v, want exactly 6", status)
	}
	if temps := tempFiles(t, filepath.Join(root, "nested")); len(temps) != 0 {
		t.Fatalf("temp files after success = %v", temps)
	}
}

func TestPersistenceCancel(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		chunk := bytes.Repeat([]byte("x"), 4096)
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
	}))
	defer srv.Close()
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	jobID := downloadJob(t, svc, srv.URL+"/stream.bin", workspace.LegacyWorkspaceID, "cancel/out.bin")
	waitForBytes(t, svc, jobID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := svc.Handle(ctx, "cancel", map[string]any{"jobId": jobID})
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if res["state"] != StateCanceled {
		t.Fatalf("cancel result = %v", res)
	}
	persisted := findPersisted(t, readJobsFile(t, jobsPath), jobID)
	if persisted.State != StateCanceled || persisted.Error != "" ||
		persisted.FinishedAtMs <= 0 || persisted.Bytes <= 0 {
		t.Fatalf("persisted canceled job = %+v", persisted)
	}
	status := statusOf(t, svc, jobID)
	if status["state"] != StateCanceled || status["error"] != "" {
		t.Fatalf("status after cancel = %+v", status)
	}
	if _, err := os.Stat(filepath.Join(root, "cancel", "out.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists after cancel: %v", err)
	}
	if temps := tempFiles(t, filepath.Join(root, "cancel")); len(temps) != 0 {
		t.Fatalf("temp files after cancel = %v", temps)
	}
}

func TestPersistenceRestartMarksInterruptedAndCleansTemp(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "state", "webtask", "jobs.json")
	now := time.Now().UnixMilli()

	// Seed a real temporary file for each active job. They must be removed at
	// load even though the target files do not exist.
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTemp := filepath.Join(root, "nested", reservedTempPrefix+"wt-run"+downloadTempSuffix)
	queueTemp := filepath.Join(root, reservedTempPrefix+"wt-queue"+downloadTempSuffix)
	for _, p := range []string{runTemp, queueTemp} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// An unrelated temp file must survive cleanup.
	unrelated := filepath.Join(root, reservedTempPrefix+"wt-other"+downloadTempSuffix)
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeJobsFile(t, jobsPath, jobsFile{Version: jobsFileVersion, Jobs: []persistedJob{
		{JobID: "wt-run", Path: "nested/out.bin", State: StateRunning, Bytes: 5, Total: 10, CreatedAtMs: now - 1000},
		{JobID: "wt-queue", Path: "queued.bin", State: StateQueued, CreatedAtMs: now - 500},
		{JobID: "wt-done", Path: "done.bin", State: StateSucceeded, Bytes: 3, Total: 3, CreatedAtMs: now - 3000, FinishedAtMs: now - 2500},
		{JobID: "wt-failed", Path: "failed.bin", State: StateFailed, Bytes: 1, Total: 2, Error: CodeNetwork, CreatedAtMs: now - 4000, FinishedAtMs: now - 3500},
	}})

	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})

	if _, err := os.Stat(runTemp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted running temp file still exists: %v", err)
	}
	if _, err := os.Stat(queueTemp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted queued temp file still exists: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated temp file was removed: %v", err)
	}

	runStatus := statusOf(t, svc, "wt-run")
	if runStatus["state"] != StateFailed || runStatus["error"] != CodeInterrupted ||
		runStatus["bytes"] != int64(5) || runStatus["total"] != int64(10) ||
		runStatus["path"] != "nested/out.bin" {
		t.Fatalf("interrupted running status = %+v", runStatus)
	}
	queueStatus := statusOf(t, svc, "wt-queue")
	if queueStatus["state"] != StateFailed || queueStatus["error"] != CodeInterrupted {
		t.Fatalf("interrupted queued status = %+v", queueStatus)
	}
	doneStatus := statusOf(t, svc, "wt-done")
	if doneStatus["state"] != StateSucceeded || doneStatus["error"] != "" ||
		doneStatus["bytes"] != int64(3) || doneStatus["total"] != int64(3) {
		t.Fatalf("finished status = %+v", doneStatus)
	}
	failedStatus := statusOf(t, svc, "wt-failed")
	if failedStatus["state"] != StateFailed || failedStatus["error"] != CodeNetwork {
		t.Fatalf("failed status = %+v", failedStatus)
	}

	listRes := mustRequestOK(t, svc, "list", map[string]any{})
	jobs := listRes["jobs"].([]map[string]any)
	if len(jobs) != 4 {
		t.Fatalf("list after restart = %d jobs, want 4", len(jobs))
	}
	wantOrder := []string{"wt-queue", "wt-run", "wt-done", "wt-failed"}
	for i, wantID := range wantOrder {
		if jobs[i]["jobId"] != wantID {
			t.Fatalf("restart list order = %v, want %v", jobs, wantOrder)
		}
	}
	if jobs[0]["state"] != StateFailed || jobs[0]["error"] != CodeInterrupted || jobs[0]["finishedAtMs"].(int64) <= 0 {
		t.Fatalf("interrupted queued list entry = %v", jobs[0])
	}
	if jobs[1]["state"] != StateFailed || jobs[1]["error"] != CodeInterrupted ||
		jobs[1]["finishedAtMs"].(int64) < now || jobs[1]["createdAtMs"] != now-1000 {
		t.Fatalf("interrupted running list entry = %v", jobs[1])
	}
	if jobs[2]["state"] != StateSucceeded || jobs[2]["finishedAtMs"] != now-2500 || jobs[2]["createdAtMs"] != now-3000 {
		t.Fatalf("finished list entry = %v", jobs[2])
	}
	if jobs[3]["state"] != StateFailed || jobs[3]["error"] != CodeNetwork || jobs[3]["finishedAtMs"] != now-3500 {
		t.Fatalf("failed list entry = %v", jobs[3])
	}
	// Job URLs/workspaces are never persisted, so every restart-loaded entry
	// (including interrupted failures) is non-retryable.
	for i, j := range jobs {
		if j["retryable"] != false {
			t.Fatalf("restart list entry %d retryable = %v, want false: %v", i, j["retryable"], j)
		}
	}
	// Retrying any restart-loaded job must not create a new job nor auto-retry.
	for _, id := range []string{"wt-run", "wt-queue", "wt-failed", "wt-done"} {
		_, err := request(t, svc, "retry", map[string]any{"jobId": id})
		requireErrorCode(t, err, CodeNotRetryable)
	}
	if after := mustRequestOK(t, svc, "list", map[string]any{})["jobs"].([]map[string]any); len(after) != 4 {
		t.Fatalf("restart retry attempts changed jobs: %v", after)
	}

	file := readJobsFile(t, jobsPath)
	persistedRun := findPersisted(t, file, "wt-run")
	if persistedRun.State != StateFailed || persistedRun.Error != CodeInterrupted ||
		persistedRun.FinishedAtMs <= 0 || persistedRun.Bytes != 5 || persistedRun.Total != 10 {
		t.Fatalf("persisted interrupted running job = %+v", persistedRun)
	}
	persistedQueue := findPersisted(t, file, "wt-queue")
	if persistedQueue.State != StateFailed || persistedQueue.Error != CodeInterrupted || persistedQueue.FinishedAtMs <= 0 {
		t.Fatalf("persisted interrupted queued job = %+v", persistedQueue)
	}
	persistedDone := findPersisted(t, file, "wt-done")
	if persistedDone.State != StateSucceeded || persistedDone.FinishedAtMs != now-2500 || persistedDone.Error != "" {
		t.Fatalf("persisted finished job = %+v", persistedDone)
	}
	for _, p := range file.Jobs {
		if p.State == StateQueued || p.State == StateRunning {
			t.Fatalf("restart left an active persisted job: %+v", p)
		}
	}
	if CodeInterrupted != "webtask.interrupted" {
		t.Fatalf("CodeInterrupted = %q", CodeInterrupted)
	}
	if err := NewError(CodeInterrupted, "interrupted", false); err.Retryable {
		t.Fatal("webtask.interrupted must not be retryable")
	}
}

func TestPersistenceFinishedSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
	body := []byte("finished-body")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	svc1 := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	jobID := downloadJob(t, svc1, srv.URL+"/done.bin", workspace.LegacyWorkspaceID, "done.bin")
	if status := waitTerminal(t, svc1, jobID); status["state"] != StateSucceeded {
		t.Fatalf("first run status = %+v", status)
	}
	firstList := mustRequestOK(t, svc1, "list", map[string]any{})["jobs"].([]map[string]any)
	if len(firstList) != 1 {
		t.Fatalf("first list = %v", firstList)
	}
	createdAt := firstList[0]["createdAtMs"].(int64)
	finishedAt := firstList[0]["finishedAtMs"].(int64)
	if err := svc1.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown svc1: %v", err)
	}
	if got := findPersisted(t, readJobsFile(t, jobsPath), jobID); got.State != StateSucceeded || got.FinishedAtMs != finishedAt {
		t.Fatalf("persisted after shutdown = %+v", got)
	}

	// A fresh service over the same jobs file preserves the finished job.
	svc2 := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	status := statusOf(t, svc2, jobID)
	if status["state"] != StateSucceeded || status["bytes"] != int64(len(body)) ||
		status["total"] != int64(len(body)) || status["path"] != "done.bin" || status["error"] != "" {
		t.Fatalf("status after restart = %+v", status)
	}
	secondList := mustRequestOK(t, svc2, "list", map[string]any{})["jobs"].([]map[string]any)
	if len(secondList) != 1 || secondList[0]["jobId"] != jobID ||
		secondList[0]["createdAtMs"] != createdAt || secondList[0]["finishedAtMs"] != finishedAt {
		t.Fatalf("list after restart = %v", secondList)
	}
	assertPersistedShape(t, jobsPath)
}

func TestPersistenceShutdownPersistsCanceledJobs(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			if _, err := w.Write(bytes.Repeat([]byte("x"), 4096)); err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(2 * time.Millisecond)
		}
	}))
	defer srv.Close()
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	jobID := downloadJob(t, svc, srv.URL+"/stream.bin", workspace.LegacyWorkspaceID, "shutdown/out.bin")
	waitForBytes(t, svc, jobID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	// Shutdown waits for active jobs, removes their temporary files, and
	// persists the canceled terminal state before returning.
	persisted := findPersisted(t, readJobsFile(t, jobsPath), jobID)
	if persisted.State != StateCanceled || persisted.Error != "" || persisted.FinishedAtMs <= 0 {
		t.Fatalf("persisted job after Shutdown = %+v", persisted)
	}
	if _, err := os.Stat(filepath.Join(root, "shutdown", "out.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists after Shutdown: %v", err)
	}
	if temps := tempFiles(t, filepath.Join(root, "shutdown")); len(temps) != 0 {
		t.Fatalf("temp files after Shutdown = %v", temps)
	}
	if _, err := request(t, svc, "status", map[string]any{"jobId": jobID}); err == nil {
		t.Fatal("status succeeded after Shutdown")
	}
}

func TestPersistenceTTLPrunePersisted(t *testing.T) {
	root := t.TempDir()
	jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("ttl"))
	}))
	defer srv.Close()
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		JobsPath: jobsPath, JobTTL: 60 * time.Millisecond, CleanupInterval: time.Hour,
	})
	jobID := downloadJob(t, svc, srv.URL+"/ttl.bin", workspace.LegacyWorkspaceID, "ttl.bin")
	if status := waitTerminal(t, svc, jobID); status["state"] != StateSucceeded {
		t.Fatalf("status = %+v", status)
	}
	if len(readJobsFile(t, jobsPath).Jobs) != 1 {
		t.Fatal("terminal job was not persisted")
	}
	time.Sleep(150 * time.Millisecond)
	// list prunes the expired terminal job lazily and persists the removal.
	res := mustRequestOK(t, svc, "list", map[string]any{})
	if jobs := res["jobs"].([]map[string]any); len(jobs) != 0 {
		t.Fatalf("list after TTL = %v, want empty", jobs)
	}
	if file := readJobsFile(t, jobsPath); len(file.Jobs) != 0 {
		t.Fatalf("persisted jobs after TTL prune = %+v, want empty", file.Jobs)
	}
	_, err := request(t, svc, "status", map[string]any{"jobId": jobID})
	requireErrorCode(t, err, CodeNotFound)
}

func TestPersistenceMissingOrEmptyFileIsEmpty(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"missing", "empty"} {
		t.Run(name, func(t *testing.T) {
			jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
			if name == "empty" {
				if err := os.MkdirAll(filepath.Dir(jobsPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(jobsPath, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			svc := newTestService(t, Options{
				Workspaces: testRegistry(t, root), AllowPrivate: true,
				JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
			})
			if jobs := mustRequestOK(t, svc, "list", map[string]any{})["jobs"].([]map[string]any); len(jobs) != 0 {
				t.Fatalf("list = %v, want empty", jobs)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := svc.Shutdown(ctx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			file := readJobsFile(t, jobsPath)
			if len(file.Jobs) != 0 {
				t.Fatalf("persisted jobs = %+v, want empty", file.Jobs)
			}
		})
	}
}

func TestPersistenceCorruptFileFailsNew(t *testing.T) {
	root := t.TempDir()
	goodJob := `{"jobId":"wt-1","path":"a.bin","state":"running","bytes":0,"total":0,"error":"","createdAtMs":1,"finishedAtMs":0}`
	cases := map[string]string{
		"malformed":          `{`,
		"trailing":           `{"version":1,"jobs":[]} trailing`,
		"unsupportedVersion": `{"version":2,"jobs":[]}`,
		"missingVersion":     `{"jobs":[]}`,
		"unknownField":       `{"version":1,"jobs":[],"url":"http://example.test/a"}`,
		"emptyJobId":         `{"version":1,"jobs":[{"jobId":"","path":"a.bin","state":"running","bytes":0,"total":0,"error":"","createdAtMs":1,"finishedAtMs":0}]}`,
		"unsafeJobId":        `{"version":1,"jobs":[{"jobId":"../x","path":"a.bin","state":"running","bytes":0,"total":0,"error":"","createdAtMs":1,"finishedAtMs":0}]}`,
		"badState":           `{"version":1,"jobs":[{"jobId":"wt-1","path":"a.bin","state":"paused","bytes":0,"total":0,"error":"","createdAtMs":1,"finishedAtMs":0}]}`,
		"badPath":            `{"version":1,"jobs":[{"jobId":"wt-1","path":"../escape","state":"running","bytes":0,"total":0,"error":"","createdAtMs":1,"finishedAtMs":0}]}`,
		"missingCreatedAt":   `{"version":1,"jobs":[{"jobId":"wt-1","path":"a.bin","state":"running","bytes":0,"total":0,"error":"","createdAtMs":0,"finishedAtMs":0}]}`,
		"missingFinishedAt":  `{"version":1,"jobs":[{"jobId":"wt-1","path":"a.bin","state":"failed","bytes":0,"total":0,"error":"webtask.network","createdAtMs":1,"finishedAtMs":0}]}`,
		"negativeBytes":      `{"version":1,"jobs":[{"jobId":"wt-1","path":"a.bin","state":"running","bytes":-1,"total":0,"error":"","createdAtMs":1,"finishedAtMs":0}]}`,
		"duplicateJobId":     `{"version":1,"jobs":[` + goodJob + `,` + goodJob + `]}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
			if err := os.MkdirAll(filepath.Dir(jobsPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(jobsPath, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			svc, err := New(Options{
				Workspaces: testRegistry(t, root), AllowPrivate: true,
				JobsPath: jobsPath, Logger: discardLogger(),
			})
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = svc.Shutdown(ctx)
				cancel()
				t.Fatalf("New accepted corrupt jobs file: %s", raw)
			}
		})
	}
	t.Run("readError", func(t *testing.T) {
		jobsPath := filepath.Join(t.TempDir(), "webtask", "jobs.json")
		if err := os.MkdirAll(jobsPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := New(Options{
			Workspaces: testRegistry(t, root), AllowPrivate: true,
			JobsPath: jobsPath, Logger: discardLogger(),
		}); err == nil {
			t.Fatal("New accepted a directory as the jobs file")
		}
	})
}

func TestPersistenceWriteFailureDoesNotBreakDownload(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not apply to root")
	}
	root := t.TempDir()
	base := t.TempDir()
	jobsDir := filepath.Join(base, "webtask")
	if err := os.MkdirAll(jobsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jobsPath := filepath.Join(jobsDir, "jobs.json")
	body := []byte("write-failure-body")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	var buf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := newTestService(t, Options{
		Workspaces: testRegistry(t, root), AllowPrivate: true,
		Logger: logger, JobsPath: jobsPath, JobTTL: time.Hour, CleanupInterval: time.Hour,
	})
	if err := os.Chmod(jobsDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(jobsDir, 0o700)
	})
	// Skip when the environment's permissions do not actually block writes.
	probe, err := os.CreateTemp(jobsDir, "probe-*")
	if err == nil {
		name := probe.Name()
		_ = probe.Close()
		_ = os.Remove(name)
		t.Skip("directory permissions do not block writes in this environment")
	}
	target := filepath.Join(root, "written.bin")
	jobID := downloadJob(t, svc, srv.URL+"/file.bin", workspace.LegacyWorkspaceID, "written.bin")
	status := waitTerminal(t, svc, jobID)
	if status["state"] != StateSucceeded || status["bytes"] != int64(len(body)) {
		t.Fatalf("download affected by persist failure: %+v", status)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("target missing after persist failure: %v", err)
	}
	if _, err := os.Stat(jobsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("jobs file unexpectedly exists despite write failure: %v", err)
	}
	if warn := buf.String(); !strings.Contains(warn, "persist jobs failed") {
		t.Fatalf("expected persist warning, got: %s", warn)
	}
	// Once the directory is writable again, Shutdown's final persist writes
	// the complete table including the succeeded job.
	if err := os.Chmod(jobsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	persisted := findPersisted(t, readJobsFile(t, jobsPath), jobID)
	if persisted.State != StateSucceeded || persisted.Bytes != int64(len(body)) || persisted.FinishedAtMs <= 0 {
		t.Fatalf("persisted job after recovery = %+v", persisted)
	}
}

// lockedBuffer lets a test logger be written from job goroutines while the
// test reads captured warnings.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func statMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}
