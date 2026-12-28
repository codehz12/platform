// Package protocol 定义客户端与内核之间协议的外层类型、限制与错误。
//
// 帧格式为 4 字节大端 JSON 头长度 + JSON 头 + 二进制 payload（见
// design/protocol/README.md §2）。本包只负责帧的编解码与信封级校验；
// requestId/op/auth 等 kind 特定的必需字段由内核与能力层校验。本包不
// 依赖任何 internal 包。
package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// ProtocolVersion 是 P0 协议主版本；不兼容即拒绝连接。
const ProtocolVersion = 1

// Kind 是协议帧的消息类别。
type Kind string

// 协议消息类别（取值见 design/protocol/README.md §2.1）。
const (
	KindHello   Kind = "hello"
	KindWelcome Kind = "welcome"
	KindRequest Kind = "request"
	KindResult  Kind = "result"
	KindFrame   Kind = "frame"
	KindAck     Kind = "ack"
	KindPing    Kind = "ping"
	KindPong    Kind = "pong"
)

// Mode 是流帧的语义模式。
type Mode string

// 流帧模式（取值见 design/protocol/README.md §5.1）。
const (
	ModeDelta    Mode = "delta"
	ModeSnapshot Mode = "snapshot"
	ModeReset    Mode = "reset"
	ModeEnd      Mode = "end"
)

// Direction 是流的传输方向。
type Direction string

// 流方向：服务端产出给客户端，或客户端输入给服务端。
const (
	DirectionServerToClient Direction = "server->client"
	DirectionClientToServer Direction = "client->server"
)

// Limits 是 welcome 声明的协议限制。
type Limits struct {
	MaxHeader           int `json:"maxHeader"`
	MaxPayload          int `json:"maxPayload"`
	StreamWindow        int `json:"streamWindow"`
	HeartbeatIntervalMs int `json:"heartbeatIntervalMs"`
	HeartbeatTimeoutMs  int `json:"heartbeatTimeoutMs"`
}

// DefaultLimits 返回协议默认限制（design/protocol/README.md §9 的 P0 暂定值）。
func DefaultLimits() Limits {
	return Limits{
		MaxHeader:           64 << 10,  // 64 KiB
		MaxPayload:          64 << 10,  // 64 KiB
		StreamWindow:        256 << 10, // 256 KiB
		HeartbeatIntervalMs: 30000,
		HeartbeatTimeoutMs:  10000,
	}
}

// Error 是协议 result / end 帧中的结构化错误。
type Error struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

// Error 实现 error 接口。code 是稳定字段，message 只面向人。
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.Code == "":
		return e.Message
	case e.Message == "":
		return e.Code
	default:
		return e.Code + ": " + e.Message
	}
}

// NewError 构造一个协议错误。
func NewError(code, message string, retryable bool) *Error {
	return &Error{Code: code, Message: message, Retryable: retryable}
}

// StreamDescriptor 描述能力操作结果中声明的一条新流。
type StreamDescriptor struct {
	StreamID  string    `json:"streamId"`
	Direction Direction `json:"direction"`
	Content   string    `json:"content"`
	Ack       string    `json:"ack"`
}

