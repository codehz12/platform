// Package hostterm implements the optional hostterm.v1 capability: it
// discovers the current user's tmux/GNU screen sessions and attaches a fresh
// mux client PTY for each View. It never creates, stops or kills host sessions.
package hostterm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"sort"
	"sync"
	"syscall"
	"time"

	creackpty "github.com/creack/pty"

	"platform/pkg/pluginkit"
)

const (
	pluginID         = "hostterm"
	pluginVersion    = "1.0.0"
	pluginCapability = "hostterm.v1"

	contentOutput = "hostterm.output"
	contentInput  = "hostterm.input"
	contentExit   = "hostterm.exit"
	ackCumulative = "cumulative"

	dirServerToClient pluginkit.Direction = "server->client"
	dirClientToServer pluginkit.Direction = "client->server"

	modeDelta pluginkit.Mode = "delta"
	modeReset pluginkit.Mode = "reset"
	modeEnd   pluginkit.Mode = "end"

	outputRetentionBytes = 1 << 20
	outputReadChunk      = 32 * 1024
	cleanupWriteTimeout  = 2 * time.Second
	processStopGrace     = 2 * time.Second
)

// newWithAdapters constructs a plugin from resolved adapters. It is also the
// test seam for injecting fake adapters.
func newWithAdapters(adapters []sourceAdapter) *plugin {
	p := &plugin{
		adapters:    adapters,
		bySource:    make(map[string]sourceAdapter, len(adapters)),
		byKey:       make(map[string]string),
		byID:        make(map[string]sessionRef),
		registered:  make(map[string]bool),
		attachments: make(map[string]*attachment),
		byStream:    make(map[string]*attachment),
	}
	for _, adapter := range adapters {
		if adapter != nil {
			p.bySource[adapter.Source()] = adapter
		}
	}
	if len(p.bySource) > 0 {
		p.caps = []string{pluginCapability}
	}
	return p
}

// New resolves the configured sources (tmux/screen) against the current PATH.
// When no adapter executable is available the plugin deliberately reports no
// capabilities, so the SDK fails before handshake and the kernel never
// advertises hostterm.v1.
func New(sources []string) pluginkit.Plugin {
	adapters := resolveAdapters(sources, exec.LookPath)
	return newWithAdapters(adapters)
}

type sessionRef struct {
	source string
	key    string
}

type attachment struct {
	id         string
	instanceID string
	outID      string
	inID       string
	cmd        *exec.Cmd
	ptmx       *os.File
	ctx        context.Context
	cancel     context.CancelFunc
	waitDone   chan struct{}

	outMu     sync.Mutex
	outClosed bool
	inMu      sync.Mutex
	closeOnce sync.Once
}

type plugin struct {
	mu   sync.Mutex
	opMu sync.Mutex

	adapters []sourceAdapter
	bySource map[string]sourceAdapter
	caps     []string

	host      pluginkit.Host
	sessionID string

	initialized  bool
	shuttingDown bool
	baseCtx      context.Context
	baseCancel   context.CancelFunc

	byKey      map[string]string
	byID       map[string]sessionRef
	registered map[string]bool

	attachments map[string]*attachment
	byStream    map[string]*attachment

	pumpWG       sync.WaitGroup
	stopWG       sync.WaitGroup
	shutdownDone chan struct{}
}

var _ pluginkit.Plugin = (*plugin)(nil)
var _ pluginkit.NoticeHandler = (*plugin)(nil)

func (*plugin) PluginID() string { return pluginID }
func (*plugin) Version() string  { return pluginVersion }
func (p *plugin) Capabilities() []string {
	if p == nil || len(p.caps) == 0 {
		return nil
	}
	return append([]string(nil), p.caps...)
}

