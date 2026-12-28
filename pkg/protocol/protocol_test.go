package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// ptRaw 按 4 字节大端头长度 + 头 + payload 组装原始帧，用于构造测试输入。
func ptRaw(header string, payload []byte) []byte {
	return ptRawBytes([]byte(header), payload)
}

func ptRawBytes(header, payload []byte) []byte {
	raw := make([]byte, 4+len(header)+len(payload))
	binary.BigEndian.PutUint32(raw[:4], uint32(len(header)))
	copy(raw[4:], header)
	copy(raw[4+len(header):], payload)
	return raw
}

// ptWantError 断言 err 是指定 code 的 *Error，且帧格式类错误不可重试。
func ptWantError(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected *protocol.Error with code %q, got nil", wantCode)
	}
	var perr *Error
	if !errors.As(err, &perr) {
		t.Fatalf("expected *protocol.Error, got %T: %v", err, err)
	}
	if perr.Code != wantCode {
		t.Fatalf("error code = %q, want %q (message: %q)", perr.Code, wantCode, perr.Message)
	}
	if perr.Retryable {
		t.Fatalf("error %q must not be retryable", wantCode)
	}
}

func ptBool(v bool) *bool { return &v }

// ptZeroHeader 报告解码失败时返回的 Header 是否为零值。Header 含 map 字段，
// 不能用 == 比较。
func ptZeroHeader(h Header) bool {
	return reflect.DeepEqual(h, Header{})
}

