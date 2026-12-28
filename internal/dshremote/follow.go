package dshremote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/coder/websocket"
)

const (
	// DefaultMaxMessages is the default DSH follow snapshot/event bound.
	DefaultMaxMessages = 20
	// MaxMaxMessages caps a follow request and its result.
	MaxMaxMessages = 100

	defaultFollowTimeout = 15 * time.Second
	eventIdleWindow      = 500 * time.Millisecond
	maxWSMessageBytes    = 8 << 20
	maxDataKeys          = 16
)

// FollowRecord is a metadata-only redaction of one DSH session wire event.
// It intentionally never includes the event data value or message text.
type FollowRecord struct {
	Type      string   `json:"type"`
	Seq       int64    `json:"seq"`
	Time      int64    `json:"time,omitempty"`
	DataBytes int      `json:"dataBytes"`
	DataKeys  []string `json:"dataKeys,omitempty"`
}

// FollowResult is the bounded, read-only snapshot plus a small number of
// durable event summaries. It never persists or replays the full session.
type FollowResult struct {
	SessionID  string         `json:"sessionId"`
	Cursor     int64          `json:"cursor"`
	HasMore    bool           `json:"hasMore"`
	Records    []FollowRecord `json:"records"`
	Events     []FollowRecord `json:"events"`
	EventCount int            `json:"eventCount"`
	Truncated  bool           `json:"truncated,omitempty"`
	Ended      bool           `json:"ended,omitempty"`
}

type followRequest struct {
	Address     sessionAddress `json:"address"`
	MaxMessages int            `json:"maxMessages"`
}

type sessionAddress struct {
	Kind            string `json:"kind"`
	SessionID       string `json:"sessionId,omitempty"`
	ParentSessionID string `json:"parentSessionId,omitempty"`
	ChildSessionID  string `json:"childSessionId,omitempty"`
	Mode            string `json:"mode,omitempty"`
}

type followArgs struct {
	Request followRequest `json:"request"`
}

type muxOpenFrame struct {
	Type     string `json:"type"`
	StreamID string `json:"streamId"`
	Endpoint string `json:"endpoint"`
	Payload  struct {
		Args followArgs `json:"args"`
	} `json:"payload"`
}

