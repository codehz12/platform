// Package dshremote also owns the platform-facing dshremote.v1 readiness and
// read-only operation service. The service never reads DSH secrets: it calls
// the registered managed DSH plugin's loopback auth proxy, which injects the
// DSH cookie and rewrites the Host/Origin fence.
package dshremote

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"platform/pkg/protocol"
)

const (
	defaultProbeTimeout = 15 * time.Second
	defaultRetryMin     = 5 * time.Second
	defaultRetryMax     = 30 * time.Second
)

// ServiceOptions configures the platform dshremote service. Resolve/Lookup and
// Observe/SetAppObserver are aliases so callers can adapt the webapp.Manager
// hooks directly without introducing a webapp import into this package.
type ServiceOptions struct {
	Resolve func(appID string) (pluginID, upstreamURL string, ok bool)
	Lookup  func(appID string) (pluginID, upstreamURL string, ok bool)
	Observe func(fn func(appID string))
	// SetAppObserver is an alias for Observe.
	SetAppObserver func(fn func(appID string))
	Logger         *slog.Logger
	// Optional tunables (tests/embedding); zero values use production defaults.
	ProbeTimeout time.Duration
	RetryMin     time.Duration
	RetryMax     time.Duration
}

type probeOutcome struct {
	generation uint64
	target     string
	client     *Client
	err        error
}

// Service exposes the read-only semantic DSH operations and tracks readiness
// of the managed DSH plugin's proxy. It creates no listeners or DSH processes.
type Service struct {
	resolve func(appID string) (pluginID, upstreamURL string, ok bool)
	log     *slog.Logger

	ctx     context.Context
	cancel  context.CancelFunc
	wake    chan struct{}
	results chan probeOutcome
	wg      sync.WaitGroup
	probeWG sync.WaitGroup

	mu     sync.Mutex
	ready  bool
	client *Client
	target string
	closed bool
	gen    uint64

	probeTimeout time.Duration
	retryMin     time.Duration
	retryMax     time.Duration
}

// NewService constructs and starts the readiness loop. It does not perform
// network I/O synchronously: Ready() stays false until the first successful
// probe of a registered dsh app. The manager observer must be installed before
// plugins start so the initial registration wakes this service.
func NewService(opts ServiceOptions) *Service {
	resolve := opts.Resolve
	if resolve == nil {
		resolve = opts.Lookup
	}
	observe := opts.Observe
	if observe == nil {
		observe = opts.SetAppObserver
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	timeout := opts.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	retryMin := opts.RetryMin
	if retryMin <= 0 {
		retryMin = defaultRetryMin
	}
	retryMax := opts.RetryMax
	if retryMax < retryMin {
		retryMax = retryMin
		if retryMax < defaultRetryMax {
			retryMax = defaultRetryMax
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		resolve:      resolve,
		log:          opts.Logger,
		ctx:          ctx,
		cancel:       cancel,
		wake:         make(chan struct{}, 1),
		results:      make(chan probeOutcome, 1),
		probeTimeout: timeout,
		retryMin:     retryMin,
		retryMax:     retryMax,
	}
	s.wg.Add(1)
	go s.run()
	if observe != nil {
		observe(func(appID string) {
			if appID == "dsh" {
				s.notify()
			}
		})
	}
	// If the app was registered before this service was constructed, probe it
	// once now; otherwise this is a cheap lookup and the loop waits for wake.
	s.notify()
	return s
}

func (s *Service) notify() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	// A registration, unregistration or operation failure invalidates the
	// current readiness snapshot. The loop will resolve the authoritative
	// manager state and either clear the client or start a fresh probe.
	s.ready = false
	s.client = nil
	s.target = ""
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) lookupTarget() (string, bool) {
	if s.resolve == nil {
		return "", false
	}
	pluginID, upstream, ok := s.resolve("dsh")
	if !ok || pluginID != "dsh" || strings.TrimSpace(upstream) == "" {
		return "", false
	}
	return upstream, true
}

func (s *Service) run() {
	defer s.wg.Done()
	var retryTimer *time.Timer
	var retryC <-chan time.Time
	var probeTarget string
	var probeGen uint64
	var probing bool
	var probeCancel context.CancelFunc
	var backoff time.Duration

	stopTimer := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
			retryC = nil
		}
	}
	cancelProbe := func() {
		if probeCancel != nil {
			probeCancel()
			probeCancel = nil
		}
		probing = false
		probeTarget = ""
	}
	startProbe := func(target string) {
		cancelProbe()
		s.mu.Lock()
		s.gen++
		probeGen = s.gen
		s.mu.Unlock()
		probeTarget = target
		probing = true
		ctx, cancel := context.WithTimeout(s.ctx, s.probeTimeout)
		probeCancel = cancel
		gen := probeGen
		s.probeWG.Add(1)
		go func() {
			defer s.probeWG.Done()
			client, err := ProbeProxy(ctx, target)
			cancel()
			outcome := probeOutcome{generation: gen, target: target, client: client, err: err}
			select {
			case s.results <- outcome:
			case <-s.ctx.Done():
			}
		}()
	}
	clearState := func() {
		s.mu.Lock()
		s.ready = false
		s.client = nil
		s.target = ""
		s.mu.Unlock()
	}

	for {
		target, ok := s.lookupTarget()
		if !ok {
			cancelProbe()
			stopTimer()
			clearState()
			select {
			case <-s.ctx.Done():
				cancelProbe()
				stopTimer()
				return
			case <-s.wake:
				continue
			}
		}
		s.mu.Lock()
		ready := s.ready
		current := s.target
		if ready && current != target {
			s.ready = false
			s.client = nil
			s.target = ""
			ready = false
		}
		s.mu.Unlock()
		if ready && current == target {
			stopTimer()
			select {
			case <-s.ctx.Done():
				cancelProbe()
				stopTimer()
				return
			case <-s.wake:
				continue
			}
		}
		if !probing && retryC == nil {
			startProbe(target)
		}
		select {
		case <-s.ctx.Done():
			cancelProbe()
			stopTimer()
			return
		case <-s.wake:
			// Re-evaluate the target; a changed/removed upstream invalidates
			// any in-flight probe and pending retry.
			nextTarget, nextOK := s.lookupTarget()
			if !nextOK || nextTarget != probeTarget {
				cancelProbe()
				stopTimer()
			}
			continue
		case out := <-s.results:
			if out.generation != probeGen {
				continue
			}
			cancelProbe()
			if out.err == nil {
				currentTarget, stillOK := s.lookupTarget()
				if !stillOK || currentTarget != out.target {
					stopTimer()
					clearState()
					continue
				}
				stopTimer()
				backoff = 0
				s.mu.Lock()
				if !s.closed {
					s.ready = true
					s.client = out.client
					s.target = out.target
				}
				s.mu.Unlock()
				continue
			}
			clearState()
			backoff = nextRetry(backoff, s.retryMin, s.retryMax)
			stopTimer()
			retryTimer = time.NewTimer(backoff)
			retryC = retryTimer.C
			continue
		case <-retryC:
			retryTimer = nil
			retryC = nil
			continue
		}
	}
}

