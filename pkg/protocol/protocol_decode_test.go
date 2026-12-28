package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

// TestProtocolDecodeVersionAndKindErrors 固定版本/kind 的错误码选择：
//   - v 缺失或为 0 → protocol.bad_frame；
//   - v 非 1（含负数）→ protocol.version_mismatch（优先于 kind 校验）；
//   - kind 缺失/为空 → protocol.bad_frame；
//   - kind 非空但未知 → protocol.unsupported。
func TestProtocolDecodeVersionAndKindErrors(t *testing.T) {
	cases := []struct {
		name     string
		header   string
		wantCode string
	}{
		{"version missing", `{"kind":"ping"}`, "protocol.bad_frame"},
		{"version zero", `{"v":0,"kind":"ping"}`, "protocol.bad_frame"},
		{"version mismatch", `{"v":2,"kind":"ping"}`, "protocol.version_mismatch"},
		{"version negative", `{"v":-1,"kind":"ping"}`, "protocol.version_mismatch"},
		{"version string", `{"v":"1","kind":"ping"}`, "protocol.bad_frame"},
		{"version fraction", `{"v":1.5,"kind":"ping"}`, "protocol.bad_frame"},
		{"kind missing", `{"v":1}`, "protocol.bad_frame"},
		{"kind empty", `{"v":1,"kind":""}`, "protocol.bad_frame"},
		{"kind unknown", `{"v":1,"kind":"notice"}`, "protocol.unsupported"},
		{"kind numeric", `{"v":1,"kind":7}`, "protocol.bad_frame"},
		{"version checked before kind", `{"v":2,"kind":"notice"}`, "protocol.version_mismatch"},
		{"valid control", `{"v":1,"kind":"ping"}`, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, payload, err := Decode(ptRaw(tc.header, nil), DefaultLimits())
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("Decode valid header: %v", err)
				}
				if h.Kind != KindPing || len(payload) != 0 {
					t.Fatalf("unexpected decode result: header=%+v payload=%x", h, payload)
				}
				return
			}
			ptWantError(t, err, tc.wantCode)
			if !ptZeroHeader(h) {
				t.Fatalf("Decode returned non-zero header on error: %+v", h)
			}
			if payload != nil {
				t.Fatalf("Decode returned payload %x on error, want nil", payload)
			}
		})
	}
}

// TestProtocolDecodeDoesNotRequireKindSpecificFields 验证本包不抢先校验
// requestId/op/auth 等业务必需字段；这些由内核/能力层处理，避免把认证错误
// 误映射为 protocol.bad_frame。
func TestProtocolDecodeDoesNotRequireKindSpecificFields(t *testing.T) {
	cases := []struct {
		name   string
		header string
		kind   Kind
	}{
		{"hello without auth", `{"v":1,"kind":"hello"}`, KindHello},
		{"welcome without session", `{"v":1,"kind":"welcome"}`, KindWelcome},
		{"request without requestId/capability/op", `{"v":1,"kind":"request"}`, KindRequest},
		{"result without requestId/ok", `{"v":1,"kind":"result"}`, KindResult},
		{"frame without streamId/seq/mode", `{"v":1,"kind":"frame"}`, KindFrame},
		{"ack without streamId/seq", `{"v":1,"kind":"ack"}`, KindAck},
		{"ping without requestId", `{"v":1,"kind":"ping"}`, KindPing},
		{"pong without requestId", `{"v":1,"kind":"pong"}`, KindPong},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, payload, err := Decode(ptRaw(tc.header, nil), DefaultLimits())
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if h.Kind != tc.kind {
				t.Fatalf("kind = %q, want %q", h.Kind, tc.kind)
			}
			if len(payload) != 0 {
				t.Fatalf("payload = %x, want empty", payload)
			}
		})
	}
}