type muxFrame struct {
	Type     string          `json:"type"`
	StreamID string          `json:"streamId"`
	Value    json.RawMessage `json:"value"`
	Error    *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type rawFollowValue struct {
	Type string `json:"type"`
}

type rawFollowSnapshot struct {
	Type   string `json:"type"`
	Header *struct {
		ID string `json:"id"`
	} `json:"header"`
	Cursor  *int64             `json:"cursor"`
	Records *[]json.RawMessage `json:"records"`
	HasMore *bool              `json:"hasMore"`
}

type rawSessionEvent struct {
	Type string          `json:"type"`
	Seq  *int64          `json:"seq"`
	Time *int64          `json:"time"`
	Data json.RawMessage `json:"data"`
}

type rawSessionHistoryRecord struct {
	Type  string           `json:"type"`
	Event *rawSessionEvent `json:"event"`
}

// FollowSession opens one read-only session/follow stream using the v1
// browser-session cookie, reads the opening snapshot and up to maxMessages
// event summaries, then cancels the stream and closes the WebSocket. It never
// sends prompt/cancel/session-control operations and never writes to DSH.
func (c *Client) FollowSession(ctx context.Context, sessionID string, maxMessages int) (FollowResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !validSessionID(sessionID) {
		return FollowResult{}, errors.New("dshremote: invalid session id")
	}
	if maxMessages <= 0 {
		maxMessages = DefaultMaxMessages
	}
	if maxMessages > MaxMaxMessages {
		maxMessages = MaxMaxMessages
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultFollowTimeout)
		defer cancel()
	}

	wsURL := *c.base
	switch wsURL.Scheme {
	case "http":
		wsURL.Scheme = "ws"
	case "https":
		wsURL.Scheme = "wss"
	default:
		return FollowResult{}, protocolError("unsupported upstream scheme")
	}
	wsURL.Path = "/api/remote.mux"
	wsURL.RawQuery = ""
	wsURL.Fragment = ""

	header := http.Header{}
	header.Set("Origin", c.origin())
	if c.auth != nil {
		cookie, err := c.auth.CookieHeader()
		if err != nil {
			return FollowResult{}, err
		}
		header.Set("Cookie", cookie)
	}
	conn, resp, err := websocket.Dial(ctx, wsURL.String(), &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp != nil {
			status := resp.StatusCode
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			if status != 0 && status != http.StatusSwitchingProtocols {
				return FollowResult{}, &HTTPError{Status: status}
			}
		}
		if ctx.Err() != nil {
			return FollowResult{}, ctx.Err()
		}
		return FollowResult{}, errors.New("dshremote: websocket dial failed")
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(maxWSMessageBytes)

	streamID := "f1"
	open := muxOpenFrame{Type: "open", StreamID: streamID, Endpoint: "session/follow"}
	open.Payload.Args.Request = followRequest{
		Address:     sessionAddress{Kind: "session", SessionID: sessionID},
		MaxMessages: maxMessages,
	}
	openRaw, err := json.Marshal(open)
	if err != nil {
		return FollowResult{}, errors.New("dshremote: cannot encode follow request")
	}
	if err := conn.Write(ctx, websocket.MessageText, openRaw); err != nil {
		if ctx.Err() != nil {
			return FollowResult{}, ctx.Err()
		}
		return FollowResult{}, errors.New("dshremote: websocket write failed")
	}

	result := FollowResult{SessionID: sessionID, Records: []FollowRecord{}, Events: []FollowRecord{}}
	snapshotSeen := false
	ended := false

	for {
		if snapshotSeen && len(result.Events) >= maxMessages {
			break
		}
		readCtx := ctx
		var cancelRead context.CancelFunc
		if snapshotSeen {
			readCtx, cancelRead = context.WithTimeout(ctx, eventIdleWindow)
		}
		typ, data, readErr := conn.Read(readCtx)
		idleDeadline := readCtx.Err() == context.DeadlineExceeded
		if cancelRead != nil {
			cancelRead()
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return FollowResult{}, ctx.Err()
			}
			if snapshotSeen && idleDeadline {
				break
			}
			if snapshotSeen && (websocket.CloseStatus(readErr) == websocket.StatusNormalClosure || websocket.CloseStatus(readErr) == websocket.StatusGoingAway) {
				ended = true
				break
			}
			if !snapshotSeen {
				return FollowResult{}, errors.New("dshremote: websocket closed before snapshot")
			}
			return FollowResult{}, errors.New("dshremote: websocket closed while following")
		}
		if typ != websocket.MessageText {
			return FollowResult{}, protocolError("follow frame is not text")
		}
		var frame muxFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			return FollowResult{}, protocolError("follow frame is not valid JSON")
		}
		if frame.StreamID != streamID {
			return FollowResult{}, protocolError("follow frame streamId mismatch")
		}
		switch frame.Type {
		case "end":
			ended = true
			// Break out of the read loop with a label so the post-loop
			// cancellation/cleanup path runs.
			goto done
		case "error":
			if frame.Error == nil || frame.Error.Code == "" {
				return FollowResult{}, protocolError("follow error frame is malformed")
			}
			return FollowResult{}, &RemoteError{Code: frame.Error.Code, Message: truncateRunes(frame.Error.Message, maxErrorMessageRunes)}
		case "item":
			if len(frame.Value) == 0 || string(frame.Value) == "null" {
				return FollowResult{}, protocolError("follow item has no value")
			}
			var head rawFollowValue
			if err := json.Unmarshal(frame.Value, &head); err != nil || head.Type == "" {
				return FollowResult{}, protocolError("follow item is malformed")
			}
			if !snapshotSeen {
				if head.Type != "snapshot" {
					return FollowResult{}, protocolError("follow opening item is not a snapshot")
				}
				snapshot, records, truncated, err := parseFollowSnapshot(frame.Value, sessionID, maxMessages)
				if err != nil {
					return FollowResult{}, err
				}
				result.Cursor = snapshot.cursor
				result.HasMore = snapshot.hasMore
				result.Records = records
				result.Truncated = truncated
				snapshotSeen = true
				continue
			}
			switch head.Type {
			case "event":
				record, err := parseFollowEvent(frame.Value)
				if err != nil {
					return FollowResult{}, err
				}
				if len(result.Events) < maxMessages {
					result.Events = append(result.Events, record)
				}
			case "assistant-stream":
				// Process-local assistant chunks are intentionally not part of
				// the Phase 0 message/task summary.
			default:
				return FollowResult{}, protocolError("follow item has unsupported type")
			}
		default:
			return FollowResult{}, protocolError("follow frame has unsupported type")
		}
	}