// TestProtocolFrameRoundTripByKind 覆盖八个 kind 的编码-解码往返，并逐字节
// 验证长度前缀、头 JSON 与二进制 payload 的位置。
func TestProtocolFrameRoundTripByKind(t *testing.T) {
	cases := []struct {
		name    string
		header  Header
		payload []byte
	}{
		{
			name: "hello",
			header: Header{
				V:            ProtocolVersion,
				Kind:         KindHello,
				Auth:         map[string]any{"deviceId": "dev-1", "token": "tok-1"},
				Client:       map[string]any{"name": "platform-test", "version": "0.1.0"},
				Capabilities: []string{"pty.v1", "fs.v1"},
			},
		},
		{
			name: "welcome",
			header: Header{
				V:            ProtocolVersion,
				Kind:         KindWelcome,
				SessionID:    "s-1",
				Server:       map[string]any{"name": "platformd", "version": "0.1.0"},
				Capabilities: []string{"platform.v1", "pty.v1", "fs.v1"},
				Limits: &Limits{
					MaxHeader:           65536,
					MaxPayload:          65536,
					StreamWindow:        262144,
					HeartbeatIntervalMs: 30000,
					HeartbeatTimeoutMs:  10000,
				},
			},
		},
		{
			name: "request with binary payload",
			header: Header{
				V:              ProtocolVersion,
				Kind:           KindRequest,
				SessionID:      "s-1",
				RequestID:      "r-1",
				Capability:     "pty.v1",
				Op:             "create",
				InstanceID:     "pty-1",
				ViewID:         "v-1",
				Target:         "/workspace/demo",
				Plugin:         "pty",
				IdempotencyKey: "idem-1",
				Params: map[string]any{
					"cwd":  "/workspace/demo",
					"cols": 80,
					"rows": 24,
					"env":  map[string]any{"TERM": "xterm-256color"},
				},
			},
			payload: []byte{0x00, 0xff, 0x7f, 0x80, 'a'},
		},
		{
			name: "result ok with result streams",
			header: Header{
				V:          ProtocolVersion,
				Kind:       KindResult,
				SessionID:  "s-1",
				RequestID:  "r-1",
				InstanceID: "pty-1",
				OK:         ptBool(true),
				Result: map[string]any{
					"instanceId": "pty-1",
					"streams": map[string]any{
						"output": map[string]any{
							"streamId":  "st-1",
							"direction": "server->client",
							"content":   "pty.output",
							"ack":       "cumulative",
						},
					},
				},
			},
		},
		{
			name: "result error with details",
			header: Header{
				V:         ProtocolVersion,
				Kind:      KindResult,
				SessionID: "s-1",
				RequestID: "r-2",
				OK:        ptBool(false),
				Error: &Error{
					Code:      "fs.not_found",
					Message:   "file not found",
					Retryable: false,
					Details:   map[string]any{"retryAfterMs": 500},
				},
			},
		},
		{
			name: "frame delta with binary payload",
			header: Header{
				V:         ProtocolVersion,
				Kind:      KindFrame,
				SessionID: "s-1",
				StreamID:  "st-1",
				Seq:       42,
				Mode:      ModeDelta,
				Content:   "pty.output",
				Digest:    "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			payload: []byte{0x00, 0xff, 0xfe, 0x01, '\n'},
		},
		{
			name: "frame end with error",
			header: Header{
				V:         ProtocolVersion,
				Kind:      KindFrame,
				SessionID: "s-1",
				StreamID:  "st-1",
				Seq:       43,
				Mode:      ModeEnd,
				Content:   "pty.output",
				Error:     &Error{Code: "pty.exit", Message: "process exited", Retryable: false},
			},
		},
		{
			name: "ack",
			header: Header{
				V:         ProtocolVersion,
				Kind:      KindAck,
				SessionID: "s-1",
				StreamID:  "st-1",
				Seq:       42,
			},
		},
		{
			name:   "ping",
			header: Header{V: ProtocolVersion, Kind: KindPing, RequestID: "hb-1"},
		},
		{
			name:   "pong",
			header: Header{V: ProtocolVersion, Kind: KindPong, RequestID: "hb-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantHeaderJSON, err := json.Marshal(tc.header)
			if err != nil {
				t.Fatalf("marshal expected header: %v", err)
			}
			raw, err := Encode(tc.header, tc.payload, DefaultLimits())
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if len(raw) < 4 {
				t.Fatalf("encoded frame too short: %d bytes", len(raw))
			}

			gotHeaderLen := binary.BigEndian.Uint32(raw[:4])
			if uint64(gotHeaderLen) != uint64(len(wantHeaderJSON)) {
				t.Fatalf("length prefix = %d, want %d", gotHeaderLen, len(wantHeaderJSON))
			}
			if !bytes.Equal(raw[4:4+int(gotHeaderLen)], wantHeaderJSON) {
				t.Fatalf("header bytes mismatch:\n got %s\nwant %s", raw[4:4+int(gotHeaderLen)], wantHeaderJSON)
			}
			if !bytes.Equal(raw[4+int(gotHeaderLen):], tc.payload) {
				t.Fatalf("payload bytes mismatch: got %x want %x", raw[4+int(gotHeaderLen):], tc.payload)
			}

			gotHeader, gotPayload, err := Decode(raw, DefaultLimits())
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			gotHeaderJSON, err := json.Marshal(gotHeader)
			if err != nil {
				t.Fatalf("marshal decoded header: %v", err)
			}
			if !bytes.Equal(gotHeaderJSON, wantHeaderJSON) {
				t.Fatalf("header round trip mismatch:\n got %s\nwant %s", gotHeaderJSON, wantHeaderJSON)
			}
			if !bytes.Equal(gotPayload, tc.payload) {
				t.Fatalf("payload round trip mismatch: got %x want %x", gotPayload, tc.payload)
			}
			if gotHeader.IsOK() != tc.header.IsOK() {
				t.Fatalf("IsOK() = %v, want %v", gotHeader.IsOK(), tc.header.IsOK())
			}
		})
	}
}

// TestProtocolPayloadRoundTrip 覆盖空/二进制 payload（含 NUL 与 0xff）。
func TestProtocolPayloadRoundTrip(t *testing.T) {
	allBytes := make([]byte, 256)
	for i := range allBytes {
		allBytes[i] = byte(i)
	}
	pattern := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef, 0x00}, 1024)

	cases := []struct {
		name    string
		payload []byte
	}{
		{"nil payload", nil},
		{"empty payload", []byte{}},
		{"NUL and 0xff", []byte{0x00, 0xff, 0x00, 0xfe}},
		{"all byte values", allBytes},
		{"looks like a length prefix", []byte{0x00, 0x00, 0x00, 0x02, '{', '}'}},
		{"larger binary pattern", pattern},
	}

	header := Header{
		V:         ProtocolVersion,
		Kind:      KindFrame,
		SessionID: "s-1",
		StreamID:  "st-1",
		Seq:       1,
		Mode:      ModeDelta,
		Content:   "fs.chunk",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := Encode(header, tc.payload, DefaultLimits())
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			headerLen := int(binary.BigEndian.Uint32(raw[:4]))
			if !bytes.Equal(raw[4+headerLen:], tc.payload) {
				t.Fatalf("encoded payload mismatch: got %x want %x", raw[4+headerLen:], tc.payload)
			}
			_, gotPayload, err := Decode(raw, DefaultLimits())
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if len(gotPayload) != len(tc.payload) {
				t.Fatalf("decoded payload length = %d, want %d", len(gotPayload), len(tc.payload))
			}
			if !bytes.Equal(gotPayload, tc.payload) {
				t.Fatalf("decoded payload mismatch: got %x want %x", gotPayload, tc.payload)
			}
		})
	}
}