// TestProtocolDecodeRejectsMalformedHeaders 覆盖空/坏 JSON、尾随垃圾、
// 头内类型错误与非 UTF-8。
func TestProtocolDecodeRejectsMalformedHeaders(t *testing.T) {
	cases := []struct {
		name     string
		header   []byte
		payload  []byte
		wantCode string
	}{
		{"empty header", []byte(""), nil, "protocol.bad_frame"},
		{"whitespace only header", []byte(" \t\n"), nil, "protocol.bad_frame"},
		{"truncated object", []byte(`{"v":1,"kind":"ping"`), nil, "protocol.bad_frame"},
		{"missing colon", []byte(`{"v":1 "kind":"ping"}`), nil, "protocol.bad_frame"},
		{"not json", []byte(`not json`), nil, "protocol.bad_frame"},
		{"array header", []byte(`[1,2]`), nil, "protocol.bad_frame"},
		{"null header", []byte(`null`), nil, "protocol.bad_frame"},
		{"string header", []byte(`"ping"`), nil, "protocol.bad_frame"},
		{"number header", []byte(`123`), nil, "protocol.bad_frame"},
		{"trailing garbage", []byte(`{"v":1,"kind":"ping"} garbage`), nil, "protocol.bad_frame"},
		{"second json value", []byte(`{"v":1,"kind":"ping"}{"v":1,"kind":"ping"}`), nil, "protocol.bad_frame"},
		{"trailing control byte", append([]byte(`{"v":1,"kind":"ping"}`), 0x00), nil, "protocol.bad_frame"},
		{"params wrong type", []byte(`{"v":1,"kind":"ping","params":[]}`), nil, "protocol.bad_frame"},
		{"params invalid nested value", []byte(`{"v":1,"kind":"ping","params":{"x":}}`), nil, "protocol.bad_frame"},
		{"ok wrong type", []byte(`{"v":1,"kind":"result","ok":"yes"}`), nil, "protocol.bad_frame"},
		{"capabilities wrong type", []byte(`{"v":1,"kind":"welcome","capabilities":"pty.v1"}`), nil, "protocol.bad_frame"},
		{"limits wrong type", []byte(`{"v":1,"kind":"welcome","limits":"default"}`), nil, "protocol.bad_frame"},
		{"error wrong type", []byte(`{"v":1,"kind":"result","error":"boom"}`), nil, "protocol.bad_frame"},
		{"seq negative", []byte(`{"v":1,"kind":"frame","seq":-1}`), nil, "protocol.bad_frame"},
		{"seq overflow", []byte(`{"v":1,"kind":"frame","seq":18446744073709551616}`), nil, "protocol.bad_frame"},
		{"invalid utf8 in string", []byte("{\"v\":1,\"kind\":\"ping\",\"sessionId\":\"\xff\"}"), nil, "protocol.bad_frame"},
		{"invalid utf8 lone continuation", []byte("{\"v\":1,\"kind\":\"ping\",\"sessionId\":\"\x80\"}"), nil, "protocol.bad_frame"},
		{"invalid utf8 truncated multibyte", []byte("{\"v\":1,\"kind\":\"ping\",\"sessionId\":\"\xe4\xb8\"}"), nil, "protocol.bad_frame"},
		{"valid trailing whitespace", []byte("{\"v\":1,\"kind\":\"ping\"} \n\t"), nil, ""},
		{"valid leading whitespace", []byte(" \n{\"v\":1,\"kind\":\"ping\"}"), nil, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, payload, err := Decode(ptRawBytes(tc.header, tc.payload), DefaultLimits())
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("Decode valid header: %v", err)
				}
				if h.Kind != KindPing {
					t.Fatalf("kind = %q, want %q", h.Kind, KindPing)
				}
				return
			}
			ptWantError(t, err, tc.wantCode)
			if !ptZeroHeader(h) || payload != nil {
				t.Fatalf("Decode returned header=%+v payload=%x on error, want zero/nil", h, payload)
			}
		})
	}
}

