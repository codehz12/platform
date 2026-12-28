package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const cdpWriteTimeout = 10 * time.Second

// cdpReadLimit bounds one CDP WebSocket message. Screenshot responses carry
// base64 JPEG (up to ~80 KiB for a 60 KiB payload), and browser events can be
// larger than the library's 32 KiB default. The default caused readLoop to
// fail with "read limited at 32769 bytes" on ordinary pages, closing CDP and
// surfacing as browser.not_ready/timeout.
const cdpReadLimit = 2 << 20

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *cdpError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpMessage struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpEvent struct {
	Method string
	Params json.RawMessage
}

var (
	errCDPTimeout = errors.New("browser: cdp timeout")
	errCDPClosed  = errors.New("browser: cdp connection closed")
)

type cdpSubscription struct {
	id      int
	methods map[string]struct{}
	ch      chan cdpEvent
}

// cdpClient is a minimal CDP client: it matches responses to requests by id,
// fans events out to subscriptions, and fails all waiters when the socket
// closes. A single goroutine reads the WebSocket; writes are serialized.
type cdpClient struct {
	conn *websocket.Conn

	writeMu sync.Mutex

	mu        sync.Mutex
	nextID    int64
	pending   map[int64]chan *cdpMessage
	subs      map[int]*cdpSubscription
	nextSub   int
	closed    chan struct{}
	closeOnce sync.Once
}

func newCDPClient(conn *websocket.Conn) *cdpClient {
	conn.SetReadLimit(cdpReadLimit)
	c := &cdpClient{
		conn:    conn,
		pending: make(map[int64]chan *cdpMessage),
		subs:    make(map[int]*cdpSubscription),
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *cdpClient) readLoop() {
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			c.fail()
			return
		}
		var msg cdpMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- &msg
			}
			continue
		}
		if msg.Method == "" {
			continue
		}
		c.mu.Lock()
		subs := make([]*cdpSubscription, 0, len(c.subs))
		for _, s := range c.subs {
			subs = append(subs, s)
		}
		c.mu.Unlock()
		for _, s := range subs {
			if _, ok := s.methods[msg.Method]; !ok {
				continue
			}
			select {
			case s.ch <- cdpEvent{Method: msg.Method, Params: msg.Params}:
			default:
				// A slow subscriber should not block the CDP reader. Navigation
				// subscribers only need a handful of recent lifecycle events.
			}
		}
	}
}

// call sends one CDP command and waits for its matching response or ctx.
func (c *cdpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	select {
	case <-c.closed:
		c.mu.Unlock()
		return nil, errCDPClosed
	default:
	}
	c.nextID++
	id := c.nextID
	ch := make(chan *cdpMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	payload, err := json.Marshal(struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{ID: id, Method: method, Params: params})
	if err != nil {
		c.removePending(id)
		return nil, err
	}
	writeCtx, cancel := context.WithTimeout(ctx, cdpWriteTimeout)
	c.writeMu.Lock()
	err = c.conn.Write(writeCtx, websocket.MessageText, payload)
	c.writeMu.Unlock()
	cancel()
	if err != nil {
		c.removePending(id)
		c.fail()
		return nil, errCDPClosed
	}

	select {
	case msg := <-ch:
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	case <-ctx.Done():
		c.removePending(id)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errCDPTimeout
		}
		return nil, ctx.Err()
	case <-c.closed:
		c.removePending(id)
		return nil, errCDPClosed
	}
}

func (c *cdpClient) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *cdpClient) subscribe(methods ...string) *cdpSubscription {
	s := &cdpSubscription{
		methods: make(map[string]struct{}, len(methods)),
		ch:      make(chan cdpEvent, 256),
	}
	for _, m := range methods {
		s.methods[m] = struct{}{}
	}
	c.mu.Lock()
	c.nextSub++
	s.id = c.nextSub
	c.subs[s.id] = s
	c.mu.Unlock()
	return s
}

func (c *cdpClient) unsubscribe(s *cdpSubscription) {
	if s == nil {
		return
	}
	c.mu.Lock()
	delete(c.subs, s.id)
	c.mu.Unlock()
}

func (c *cdpClient) close() {
	c.fail()
}

func (c *cdpClient) fail() {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.conn.CloseNow()
	})
}
