// Package webtask implements the Wave 9 server-side "direct web download"
// capability (webtask.v1).
//
// The service probes a public URL without browser state and, when the response
// is downloadable without a session, streams it into a workspace as a
// background job. It never forwards cookies or authorization headers, never
// logs URLs or file contents, and uses os.Root for every workspace filesystem
// operation so that a relative target path cannot escape the workspace.
package webtask

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"platform/internal/workspace"
)

// Capability is the kernel capability implemented by Service.
const Capability = "webtask.v1"

// Stable webtask error codes. The first group is the design's vocabulary;
// not_direct and unavailable cover two protocol-visible outcomes the design
// mentions only in prose.
const (
	CodeInvalidRequest       = "webtask.invalid_request"
	CodeUnsupportedURL       = "webtask.unsupported_url"
	CodePrivateAddress       = "webtask.private_address"
	CodeAuthRequired         = "webtask.auth_required"
	CodeHTMLPage             = "webtask.html_page"
	CodeTooLarge             = "webtask.too_large"
	CodeNotFound             = "webtask.not_found"
	CodeExists               = "webtask.exists"
	CodeWorkspaceUnavailable = "webtask.workspace_unavailable"
	CodeNetwork              = "webtask.network"
	CodeTimeout              = "webtask.timeout"
	CodeCanceled             = "webtask.canceled"
	CodeIO                   = "webtask.io"
	CodeNotDirect            = "webtask.not_direct"
	CodeUnavailable          = "webtask.unavailable"
	// CodeNotRetryable marks a retry request targeting a job that is not
	// terminal failed/canceled or whose URL/workspace are no longer available
	// in process memory (for example after a restart).
	CodeNotRetryable = "webtask.not_retryable"
	// CodeInterrupted marks a queued/running job that was loaded from the
	// persisted job table after the service process stopped. Not retryable:
	// the URL is never persisted, so the client must start a new download.
	CodeInterrupted = "webtask.interrupted"
)

// Job states returned by status/cancel.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCanceled  = "canceled"
)

const (
	defaultProbeTimeout    = 8 * time.Second
	defaultProbeReadLimit  = 64 << 10
	defaultMaxDownload     = int64(2) << 30
	defaultConnectTimeout  = 30 * time.Second
	defaultDownloadTimeout = 10 * time.Minute
	defaultJobTTL          = time.Hour
	maxRedirects           = 5
	downloadBufferSize     = 32 << 10
	jobIDBytes             = 12
	cleanupIntervalCap     = 5 * time.Minute
	reservedTempPrefix     = ".platform-webtask-"
	downloadTempSuffix     = ".tmp"
)

// Error is the service's structured error. Kernel maps it to a protocol
// error with the same code/message/retryable values.
type Error struct {
	Code      string
	Message   string
	Retryable bool
}

// Error implements error.
func (e Error) Error() string {
	switch {
	case e.Code == "":
		return e.Message
	case e.Message == "":
		return e.Code
	default:
		return e.Code + ": " + e.Message
	}
}

// NewError constructs a webtask error.
func NewError(code, message string, retryable bool) *Error {
	return &Error{Code: code, Message: message, Retryable: retryable}
}

func asWebTaskError(err error) (*Error, bool) {
	if err == nil {
		return nil, false
	}
	var perr *Error
	if errors.As(err, &perr) && perr != nil {
		return perr, true
	}
	var verr Error
	if errors.As(err, &verr) {
		return &verr, true
	}
	return nil, false
}

// Options configures a Service.
//
// The zero values use the production limits. AllowPrivate and the timeout/size
// fields are test/embedding hooks and are never exposed through RPC.
type Options struct {
	Workspaces *workspace.Registry
	Logger     *slog.Logger

	// JobsPath optionally persists job metadata as JSON (the platformd service
	// uses <stateDir>/webtask/jobs.json). Empty keeps the original in-memory
	// behavior. Only metadata is stored: never URLs, cookies or file contents.
	JobsPath string

	// AllowPrivate disables the public-address check. It exists only so tests
	// using httptest servers on loopback can exercise the full service; it must
	// not be wired to any request field.
	AllowPrivate bool

	// Test/embedding tunables. Zero values use production defaults.
	ProbeTimeout     time.Duration
	ProbeReadLimit   int64
	MaxDownloadBytes int64
	ConnectTimeout   time.Duration
	DownloadTimeout  time.Duration
	JobTTL           time.Duration
	// CleanupInterval controls the periodic terminal-job sweep. Zero derives
	// an interval from JobTTL.
	CleanupInterval time.Duration
}

// Service is the webtask.v1 implementation. It is safe for concurrent use.
type Service struct {
	log *slog.Logger

	allowPrivate     bool
	probeTimeout     time.Duration
	probeReadLimit   int64
	maxDownloadBytes int64
	connectTimeout   time.Duration
	downloadTimeout  time.Duration
	jobTTL           time.Duration
	cleanupInterval  time.Duration

	// lookupIP is overridable by in-package tests. Production resolves with
	// the default resolver; no environment proxy or alternate resolver is used.
	lookupIP func(context.Context, string) ([]net.IPAddr, error)

	client    *http.Client
	transport *http.Transport
	dialer    *net.Dialer

	now func() time.Time

	mu         sync.Mutex
	workspaces *workspace.Registry
	jobs       map[string]*job
	closed     bool

	// jobsPath is empty when persistence is disabled. persistMu serializes
	// full-table snapshots so concurrent job state changes cannot write an
	// older table over a newer one.
	jobsPath  string
	persistMu sync.Mutex
	// publishMu orders state publication with persistence: status/list/cancel
	// observe a created or terminal job only after the matching persist call
	// has returned. Lock order: publishMu → persistMu → mu.
	publishMu sync.RWMutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	shutdownOnce sync.Once
}