// TestProtocolDecodeRejectsIllegalHeaderLengths 覆盖长度前缀不足、头长度
// 越界/与实际帧长不符、以及头被截断。
func TestProtocolDecodeRejectsIllegalHeaderLengths(t *testing.T) {
	validHeader := []byte(`{"v":1,"kind":"ping"}`)

	// 前缀声明的长度比帧内实际头字节多 1。
	lengthBeyondFrame := make([]byte, 4+len(validHeader))
	binary.BigEndian.PutUint32(lengthBeyondFrame[:4], uint32(len(validHeader)+1))
	copy(lengthBeyondFrame[4:], validHeader)

	// 前缀声明最大 uint32。
	maxLength := make([]byte, 4+len(validHeader))
	binary.BigEndian.PutUint32(maxLength[:4], ^uint32(0))
	copy(maxLength[4:], validHeader)

	// 头被截掉最后一个字节，剩余字节自然成为 payload。
	truncatedHeader := make([]byte, 4+len(validHeader)-1)
	binary.BigEndian.PutUint32(truncatedHeader[:4], uint32(len(validHeader)-1))
	copy(truncatedHeader[4:], validHeader)

	cases := []struct {
		name     string
		raw      []byte
		wantCode string
	}{
		{"nil frame", nil, "protocol.bad_frame"},
		{"one byte", []byte{0x00}, "protocol.bad_frame"},
		{"two bytes", []byte{0x00, 0x00}, "protocol.bad_frame"},
		{"three bytes", []byte{0x00, 0x00, 0x00}, "protocol.bad_frame"},
		{"zero header length", []byte{0x00, 0x00, 0x00, 0x00}, "protocol.bad_frame"},
		{"zero header length with body", ptRawBytes(nil, validHeader), "protocol.bad_frame"},
		{"header length beyond frame", lengthBeyondFrame, "protocol.bad_frame"},
		{"max uint32 header length", maxLength, "protocol.bad_frame"},
		{"truncated header json", truncatedHeader, "protocol.bad_frame"},
		{"valid control", ptRawBytes(validHeader, nil), ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, payload, err := Decode(tc.raw, DefaultLimits())
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				if h.Kind != KindPing || len(payload) != 0 {
					t.Fatalf("unexpected decode result: header=%+v payload=%x", h, payload)
				}
				return
			}
			ptWantError(t, err, tc.wantCode)
			if !ptZeroHeader(h) || payload != nil {
				t.Fatalf("Decode returned header=%+v payload=%x on error, want zero/nil", h, payload)
			}
		})
	}
}

// ptPingHeaderWithLength 构造恰好 n 字节的合法 ping 头（用 params.pad 填充）。
func ptPingHeaderWithLength(t *testing.T, n int) []byte {
	t.Helper()
	const prefix = `{"v":1,"kind":"ping","params":{"pad":"`
	const suffix = `"}}`
	pad := n - len(prefix) - len(suffix)
	if pad < 0 {
		t.Fatalf("requested header length %d is smaller than minimal ping header (%d)",
			n, len(prefix)+len(suffix))
	}
	return []byte(prefix + strings.Repeat("x", pad) + suffix)
}

