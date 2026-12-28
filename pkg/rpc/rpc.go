// Package rpc 实现本地 RPC（内核 ↔ 插件、管理客户端 ↔ 内核）的帧类型、
// 编解码与双向并发连接。
//
// 帧格式（design/server/plugins/rpc.md 与 docs/impl/README.md 第 2 轮裁决）：
//
//	4 字节大端 L | L 字节 UTF-8 JSON 头 | payloadLength 字节二进制 payload
//
// L 只是 JSON 头的长度；payload 长度写在 JSON 头可选整数字段 payloadLength 中
// （缺失按 0 处理）。EncodeMessage/WriteMessage 会自动填写该字段，调用方不需要
// （也不应该）手工维护。该字段仅用于本地 RPC，不进入客户端协议信封。
package rpc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// Version 是本地 RPC 协议版本。
const Version = 1

// 本地 RPC 头部的 kind 取值（design/server/plugins/rpc.md）。
const (
	KindHello   = "hello"
	KindWelcome = "welcome"
	KindRequest = "request"
	KindResult  = "result"
	KindNotice  = "notice"
)

// Error 是本地 RPC 的结构化错误。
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

// Limits 是本地 RPC 的帧大小限制。
type Limits struct {
	MaxHeader  int `json:"maxHeader"`
	MaxPayload int `json:"maxPayload"`
}

// DefaultLimits 返回本地 RPC 默认限制：头 64 KiB、payload 1 MiB
// （design/server/plugins/rpc.md）。发到客户端的单个 payload 仍不得超过
// 客户端协议声明的 limits.maxPayload（64 KiB），由插件负责切块。
func DefaultLimits() Limits {
	return Limits{
		MaxHeader:  64 << 10,
		MaxPayload: 1 << 20,
	}
}