// New constructs the service. The Workspaces registry may be nil; probe still
// works, while download reports webtask.workspace_unavailable.
func New(opts Options) (*Service, error) {
	if opts.ProbeTimeout < 0 || opts.MaxDownloadBytes < 0 || opts.ConnectTimeout < 0 ||
		opts.DownloadTimeout < 0 || opts.JobTTL < 0 || opts.CleanupInterval < 0 || opts.ProbeReadLimit < 0 {
		return nil, errors.New("webtask: options must not be negative")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Service{
		log:              opts.Logger,
		allowPrivate:     opts.AllowPrivate,
		probeTimeout:     durationOr(opts.ProbeTimeout, defaultProbeTimeout),
		probeReadLimit:   int64Or(opts.ProbeReadLimit, defaultProbeReadLimit),
		maxDownloadBytes: int64Or(opts.MaxDownloadBytes, defaultMaxDownload),
		connectTimeout:   durationOr(opts.ConnectTimeout, defaultConnectTimeout),
		downloadTimeout:  durationOr(opts.DownloadTimeout, defaultDownloadTimeout),
		jobTTL:           durationOr(opts.JobTTL, defaultJobTTL),
		jobs:             make(map[string]*job),
		now:              time.Now,
	}
	s.cleanupInterval = opts.CleanupInterval
	if s.cleanupInterval <= 0 {
		s.cleanupInterval = s.jobTTL / 4
		if s.cleanupInterval > cleanupIntervalCap {
			s.cleanupInterval = cleanupIntervalCap
		}
		if s.cleanupInterval < 50*time.Millisecond {
			s.cleanupInterval = 50 * time.Millisecond
		}
	}
	if opts.Workspaces != nil {
		s.workspaces = opts.Workspaces.Clone()
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.lookupIP = defaultLookupIP
	s.initHTTP()
	if opts.JobsPath != "" {
		s.jobsPath = opts.JobsPath
		if err := s.loadPersistedJobs(); err != nil {
			s.cancel()
			return nil, err
		}
	}
	s.wg.Add(1)
	go s.cleanupLoop()
	return s, nil
}

// SetWorkspaces replaces the service's workspace registry snapshot. Kernel
// calls this through an optional interface when runtime admin mutations
// publish a new registry.
func (s *Service) SetWorkspaces(reg *workspace.Registry) {
	var cloned *workspace.Registry
	if reg != nil {
		cloned = reg.Clone()
	}
	s.mu.Lock()
	s.workspaces = cloned
	s.mu.Unlock()
}

func (s *Service) currentWorkspaces() *workspace.Registry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workspaces
}

// Handle implements the capability operations. All parameter validation is
// repeated here so the service is safe to use without the kernel.
func (s *Service) Handle(ctx context.Context, op string, params map[string]any) (map[string]any, error) {
	if s.isClosed() {
		return nil, NewError(CodeUnavailable, "webtask service is shutting down", true)
	}
	switch op {
	case "probe":
		return s.handleProbe(ctx, params)
	case "download":
		return s.handleDownload(ctx, params)
	case "retry":
		return s.handleRetry(ctx, params)
	case "status":
		return s.handleStatus(params)
	case "list":
		return s.handleList(params)
	case "cancel":
		return s.handleCancel(ctx, params)
	default:
		return nil, NewError(CodeInvalidRequest, "unsupported webtask operation", false)
	}
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// cleanupLoop periodically drops terminal jobs past their TTL. Status also
// prunes lazily, so correctness does not depend on the ticker.
func (s *Service) cleanupLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.pruneExpired(now)
		}
	}
}

func (s *Service) pruneExpired(now time.Time) {
	s.mu.Lock()
	removed := s.pruneExpiredLocked(now)
	s.mu.Unlock()
	if removed {
		s.persist()
	}
}

// Shutdown cancels all jobs, waits for their temporary files to be removed,
// and stops the cleanup loop. It is idempotent.
func (s *Service) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		for _, j := range s.jobs {
			if j.terminal() {
				continue
			}
			j.cancelRequested = true
			if j.cancel != nil {
				j.cancel()
			}
		}
		s.mu.Unlock()
		s.cancel()
		s.client.CloseIdleConnections()
	})
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		// All jobs have reached a terminal state (or the shutdown context
		// expired and the jobs are still finishing); persist the final table.
		s.persist()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func durationOr(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

func int64Or(v, def int64) int64 {
	if v <= 0 {
		return def
	}
	return v
}

// validateStringParams validates an operation's parameters. All current
// webtask operations have only required non-empty string parameters; unknown
// keys are rejected to keep the wire contract strict.
func validateStringParams(params map[string]any, op string, allowed []string, required ...string) ([]string, *Error) {
	if params == nil {
		return nil, NewError(CodeInvalidRequest, op+" requires a params object", false)
	}
	known := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		known[key] = true
	}
	for key := range params {
		if !known[key] {
			return nil, NewError(CodeInvalidRequest, op+" contains an unknown parameter", false)
		}
	}
	values := make([]string, 0, len(required))
	for _, key := range required {
		v, ok := params[key]
		if !ok {
			return nil, NewError(CodeInvalidRequest, op+" requires params."+key, false)
		}
		str, ok := v.(string)
		if !ok || str == "" {
			return nil, NewError(CodeInvalidRequest, op+" requires a non-empty string params."+key, false)
		}
		values = append(values, str)
	}
	return values, nil
}
