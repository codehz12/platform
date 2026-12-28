package webtask

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type job struct {
	id   string
	path string

	// url and workspaceID exist only in process memory so a terminal failed or
	// canceled job can be retried in this process. They are never persisted,
	// returned by status/list, or written to logs/audit.
	url         string
	workspaceID string

	state   string
	bytes   int64
	total   int64
	errCode string

	createdAt  time.Time
	finishedAt time.Time

	cancelRequested bool
	cancel          context.CancelFunc
	done            chan struct{}
}

func (j *job) terminal() bool {
	switch j.state {
	case StateSucceeded, StateFailed, StateCanceled:
		return true
	default:
		return false
	}
}

// retryable reports whether list should offer a retry action. Only terminal
// failed/canceled jobs that still hold their URL and workspace id in process
// memory qualify; queued/running/succeeded and restart-loaded jobs do not.
func (j *job) retryable() bool {
	switch j.state {
	case StateFailed, StateCanceled:
		return j.url != "" && j.workspaceID != ""
	default:
		return false
	}
}

type downloadOutcome struct {
	state string
	code  string
	bytes int64
	total int64
}

// handleDownload validates the request and workspace path, refuses an
// existing target, and starts the background HTTP job. It never performs the
// streaming GET itself.
func (s *Service) handleDownload(ctx context.Context, params map[string]any) (map[string]any, error) {
	values, perr := validateStringParams(params, "download", []string{"url", "workspaceId", "path"}, "url", "workspaceId", "path")
	if perr != nil {
		return nil, perr
	}
	return s.startDownload(ctx, values[0], values[1], values[2])
}

// handleRetry starts a fresh download for a terminal failed/canceled job whose
// URL and workspace are still cached in memory. The old job record is kept;
// the new job gets a new id and reuses the same target path and validation.
func (s *Service) handleRetry(ctx context.Context, params map[string]any) (map[string]any, error) {
	values, perr := validateStringParams(params, "retry", []string{"jobId"}, "jobId")
	if perr != nil {
		return nil, perr
	}
	id := values[0]
	s.publishMu.RLock()
	s.mu.Lock()
	removed := s.pruneExpiredLocked(s.now())
	j := s.jobs[id]
	var (
		state       string
		rawURL      string
		workspaceID string
		targetPath  string
	)
	if j != nil {
		state = j.state
		rawURL = j.url
		workspaceID = j.workspaceID
		targetPath = j.path
	}
	s.mu.Unlock()
	s.publishMu.RUnlock()
	if removed {
		s.persist()
	}
	if j == nil {
		return nil, NewError(CodeNotFound, "download job not found", false)
	}
	if state != StateFailed && state != StateCanceled {
		return nil, NewError(CodeNotRetryable, "download job is not retryable", false)
	}
	if rawURL == "" || workspaceID == "" {
		return nil, NewError(CodeNotRetryable, "download job is not retryable", false)
	}
	return s.startDownload(ctx, rawURL, workspaceID, targetPath)
}