done:
	if !ended {
		cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = conn.Write(cancelCtx, websocket.MessageText, []byte(`{"type":"cancel","streamId":"`+streamID+`"}`))
		cancel()
	}
	if !snapshotSeen {
		return FollowResult{}, errors.New("dshremote: follow ended before snapshot")
	}
	result.Ended = ended
	result.EventCount = len(result.Events)
	if result.Records == nil {
		result.Records = []FollowRecord{}
	}
	if result.Events == nil {
		result.Events = []FollowRecord{}
	}
	return result, nil
}

type parsedSnapshot struct {
	cursor  int64
	hasMore bool
}

func parseFollowSnapshot(raw json.RawMessage, sessionID string, maxMessages int) (parsedSnapshot, []FollowRecord, bool, error) {
	var snapshot rawFollowSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return parsedSnapshot{}, nil, false, protocolError("snapshot is malformed")
	}
	if snapshot.Type != "snapshot" {
		return parsedSnapshot{}, nil, false, protocolError("snapshot type is invalid")
	}
	if snapshot.Header == nil || snapshot.Header.ID == "" {
		return parsedSnapshot{}, nil, false, protocolError("snapshot has no header id")
	}
	if snapshot.Header.ID != sessionID {
		return parsedSnapshot{}, nil, false, protocolError("snapshot header id mismatch")
	}
	if snapshot.Cursor == nil || snapshot.HasMore == nil || snapshot.Records == nil {
		return parsedSnapshot{}, nil, false, protocolError("snapshot is missing required fields")
	}
	records := make([]FollowRecord, 0, len(*snapshot.Records))
	truncated := false
	for i, rawRecord := range *snapshot.Records {
		if i >= maxMessages {
			truncated = true
			break
		}
		record, err := parseHistoryRecord(rawRecord)
		if err != nil {
			return parsedSnapshot{}, nil, false, err
		}
		records = append(records, record)
	}
	if len(*snapshot.Records) > maxMessages {
		truncated = true
	}
	return parsedSnapshot{cursor: *snapshot.Cursor, hasMore: *snapshot.HasMore}, records, truncated, nil
}

func parseHistoryRecord(raw json.RawMessage) (FollowRecord, error) {
	var record rawSessionHistoryRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return FollowRecord{}, protocolError("snapshot record is malformed")
	}
	if record.Type != "event" || record.Event == nil {
		return FollowRecord{}, protocolError("snapshot record is not an event")
	}
	return summarizeEvent(record.Event)
}

func parseFollowEvent(raw json.RawMessage) (FollowRecord, error) {
	var record rawSessionHistoryRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return FollowRecord{}, protocolError("follow event is malformed")
	}
	if record.Type != "event" || record.Event == nil {
		return FollowRecord{}, protocolError("follow event is not an event")
	}
	return summarizeEvent(record.Event)
}

func summarizeEvent(event *rawSessionEvent) (FollowRecord, error) {
	if event.Type == "" || event.Seq == nil || event.Time == nil || len(event.Data) == 0 {
		return FollowRecord{}, protocolError("session event is missing required fields")
	}
	keys := []string{}
	if len(event.Data) > 0 && event.Data[0] == '{' {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(event.Data, &obj); err != nil {
			return FollowRecord{}, protocolError("session event data is malformed")
		}
		for key := range obj {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if len(keys) > maxDataKeys {
			keys = keys[:maxDataKeys]
		}
	}
	return FollowRecord{
		Type:      event.Type,
		Seq:       *event.Seq,
		Time:      *event.Time,
		DataBytes: len(event.Data),
		DataKeys:  keys,
	}, nil
}

func validSessionID(value string) bool {
	if value == "" || len(value) > 200 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}