func (p *plugin) Init(ctx context.Context, host pluginkit.Host) error {
	if host == nil {
		return errInternal("hostterm: host is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(p.bySource) == 0 {
		return errUnavailable("hostterm: no supported host session adapter is available")
	}
	p.mu.Lock()
	if p.initialized {
		p.mu.Unlock()
		return errInternal("hostterm: plugin is already initialized")
	}
	p.mu.Unlock()

	sessionID, _, err := host.SessionGet(ctx)
	if err != nil {
		return err
	}
	if sessionID == "" {
		return errInternal("hostterm: session id is empty")
	}

	p.mu.Lock()
	if p.initialized {
		p.mu.Unlock()
		return errInternal("hostterm: plugin is already initialized")
	}
	p.host = host
	p.sessionID = sessionID
	p.baseCtx, p.baseCancel = context.WithCancel(context.Background())
	p.initialized = true
	p.mu.Unlock()
	return nil
}

func (p *plugin) checkReady(sessionID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.initialized {
		return errInternal("hostterm: plugin is not initialized")
	}
	if p.shuttingDown {
		return errInternal("hostterm: plugin is shutting down")
	}
	if sessionID != "" && p.sessionID != "" && sessionID != p.sessionID {
		return errPermissionDenied()
	}
	return nil
}

func (p *plugin) HandleRequest(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.checkReady(req.SessionID); err != nil {
		return pluginkit.Result{}, err
	}
	switch req.Op {
	case "list":
		return p.opList(ctx)
	case "attach":
		return p.opAttach(ctx, req)
	case "resize":
		return p.opResize(ctx, req)
	case "detach":
		return p.opDetach(req)
	default:
		return pluginkit.Result{}, errProtocolUnsupported("hostterm: unsupported operation")
	}
}

// --- list --------------------------------------------------------------------

type listEntry struct {
	id  string
	s   hostSession
	new bool
}

func (p *plugin) opList(ctx context.Context) (pluginkit.Result, error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("hostterm: plugin is shutting down")
	}
	adapters := append([]sourceAdapter(nil), p.adapters...)
	p.mu.Unlock()

	if len(adapters) == 0 {
		return pluginkit.Result{}, errUnavailable("hostterm: no supported host session adapter is available")
	}
	var sessions []hostSession
	for _, adapter := range adapters {
		if adapter == nil {
			continue
		}
		found, err := adapter.List(ctx)
		if err != nil {
			if pe, ok := err.(*pluginkit.Error); ok {
				return pluginkit.Result{}, pe
			}
			return pluginkit.Result{}, errUnavailable("hostterm: host session enumeration failed")
		}
		sessions = append(sessions, found...)
	}

	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("hostterm: plugin is shutting down")
	}
	entries := make([]listEntry, 0, len(sessions))
	for _, s := range sessions {
		key := s.Source + "\x00" + s.Key
		id, ok := p.byKey[key]
		if !ok {
			var err error
			id, err = newOpaqueID("ht-")
			if err != nil {
				p.mu.Unlock()
				return pluginkit.Result{}, errInternal("hostterm: failed to allocate session reference")
			}
			p.byKey[key] = id
			p.byID[id] = sessionRef{source: s.Source, key: s.Key}
		}
		entries = append(entries, listEntry{id: id, s: s, new: !p.registered[id]})
	}
	p.mu.Unlock()

	// Register newly discovered references with the kernel before exposing
	// them. Instance ids stay stable for the lifetime of this plugin process.
	for i := range entries {
		if !entries[i].new {
			continue
		}
		if err := p.host.InstanceRegister(ctx, pluginCapability, entries[i].id); err != nil {
			return pluginkit.Result{}, errUnavailable("hostterm: failed to register session reference")
		}
		p.mu.Lock()
		p.registered[entries[i].id] = true
		p.mu.Unlock()
		entries[i].new = false
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.s.Source != b.s.Source {
			return a.s.Source < b.s.Source
		}
		ac, bc := entryCreatedAt(a.s), entryCreatedAt(b.s)
		if ac != bc {
			return ac < bc
		}
		return a.id < b.id
	})
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		m := map[string]any{
			"instanceId": e.id,
			"source":     e.s.Source,
			"name":       e.s.Name,
			"cols":       clampDimension(e.s.Cols),
			"rows":       clampDimension(e.s.Rows),
		}
		if e.s.Cwd != "" {
			m["cwd"] = e.s.Cwd
		}
		if e.s.HasCreated && e.s.CreatedAtMs > 0 {
			m["createdAtMs"] = e.s.CreatedAtMs
		}
		if e.s.HasAttached {
			m["attachedClients"] = e.s.AttachedClients
		}
		out = append(out, m)
	}
	return pluginkit.Result{Result: map[string]any{"sessions": out}}, nil
}