// startDownload applies the shared download validation (URL, workspace path,
// target state, public-host check, temp file) and starts a background job. It
// is used by both download and retry.
func (s *Service) startDownload(ctx context.Context, rawURL, workspaceID, rawPath string) (map[string]any, error) {
	u, perr := parseTargetURL(rawURL)
	if perr != nil {
		return nil, perr
	}
	rel, perr := validateWorkspacePath(rawPath)
	if perr != nil {
		return nil, perr
	}
	root, perr := s.openWorkspaceRoot(workspaceID)
	if perr != nil {
		return nil, perr
	}
	ownedByJob := false
	var f *os.File
	tempCreated := false
	tempRel := ""
	defer func() {
		if ownedByJob {
			return
		}
		if f != nil {
			_ = f.Close()
		}
		if tempCreated {
			_ = root.Remove(tempRel)
		}
		_ = root.Close()
	}()

	exists, missing, perr := targetState(root, rel)
	if perr != nil {
		return nil, perr
	}
	if exists {
		return nil, NewError(CodeExists, "target already exists", false)
	}
	// Initial URL host validation is synchronous so private/unsupported URLs
	// fail this call instead of surfacing later in status. The dialer repeats
	// the check for the real connection, and redirects are checked on every
	// hop.
	if !s.allowPrivate {
		pctx, cancel := context.WithTimeout(ctx, s.connectTimeout)
		_, herr := s.validateHost(pctx, u.Hostname())
		cancel()
		if herr != nil {
			return nil, herr
		}
	}

	if parent := relParent(rel); parent != "" {
		if merr := ensureParentDirs(root, parent); merr != nil {
			return nil, merr
		}
	}
	// Re-check after creating directories. Any symlink component is rejected;
	// a concurrent target creation is reported as exists.
	exists, missing, perr = targetState(root, rel)
	if perr != nil {
		return nil, perr
	}
	if exists {
		return nil, NewError(CodeExists, "target already exists", false)
	}
	if missing {
		return nil, NewError(CodeIO, "could not create the target directory", false)
	}

	var id string
	id, tempRel, f, perr = s.createJobFile(root, rel)
	if perr != nil {
		return nil, perr
	}
	tempCreated = true

	jobCtx, cancelJob := context.WithTimeout(s.ctx, s.downloadTimeout)
	j := &job{
		id:          id,
		path:        rel,
		url:         rawURL,
		workspaceID: workspaceID,
		state:       StateQueued,
		createdAt:   s.now(),
		cancel:      cancelJob,
		done:        make(chan struct{}),
	}
	s.publishMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.publishMu.Unlock()
		cancelJob()
		return nil, NewError(CodeUnavailable, "webtask service is shutting down", true)
	}
	if _, collision := s.jobs[id]; collision {
		s.mu.Unlock()
		s.publishMu.Unlock()
		cancelJob()
		return nil, NewError(CodeIO, "could not allocate a download job", false)
	}
	s.jobs[id] = j
	s.wg.Add(1)
	s.mu.Unlock()

	ownedByJob = true
	// Persist the queued job before the background goroutine starts and before
	// status/list can observe it. A write failure only logs a warning and must
	// not abort the active download.
	s.persist()
	s.publishMu.Unlock()
	go s.runDownload(j, jobCtx, root, f, tempRel, rel, u.String())
	return map[string]any{"jobId": id}, nil
}

