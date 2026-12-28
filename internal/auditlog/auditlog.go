// Package auditlog implements the bounded append-only audit trail for
// mutating management operations (Wave 12, design/server/admin.md §8).
//
// Events are stored as one JSON object per line in a single file (for example
// <stateDir>/audit.jsonl). The in-memory and on-disk history is bounded by a
// maximum event count and approximate byte size; older events are dropped and
// the file is atomically rewritten when the bounds are exceeded. A missing
// file is an empty history. Invalid lines are skipped with a warning when the
// file is loaded. Write failures are logged as warnings and never propagate
// into the management operation that triggered the audit event.
//
// Event values contain only structured metadata. Callers must not put URLs,
// file names/paths, device names, tokens, cookies, pairing codes, keys or
// payload/body content into any field.
package auditlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxEvents is the default retained event limit.
	DefaultMaxEvents = 500
	// DefaultMaxBytes is the default approximate retained-history size.
	DefaultMaxBytes int64 = 1 << 20

	fileMode = 0o600
	dirMode  = 0o700
)

// Event is one management audit record. The required fields (id, tsMs, op,
// source, deviceId, ok, code) are always serialized; optional fields are
// omitted when empty. ID and TsMs are assigned by Log.Append when zero.
type Event struct {
	ID       uint64 `json:"id"`
	TsMs     int64  `json:"tsMs"`
	Op       string `json:"op"`
	Source   string `json:"source"`
	DeviceID string `json:"deviceId"`
	Ok       bool   `json:"ok"`
	Code     string `json:"code"`

	AccessMode        string `json:"accessMode,omitempty"`
	EffectiveRole     string `json:"effectiveRole,omitempty"`
	TargetDeviceID    string `json:"targetDeviceId,omitempty"`
	TargetWorkspaceID string `json:"targetWorkspaceId,omitempty"`
	TargetPluginID    string `json:"targetPluginId,omitempty"`
	TargetJobID       string `json:"targetJobId,omitempty"`
}

// Options configures a Log. Zero values use the package defaults.
type Options struct {
	Logger *slog.Logger
	// Now overrides the clock used for events appended without a timestamp.
	Now func() time.Time
	// MaxEvents bounds the number of retained events (default 500).
	MaxEvents int
	// MaxBytes bounds the approximate retained history size (default 1 MiB).
	MaxBytes int64
}

// Log is a bounded JSONL audit history. It is safe for concurrent use.
type Log struct {
	path string
	log  *slog.Logger
	now  func() time.Time

	maxEvents int
	maxBytes  int64

	mu           sync.Mutex
	events       []Event
	sizes        []int
	totalBytes   int64
	nextID       uint64
	needsRewrite bool
	closed       bool
}

// Open opens or creates the audit log at path, loads the retained events and
// enforces the configured bounds. A read error or an unusable path is returned
// to the caller (platformd treats it as a startup failure). Invalid individual
// lines are skipped with a warning.
func Open(path string, opts Options) (*Log, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("auditlog: path is required")
	}
	maxEvents := opts.MaxEvents
	if maxEvents <= 0 {
		maxEvents = DefaultMaxEvents
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("auditlog: create directory: %w", err)
	}
	// Open with read+write to fail closed at startup when the file cannot be
	// read or written. 0600 applies when the file is created.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, fileMode)
	if err != nil {
		return nil, fmt.Errorf("auditlog: open file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("auditlog: close file: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auditlog: read file: %w", err)
	}

	l := &Log{
		path:      path,
		log:       logger,
		now:       now,
		maxEvents: maxEvents,
		maxBytes:  maxBytes,
	}
	trimmed := l.loadLocked(data)
	if trimmed {
		if err := l.rewriteLocked(); err != nil {
			// The in-memory history is still usable; retry on the next append
			// or Close. Degraded persistence must not discard the loaded data.
			l.needsRewrite = true
			l.warn("audit log: rewrite after load failed", "error", err)
		}
	}
	return l, nil
}