func entryCreatedAt(s hostSession) int64 {
	if !s.HasCreated || s.CreatedAtMs <= 0 {
		return math.MaxInt64
	}
	return s.CreatedAtMs
}

// --- attach / resize / detach ------------------------------------------------

func (p *plugin) opAttach(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		return pluginkit.Result{}, errInternal("hostterm: plugin is shutting down")
	}
	ref, ok := p.byID[req.InstanceID]
	adapter := p.bySource[ref.source]
	p.mu.Unlock()
	if !ok || adapter == nil {
		return pluginkit.Result{}, errSessionNotFound()
	}

	// Re-enumerate right before attach: the client-supplied id must match a
	// session currently reported by the same adapter, and we never pass raw
	// client text to the mux command.
	sessions, err := adapter.List(ctx)
	if err != nil {
		if pe, ok := err.(*pluginkit.Error); ok {
			return pluginkit.Result{}, pe
		}
		return pluginkit.Result{}, errUnavailable("hostterm: host session enumeration failed")
	}
	var session *hostSession
	for i := range sessions {
		if sessions[i].Key == ref.key {
			session = &sessions[i]
			break
		}
	}
	if session == nil {
		return pluginkit.Result{}, errSessionNotFound()
	}

	cols, _, colsErr := parseDimension(req.Params, "cols", session.Cols)
	if colsErr != nil {
		return pluginkit.Result{}, colsErr
	}
	rows, _, rowsErr := parseDimension(req.Params, "rows", session.Rows)
	if rowsErr != nil {
		return pluginkit.Result{}, rowsErr
	}
	if cols < minDimension || cols > maxDimension || rows < minDimension || rows > maxDimension {
		return pluginkit.Result{}, errInvalidSize("hostterm: cols/rows must be integers between 1 and 1000")
	}

	spec, specErr := adapter.AttachSpec(*session)
	if specErr != nil {
		if pe, ok := specErr.(*pluginkit.Error); ok {
			return pluginkit.Result{}, pe
		}
		return pluginkit.Result{}, errSessionNotFound()
	}
	cmd := exec.Command(spec.path, spec.args...)
	cmd.Env = muxEnv()
	ptmx, startErr := creackpty.StartWithSize(cmd, &creackpty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if startErr != nil {
		return pluginkit.Result{}, errAttachFailed()
	}

	attachmentID, idErr := newOpaqueID("ha-")
	if idErr != nil {
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		return pluginkit.Result{}, errInternal("hostterm: failed to allocate attachment id")
	}

	outID, err := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability:     pluginCapability,
		InstanceID:     req.InstanceID,
		Direction:      dirServerToClient,
		Content:        contentOutput,
		RetentionBytes: outputRetentionBytes,
	})
	if err != nil {
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		return pluginkit.Result{}, errUnavailable("hostterm: failed to open attachment output stream")
	}
	inID, err := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability: pluginCapability,
		InstanceID: req.InstanceID,
		Direction:  dirClientToServer,
		Content:    contentInput,
	})
	if err != nil {
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		return pluginkit.Result{}, errUnavailable("hostterm: failed to open attachment input stream")
	}

	// The first output frame is always reset; mux redraw follows as deltas.
	if _, err := p.host.StreamWrite(ctx, pluginkit.WriteRequest{
		StreamID: outID,
		Mode:     modeReset,
		Content:  contentOutput,
	}); err != nil {
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		return pluginkit.Result{}, errAttachFailed()
	}

	attCtx, cancel := context.WithCancel(p.baseCtx)
	att := &attachment{
		id:         attachmentID,
		instanceID: req.InstanceID,
		outID:      outID,
		inID:       inID,
		cmd:        cmd,
		ptmx:       ptmx,
		ctx:        attCtx,
		cancel:     cancel,
		waitDone:   make(chan struct{}),
	}
	// Start the wait goroutine before registering so a fast exit is reaped.
	go func() {
		_ = cmd.Wait()
		close(att.waitDone)
	}()
	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		cancel()
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		return pluginkit.Result{}, errInternal("hostterm: plugin is shutting down")
	}
	p.attachments[attachmentID] = att
	p.byStream[outID] = att
	p.byStream[inID] = att
	p.mu.Unlock()

	p.pumpWG.Add(1)
	go func() {
		defer p.pumpWG.Done()
		p.pump(att)
	}()
	return pluginkit.Result{Result: map[string]any{
		"cols":         cols,
		"rows":         rows,
		"attachmentId": attachmentID,
		"streams": map[string]any{
			"output": streamDescriptor(outID, dirServerToClient, contentOutput),
			"input":  streamDescriptor(inID, dirClientToServer, contentInput),
		},
	}}, nil
}