// TestProtocolLimitsFallbackToDefaults 验证 Limits 的零值/负值字段回退为
// DefaultLimits，并验证恰好等于上限时接受、超过 1 字节时拒绝。
func TestProtocolLimitsFallbackToDefaults(t *testing.T) {
	defaults := DefaultLimits()

	atHeaderFrame := ptRawBytes(ptPingHeaderWithLength(t, defaults.MaxHeader), nil)
	overHeaderFrame := ptRawBytes(ptPingHeaderWithLength(t, defaults.MaxHeader+1), nil)
	const smallHeader = `{"v":1,"kind":"ping"}`
	atPayload := ptRaw(smallHeader, bytes.Repeat([]byte{0x5a}, defaults.MaxPayload))
	overPayload := ptRaw(smallHeader, bytes.Repeat([]byte{0x5a}, defaults.MaxPayload+1))

	for _, tc := range []struct {
		name   string
		limits Limits
	}{
		{"zero limits", Limits{}},
		{"negative limits", Limits{MaxHeader: -1, MaxPayload: -1}},
	} {
		t.Run("decode with "+tc.name, func(t *testing.T) {
			h, payload, err := Decode(atHeaderFrame, tc.limits)
			if err != nil {
				t.Fatalf("header exactly at default maxHeader should decode: %v", err)
			}
			if h.Kind != KindPing || len(payload) != 0 {
				t.Fatalf("unexpected decode result: header=%+v payload=%x", h, payload)
			}

			_, _, err = Decode(overHeaderFrame, tc.limits)
			ptWantError(t, err, "protocol.bad_frame")

			if _, _, err := Decode(atPayload, tc.limits); err != nil {
				t.Fatalf("payload exactly at default maxPayload should decode: %v", err)
			}
			_, _, err = Decode(overPayload, tc.limits)
			ptWantError(t, err, "protocol.bad_frame")
		})
	}

	// Encode 的头长度上限回退：构造恰好 maxHeader 的头。
	base := Header{V: ProtocolVersion, Kind: KindPing, Params: map[string]any{"pad": ""}}
	baseJSON, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal base header: %v", err)
	}
	padLen := defaults.MaxHeader - len(baseJSON)
	if padLen <= 0 {
		t.Fatalf("default maxHeader %d too small for base header %d", defaults.MaxHeader, len(baseJSON))
	}
	atEncodeHeader := Header{
		V:      ProtocolVersion,
		Kind:   KindPing,
		Params: map[string]any{"pad": strings.Repeat("x", padLen)},
	}
	encoded, err := Encode(atEncodeHeader, nil, Limits{})
	if err != nil {
		t.Fatalf("Encode header at default maxHeader: %v", err)
	}
	if got := binary.BigEndian.Uint32(encoded[:4]); int(got) != defaults.MaxHeader {
		t.Fatalf("encoded header length = %d, want %d", got, defaults.MaxHeader)
	}
	overEncodeHeader := Header{
		V:      ProtocolVersion,
		Kind:   KindPing,
		Params: map[string]any{"pad": strings.Repeat("x", padLen+1)},
	}
	_, err = Encode(overEncodeHeader, nil, Limits{})
	ptWantError(t, err, "protocol.bad_frame")

	// Encode 的 payload 上限回退。
	if _, err := Encode(Header{V: ProtocolVersion, Kind: KindPing},
		make([]byte, defaults.MaxPayload), Limits{}); err != nil {
		t.Fatalf("Encode payload at default maxPayload: %v", err)
	}
	_, err = Encode(Header{V: ProtocolVersion, Kind: KindPing},
		make([]byte, defaults.MaxPayload+1), Limits{})
	ptWantError(t, err, "protocol.bad_frame")
}

