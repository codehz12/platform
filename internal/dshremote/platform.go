package dshremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

const (
	// PlatformDefaultLimit is the default dshremote.v1 sessions.list limit.
	PlatformDefaultLimit = 20
	// PlatformMaxLimit is the hard dshremote.v1 sessions.list limit.
	PlatformMaxLimit = 50
	// PlatformMaxOffset is the maximum sessions.list offset.
	PlatformMaxOffset = 10000
	// PlatformDefaultMaxMessages is the default snapshot window.
	PlatformDefaultMaxMessages = 20
	// PlatformMaxMaxMessages is the hard snapshot message limit.
	PlatformMaxMaxMessages = 50
	// MaxMessageTextRunes bounds one projected message text.
	MaxMessageTextRunes = 2000
	// MaxSnapshotBytes is the hard encoded snapshot response limit.
	MaxSnapshotBytes = 64 << 10
)

// ListPageResult is the dshremote.v1 sessions.list response. It contains only
// trimmed session summaries; the raw DSH list (which includes cwd/projections)
// never leaves the client.
type ListPageResult struct {
	Sessions      []SessionSummary `json:"sessions"`
	Total         int              `json:"total"`
	Offset        int              `json:"offset"`
	Limit         int              `json:"limit"`
	HasMore       bool             `json:"hasMore"`
	NextOffset    *int             `json:"nextOffset,omitempty"`
	GeneratedAtMs int64            `json:"generatedAtMs"`
}

// ListSessionsPage fetches the full DSH list, trims it, applies a stable
// updatedAt-desc/sessionId-asc order and returns the requested slice. DSH
// 0.2.1-rc.2 ignores pagination, so offset slicing is platform-side.
func (c *Client) ListSessionsPage(ctx context.Context, offset, limit int) (ListPageResult, error) {
	if offset < 0 || limit <= 0 || limit > PlatformMaxLimit {
		return ListPageResult{}, errors.New("dshremote: invalid list page")
	}
	all, err := c.allSessions(ctx)
	if err != nil {
		return ListPageResult{}, err
	}
	total := len(all)
	page := []SessionSummary{}
	end := offset
	if offset < total {
		end = offset + limit
		if end > total {
			end = total
		}
		page = all[offset:end]
	}
	result := ListPageResult{
		Sessions:      page,
		Total:         total,
		Offset:        offset,
		Limit:         limit,
		HasMore:       end < total,
		GeneratedAtMs: time.Now().UnixMilli(),
	}
	if result.HasMore {
		next := end
		result.NextOffset = &next
	}
	return result, nil
}

// AttachmentCounts reports only block counts, never attachment bytes/paths/ids.
type AttachmentCounts struct {
	Images int `json:"images"`
	Files  int `json:"files"`
}

// SnapshotMessage is one whitelisted, preview-only message projection.
type SnapshotMessage struct {
	Kind        string            `json:"kind"`
	Seq         *int64            `json:"seq,omitempty"`
	Time        *int64            `json:"time,omitempty"`
	Text        string            `json:"text,omitempty"`
	Truncated   bool              `json:"truncated,omitempty"`
	ToolName    string            `json:"toolName,omitempty"`
	ToolCalls   []string          `json:"toolCalls,omitempty"`
	IsError     *bool             `json:"isError,omitempty"`
	Attachments *AttachmentCounts `json:"attachments,omitempty"`

	ordinal int
}

// SnapshotResult is the bounded newest-message window for one session. Raw
// DSH projections/arguments/reasoning/attachment data are never included.
type SnapshotResult struct {
	SessionID      string            `json:"sessionId"`
	Cursor         int64             `json:"cursor"`
	HasMore        bool              `json:"hasMore"`
	Messages       []SnapshotMessage `json:"messages"`
	OmittedRecords int               `json:"omittedRecords"`
	Truncated      bool              `json:"truncated"`
	GeneratedAtMs  int64             `json:"generatedAtMs"`
}