func (s *Service) createJobFile(root *os.Root, targetRel string) (string, string, *os.File, *Error) {
	parent := relParent(targetRel)
	for attempt := 0; attempt < 4; attempt++ {
		id, err := newJobID()
		if err != nil {
			return "", "", nil, NewError(CodeIO, "could not allocate a download job", false)
		}
		name := reservedTempPrefix + id + downloadTempSuffix
		tempRel := name
		if parent != "" {
			tempRel = parent + "/" + name
		}
		f, oerr := root.OpenFile(tempRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if oerr != nil {
			if errors.Is(oerr, fs.ErrExist) {
				continue
			}
			return "", "", nil, NewError(CodeIO, "could not create the temporary download file", false)
		}
		if cerr := f.Chmod(0o644); cerr != nil {
			_ = f.Close()
			_ = root.Remove(tempRel)
			return "", "", nil, NewError(CodeIO, "could not set the download file permissions", false)
		}
		return id, tempRel, f, nil
	}
	return "", "", nil, NewError(CodeIO, "could not allocate a download job", false)
}

func newJobID() (string, error) {
	var raw [jobIDBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "wt-" + hex.EncodeToString(raw[:]), nil
}

func (s *Service) openWorkspaceRoot(workspaceID string) (*os.Root, *Error) {
	reg := s.currentWorkspaces()
	if reg == nil {
		return nil, NewError(CodeWorkspaceUnavailable, "workspace is not available", false)
	}
	ws, ok := reg.WorkspaceByID(workspaceID)
	if !ok || !ws.Enabled {
		return nil, NewError(CodeWorkspaceUnavailable, "workspace is not available", false)
	}
	root, err := os.OpenRoot(ws.HostRoot)
	if err != nil {
		return nil, NewError(CodeWorkspaceUnavailable, "workspace is not available", false)
	}
	return root, nil
}

// validateWorkspacePath normalizes a workspace-relative POSIX path and rejects
// absolute paths, dotdot components, reserved temp prefixes, NUL bytes and
// invalid UTF-8 before any filesystem call.
func validateWorkspacePath(raw string) (string, *Error) {
	if raw == "" || !utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0 || strings.HasPrefix(raw, "/") {
		return "", NewError(CodeInvalidRequest, "path is invalid", false)
	}
	for _, comp := range strings.Split(raw, "/") {
		if comp == ".." {
			return "", NewError(CodeInvalidRequest, "path must not contain '..'", false)
		}
		if comp != "" && comp != "." && strings.HasPrefix(comp, reservedTempPrefix) {
			return "", NewError(CodeInvalidRequest, "path contains a reserved temporary prefix", false)
		}
	}
	clean := path.Clean(raw)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") {
		return "", NewError(CodeInvalidRequest, "path is invalid", false)
	}
	for _, comp := range strings.Split(clean, "/") {
		if comp == "" || comp == "." || comp == ".." {
			return "", NewError(CodeInvalidRequest, "path is invalid", false)
		}
		if strings.HasPrefix(comp, reservedTempPrefix) {
			return "", NewError(CodeInvalidRequest, "path contains a reserved temporary prefix", false)
		}
	}
	return clean, nil
}

// targetState walks the target path one component at a time from the os.Root.
// It rejects every symlink component except the final one (an existing final
// symlink is simply an existing target, never followed for commit). The bool
// results are: target exists, a parent component is missing.
func targetState(root *os.Root, rel string) (exists, missingParent bool, perr *Error) {
	parts := strings.Split(rel, "/")
	prefix := ""
	for i, part := range parts {
		name := part
		if prefix != "" {
			name = prefix + "/" + part
		}
		fi, err := root.Lstat(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if i < len(parts)-1 {
					return false, true, nil
				}
				return false, false, nil
			}
			return false, false, NewError(CodeIO, "could not inspect the target path", false)
		}
		isLast := i == len(parts)-1
		if fi.Mode()&os.ModeSymlink != 0 {
			if isLast {
				return true, false, nil
			}
			return false, false, NewError(CodeInvalidRequest, "path contains a symbolic link", false)
		}
		if !isLast {
			if !fi.IsDir() {
				return false, false, NewError(CodeInvalidRequest, "path component is not a directory", false)
			}
			prefix = name
			continue
		}
		return true, false, nil
	}
	return false, false, nil
}

func relParent(rel string) string {
	if rel == "" {
		return ""
	}
	dir := path.Dir(rel)
	if dir == "." || dir == "/" {
		return ""
	}
	return dir
}

// ensureParentDirs creates the missing directory components under the os.Root.
// os.Root.MkdirAll is a Go 1.25 API while this module targets Go 1.24, so the
// walk is explicit. Every component is lstat'ed by the root and a component
// that is a symlink is rejected rather than followed.
func ensureParentDirs(root *os.Root, parent string) *Error {
	if parent == "" {
		return nil
	}
	prefix := ""
	for _, comp := range strings.Split(parent, "/") {
		name := comp
		if prefix != "" {
			name = prefix + "/" + comp
		}
		fi, err := root.Lstat(name)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return NewError(CodeInvalidRequest, "path contains a symbolic link", false)
			}
			if !fi.IsDir() {
				return NewError(CodeInvalidRequest, "path component is not a directory", false)
			}
			prefix = name
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return NewError(CodeIO, "could not inspect the target directory", false)
		}
		if merr := root.Mkdir(name, 0o755); merr != nil {
			if !errors.Is(merr, fs.ErrExist) {
				return NewError(CodeIO, "could not create the target directory", false)
			}
			// Another actor created the component between lstat and mkdir;
			// accept it only if it is still a real directory in the root.
			fi, lerr := root.Lstat(name)
			if lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return NewError(CodeInvalidRequest, "path contains a symbolic link", false)
			}
		}
		prefix = name
	}
	return nil
}

// openDirAt returns a directory handle for relDir anchored at root. The
// returned file's descriptor is used with renameat so the rename cannot follow
// a symlink that replaced an ancestor between validation and commit.
func openDirAt(root *os.Root, relDir string) (*os.File, error) {
	name := relDir
	if name == "" {
		name = "."
	}
	droot, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	f, ferr := droot.Open(".")
	_ = droot.Close()
	return f, ferr
}