// Append records one event. The log assigns a monotonically increasing ID and
// fills TsMs from the clock when it is zero. On a disk write failure the event
// remains in the in-memory history (so the timeline still shows it), a warning
// is logged, and the error is returned to the caller for observability. The
// next successful append or Close rewrites the full retained history to
// recover from the failure.
func (l *Log) Append(ev Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		err := errors.New("auditlog: log is closed")
		l.warn("audit log: append after close", "error", err)
		return err
	}
	l.nextID++
	ev.ID = l.nextID
	if ev.TsMs <= 0 {
		ev.TsMs = l.now().UnixMilli()
	}
	line, err := json.Marshal(ev)
	if err != nil {
		// Event only contains JSON-safe scalar fields; this is defensive.
		l.warn("audit log: encode event failed", "error", err)
		return err
	}
	l.events = append(l.events, ev)
	l.sizes = append(l.sizes, len(line)+1)
	l.totalBytes += int64(len(line) + 1)
	trimmed := l.trimLocked()

	if l.needsRewrite || trimmed {
		if err := l.rewriteLocked(); err != nil {
			l.needsRewrite = true
			l.warn("audit log: rewrite failed", "error", err)
			return err
		}
		l.needsRewrite = false
		return nil
	}
	if err := l.appendLineLocked(line); err != nil {
		l.needsRewrite = true
		l.warn("audit log: append failed", "error", err)
		return err
	}
	return nil
}

// List returns retained events newest first: tsMs descending, then id
// descending. A limit <= 0 returns every retained event. The returned slice is
// a copy.
func (l *Log) List(limit int) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Event, len(l.events))
	copy(out, l.events)
	sort.Slice(out, func(i, j int) bool {
		if out[i].TsMs != out[j].TsMs {
			return out[i].TsMs > out[j].TsMs
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []Event{}
	}
	return out
}

// Close flushes a pending full rewrite and marks the log closed. It is
// idempotent. Appended events are written synchronously, so no separate flush
// is normally required; Close is the last chance to recover a failed rewrite.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.needsRewrite {
		if err := l.rewriteLocked(); err != nil {
			l.needsRewrite = true
			l.warn("audit log: flush failed", "error", err)
			return err
		}
		l.needsRewrite = false
	}
	return nil
}

// Shutdown implements the optional shutdown hook used by platformd; it closes
// the log. The context is accepted for interface symmetry.
func (l *Log) Shutdown(ctx context.Context) error {
	_ = ctx
	return l.Close()
}

func (l *Log) loadLocked(data []byte) (trimmed bool) {
	if len(data) == 0 {
		return false
	}
	lines := bytes.Split(data, []byte{'\n'})
	for i, raw := range lines {
		raw = bytes.TrimSuffix(raw, []byte{'\r'})
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil || !validStoredEvent(ev) {
			// Never include the raw line: it could contain unexpected content.
			l.warn("audit log: skipping invalid line", "line", i+1)
			continue
		}
		l.events = append(l.events, ev)
		l.sizes = append(l.sizes, len(raw)+1)
		l.totalBytes += int64(len(raw) + 1)
		if ev.ID > l.nextID {
			l.nextID = ev.ID
		}
	}
	return l.trimLocked()
}

func validStoredEvent(ev Event) bool {
	return ev.ID > 0 && ev.TsMs > 0 && ev.Op != ""
}

func (l *Log) trimLocked() bool {
	trimmed := false
	for len(l.events) > l.maxEvents {
		l.dropOldestLocked()
		trimmed = true
	}
	for l.totalBytes > l.maxBytes && len(l.events) > 1 {
		l.dropOldestLocked()
		trimmed = true
	}
	return trimmed
}

func (l *Log) dropOldestLocked() {
	if len(l.events) == 0 {
		return
	}
	l.totalBytes -= int64(l.sizes[0])
	l.events = l.events[1:]
	l.sizes = l.sizes[1:]
}

func (l *Log) appendLineLocked(line []byte) error {
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, fileMode)
	if err != nil {
		return err
	}
	buf := make([]byte, 0, len(line)+1)
	buf = append(buf, line...)
	buf = append(buf, '\n')
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (l *Log) rewriteLocked() error {
	dir := filepath.Dir(l.path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, ev := range l.events {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(dir, ".audit-*.tmp")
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
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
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
	if err := os.Rename(tmpName, l.path); err != nil {
		return err
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func (l *Log) warn(msg string, attrs ...any) {
	if l.log != nil {
		l.log.Warn(msg, attrs...)
	}
}