// Message 是本地 RPC 帧的 JSON 头。
//
// PayloadLength 是帧末尾二进制 payload 的字节数，由 EncodeMessage/WriteMessage
// 根据实际 payload 自动写入；解码时缺失按 0 处理。
type Message struct {
	V             int             `json:"v"`
	Kind          string          `json:"kind"`
	ID            string          `json:"id,omitempty"`
	Method        string          `json:"method,omitempty"`
	Params        json.RawMessage `json:"params,omitempty"`
	OK            *bool           `json:"ok,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	Error         *Error          `json:"error,omitempty"`
	PluginID      string          `json:"pluginId,omitempty"`
	Version       string          `json:"version,omitempty"`
	Capabilities  []string        `json:"capabilities,omitempty"`
	Limits        map[string]any  `json:"limits,omitempty"`
	PayloadLength int             `json:"payloadLength,omitempty"`
}

// normalizeLimits 把非正的限制回退到默认值，避免零值 Limits 意外拒绝所有帧，
// 也避免把 0 当成“无限制”。
func normalizeLimits(limits Limits) Limits {
	def := DefaultLimits()
	if limits.MaxHeader <= 0 {
		limits.MaxHeader = def.MaxHeader
	}
	if limits.MaxPayload <= 0 {
		limits.MaxPayload = def.MaxPayload
	}
	return limits
}

func isKnownKind(kind string) bool {
	switch kind {
	case KindHello, KindWelcome, KindRequest, KindResult, KindNotice:
		return true
	default:
		return false
	}
}

func badFrame(format string, args ...any) *Error {
	return &Error{Code: "protocol.bad_frame", Message: "rpc: " + fmt.Sprintf(format, args...)}
}

func versionMismatch(v int) *Error {
	return &Error{
		Code:    "protocol.version_mismatch",
		Message: fmt.Sprintf("rpc: unsupported protocol version %d (want %d)", v, Version),
		Details: map[string]any{"version": v, "expected": Version},
	}
}

func unsupportedKind(kind string) *Error {
	return &Error{
		Code:    "protocol.unsupported",
		Message: "rpc: unsupported message kind " + fmt.Sprintf("%q", kind),
		Details: map[string]any{"kind": kind},
	}
}

// decodeHeader 校验单个 JSON 头并解析为 Message。limits 必须已归一化。
func decodeHeader(header []byte, limits Limits) (Message, error) {
	var msg Message
	if len(header) == 0 {
		return msg, badFrame("empty header")
	}
	if !utf8.Valid(header) {
		return msg, badFrame("header is not valid UTF-8")
	}
	trimmed := bytes.TrimSpace(header)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return msg, badFrame("header JSON must be an object")
	}
	if err := json.Unmarshal(header, &msg); err != nil {
		return msg, badFrame("invalid header JSON: %v", err)
	}
	if msg.V != Version {
		return msg, versionMismatch(msg.V)
	}
	if !isKnownKind(msg.Kind) {
		return msg, unsupportedKind(msg.Kind)
	}
	if msg.PayloadLength < 0 {
		return msg, badFrame("payloadLength %d must not be negative", msg.PayloadLength)
	}
	if msg.PayloadLength > limits.MaxPayload {
		return msg, badFrame("payloadLength %d exceeds maxPayload %d", msg.PayloadLength, limits.MaxPayload)
	}
	return msg, nil
}

// EncodeMessage 把消息编码为 4 字节大端头长度 + JSON 头 + payload。
//
// msg.PayloadLength 会被自动改写为 len(payload)，调用方传入的值被忽略。
// 返回的错误在协议/长度问题时都是 *rpc.Error（protocol.bad_frame /
// protocol.unsupported / protocol.version_mismatch）。
func EncodeMessage(msg Message, payload []byte, limits Limits) ([]byte, error) {
	limits = normalizeLimits(limits)
	if msg.V != Version {
		return nil, versionMismatch(msg.V)
	}
	if !isKnownKind(msg.Kind) {
		return nil, unsupportedKind(msg.Kind)
	}
	if len(payload) > limits.MaxPayload {
		return nil, badFrame("payload length %d exceeds maxPayload %d", len(payload), limits.MaxPayload)
	}
	msg.PayloadLength = len(payload)
	header, err := json.Marshal(msg)
	if err != nil {
		return nil, badFrame("encode header: %v", err)
	}
	if len(header) == 0 {
		return nil, badFrame("encoded header is empty")
	}
	if len(header) > limits.MaxHeader {
		return nil, badFrame("header length %d exceeds maxHeader %d", len(header), limits.MaxHeader)
	}
	if uint64(len(header)) > uint64(^uint32(0)) {
		return nil, badFrame("header length %d exceeds the 4-byte length field", len(header))
	}
	frame := make([]byte, 4+len(header)+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(header)))
	copy(frame[4:4+len(header)], header)
	copy(frame[4+len(header):], payload)
	return frame, nil
}

// DecodeMessage 把一条完整的原始帧（来自内存缓冲）解码为消息头和 payload。
//
// raw 必须恰好是一条帧：4 字节头长度、L 字节头、payloadLength 字节 payload，
// 多余或缺少的字节都按 protocol.bad_frame 拒绝。返回的 payload 是独立副本，
// 不与 raw 共享底层数组。
func DecodeMessage(raw []byte, limits Limits) (Message, []byte, error) {
	limits = normalizeLimits(limits)
	if len(raw) < 4 {
		return Message{}, nil, badFrame("frame is shorter than the 4-byte header length")
	}
	headerLen := binary.BigEndian.Uint32(raw[:4])
	if headerLen == 0 {
		return Message{}, nil, badFrame("header length is zero")
	}
	if uint64(headerLen) > uint64(limits.MaxHeader) {
		return Message{}, nil, badFrame("header length %d exceeds maxHeader %d", headerLen, limits.MaxHeader)
	}
	headerEnd := 4 + uint64(headerLen)
	if uint64(len(raw)) < headerEnd {
		return Message{}, nil, badFrame("truncated header: need %d bytes, have %d", headerEnd, len(raw))
	}
	msg, err := decodeHeader(raw[4:int(headerEnd)], limits)
	if err != nil {
		return Message{}, nil, err
	}
	want := headerEnd + uint64(msg.PayloadLength)
	if uint64(len(raw)) != want {
		if uint64(len(raw)) < want {
			return Message{}, nil, badFrame("truncated payload: frame is %d bytes, header declares %d", len(raw), want)
		}
		return Message{}, nil, badFrame("trailing data: frame is %d bytes, header declares %d", len(raw), want)
	}
	if msg.PayloadLength == 0 {
		return msg, nil, nil
	}
	payload := make([]byte, msg.PayloadLength)
	copy(payload, raw[headerEnd:])
	return msg, payload, nil
}

// ReadMessage 从字节流 r 读取并校验一帧本地 RPC 消息。
//
// 读取分为精确的三段：4 字节头长度、L 字节 JSON 头、payloadLength 字节 payload。
// 对端在帧边界关闭时原样返回 io.EOF；帧内提前结束返回 io.ErrUnexpectedEOF
// （或底层读取错误）；协议/长度问题返回带 protocol.* code 的 *rpc.Error。
// 头长度与 payloadLength 都在分配内存前按 limits 校验。
func ReadMessage(r io.Reader, limits Limits) (Message, []byte, error) {
	limits = normalizeLimits(limits)
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return Message{}, nil, err
	}
	headerLen := binary.BigEndian.Uint32(lenBuf[:])
	if headerLen == 0 {
		return Message{}, nil, badFrame("header length is zero")
	}
	if uint64(headerLen) > uint64(limits.MaxHeader) {
		return Message{}, nil, badFrame("header length %d exceeds maxHeader %d", headerLen, limits.MaxHeader)
	}
	header := make([]byte, int(headerLen))
	if _, err := io.ReadFull(r, header); err != nil {
		return Message{}, nil, err
	}
	msg, err := decodeHeader(header, limits)
	if err != nil {
		return Message{}, nil, err
	}
	if msg.PayloadLength == 0 {
		return msg, nil, nil
	}
	payload := make([]byte, msg.PayloadLength)
	if _, err := io.ReadFull(r, payload); err != nil {
		return Message{}, nil, err
	}
	return msg, payload, nil
}

// WriteMessage 向 w 写入完整的一帧本地 RPC 消息。
//
// 先完成编码与校验，再循环写到 w；写失败时返回底层错误，帧可能已部分写出，
// 调用方应把该连接视为损坏。
func WriteMessage(w io.Writer, msg Message, payload []byte, limits Limits) error {
	frame, err := EncodeMessage(msg, payload, limits)
	if err != nil {
		return err
	}
	return writeAll(w, frame)
}

// writeAll 写完整 b，处理短写。Writer 返回 0 字节且无错误时返回 io.ErrShortWrite。
func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if n < 0 || n > len(b) {
			return io.ErrShortWrite
		}
		if n > 0 {
			b = b[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
