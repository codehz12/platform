// Package traffic counts loopback HTTP/WS payload bytes per listener so
// operators can inspect network usage on the server. It never inspects or logs
// payloads, paths, tokens, or device data.
package traffic

import (
	"context"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultInterval is how often Run emits an active traffic summary.
const DefaultInterval = 60 * time.Second

// Sample is a point-in-time count for one listener or connection.
type Sample struct {
	RXBytes           int64
	TXBytes           int64
	ActiveConnections int64
	TotalConnections  int64
}

// Counter tracks bytes and connections for one named listener.
type Counter struct {
	name       string
	rxBytes    atomic.Int64
	txBytes    atomic.Int64
	active     atomic.Int64
	totalConns atomic.Int64
}

// Name returns the listener label used in log attributes.
func (c *Counter) Name() string { return c.name }

// Snapshot returns cumulative counters plus the current active connection count.
func (c *Counter) Snapshot() Sample {
	return Sample{
		RXBytes:           c.rxBytes.Load(),
		TXBytes:           c.txBytes.Load(),
		ActiveConnections: c.active.Load(),
		TotalConnections:  c.totalConns.Load(),
	}
}

type countingConn struct {
	net.Conn
	counter *Counter
	once    sync.Once
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.counter.rxBytes.Add(int64(n))
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.counter.txBytes.Add(int64(n))
	}
	return n, err
}

func (c *countingConn) Close() error {
	c.once.Do(func() { c.counter.active.Add(-1) })
	return c.Conn.Close()
}

type countingListener struct {
	net.Listener
	counter *Counter
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.counter.active.Add(1)
	l.counter.totalConns.Add(1)
	return &countingConn{Conn: conn, counter: l.counter}, nil
}

// Registry owns named listener counters and emits periodic summaries. It is
// safe for concurrent use.
type Registry struct {
	mu       sync.RWMutex
	counters []*Counter
	byName   map[string]*Counter
}

// NewRegistry creates an empty traffic counter registry.
func NewRegistry() *Registry {
	return &Registry{byName: make(map[string]*Counter)}
}

// WrapListener wraps ln so accepted connections count read/write payload bytes
// at this process boundary. The returned listener preserves Accept behavior.
func (r *Registry) WrapListener(name string, ln net.Listener) net.Listener {
	if r == nil || ln == nil {
		return ln
	}
	if name == "" {
		name = "listener"
	}
	r.mu.Lock()
	c := r.byName[name]
	if c == nil {
		c = &Counter{name: name}
		r.byName[name] = c
		r.counters = append(r.counters, c)
	}
	r.mu.Unlock()
	return &countingListener{Listener: ln, counter: c}
}

// Snapshot returns a copy of all named counter samples in registration order.
func (r *Registry) Snapshot() map[string]Sample {
	out := make(map[string]Sample)
	if r == nil {
		return out
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, c := range r.counters {
		out[c.name] = c.Snapshot()
	}
	return out
}

// Run emits deltas for listeners that saw traffic or new connections each
// interval, and a final cumulative delta when ctx ends. It returns when ctx ends.
func (r *Registry) Run(ctx context.Context, logger *slog.Logger, interval time.Duration) {
	if r == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	if interval <= 0 {
		interval = DefaultInterval
	}
	// Start from zero so the first summary includes traffic that happened
	// between listener setup and Run starting.
	prev := make(map[string]Sample)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			r.logDelta(logger, "traffic final summary", interval, prev)
			return
		case <-ticker.C:
			prev = r.logDelta(logger, "traffic summary", interval, prev)
		}
	}
}

func (r *Registry) logDelta(logger *slog.Logger, message string, interval time.Duration, prev map[string]Sample) map[string]Sample {
	r.mu.RLock()
	counters := append([]*Counter(nil), r.counters...)
	r.mu.RUnlock()
	next := make(map[string]Sample, len(counters))
	attrs := []any{"interval_seconds", int64(interval / time.Second)}
	active := false
	for _, c := range counters {
		cur := c.Snapshot()
		next[c.name] = cur
		before := prev[c.name]
		rx := cur.RXBytes - before.RXBytes
		tx := cur.TXBytes - before.TXBytes
		newConns := cur.TotalConnections - before.TotalConnections
		if rx == 0 && tx == 0 && newConns == 0 {
			continue
		}
		active = true
		attrs = append(attrs,
			c.name+"_rx_bytes", rx,
			c.name+"_tx_bytes", tx,
			c.name+"_new_connections", newConns,
			c.name+"_active_connections", cur.ActiveConnections,
		)
	}
	if active {
		logger.Info(message, attrs...)
	} else if message == "traffic final summary" {
		// Always record one final line at shutdown, even when idle.
		logger.Info(message, attrs...)
	}
	return next
}

// FormatBytes is a small helper for tests and text logs: plain decimal bytes.
func FormatBytes(n int64) string { return strconv.FormatInt(n, 10) + "B" }