// renameAt performs an atomic rename through parent directory descriptors.
// os.Root.Rename is a Go 1.25 API while this module targets Go 1.24; this is
// the same mechanism the fs plugin uses. Both paths live under the same root.
func renameAt(root *os.Root, from, to string) error {
	fromBase := path.Base(from)
	toBase := path.Base(to)
	if fromBase == "." || fromBase == ".." || toBase == "." || toBase == ".." || fromBase == "/" || toBase == "/" {
		return errors.New("webtask: invalid rename path")
	}
	fromParent, err := openDirAt(root, relParent(from))
	if err != nil {
		return err
	}
	defer func() { _ = fromParent.Close() }()
	toParent, err := openDirAt(root, relParent(to))
	if err != nil {
		return err
	}
	defer func() { _ = toParent.Close() }()
	return syscall.Renameat(int(fromParent.Fd()), fromBase, int(toParent.Fd()), toBase)
}

func (s *Service) runDownload(j *job, ctx context.Context, root *os.Root, f *os.File, tempRel, targetRel, rawURL string) {
	defer s.wg.Done()
	s.mu.Lock()
	if !j.cancelRequested {
		j.state = StateRunning
	}
	s.mu.Unlock()

	out := s.executeDownload(ctx, j, root, f, tempRel, targetRel, rawURL)
	s.finishJob(j, out)
}

func (s *Service) executeDownload(ctx context.Context, j *job, root *os.Root, f *os.File, tempRel, targetRel, rawURL string) downloadOutcome {
	committed := false
	fileClosed := false
	bytesWritten := int64(0)
	total := int64(0)
	defer func() {
		if !fileClosed {
			_ = f.Close()
		}
		if !committed {
			_ = root.Remove(tempRel)
		}
		_ = root.Close()
	}()

	fail := func(code string) downloadOutcome {
		return downloadOutcome{state: StateFailed, code: code, bytes: bytesWritten, total: total}
	}
	canceled := func() downloadOutcome {
		return downloadOutcome{state: StateCanceled, bytes: bytesWritten, total: total}
	}
	if s.jobStopped(ctx, j) {
		return canceled()
	}

	headers := make(http.Header)
	headers.Set("Accept-Encoding", "identity")
	req, perr := s.request(ctx, http.MethodGet, rawURL, headers)
	if perr != nil {
		return fail(perr.Code)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return s.downloadTransportFailure(ctx, j, err, bytesWritten, total)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.ContentLength > 0 {
		total = resp.ContentLength
		s.setJobTotal(j, total)
	}
	if code := downloadResponseError(resp); code != "" {
		return fail(code)
	}
	if responseExceedsLimit(resp, s.maxDownloadBytes) {
		return fail(CodeTooLarge)
	}

	writer := &downloadWriter{s: s, j: j, f: f, limit: s.maxDownloadBytes}
	n, copyErr := io.CopyBuffer(writer, resp.Body, make([]byte, downloadBufferSize))
	bytesWritten = writer.written
	if copyErr != nil {
		if errors.Is(copyErr, errTooLarge) {
			return fail(CodeTooLarge)
		}
		if s.jobStopped(ctx, j) {
			return canceled()
		}
		if ctx.Err() == context.DeadlineExceeded || errors.Is(copyErr, context.DeadlineExceeded) {
			return fail(CodeTimeout)
		}
		if werr := mapNetworkError(ctx, copyErr); werr != nil && werr.Code != CodeNetwork {
			if werr.Code == CodeCanceled {
				return canceled()
			}
			return fail(werr.Code)
		}
		return fail(CodeNetwork)
	}
	bytesWritten = n

	if s.jobStopped(ctx, j) {
		return canceled()
	}
	if err := f.Sync(); err != nil {
		return fail(CodeIO)
	}
	if err := f.Close(); err != nil {
		fileClosed = true
		return fail(CodeIO)
	}
	fileClosed = true
	if s.jobStopped(ctx, j) {
		return canceled()
	}

	// Commit only after re-walking the path. If a target appeared while the
	// download was in flight, leave it untouched and fail with webtask.exists.
	exists, missing, perr := targetState(root, targetRel)
	if perr != nil {
		return fail(perr.Code)
	}
	if missing {
		return fail(CodeIO)
	}
	if exists {
		return fail(CodeExists)
	}
	if err := renameAt(root, tempRel, targetRel); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fail(CodeExists)
		}
		return fail(CodeIO)
	}
	committed = true
	return downloadOutcome{state: StateSucceeded, bytes: bytesWritten, total: total}
}

