package webtask

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"time"
	"unicode/utf8"
)

// jobsFileVersion is the on-disk schema version of jobs.json. The file stores
// only job metadata: never URLs, cookies, headers, response bodies or other
// request material.
const jobsFileVersion = 1

type persistedJob struct {
	JobID        string `json:"jobId"`
	Path         string `json:"path"`
	State        string `json:"state"`
	Bytes        int64  `json:"bytes"`
	Total        int64  `json:"total"`
	Error        string `json:"error"`
	CreatedAtMs  int64  `json:"createdAtMs"`
	FinishedAtMs int64  `json:"finishedAtMs"`
}

type jobsFile struct {
	Version int            `json:"version"`
	Jobs    []persistedJob `json:"jobs"`
}

// loadPersistedJobs loads jobs from JobsPath at startup. A missing or empty
// file yields an empty job table. Read errors and malformed/unsupported files
// are returned so platformd fails startup instead of silently losing history.
// Jobs that were queued/running when the previous process stopped are marked
// failed with webtask.interrupted and their temporary files are removed on a
// best-effort basis; terminal jobs are preserved until their TTL expires.
func (s *Service) loadPersistedJobs() error {
	data, err := os.ReadFile(s.jobsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("webtask: read jobs file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var file jobsFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return fmt.Errorf("webtask: malformed jobs file: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("webtask: malformed jobs file: unexpected trailing data")
	}
	if file.Version != jobsFileVersion {
		return fmt.Errorf("webtask: unsupported jobs file version %d", file.Version)
	}

	now := s.now()
	loaded := make(map[string]*job, len(file.Jobs))
	dirty := false
	for i, p := range file.Jobs {
		cleanPath, perr := validatePersistedJob(p)
		if perr != "" {
			return fmt.Errorf("webtask: invalid jobs file entry %d: %s", i, perr)
		}
		if _, duplicate := loaded[p.JobID]; duplicate {
			return fmt.Errorf("webtask: invalid jobs file entry %d: duplicate jobId", i)
		}
		j := &job{
			id:         p.JobID,
			path:       cleanPath,
			state:      p.State,
			bytes:      p.Bytes,
			total:      p.Total,
			errCode:    p.Error,
			createdAt:  time.UnixMilli(p.CreatedAtMs),
			finishedAt: time.UnixMilli(p.FinishedAtMs),
		}
		switch p.State {
		case StateQueued, StateRunning:
			// The previous process stopped before the download terminated. No
			// URL or credential is persisted, so the job cannot be resumed;
			// surface it as interrupted and remove its temp file.
			j.state = StateFailed
			j.errCode = CodeInterrupted
			j.finishedAt = now
			dirty = true
			s.cleanupInterruptedTemp(j)
		}
		loaded[p.JobID] = j
	}

	s.mu.Lock()
	s.jobs = loaded
	pruned := s.pruneExpiredLocked(now)
	s.mu.Unlock()
	if dirty || pruned {
		s.persist()
	}
	return nil
}

// validatePersistedJob validates one entry and returns the normalized target
// path. Error strings must not include user-controlled path/id values.
func validatePersistedJob(p persistedJob) (string, string) {
	if !validPersistedJobID(p.JobID) {
		return "", "invalid jobId"
	}
	switch p.State {
	case StateQueued, StateRunning, StateSucceeded, StateFailed, StateCanceled:
	default:
		return "", "invalid state"
	}
	if p.Bytes < 0 || p.Total < 0 {
		return "", "invalid byte counts"
	}
	if p.CreatedAtMs <= 0 {
		return "", "invalid createdAtMs"
	}
	if p.FinishedAtMs < 0 {
		return "", "invalid finishedAtMs"
	}
	if p.State == StateSucceeded || p.State == StateFailed || p.State == StateCanceled {
		if p.FinishedAtMs <= 0 {
			return "", "missing finishedAtMs"
		}
	}
	clean, perr := validateWorkspacePath(p.Path)
	if perr != nil {
		return "", "invalid path"
	}
	return clean, ""
}

func validPersistedJobID(id string) bool {
	if id == "" || len(id) > 256 || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// cleanupInterruptedTemp removes <targetDir>/.platform-webtask-<jobId>.tmp
// from every registered workspace root on a best-effort basis. The persisted
// metadata does not contain a workspace id, so cleanup walks the registry;
// os.Root keeps every removal inside its workspace.
func (s *Service) cleanupInterruptedTemp(j *job) {
	reg := s.currentWorkspaces()
	if reg == nil {
		return
	}
	name := reservedTempPrefix + j.id + downloadTempSuffix
	rel := name
	if parent := relParent(j.path); parent != "" {
		rel = path.Join(parent, name)
	}
	for _, ws := range reg.Workspaces {
		root, err := os.OpenRoot(ws.HostRoot)
		if err != nil {
			continue
		}
		rerr := root.Remove(rel)
		_ = root.Close()
		if rerr == nil {
			s.log.Debug("webtask: removed interrupted temporary file", "jobId", j.id)
		}
	}
}

// persist writes the current job table to JobsPath. It is a no-op when no
// persistence path is configured. Writes are serialized and the snapshot is
// taken under persistMu so a stale snapshot can never overwrite a newer one.
// Failures are logged as warnings only: an active download is never aborted
// because its metadata could not be written.
func (s *Service) persist() {
	if s.jobsPath == "" {
		return
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	jobs := make([]persistedJob, 0, len(s.jobs))
	for _, j := range s.jobs {
		pj := persistedJob{
			JobID: j.id,
			Path:  j.path,
			State: j.state,
			Bytes: j.bytes,
			Total: j.total,
			Error: j.errCode,
		}
		if !j.createdAt.IsZero() {
			pj.CreatedAtMs = j.createdAt.UnixMilli()
		}
		if j.terminal() && !j.finishedAt.IsZero() {
			pj.FinishedAtMs = j.finishedAt.UnixMilli()
		}
		jobs = append(jobs, pj)
	}
	s.mu.Unlock()

	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].CreatedAtMs != jobs[j].CreatedAtMs {
			return jobs[i].CreatedAtMs < jobs[j].CreatedAtMs
		}
		return jobs[i].JobID < jobs[j].JobID
	})
	data, err := json.MarshalIndent(jobsFile{Version: jobsFileVersion, Jobs: jobs}, "", "  ")
	if err != nil {
		s.log.Warn("webtask: encode jobs failed", "error", err)
		return
	}
	data = append(data, '\n')
	if err := atomicWriteFile(s.jobsPath, data, 0o600); err != nil {
		s.log.Warn("webtask: persist jobs failed", "error", err)
	}
}

// atomicWriteFile creates missing parent directories with mode 0700, writes
// data to a temporary file in the same directory, fsyncs, and renames it over
// path. The temporary file is created with (and chmod'ed to) mode 0600.
func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".webtask-jobs-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