// TestProtocolHeaderJSONOptionalFields 验证空的可选字段按 tag omitempty，
// 以及 OK *bool 能显式表达 ok:false / ok:true 和缺失。
func TestProtocolHeaderJSONOptionalFields(t *testing.T) {
	limits := DefaultLimits()

	raw, err := Encode(Header{V: ProtocolVersion, Kind: KindPing}, nil, limits)
	if err != nil {
		t.Fatalf("Encode minimal header: %v", err)
	}
	headerLen := binary.BigEndian.Uint32(raw[:4])
	if got, want := string(raw[4:4+headerLen]), `{"v":1,"kind":"ping"}`; got != want {
		t.Fatalf("minimal header JSON = %s, want %s", got, want)
	}
	decoded, _, err := Decode(raw, limits)
	if err != nil {
		t.Fatalf("Decode minimal header: %v", err)
	}
	if decoded.OK != nil {
		t.Fatalf("OK = %v, want nil for omitted ok", *decoded.OK)
	}
	if decoded.IsOK() {
		t.Fatal("IsOK() = true for omitted ok, want false")
	}

	cases := []struct {
		name        string
		ok          *bool
		wantHeader  string
		wantIsOK    bool
		wantOKIsNil bool
	}{
		{
			name:        "ok omitted when nil",
			ok:          nil,
			wantHeader:  `{"v":1,"kind":"result"}`,
			wantIsOK:    false,
			wantOKIsNil: true,
		},
		{
			name:        "ok false is explicit",
			ok:          ptBool(false),
			wantHeader:  `{"v":1,"kind":"result","ok":false}`,
			wantIsOK:    false,
			wantOKIsNil: false,
		},
		{
			name:        "ok true is explicit",
			ok:          ptBool(true),
			wantHeader:  `{"v":1,"kind":"result","ok":true}`,
			wantIsOK:    true,
			wantOKIsNil: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := Encode(Header{V: ProtocolVersion, Kind: KindResult, OK: tc.ok}, nil, limits)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			headerLen := binary.BigEndian.Uint32(raw[:4])
			if got := string(raw[4 : 4+headerLen]); got != tc.wantHeader {
				t.Fatalf("header JSON = %s, want %s", got, tc.wantHeader)
			}
			got, _, err := Decode(raw, limits)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if got.IsOK() != tc.wantIsOK {
				t.Fatalf("IsOK() = %v, want %v", got.IsOK(), tc.wantIsOK)
			}
			if tc.wantOKIsNil {
				if got.OK != nil {
					t.Fatalf("OK = %v, want nil", *got.OK)
				}
				return
			}
			if got.OK == nil {
				t.Fatal("OK = nil, want non-nil")
			}
			if *got.OK != *tc.ok {
				t.Fatalf("*OK = %v, want %v", *got.OK, *tc.ok)
			}
		})
	}
}