func (s *Service) downloadTransportFailure(ctx context.Context, j *job, err error, bytesWritten, total int64) downloadOutcome {
	if s.jobStopped(ctx, j) {
		return downloadOutcome{state: StateCanceled, bytes: bytesWritten, total: total}
	}
	werr := mapNetworkError(ctx, err)
	if werr == nil {
		werr = NewError(CodeNetwork, "request failed", true)
	}
	if werr.Code == CodeCanceled {
		return downloadOutcome{state: StateCanceled, bytes: bytesWritten, total: total}
	}
	return downloadOutcome{state: StateFailed, code: werr.Code, bytes: bytesWritten, total: total}
}

// downloadResponseError maps a response that is not a direct download.
func downloadResponseError(resp *http.Response) string {
	if resp == nil {
		return CodeNetwork
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusProxyAuthRequired:
		return CodeAuthRequired
	case http.StatusNotFound:
		return CodeNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CodeNotDirect
	}
	if isHTMLContentType(resp.Header.Get("Content-Type")) && !isAttachment(resp.Header.Get("Content-Disposition")) {
		return CodeNotDirect
	}
	return ""
}

func (s *Service) jobStopped(ctx context.Context, j *job) bool {
	s.mu.Lock()
	requested := j.cancelRequested
	s.mu.Unlock()
	if requested {
		return true
	}
	return errors.Is(ctx.Err(), context.Canceled)
}

func (s *Service) setJobTotal(j *job, total int64) {
	s.mu.Lock()
	j.total = total
	s.mu.Unlock()
}

var errTooLarge = errors.New("webtask: download exceeds size limit")

type downloadWriter struct {
	s       *Service
	j       *job
	f       *os.File
	limit   int64
	written int64
}

func (w *downloadWriter) Write(p []byte) (int, error) {
	if w.written >= w.limit {
		return 0, errTooLarge
	}
	allowed := w.limit - w.written
	if int64(len(p)) > allowed {
		n, err := w.f.Write(p[:allowed])
		if n > 0 {
			w.written += int64(n)
			w.update()
		}
		if err != nil {
			return n, err
		}
		return n, errTooLarge
	}
	n, err := w.f.Write(p)
	if n > 0 {
		w.written += int64(n)
		w.update()
	}
	return n, err
}

func (w *downloadWriter) update() {
	w.s.mu.Lock()
	w.j.bytes = w.written
	w.s.mu.Unlock()
}

func (s *Service) finishJob(j *job, out downloadOutcome) {
	s.publishMu.Lock()
	s.mu.Lock()
	j.state = out.state
	j.errCode = out.code
	j.bytes = out.bytes
	j.total = out.total
	j.finishedAt = s.now()
	cancel := j.cancel
	done := j.done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Persist the terminal state while holding publishMu so status/list only
	// observe the terminal state after the durable record has been written.
	// Failures are logged by persist and never change the job outcome.
	s.persist()
	s.publishMu.Unlock()
	// Closing done after the persist lets cancel and Shutdown observe the
	// durable record when they return.
	close(done)
	// Log at most the stable identifiers and error code, never the URL/path.
	s.log.Debug("webtask download job finished", "jobId", j.id, "op", "download", "code", out.code)
}

func (s *Service) handleStatus(params map[string]any) (map[string]any, error) {
	values, perr := validateStringParams(params, "status", []string{"jobId"}, "jobId")
	if perr != nil {
		return nil, perr
	}
	id := values[0]
	s.publishMu.RLock()
	s.mu.Lock()
	removed := s.pruneExpiredLocked(s.now())
	j := s.jobs[id]
	if j == nil {
		s.mu.Unlock()
		s.publishMu.RUnlock()
		if removed {
			s.persist()
		}
		return nil, NewError(CodeNotFound, "download job not found", false)
	}
	entry := map[string]any{
		"jobId": j.id,
		"state": j.state,
		"bytes": j.bytes,
		"total": j.total,
		"path":  j.path,
		"error": j.errCode,
	}
	s.mu.Unlock()
	s.publishMu.RUnlock()
	if removed {
		s.persist()
	}
	return entry, nil
}