func (p *plugin) opResize(ctx context.Context, req pluginkit.Request) (pluginkit.Result, error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	attachmentID, ok := stringParam(req.Params, "attachmentId")
	if !ok {
		return pluginkit.Result{}, errAttachmentNotFound()
	}
	cols, err := parseRequiredDimension(req.Params, "cols")
	if err != nil {
		return pluginkit.Result{}, err
	}
	rows, err := parseRequiredDimension(req.Params, "rows")
	if err != nil {
		return pluginkit.Result{}, err
	}
	p.mu.Lock()
	att := p.attachments[attachmentID]
	if att != nil && att.instanceID != req.InstanceID {
		att = nil
	}
	p.mu.Unlock()
	if att == nil {
		return pluginkit.Result{}, errAttachmentNotFound()
	}
	if err := creackpty.Setsize(att.ptmx, &creackpty.Winsize{Rows: uint16(rows), Cols: uint16(cols)}); err != nil {
		return pluginkit.Result{}, errAttachmentNotFound()
	}
	return pluginkit.Result{Result: map[string]any{"cols": cols, "rows": rows}}, nil
}

func (p *plugin) opDetach(req pluginkit.Request) (pluginkit.Result, error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	attachmentID, ok := stringParam(req.Params, "attachmentId")
	if !ok {
		return pluginkit.Result{Result: map[string]any{"detached": true}}, nil
	}
	p.mu.Lock()
	att := p.attachments[attachmentID]
	if att != nil && att.instanceID != req.InstanceID {
		att = nil
	}
	p.mu.Unlock()
	if att != nil {
		p.finishAttachment(att, "detached")
	}
	return pluginkit.Result{Result: map[string]any{"detached": true}}, nil
}

// --- streams and attachment lifecycle ---------------------------------------

func (p *plugin) pump(att *attachment) {
	buf := make([]byte, outputReadChunk)
	for {
		n, err := att.ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if !p.writeDelta(att, chunk) {
				return
			}
		}
		if err != nil {
			p.finishAttachment(att, "session_ended")
			return
		}
	}
}

func (p *plugin) writeDelta(att *attachment, chunk []byte) bool {
	att.outMu.Lock()
	if att.outClosed {
		att.outMu.Unlock()
		return false
	}
	_, err := p.host.StreamWrite(att.ctx, pluginkit.WriteRequest{
		StreamID: att.outID,
		Mode:     modeDelta,
		Content:  contentOutput,
		Payload:  chunk,
	})
	att.outMu.Unlock()
	if err != nil {
		if att.ctx.Err() == nil {
			p.finishAttachment(att, "detached")
		}
		return false
	}
	return true
}

// finishAttachment is idempotent. It releases only this attachment's mux
// client PTY and streams; it never sends a command that could end the host
// session itself.
func (p *plugin) finishAttachment(att *attachment, reason string) {
	if att == nil {
		return
	}
	att.closeOnce.Do(func() {
		p.mu.Lock()
		if cur, ok := p.attachments[att.id]; ok && cur == att {
			delete(p.attachments, att.id)
		}
		for _, streamID := range []string{att.outID, att.inID} {
			if cur, ok := p.byStream[streamID]; ok && cur == att {
				delete(p.byStream, streamID)
			}
		}
		p.mu.Unlock()

		att.cancel()
		if att.ptmx != nil {
			_ = att.ptmx.Close()
		}
		if att.cmd != nil && att.cmd.Process != nil {
			p.stopWG.Add(1)
			go func() {
				defer p.stopWG.Done()
				p.stopMuxClient(att)
			}()
		}

		// Serialize the final end frame with any in-flight delta writes.
		att.outMu.Lock()
		if !att.outClosed {
			att.outClosed = true
			ctx, cancel := context.WithTimeout(context.Background(), cleanupWriteTimeout)
			_, _ = p.host.StreamWrite(ctx, pluginkit.WriteRequest{
				StreamID: att.outID,
				Mode:     modeEnd,
				Content:  contentExit,
				Payload:  exitPayload(reason),
			})
			cancel()
		}
		att.outMu.Unlock()
	})
}