// Snapshot opens session/follow with the v1 cookie, reads only the opening
// snapshot, cancels the stream and closes the WebSocket. It never subscribes
// to events or writes to DSH. Subagent sessions, which DSH rejects under a
// plain session address, are retried once using the durable parent address.
func (c *Client) Snapshot(ctx context.Context, sessionID string, maxMessages int) (SnapshotResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !validSessionID(sessionID) {
		return SnapshotResult{}, errors.New("dshremote: invalid session id")
	}
	if maxMessages <= 0 {
		maxMessages = PlatformDefaultMaxMessages
	}
	if maxMessages > PlatformMaxMaxMessages {
		maxMessages = PlatformMaxMaxMessages
	}
	result, err := c.snapshotWithAddress(ctx, sessionID, maxMessages, sessionAddress{Kind: "session", SessionID: sessionID})
	if err == nil {
		return result, nil
	}
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.Code != "session/agent-busy" {
		return SnapshotResult{}, err
	}
	// DSH 0.2.1-rc.2 rejects session/follow on subagent Sessions unless the
	// caller supplies the durable parent address and mode.
	summaries, listErr := c.allSessions(ctx)
	if listErr != nil {
		return SnapshotResult{}, err
	}
	for _, s := range summaries {
		if s.SessionID != sessionID || s.Origin != "subagent" || s.ParentSessionID == "" {
			continue
		}
		address := sessionAddress{
			Kind:            "subagent",
			ParentSessionID: s.ParentSessionID,
			ChildSessionID:  sessionID,
			Mode:            "unknown",
		}
		return c.snapshotWithAddress(ctx, sessionID, maxMessages, address)
	}
	return SnapshotResult{}, err
}

func (c *Client) snapshotWithAddress(ctx context.Context, sessionID string, maxMessages int, address sessionAddress) (SnapshotResult, error) {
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
		return SnapshotResult{}, protocolError("unsupported upstream scheme")
	}
	wsURL.Path = "/api/remote.mux"
	wsURL.RawQuery = ""
	wsURL.Fragment = ""
	header := http.Header{}
	header.Set("Origin", c.origin())
	if c.auth != nil {
		cookie, err := c.auth.CookieHeader()
		if err != nil {
			return SnapshotResult{}, err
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
				return SnapshotResult{}, &HTTPError{Status: status}
			}
		}
		if ctx.Err() != nil {
			return SnapshotResult{}, ctx.Err()
		}
		return SnapshotResult{}, errors.New("dshremote: websocket dial failed")
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(maxWSMessageBytes)

	const streamID = "f1"
	open := muxOpenFrame{Type: "open", StreamID: streamID, Endpoint: "session/follow"}
	open.Payload.Args.Request = followRequest{Address: address, MaxMessages: maxMessages}
	raw, err := json.Marshal(open)
	if err != nil {
		return SnapshotResult{}, errors.New("dshremote: cannot encode follow request")
	}
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		if ctx.Err() != nil {
			return SnapshotResult{}, ctx.Err()
		}
		return SnapshotResult{}, errors.New("dshremote: websocket write failed")
	}

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return SnapshotResult{}, ctx.Err()
			}
			return SnapshotResult{}, errors.New("dshremote: websocket closed before snapshot")
		}
		if typ != websocket.MessageText {
			return SnapshotResult{}, protocolError("follow frame is not text")
		}
		var frame muxFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			return SnapshotResult{}, protocolError("follow frame is not valid JSON")
		}
		if frame.StreamID != streamID {
			return SnapshotResult{}, protocolError("follow frame streamId mismatch")
		}
		switch frame.Type {
		case "error":
			if frame.Error == nil || frame.Error.Code == "" {
				return SnapshotResult{}, protocolError("follow error frame is malformed")
			}
			return SnapshotResult{}, &RemoteError{Code: frame.Error.Code, Message: truncateRunes(frame.Error.Message, maxErrorMessageRunes)}
		case "end":
			return SnapshotResult{}, errors.New("dshremote: follow ended before snapshot")
		case "item":
			if len(frame.Value) == 0 || string(frame.Value) == "null" {
				return SnapshotResult{}, protocolError("follow item has no value")
			}
			var head rawFollowValue
			if err := json.Unmarshal(frame.Value, &head); err != nil || head.Type == "" {
				return SnapshotResult{}, protocolError("follow item is malformed")
			}
			if head.Type != "snapshot" {
				// Ignore process-local assistant chunks before snapshot; do not
				// follow them.
				continue
			}
			result, err := projectSnapshot(frame.Value, sessionID, maxMessages)
			if err != nil {
				return SnapshotResult{}, err
			}
			cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = conn.Write(cancelCtx, websocket.MessageText, []byte(`{"type":"cancel","streamId":"`+streamID+`"}`))
			cancel()
			return result, nil
		default:
			return SnapshotResult{}, protocolError("follow frame has unsupported type")
		}
	}
}

type rawSnapshotProjection struct {
	Type   string `json:"type"`
	Header *struct {
		ID string `json:"id"`
	} `json:"header"`
	Cursor  *int64             `json:"cursor"`
	HasMore *bool              `json:"hasMore"`
	Records *[]json.RawMessage `json:"records"`
}