// Header 是协议帧的 JSON 头。字段顺序即冻结契约中的顺序。
type Header struct {
	V              int            `json:"v"`
	Kind           Kind           `json:"kind"`
	SessionID      string         `json:"sessionId,omitempty"`
	RequestID      string         `json:"requestId,omitempty"`
	Capability     string         `json:"capability,omitempty"`
	Op             string         `json:"op,omitempty"`
	InstanceID     string         `json:"instanceId,omitempty"`
	WorkspaceID    string         `json:"workspaceId,omitempty"`
	ViewID         string         `json:"viewId,omitempty"`
	Target         string         `json:"target,omitempty"`
	Plugin         string         `json:"plugin,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	StreamID       string         `json:"streamId,omitempty"`
	Seq            uint64         `json:"seq,omitempty"`
	Mode           Mode           `json:"mode,omitempty"`
	Content        string         `json:"content,omitempty"`
	Digest         string         `json:"digest,omitempty"`
	Params         map[string]any `json:"params,omitempty"`
	Result         map[string]any `json:"result,omitempty"`
	OK             *bool          `json:"ok,omitempty"`
	Error          *Error         `json:"error,omitempty"`
	Auth           map[string]any `json:"auth,omitempty"`
	Client         map[string]any `json:"client,omitempty"`
	Server         map[string]any `json:"server,omitempty"`
	Capabilities   []string       `json:"capabilities,omitempty"`
	Role           string         `json:"role,omitempty"`
	AccessMode     string         `json:"accessMode,omitempty"`
	Limits         *Limits        `json:"limits,omitempty"`
}

// IsOK 报告 result 是否显式成功。ok 缺失或为 false 都视为未成功；
// 使用 *bool 是为了让 error result 能显式写 ok:false。
func (h Header) IsOK() bool {
	return h.OK != nil && *h.OK
}

// badFrame 构造 protocol.bad_frame 错误；message 只面向人，不用于程序判断。
func badFrame(format string, args ...any) *Error {
	return NewError("protocol.bad_frame", fmt.Sprintf(format, args...), false)
}

// isKnownKind 报告 kind 是否属于 P0 协议定义的八个消息类别。
func isKnownKind(kind Kind) bool {
	switch kind {
	case KindHello, KindWelcome, KindRequest, KindResult,
		KindFrame, KindAck, KindPing, KindPong:
		return true
	default:
		return false
	}
}

// effectiveLimits 把未设置（<=0）的 maxHeader/maxPayload 回退为 DefaultLimits
// 的值。只回退帧编解码用到的两个字段；其余字段由 welcome/连接层使用。
func effectiveLimits(limits Limits) Limits {
	defaults := DefaultLimits()
	if limits.MaxHeader <= 0 {
		limits.MaxHeader = defaults.MaxHeader
	}
	if limits.MaxPayload <= 0 {
		limits.MaxPayload = defaults.MaxPayload
	}
	return limits
}

// validateEnvelope 校验所有 kind 共有的版本与类别字段。
//
// 固定选择（测试中有对应断言）：
//   - v 缺失（0）→ protocol.bad_frame；
//   - v 非 1（含负数）→ protocol.version_mismatch；
//   - kind 为空 → protocol.bad_frame；
//   - kind 非空但未知 → protocol.unsupported。
//
// 其余 kind 特定的必需字段（如 request 的 requestId/op、hello 的 auth）不在
// 这里校验，交由内核/能力层处理，避免把认证错误提前误映射成 bad_frame。
func validateEnvelope(v int, kind Kind) *Error {
	switch {
	case v == 0:
		return badFrame("header is missing protocol version")
	case v != ProtocolVersion:
		return NewError("protocol.version_mismatch",
			fmt.Sprintf("unsupported protocol version %d (want %d)", v, ProtocolVersion), false)
	case kind == "":
		return badFrame("header is missing kind")
	case !isKnownKind(kind):
		return NewError("protocol.unsupported",
			fmt.Sprintf("unsupported message kind %q", string(kind)), false)
	}
	return nil
}

// Encode 把 Header 与 payload 编码为 4 字节大端头长度 + JSON 头 + payload。
//
// 校验版本、kind、payload 与头长度上限；limits 中 <=0 的上限回退为
// DefaultLimits。返回的切片是新的，不与调用方的 payload 共享底层数组，
// 编码过程也不会修改调用方的 Header map 或 payload。
func Encode(h Header, payload []byte, limits Limits) ([]byte, error) {
	limits = effectiveLimits(limits)

	if perr := validateEnvelope(h.V, h.Kind); perr != nil {
		return nil, perr
	}
	if len(payload) > limits.MaxPayload {
		return nil, badFrame("payload length %d exceeds maxPayload %d",
			len(payload), limits.MaxPayload)
	}

	header, err := json.Marshal(h)
	if err != nil {
		return nil, badFrame("encode header: %v", err)
	}
	if len(header) > limits.MaxHeader {
		return nil, badFrame("header length %d exceeds maxHeader %d",
			len(header), limits.MaxHeader)
	}
	// 头长度字段只有 4 字节；协议上限远小于它，但显式拦住截断。
	if uint64(len(header)) > 0xffffffff {
		return nil, badFrame("header length %d exceeds 4-byte length prefix", len(header))
	}

	// 新分配一块连续内存：4 字节长度 + 头 + payload 副本。
	raw := make([]byte, 4+len(header)+len(payload))
	binary.BigEndian.PutUint32(raw[:4], uint32(len(header)))
	copy(raw[4:], header)
	copy(raw[4+len(header):], payload)
	return raw, nil
}

// Decode 把原始帧解码为 Header 与 payload，并按 limits 校验。
//
// 头用 json.Decoder.UseNumber 解码，map 中的数值保留为 json.Number，避免
// 大整数在 float64 中丢精度；未知字段被忽略（向前兼容）。返回的 payload 是
// raw 中 payload 部分的副本，不随调用方复用 raw 而改变。
//
// 所有格式/上限错误都是 *Error：格式问题为 protocol.bad_frame，版本不符为
// protocol.version_mismatch，未知 kind 为 protocol.unsupported。
func Decode(raw []byte, limits Limits) (Header, []byte, error) {
	limits = effectiveLimits(limits)

	if len(raw) < 4 {
		return Header{}, nil, badFrame("frame is shorter than the 4-byte header length prefix")
	}
	headerLen := uint64(binary.BigEndian.Uint32(raw[:4]))
	if headerLen > uint64(limits.MaxHeader) {
		return Header{}, nil, badFrame("header length %d exceeds maxHeader %d",
			headerLen, limits.MaxHeader)
	}
	if headerLen > uint64(len(raw)-4) {
		return Header{}, nil, badFrame("header length %d exceeds remaining frame bytes %d",
			headerLen, len(raw)-4)
	}

	headerEnd := 4 + int(headerLen)
	headerBytes := raw[4:headerEnd]
	payload := raw[headerEnd:]
	if len(payload) > limits.MaxPayload {
		return Header{}, nil, badFrame("payload length %d exceeds maxPayload %d",
			len(payload), limits.MaxPayload)
	}

	if !utf8.Valid(headerBytes) {
		return Header{}, nil, badFrame("header is not valid UTF-8")
	}
	// JSON 头必须是一个对象：先排除空头、数组、字符串、数字、null 等。
	trimmed := bytes.TrimSpace(headerBytes)
	if len(trimmed) == 0 {
		return Header{}, nil, badFrame("header is empty")
	}
	if trimmed[0] != '{' {
		return Header{}, nil, badFrame("header is not a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(headerBytes))
	dec.UseNumber()
	var h Header
	if err := dec.Decode(&h); err != nil {
		return Header{}, nil, badFrame("invalid JSON header: %v", err)
	}
	// 只允许 JSON 头后面跟空白；任何额外内容（尾随垃圾/第二个 JSON 值）都拒绝。
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return Header{}, nil, badFrame("header has trailing JSON data")
		}
		return Header{}, nil, badFrame("header has trailing data: %v", err)
	}

	if perr := validateEnvelope(h.V, h.Kind); perr != nil {
		return Header{}, nil, perr
	}

	if len(payload) == 0 {
		return h, nil, nil
	}
	payloadCopy := make([]byte, len(payload))
	copy(payloadCopy, payload)
	return h, payloadCopy, nil
}