func nextRetry(current, min, max time.Duration) time.Duration {
	if current <= 0 {
		return min
	}
	next := current * 2
	if next > max {
		return max
	}
	return next
}

// ProbeProxy validates a managed proxy origin and performs one read-only
// session/list probe. It returns the client only after the DSH shape is
// accepted; the raw list is discarded.
func ProbeProxy(ctx context.Context, proxyOrigin string) (*Client, error) {
	client, err := NewProxy(proxyOrigin)
	if err != nil {
		return nil, err
	}
	if _, err := client.ListSessions(ctx, 1); err != nil {
		return nil, err
	}
	return client, nil
}

// Ready is a cached, non-blocking readiness read used by welcome.capabilities.
func (s *Service) Ready() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.ready && s.client != nil
}

func (s *Service) currentClient() *Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.ready {
		return nil
	}
	return s.client
}

func (s *Service) degrade(client *Client) {
	s.mu.Lock()
	if s.client == client {
		s.ready = false
		s.client = nil
		s.target = ""
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// List implements dshremote.v1 sessions.list. Invalid parameters are rejected
// before touching the proxy.
func (s *Service) List(ctx context.Context, offset, limit int) (ListPageResult, error) {
	if offset < 0 || offset > PlatformMaxOffset || limit < 1 || limit > PlatformMaxLimit {
		return ListPageResult{}, protocol.NewError("dshremote.invalid_request", "invalid sessions.list pagination", false)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := s.currentClient()
	if client == nil {
		return ListPageResult{}, protocol.NewError("dshremote.unavailable", "DSH remote service is unavailable", true)
	}
	result, err := client.ListSessionsPage(ctx, offset, limit)
	if err != nil {
		return ListPageResult{}, s.mapError(client, err)
	}
	return result, nil
}

// Snapshot implements dshremote.v1 sessions.snapshot. It reads only the
// opening snapshot and cancels the follow stream immediately.
func (s *Service) Snapshot(ctx context.Context, sessionID string, maxMessages int) (SnapshotResult, error) {
	if !validSessionID(sessionID) || maxMessages < 1 || maxMessages > PlatformMaxMaxMessages {
		return SnapshotResult{}, protocol.NewError("dshremote.invalid_request", "invalid sessions.snapshot parameters", false)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := s.currentClient()
	if client == nil {
		return SnapshotResult{}, protocol.NewError("dshremote.unavailable", "DSH remote service is unavailable", true)
	}
	result, err := client.Snapshot(ctx, sessionID, maxMessages)
	if err != nil {
		return SnapshotResult{}, s.mapError(client, err)
	}
	return result, nil
}

// mapError converts internal DSH errors to fixed protocol errors. Raw DSH
// messages are never forwarded. Availability/shape failures also drop the
// current client so the loop re-probes the registered proxy.
func (s *Service) mapError(client *Client, err error) error {
	var remote *RemoteError
	if errors.As(err, &remote) {
		switch remote.Code {
		case "session/not-found":
			return protocol.NewError("dshremote.session_not_found", "DSH session was not found", false)
		case "session/agent-busy":
			return protocol.NewError("dshremote.unsupported", "DSH session address is not supported", false)
		}
		s.degrade(client)
		return protocol.NewError("dshremote.unavailable", "DSH remote service is unavailable", true)
	}
	var protocolErr *ProtocolError
	if errors.As(err, &protocolErr) {
		s.degrade(client)
		return protocol.NewError("dshremote.unsupported", "DSH response shape is not supported", false)
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		s.degrade(client)
		return protocol.NewError("dshremote.unavailable", "DSH remote service is unavailable", true)
	}
	// Network failures, timeouts and caller cancellation are all reported as
	// unavailable without exposing the underlying error text. A caller cancel
	// does not need to poison a healthy client; everything else does.
	if errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return protocol.NewError("dshremote.unavailable", "DSH remote request was canceled", true)
	}
	s.degrade(client)
	return protocol.NewError("dshremote.unavailable", "DSH remote service is unavailable", true)
}

// Close stops probe/retry goroutines, cancels in-flight probes and drops the
// client. It is idempotent and never stops the DSH process.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.ready = false
	s.client = nil
	s.target = ""
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	s.probeWG.Wait()
}

// ValidSessionID exposes the protocol session id grammar for the kernel's
// strict parameter validation.
func ValidSessionID(value string) bool { return validSessionID(value) }