// TestProtocolGoldenFrames 锁定线上字节格式（长度前缀、头字段顺序、payload），
// 供其他包/客户端测试作为 golden 依据。
func TestProtocolGoldenFrames(t *testing.T) {
	cases := []struct {
		name       string
		header     Header
		payload    []byte
		wantHeader string
	}{
		{
			name:       "ping",
			header:     Header{V: 1, Kind: KindPing, SessionID: "s-1", RequestID: "hb-1"},
			wantHeader: `{"v":1,"kind":"ping","sessionId":"s-1","requestId":"hb-1"}`,
		},
		{
			name: "frame with binary payload",
			header: Header{
				V:         1,
				Kind:      KindFrame,
				SessionID: "s-1",
				StreamID:  "st-1",
				Seq:       7,
				Mode:      ModeDelta,
				Content:   "pty.output",
			},
			payload:    []byte{0x00, 0xff},
			wantHeader: `{"v":1,"kind":"frame","sessionId":"s-1","streamId":"st-1","seq":7,"mode":"delta","content":"pty.output"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := ptRaw(tc.wantHeader, tc.payload)
			raw, err := Encode(tc.header, tc.payload, DefaultLimits())
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if !bytes.Equal(raw, want) {
				t.Fatalf("encoded golden frame mismatch:\n got %x\nwant %x", raw, want)
			}
			gotHeader, gotPayload, err := Decode(want, DefaultLimits())
			if err != nil {
				t.Fatalf("Decode golden frame: %v", err)
			}
			reencoded, err := Encode(gotHeader, gotPayload, DefaultLimits())
			if err != nil {
				t.Fatalf("re-Encode decoded golden frame: %v", err)
			}
			if !bytes.Equal(reencoded, want) {
				t.Fatalf("re-encoded golden frame mismatch:\n got %x\nwant %x", reencoded, want)
			}
		})
	}
}

// TestProtocolDecodeIgnoresUnknownFields 验证未知字段被忽略（向前兼容），
// 但 params 内的未知键作为业务数据保留。
func TestProtocolDecodeIgnoresUnknownFields(t *testing.T) {
	const headerJSON = `{"v":1,"kind":"request","sessionId":"s-1","requestId":"r-1",` +
		`"capability":"fs.v1","op":"write",` +
		`"params":{"known":1,"nestedUnknown":{"a":[1,2,3]},"deep":{"x":true}},` +
		`"futureTopLevel":{"ignored":true},"anotherUnknown":[1,2,3]}`
	payload := []byte{0xab}

	h, gotPayload, err := Decode(ptRaw(headerJSON, payload), DefaultLimits())
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if h.Kind != KindRequest || h.SessionID != "s-1" || h.RequestID != "r-1" ||
		h.Capability != "fs.v1" || h.Op != "write" {
		t.Fatalf("unexpected decoded header: %+v", h)
	}
	if !bytes.Equal(gotPayload, payload) {
		t.Fatalf("payload = %x, want %x", gotPayload, payload)
	}
	known, ok := h.Params["known"].(json.Number)
	if !ok || known.String() != "1" {
		t.Fatalf("params.known = %#v, want json.Number(\"1\")", h.Params["known"])
	}
	if _, ok := h.Params["nestedUnknown"]; !ok {
		t.Fatal("params.nestedUnknown was dropped; params must be opaque to the envelope")
	}
	if _, ok := h.Params["futureTopLevel"]; ok {
		t.Fatal("unknown top-level field leaked into params")
	}

	// 重新编码不应凭空生成未知顶层字段，且解码结果仍一致。
	raw, err := Encode(h, gotPayload, DefaultLimits())
	if err != nil {
		t.Fatalf("Encode decoded header: %v", err)
	}
	headerLen := binary.BigEndian.Uint32(raw[:4])
	reencodedHeader := string(raw[4 : 4+headerLen])
	for _, unknown := range []string{"futureTopLevel", "anotherUnknown"} {
		if strings.Contains(reencodedHeader, unknown) {
			t.Fatalf("re-encoded header unexpectedly contains unknown field %q: %s", unknown, reencodedHeader)
		}
	}
	h2, payload2, err := Decode(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("Decode re-encoded frame: %v", err)
	}
	if got, want := h2.Params["nestedUnknown"], h.Params["nestedUnknown"]; !jsonEqual(t, got, want) {
		t.Fatalf("params.nestedUnknown changed after round trip: got %v want %v", got, want)
	}
	if !bytes.Equal(payload2, payload) {
		t.Fatalf("payload after round trip = %x, want %x", payload2, payload)
	}
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	ja, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal %v: %v", a, err)
	}
	jb, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal %v: %v", b, err)
	}
	return bytes.Equal(ja, jb)
}

// TestProtocolDecodePreservesLargeNumbers 验证 UseNumber：大整数在
// params/result/error.details 中保持为 json.Number，且进出往返不丢精度。
func TestProtocolDecodePreservesLargeNumbers(t *testing.T) {
	const headerJSON = `{"v":1,"kind":"result","sessionId":"s-1","requestId":"r-1",` +
		`"seq":9007199254740993,"ok":true,` +
		`"result":{"big":90071992547409931234567890,"neg":-12345678901234567890},` +
		`"params":{"m":18446744073709551617,"exp":1e3},` +
		`"error":{"code":"x","message":"y","retryable":false,` +
		`"details":{"huge":123456789012345678901234567890}}}`

	h, _, err := Decode(ptRaw(headerJSON, nil), DefaultLimits())
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if h.Seq != 9007199254740993 {
		t.Fatalf("seq = %d, want 9007199254740993", h.Seq)
	}

	wantNumbers := []struct {
		name string
		got  any
		want string
	}{
		{"result.big", h.Result["big"], "90071992547409931234567890"},
		{"result.neg", h.Result["neg"], "-12345678901234567890"},
		{"params.m", h.Params["m"], "18446744073709551617"},
		{"params.exp", h.Params["exp"], "1e3"},
		{"error.details.huge", h.Error.Details["huge"], "123456789012345678901234567890"},
	}
	for _, tc := range wantNumbers {
		got, ok := tc.got.(json.Number)
		if !ok {
			t.Fatalf("%s type = %T, want json.Number", tc.name, tc.got)
		}
		if got.String() != tc.want {
			t.Fatalf("%s = %s, want %s", tc.name, got.String(), tc.want)
		}
	}

	// 再编码-解码一轮，字面值仍精确。
	raw, err := Encode(h, nil, DefaultLimits())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	h2, _, err := Decode(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("Decode re-encoded: %v", err)
	}
	for _, tc := range []struct {
		name string
		got  any
		want string
	}{
		{"result.big", h2.Result["big"], "90071992547409931234567890"},
		{"result.neg", h2.Result["neg"], "-12345678901234567890"},
		{"params.m", h2.Params["m"], "18446744073709551617"},
		{"error.details.huge", h2.Error.Details["huge"], "123456789012345678901234567890"},
	} {
		got, ok := tc.got.(json.Number)
		if !ok || got.String() != tc.want {
			t.Fatalf("%s after round trip = %#v, want json.Number(%q)", tc.name, tc.got, tc.want)
		}
	}
}

// TestProtocolEncodeValidatesEnvelopeAndLimits 验证 Encode 同样校验版本、
// kind、payload 与头长度，并返回新的空结果。
func TestProtocolEncodeValidatesEnvelopeAndLimits(t *testing.T) {
	tooBigPayload := make([]byte, DefaultLimits().MaxPayload+1)
	cases := []struct {
		name     string
		header   Header
		payload  []byte
		limits   Limits
		wantCode string
	}{
		{"version missing", Header{Kind: KindPing}, nil, Limits{}, "protocol.bad_frame"},
		{"version zero", Header{V: 0, Kind: KindPing}, nil, Limits{}, "protocol.bad_frame"},
		{"version mismatch", Header{V: 2, Kind: KindPing}, nil, Limits{}, "protocol.version_mismatch"},
		{"version negative", Header{V: -1, Kind: KindPing}, nil, Limits{}, "protocol.version_mismatch"},
		{"kind missing", Header{V: ProtocolVersion}, nil, Limits{}, "protocol.bad_frame"},
		{"kind unknown", Header{V: ProtocolVersion, Kind: Kind("notice")}, nil, Limits{}, "protocol.unsupported"},
		{"payload exceeds default with zero limits", Header{V: ProtocolVersion, Kind: KindPing}, tooBigPayload, Limits{}, "protocol.bad_frame"},
		{"payload exceeds custom maxPayload", Header{V: ProtocolVersion, Kind: KindPing}, []byte{1, 2, 3, 4, 5}, Limits{MaxPayload: 4}, "protocol.bad_frame"},
		{"header exceeds custom maxHeader", Header{V: ProtocolVersion, Kind: KindPing}, nil, Limits{MaxHeader: 10}, "protocol.bad_frame"},
		{"valid control", Header{V: ProtocolVersion, Kind: KindPing}, []byte("ok"), Limits{}, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := Encode(tc.header, tc.payload, tc.limits)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				h, payload, err := Decode(raw, Limits{})
				if err != nil {
					t.Fatalf("Decode: %v", err)
				}
				if h.Kind != tc.header.Kind || !bytes.Equal(payload, tc.payload) {
					t.Fatalf("round trip mismatch: header=%+v payload=%x", h, payload)
				}
				return
			}
			ptWantError(t, err, tc.wantCode)
			if raw != nil {
				t.Fatalf("Encode returned %d bytes on error, want nil", len(raw))
			}
		})
	}
}

// TestProtocolEncodeJSONMarshalFailure 验证不可序列化的 Header 值也返回
// *Error，而不是裸的 encoding/json 错误。
func TestProtocolEncodeJSONMarshalFailure(t *testing.T) {
	h := Header{
		V:      ProtocolVersion,
		Kind:   KindPing,
		Params: map[string]any{"bad": make(chan int)},
	}
	raw, err := Encode(h, nil, DefaultLimits())
	ptWantError(t, err, "protocol.bad_frame")
	if raw != nil {
		t.Fatalf("Encode returned %d bytes on marshal failure, want nil", len(raw))
	}
}

// TestProtocolEncodeDoesNotMutateOrShareInputs 验证编码不修改调用方 payload、
// params，且每次返回独立的新切片。
func TestProtocolEncodeDoesNotMutateOrShareInputs(t *testing.T) {
	params := map[string]any{"k": "v", "n": 5}
	payload := []byte{0x01, 0x02, 0x03, 0xff, 0x00}
	payloadBefore := append([]byte(nil), payload...)
	paramsBefore, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params baseline: %v", err)
	}

	h := Header{
		V:          ProtocolVersion,
		Kind:       KindRequest,
		SessionID:  "s-1",
		RequestID:  "r-1",
		Capability: "fs.v1",
		Op:         "write",
		Params:     params,
	}

	raw1, err := Encode(h, payload, DefaultLimits())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Equal(payload, payloadBefore) {
		t.Fatalf("Encode mutated caller payload: got %x want %x", payload, payloadBefore)
	}
	afterEncode, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params after encode: %v", err)
	}
	if !bytes.Equal(afterEncode, paramsBefore) {
		t.Fatalf("Encode mutated caller params: got %s want %s", afterEncode, paramsBefore)
	}

	raw2, err := Encode(h, payload, DefaultLimits())
	if err != nil {
		t.Fatalf("second Encode: %v", err)
	}
	if len(raw1) == 0 || len(raw2) == 0 {
		t.Fatal("Encode returned empty frame")
	}
	if &raw1[0] == &raw2[0] {
		t.Fatal("two Encode calls share the same backing array")
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("Encode is not deterministic:\n%x\n%x", raw1, raw2)
	}

	// 编码后修改调用方 payload/map，不应影响已经编码好的帧。
	payload[0] = 0xAA
	params["k"] = "mutated"
	gotHeader, gotPayload, err := Decode(raw1, DefaultLimits())
	if err != nil {
		t.Fatalf("Decode raw1: %v", err)
	}
	if !bytes.Equal(gotPayload, payloadBefore) {
		t.Fatalf("encoded frame aliased caller payload: got %x want %x", gotPayload, payloadBefore)
	}
	if gotHeader.Params["k"] != "v" {
		t.Fatalf("encoded frame aliased caller params: k = %v, want v", gotHeader.Params["k"])
	}

	// 修改 raw1 的 payload 区不应影响 raw2。
	raw1[len(raw1)-1] = 0xEE
	_, payload2, err := Decode(raw2, DefaultLimits())
	if err != nil {
		t.Fatalf("Decode raw2: %v", err)
	}
	if !bytes.Equal(payload2, payloadBefore) {
		t.Fatalf("raw2 changed after mutating raw1: got %x want %x", payload2, payloadBefore)
	}
}

// TestProtocolDecodeCopiesPayloadAndDoesNotMutateRaw 验证解码返回的 payload
// 不别名 raw，且解码不修改输入帧。
func TestProtocolDecodeCopiesPayloadAndDoesNotMutateRaw(t *testing.T) {
	h := Header{
		V:         ProtocolVersion,
		Kind:      KindFrame,
		SessionID: "s-1",
		StreamID:  "st-1",
		Seq:       1,
		Mode:      ModeDelta,
		Content:   "pty.output",
	}
	payload := []byte{0x01, 0x02, 0x03}
	raw, err := Encode(h, payload, DefaultLimits())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	rawBefore := append([]byte(nil), raw...)

	gotHeader, gotPayload, err := Decode(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !bytes.Equal(raw, rawBefore) {
		t.Fatalf("Decode mutated raw frame: got %x want %x", raw, rawBefore)
	}
	if !bytes.Equal(gotPayload, payload) {
		t.Fatalf("decoded payload = %x, want %x", gotPayload, payload)
	}
	if gotHeader.Seq != 1 {
		t.Fatalf("decoded seq = %d, want 1", gotHeader.Seq)
	}

	// 修改 raw 的 payload 区,已解码的 payload 不应变化。
	raw[len(raw)-1] = 0xEE
	if gotPayload[2] != 0x03 {
		t.Fatalf("decoded payload aliases raw: got %x", gotPayload)
	}
	// 修改已解码的 payload,raw 不应变化。
	gotPayload[0] = 0x99
	if raw[len(raw)-3] != 0x01 {
		t.Fatalf("decoded payload aliases raw: raw payload byte = %x, want 01", raw[len(raw)-3])
	}
}