// handleList returns a snapshot of retained in-memory jobs. It accepts an
// absent params object or an exact empty object; any parameter is rejected.
func (s *Service) handleList(params map[string]any) (map[string]any, error) {
	if len(params) != 0 {
		return nil, NewError(CodeInvalidRequest, "list does not accept parameters", false)
	}

	type jobView struct {
		jobID        string
		state        string
		bytes        int64
		total        int64
		path         string
		errCode      string
		createdAtMs  int64
		finishedAtMs int64
		retryable    bool
	}

	s.publishMu.RLock()
	s.mu.Lock()
	removed := s.pruneExpiredLocked(s.now())
	views := make([]jobView, 0, len(s.jobs))
	for _, j := range s.jobs {
		finishedAtMs := int64(0)
		if j.terminal() && !j.finishedAt.IsZero() {
			finishedAtMs = j.finishedAt.UnixMilli()
		}
		views = append(views, jobView{
			jobID:        j.id,
			state:        j.state,
			bytes:        j.bytes,
			total:        j.total,
			path:         j.path,
			errCode:      j.errCode,
			createdAtMs:  j.createdAt.UnixMilli(),
			finishedAtMs: finishedAtMs,
			retryable:    j.retryable(),
		})
	}
	s.mu.Unlock()
	s.publishMu.RUnlock()
	if removed {
		s.persist()
	}

	sort.Slice(views, func(i, j int) bool {
		if views[i].createdAtMs != views[j].createdAtMs {
			return views[i].createdAtMs > views[j].createdAtMs
		}
		return views[i].jobID < views[j].jobID
	})

	jobs := make([]map[string]any, 0, len(views))
	for _, v := range views {
		jobs = append(jobs, map[string]any{
			"jobId":        v.jobID,
			"state":        v.state,
			"bytes":        v.bytes,
			"total":        v.total,
			"path":         v.path,
			"error":        v.errCode,
			"createdAtMs":  v.createdAtMs,
			"finishedAtMs": v.finishedAtMs,
			"retryable":    v.retryable,
		})
	}
	return map[string]any{"jobs": jobs}, nil
}

func (s *Service) handleCancel(ctx context.Context, params map[string]any) (map[string]any, error) {
	values, perr := validateStringParams(params, "cancel", []string{"jobId"}, "jobId")
	if perr != nil {
		return nil, perr
	}
	id := values[0]
	s.publishMu.RLock()
	s.mu.Lock()
	removed := s.pruneExpiredLocked(s.now())
	j := s.jobs[id]
	if j == nil {
		s.mu.Unlock()
		s.publishMu.RUnlock()
		if removed {
			s.persist()
		}
		return nil, NewError(CodeNotFound, "download job not found", false)
	}
	if j.terminal() {
		state := j.state
		s.mu.Unlock()
		s.publishMu.RUnlock()
		if removed {
			s.persist()
		}
		return map[string]any{"jobId": id, "state": state}, nil
	}
	j.cancelRequested = true
	cancel := j.cancel
	done := j.done
	s.mu.Unlock()
	s.publishMu.RUnlock()
	if removed {
		s.persist()
	}
	if cancel != nil {
		cancel()
	}
	// Waiting for the job to finish guarantees the temporary file is gone
	// before cancel returns (or the caller's control deadline expires).
	select {
	case <-done:
	case <-ctx.Done():
	}
	s.mu.Lock()
	state := j.state
	s.mu.Unlock()
	return map[string]any{"jobId": id, "state": state}, nil
}

func (s *Service) pruneExpiredLocked(now time.Time) bool {
	removed := false
	for id, j := range s.jobs {
		if !j.terminal() || j.finishedAt.IsZero() {
			continue
		}
		if now.Sub(j.finishedAt) >= s.jobTTL {
			delete(s.jobs, id)
			removed = true
		}
	}
	return removed
}