// TestProtocolFrameSizeBoundariesWithCustomLimits 用较小的自定义 limits 验证
// 恰好等于上限/小于上限 1 字节的编解码边界。
func TestProtocolFrameSizeBoundariesWithCustomLimits(t *testing.T) {
	header := Header{
		V:         ProtocolVersion,
		Kind:      KindFrame,
		SessionID: "s-1",
		StreamID:  "st-1",
		Seq:       42,
		Mode:      ModeDelta,
		Content:   "pty.output",
		Digest:    "sha256:abc",
	}
	payload := []byte{0x00, 0x01, 0x02, 0xff, 0xfe, 0x03, 0x04, 0x05}

	full, err := Encode(header, payload, DefaultLimits())
	if err != nil {
		t.Fatalf("Encode full frame: %v", err)
	}
	headerLen := int(binary.BigEndian.Uint32(full[:4]))
	payloadLen := len(payload)
	if headerLen <= 0 || payloadLen <= 0 {
		t.Fatalf("unexpected sample sizes: header=%d payload=%d", headerLen, payloadLen)
	}

	boundaries := []struct {
		name     string
		limits   Limits
		wantCode string
	}{
		{"both exactly at custom limits", Limits{MaxHeader: headerLen, MaxPayload: payloadLen}, ""},
		{"header one byte under", Limits{MaxHeader: headerLen - 1, MaxPayload: payloadLen}, "protocol.bad_frame"},
		{"payload one byte under", Limits{MaxHeader: headerLen, MaxPayload: payloadLen - 1}, "protocol.bad_frame"},
		{"zero limits fall back to defaults", Limits{}, ""},
	}

	for _, tc := range boundaries {
		t.Run("decode "+tc.name, func(t *testing.T) {
			h, gotPayload, err := Decode(full, tc.limits)
			if tc.wantCode != "" {
				ptWantError(t, err, tc.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if h.Kind != KindFrame || !bytes.Equal(gotPayload, payload) {
				t.Fatalf("unexpected decode result: header=%+v payload=%x", h, gotPayload)
			}
		})
		t.Run("encode "+tc.name, func(t *testing.T) {
			raw, err := Encode(header, payload, tc.limits)
			if tc.wantCode != "" {
				ptWantError(t, err, tc.wantCode)
				if raw != nil {
					t.Fatalf("Encode returned %d bytes on error, want nil", len(raw))
				}
				return
			}
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if !bytes.Equal(raw, full) {
				t.Fatalf("Encode at %s produced different bytes:\n got %x\nwant %x", tc.name, raw, full)
			}
		})
	}
}

// TestProtocolLimitsMixedFallback 验证只设置一个上限时，另一个为 0 的字段
// 独立回退默认值。
func TestProtocolLimitsMixedFallback(t *testing.T) {
	header := Header{V: ProtocolVersion, Kind: KindPing, SessionID: "s-1"}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	headerLen := len(headerJSON)

	payload := []byte{1, 2, 3, 4}
	payloadLen := len(payload)

	// MaxHeader 精确设置，MaxPayload 为 0（回退默认）。
	customHeaderOnly := Limits{MaxHeader: headerLen, MaxPayload: 0}
	raw, err := Encode(header, payload, customHeaderOnly)
	if err != nil {
		t.Fatalf("Encode with exact custom maxHeader and default maxPayload: %v", err)
	}
	if _, gotPayload, err := Decode(raw, customHeaderOnly); err != nil {
		t.Fatalf("Decode with exact custom maxHeader and default maxPayload: %v", err)
	} else if !bytes.Equal(gotPayload, payload) {
		t.Fatalf("payload = %x, want %x", gotPayload, payload)
	}

	// 头上限比实际小 1：编码和解码都拒绝。
	headerUnder := Limits{MaxHeader: headerLen - 1, MaxPayload: 0}
	if _, err := Encode(header, payload, headerUnder); err == nil {
		t.Fatal("Encode accepted header beyond custom maxHeader")
	} else {
		ptWantError(t, err, "protocol.bad_frame")
	}
	if _, _, err := Decode(raw, headerUnder); err == nil {
		t.Fatal("Decode accepted header beyond custom maxHeader")
	} else {
		ptWantError(t, err, "protocol.bad_frame")
	}

	// MaxHeader 为 0（回退默认），MaxPayload 精确设置。
	customPayloadOnly := Limits{MaxHeader: 0, MaxPayload: payloadLen}
	if _, err := Encode(header, payload, customPayloadOnly); err != nil {
		t.Fatalf("Encode with default maxHeader and exact custom maxPayload: %v", err)
	}
	if _, _, err := Decode(raw, customPayloadOnly); err != nil {
		t.Fatalf("Decode with default maxHeader and exact custom maxPayload: %v", err)
	}

	overPayload := append(append([]byte(nil), payload...), 5)
	if _, err := Encode(header, overPayload, customPayloadOnly); err == nil {
		t.Fatal("Encode accepted payload beyond custom maxPayload")
	} else {
		ptWantError(t, err, "protocol.bad_frame")
	}
	overPayloadFrame := ptRawBytes(headerJSON, overPayload)
	if _, _, err := Decode(overPayloadFrame, customPayloadOnly); err == nil {
		t.Fatal("Decode accepted payload beyond custom maxPayload")
	} else {
		ptWantError(t, err, "protocol.bad_frame")
	}
}