type rawSessionEventProjection struct {
	Type string          `json:"type"`
	Seq  *int64          `json:"seq"`
	Time *int64          `json:"time"`
	Data json.RawMessage `json:"data"`
}

type rawHistoryRecordProjection struct {
	Type  string                     `json:"type"`
	Event *rawSessionEventProjection `json:"event"`
}

func projectSnapshot(raw json.RawMessage, sessionID string, maxMessages int) (SnapshotResult, error) {
	var snapshot rawSnapshotProjection
	if err := json.Unmarshal(raw, &snapshot); err != nil || snapshot.Type != "snapshot" {
		return SnapshotResult{}, protocolError("snapshot is malformed")
	}
	if snapshot.Header == nil || snapshot.Header.ID == "" || snapshot.Header.ID != sessionID {
		return SnapshotResult{}, protocolError("snapshot header id mismatch")
	}
	if snapshot.Cursor == nil || snapshot.HasMore == nil || snapshot.Records == nil {
		return SnapshotResult{}, protocolError("snapshot is missing required fields")
	}
	messages := make([]SnapshotMessage, 0, len(*snapshot.Records))
	callNames := make(map[string]string)
	omitted := 0
	truncated := false
	for _, rawRecord := range *snapshot.Records {
		msg, ok, err := projectHistoryRecord(rawRecord, callNames)
		if err != nil {
			return SnapshotResult{}, err
		}
		if !ok {
			omitted++
			continue
		}
		messages = append(messages, *msg)
	}
	for i := range messages {
		messages[i].ordinal = i
	}
	sort.SliceStable(messages, func(i, j int) bool {
		if messages[i].Seq != nil && messages[j].Seq != nil && *messages[i].Seq != *messages[j].Seq {
			return *messages[i].Seq < *messages[j].Seq
		}
		return messages[i].ordinal < messages[j].ordinal
	})
	droppedMessages := false
	if len(messages) > maxMessages {
		messages = messages[len(messages)-maxMessages:]
		truncated = true
		droppedMessages = true
	}
	for i := range messages {
		if messages[i].Truncated {
			truncated = true
			break
		}
	}
	hasMore := *snapshot.HasMore
	if droppedMessages {
		// Dropping the oldest message because of maxMessages/64KiB means the
		// client must not claim it has the complete window. A truncated text
		// preview alone does not imply older history exists.
		hasMore = true
	}
	if messages == nil {
		messages = []SnapshotMessage{}
	}
	result := SnapshotResult{
		SessionID:      sessionID,
		Cursor:         *snapshot.Cursor,
		HasMore:        hasMore,
		Messages:       messages,
		OmittedRecords: omitted,
		Truncated:      truncated,
		GeneratedAtMs:  time.Now().UnixMilli(),
	}
	// Hard response bound: drop the oldest projected message until the encoded
	// result fits. Truncated/hasMore stay explicit.
	for len(result.Messages) > 0 {
		encoded, err := json.Marshal(result)
		if err != nil {
			return SnapshotResult{}, errors.New("dshremote: cannot encode snapshot")
		}
		if len(encoded) <= MaxSnapshotBytes {
			break
		}
		result.Messages = result.Messages[1:]
		result.Truncated = true
		result.HasMore = true
	}
	if result.Messages == nil {
		result.Messages = []SnapshotMessage{}
	}
	return result, nil
}