func (p *plugin) stopMuxClient(att *attachment) {
	if att.cmd == nil || att.cmd.Process == nil {
		select {
		case <-att.waitDone:
		case <-time.After(processStopGrace):
		}
		return
	}
	_ = att.cmd.Process.Signal(syscall.SIGHUP)
	select {
	case <-att.waitDone:
		return
	case <-time.After(processStopGrace):
	}
	_ = att.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-att.waitDone:
		return
	case <-time.After(processStopGrace):
	}
	_ = att.cmd.Process.Kill()
	<-att.waitDone
}

func (p *plugin) Apply(ctx context.Context, frame pluginkit.ApplyFrame) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		return errInternal("hostterm: plugin is shutting down")
	}
	att := p.byStream[frame.StreamID]
	if att == nil || att.inID != frame.StreamID {
		p.mu.Unlock()
		return &pluginkit.Error{Code: "stream.not_found", Message: "hostterm: input stream not found", Retryable: false}
	}
	p.mu.Unlock()
	if frame.Mode == modeEnd {
		return errProtocolBadFrame("hostterm: hostterm.input does not accept end frames")
	}
	if len(frame.Payload) == 0 {
		return nil
	}
	att.inMu.Lock()
	err := writeAll(att.ptmx, frame.Payload)
	att.inMu.Unlock()
	if err != nil {
		if att.ctx.Err() == nil {
			p.finishAttachment(att, "client_exited")
		}
		return &pluginkit.Error{Code: "stream.closed", Message: "hostterm: attachment input is closed", Retryable: false}
	}
	return nil
}

// HandleNotice implements the optional pluginkit.NoticeHandler so a closed or
// expired stream releases the corresponding mux client promptly rather than
// leaving an extra attached client on the host session.
func (p *plugin) HandleNotice(ctx context.Context, method string, params []byte) error {
	_ = ctx
	if method != "plugin.stream.closed" {
		return errProtocolUnsupported("hostterm: unsupported notice")
	}
	var n struct {
		StreamID string `json:"streamId"`
	}
	if err := json.Unmarshal(params, &n); err != nil || n.StreamID == "" {
		return errProtocolBadFrame("hostterm: invalid stream-closed notice")
	}
	p.mu.Lock()
	att := p.byStream[n.StreamID]
	p.mu.Unlock()
	if att != nil {
		p.finishAttachment(att, "detached")
	}
	return nil
}

func (p *plugin) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.shuttingDown {
		done := p.shutdownDone
		p.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	p.mu.Unlock()

	p.opMu.Lock()
	p.mu.Lock()
	if p.shuttingDown {
		done := p.shutdownDone
		p.mu.Unlock()
		p.opMu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	p.shuttingDown = true
	done := make(chan struct{})
	p.shutdownDone = done
	if p.baseCancel != nil {
		p.baseCancel()
	}
	atts := make([]*attachment, 0, len(p.attachments))
	for _, att := range p.attachments {
		atts = append(atts, att)
	}
	p.mu.Unlock()
	p.opMu.Unlock()

	for _, att := range atts {
		p.finishAttachment(att, "detached")
	}
	waitDone := make(chan struct{})
	go func() {
		p.pumpWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-ctx.Done():
		close(done)
		return ctx.Err()
	}
	stopDone := make(chan struct{})
	go func() {
		p.stopWG.Wait()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-ctx.Done():
		close(done)
		return ctx.Err()
	}
	close(done)
	return nil
}

// --- helpers -----------------------------------------------------------------

func exitPayload(reason string) []byte {
	b, err := json.Marshal(struct {
		Reason string `json:"reason"`
	}{Reason: reason})
	if err != nil {
		return []byte(`{"reason":"session_ended"}`)
	}
	return b
}

func streamDescriptor(streamID string, direction pluginkit.Direction, content string) map[string]any {
	return map[string]any{
		"streamId":  streamID,
		"direction": string(direction),
		"content":   content,
		"ack":       ackCumulative,
	}
}

func newOpaqueID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func writeAll(file *os.File, data []byte) error {
	for len(data) > 0 {
		n, err := file.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