func projectHistoryRecord(raw json.RawMessage, callNames map[string]string) (*SnapshotMessage, bool, error) {
	var record rawHistoryRecordProjection
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, false, protocolError("snapshot record is malformed")
	}
	if record.Type != "event" || record.Event == nil {
		return nil, false, nil
	}
	event := record.Event
	if event.Type == "" {
		return nil, false, protocolError("session event has no type")
	}
	switch event.Type {
	case "user/message", "assistant/message", "tool/call", "tool/result":
	default:
		return nil, false, nil
	}
	if event.Seq == nil || event.Time == nil || len(event.Data) == 0 || string(event.Data) == "null" {
		return nil, false, protocolError("session event is missing required fields")
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(event.Data, &data); err != nil || data == nil {
		return nil, false, protocolError("session event data is malformed")
	}
	msg := &SnapshotMessage{Seq: event.Seq, Time: event.Time}
	switch event.Type {
	case "user/message":
		rawSource, ok := data["source"]
		if !ok {
			return nil, false, protocolError("user message is missing source")
		}
		var source struct {
			Kind *string `json:"kind"`
		}
		if err := json.Unmarshal(rawSource, &source); err != nil || source.Kind == nil || *source.Kind == "" {
			return nil, false, protocolError("user message source is malformed")
		}
		if *source.Kind == "user" {
			msg.Kind = "user"
		} else {
			msg.Kind = "context"
		}
		content, err := parseContent(data["content"])
		if err != nil {
			return nil, false, err
		}
		msg.Text, msg.Truncated = previewText(content.texts)
		msg.Attachments = countsIfAny(content.images, content.files)
	case "assistant/message":
		rawMessage, ok := data["message"]
		if !ok {
			return nil, false, protocolError("assistant message is missing message")
		}
		var message map[string]json.RawMessage
		if err := json.Unmarshal(rawMessage, &message); err != nil || message == nil {
			return nil, false, protocolError("assistant message is malformed")
		}
		content, err := parseContent(message["content"])
		if err != nil {
			return nil, false, err
		}
		msg.Kind = "assistant"
		msg.Text, msg.Truncated = previewText(content.texts)
		msg.ToolCalls = content.toolCalls
		msg.Attachments = countsIfAny(content.images, content.files)
	case "tool/call":
		name, ok := rawString(data["name"])
		if !ok || name == "" {
			return nil, false, protocolError("tool call is missing name")
		}
		callID, ok := rawString(data["callId"])
		if !ok || callID == "" {
			return nil, false, protocolError("tool call is missing callId")
		}
		callNames[callID] = name
		msg.Kind = "tool_call"
		msg.ToolName = name
	case "tool/result":
		rawMessage, ok := data["message"]
		if !ok {
			return nil, false, protocolError("tool result is missing message")
		}
		var message map[string]json.RawMessage
		if err := json.Unmarshal(rawMessage, &message); err != nil || message == nil {
			return nil, false, protocolError("tool result message is malformed")
		}
		content, err := parseContent(message["content"])
		if err != nil {
			return nil, false, err
		}
		isError := false
		if rawError, ok := message["isError"]; ok && string(rawError) != "null" {
			if err := json.Unmarshal(rawError, &isError); err != nil {
				return nil, false, protocolError("tool result isError is malformed")
			}
		}
		var callID string
		if rawID, ok := message["toolCallId"]; ok {
			callID, _ = rawString(rawID)
		}
		if callID == "" {
			if rawSource, ok := message["source"]; ok {
				var source struct {
					CallID *string `json:"callId"`
				}
				if err := json.Unmarshal(rawSource, &source); err == nil && source.CallID != nil {
					callID = *source.CallID
				}
			}
		}
		msg.Kind = "tool_result"
		msg.ToolName = callNames[callID]
		msg.IsError = &isError
		msg.Text, msg.Truncated = previewText(content.texts)
		msg.Attachments = countsIfAny(content.images, content.files)
	default:
		return nil, false, nil
	}
	return msg, true, nil
}

type contentProjection struct {
	texts     []string
	toolCalls []string
	images    int
	files     int
}

func parseContent(raw json.RawMessage) (contentProjection, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return contentProjection{}, protocolError("message content is missing")
	}
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return contentProjection{}, protocolError("message content is malformed")
	}
	out := contentProjection{}
	for _, block := range blocks {
		blockType, ok := rawString(block["type"])
		if !ok || blockType == "" {
			return contentProjection{}, protocolError("content block type is malformed")
		}
		switch blockType {
		case "text":
			text, ok := rawString(block["text"])
			if !ok {
				return contentProjection{}, protocolError("text content block is malformed")
			}
			out.texts = append(out.texts, text)
		case "tool-call":
			name, ok := rawString(block["name"])
			if !ok || name == "" {
				return contentProjection{}, protocolError("tool-call content block is malformed")
			}
			out.toolCalls = append(out.toolCalls, name)
		case "image":
			out.images++
		case "file":
			out.files++
		case "reasoning", "tool-addition", "tool-removal":
			// Never projected; validate nothing else.
		default:
			// ContentBlock is merge-extensible; unknown blocks are ignored.
		}
	}
	return out, nil
}

func rawString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func previewText(texts []string) (string, bool) {
	text := strings.Join(texts, "\n")
	if utf8.RuneCountInString(text) <= MaxMessageTextRunes {
		return text, false
	}
	runes := []rune(text)
	return string(runes[:MaxMessageTextRunes-1]) + "…", true
}

func countsIfAny(images, files int) *AttachmentCounts {
	if images == 0 && files == 0 {
		return nil
	}
	return &AttachmentCounts{Images: images, Files: files}
}

func formatAttachmentCounts(images, files int) string {
	return fmt.Sprintf("%d/%d", images, files)
}
