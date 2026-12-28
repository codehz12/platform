package rpc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultLimits(t *testing.T) {
	got := DefaultLimits()
	want := Limits{MaxHeader: 64 << 10, MaxPayload: 1 << 20}
	if got != want {
		t.Fatalf("DefaultLimits() = %+v, want %+v", got, want)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	okTrue, okFalse := true, false
	payload := []byte{0x00, 0x01, 0x02, 0xff, 0x7f, 0x80, 'a', 'b'}
	tests := []struct {
		name    string
		msg     Message
		payload []byte
	}{
		{
			name: "hello",
			msg:  Message{V: Version, Kind: KindHello, PluginID: "pty", Version: "1.2.3", Capabilities: []string{"pty.v1", "fs.v1"}},
		},
		{
			name: "welcome",
			msg:  Message{V: Version, Kind: KindWelcome, Limits: map[string]any{"maxPayload": float64(64 << 10)}},
		},
		{
			name: "request-with-payload",
			msg: Message{
				V:      Version,
				Kind:   KindRequest,
				ID:     "r-1",
				Method: "plugin.request",
				Params: json.RawMessage(`{"sessionId":"s-1","params":{"rows":24}}`),
			},
			payload: payload,
		},
		{
			name: "result-ok",
			msg: Message{
				V:      Version,
				Kind:   KindResult,
				ID:     "r-1",
				OK:     &okTrue,
				Result: json.RawMessage(`{"streams":[{"streamId":"st-1"}]}`),
			},
			payload: []byte{0, 1, 2, 255},
		},
		{
			name: "result-error",
			msg: Message{
				V:    Version,
				Kind: KindResult,
				ID:   "r-2",
				OK:   &okFalse,
				Error: &Error{
					Code:      "pty.invalid_size",
					Message:   "rows must be > 0",
					Retryable: true,
					Details:   map[string]any{"rows": float64(0)},
				},
			},
		},
		{
			name:    "notice",
			msg:     Message{V: Version, Kind: KindNotice, Method: "plugin.stream.closed", Params: json.RawMessage(`{"streamId":"st-1"}`)},
			payload: nil,
		},
		{
			name: "result-omitted-empty",
			msg:  Message{V: Version, Kind: KindResult, ID: "r-3", OK: &okTrue},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.msg
			// 调用方传入错误/过时的 payloadLength 时必须被自动纠正。
			msg.PayloadLength = 12345

			raw, err := EncodeMessage(msg, tc.payload, DefaultLimits())
			if err != nil {
				t.Fatalf("EncodeMessage: %v", err)
			}
			if msg.PayloadLength != 12345 {
				t.Fatalf("EncodeMessage mutated caller's message: PayloadLength = %d", msg.PayloadLength)
			}

			// 验证 4 字节大端 L = JSON 头长度，总长度 = 4+L+payload。
			if len(raw) < 4 {
				t.Fatalf("frame too short: %d", len(raw))
			}
			headerLen := binary.BigEndian.Uint32(raw[:4])
			if int(headerLen) != len(raw)-4-len(tc.payload) {
				t.Fatalf("header length field = %d, want %d", headerLen, len(raw)-4-len(tc.payload))
			}
			header := raw[4 : 4+headerLen]

			// 头里的 payloadLength 由编码器写入。
			var flat map[string]json.RawMessage
			if err := json.Unmarshal(header, &flat); err != nil {
				t.Fatalf("header is not JSON: %v (%s)", err, header)
			}
			plRaw, has := flat["payloadLength"]
			if len(tc.payload) == 0 {
				if has {
					t.Fatalf("empty payload must omit payloadLength, header = %s", header)
				}
			} else {
				if !has {
					t.Fatalf("non-empty payload must set payloadLength, header = %s", header)
				}
				var n int
				if err := json.Unmarshal(plRaw, &n); err != nil || n != len(tc.payload) {
					t.Fatalf("payloadLength = %s (%v), want %d", plRaw, err, len(tc.payload))
				}
			}

			// DecodeMessage 往返。
			decMsg, decPayload, err := DecodeMessage(raw, DefaultLimits())
			if err != nil {
				t.Fatalf("DecodeMessage: %v", err)
			}
			if decMsg.PayloadLength != len(tc.payload) {
				t.Fatalf("decoded payloadLength = %d, want %d", decMsg.PayloadLength, len(tc.payload))
			}
			if !bytes.Equal(decPayload, tc.payload) {
				t.Fatalf("decoded payload = %x, want %x", decPayload, tc.payload)
			}
			checkMessageCore(t, tc.msg, decMsg)

			// WriteMessage/ReadMessage 往返（字节缓冲）。
			var buf bytes.Buffer
			if err := WriteMessage(&buf, tc.msg, tc.payload, DefaultLimits()); err != nil {
				t.Fatalf("WriteMessage: %v", err)
			}
			if !bytes.Equal(buf.Bytes(), raw) {
				t.Fatalf("WriteMessage and EncodeMessage produced different bytes")
			}
			readMsg, readPayload, err := ReadMessage(&buf, DefaultLimits())
			if err != nil {
				t.Fatalf("ReadMessage: %v", err)
			}
			checkMessageCore(t, tc.msg, readMsg)
			if !bytes.Equal(readPayload, tc.payload) {
				t.Fatalf("read payload = %x, want %x", readPayload, tc.payload)
			}
		})
	}
}

// checkMessageCore 对比消息的核心字段（忽略调用方可能预置的 PayloadLength）。
func checkMessageCore(t *testing.T, want, got Message) {
	t.Helper()
	want.PayloadLength = 0
	got.PayloadLength = 0
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("message = %+v, want %+v", got, want)
	}
}

func TestMessagePayloadLengthCanBeOmitting(t *testing.T) {
	// 旧式帧（头里没有 payloadLength）：缺失按 0，payload 为空即可解码。
	header := []byte(`{"v":1,"kind":"notice","method":"plugin.ping"}`)
	raw := rawFrame(header, nil)

	msg, payload, err := DecodeMessage(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("DecodeMessage: %v", err)
	}
	if msg.PayloadLength != 0 || len(payload) != 0 {
		t.Fatalf("payloadLength = %d, payload = %x; want 0/empty", msg.PayloadLength, payload)
	}
	if msg.Kind != KindNotice || msg.Method != "plugin.ping" {
		t.Fatalf("decoded msg = %+v", msg)
	}

	// ReadMessage 同样接受缺失 payloadLength 的帧。
	msg2, payload2, err := ReadMessage(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if msg2.Method != "plugin.ping" || len(payload2) != 0 {
		t.Fatalf("read msg = %+v payload=%x", msg2, payload2)
	}
}

func TestUnknownHeaderFieldsIgnored(t *testing.T) {
	header := []byte(`{"v":1,"kind":"notice","method":"plugin.stream.closed","params":{"streamId":"st-1"},"payloadLength":3,"futureField":{"nested":[1,2,3]},"another":null}`)
	raw := rawFrame(header, []byte("abc"))

	for _, decode := range []struct {
		name string
		fn   func() (Message, []byte, error)
	}{
		{"DecodeMessage", func() (Message, []byte, error) { return DecodeMessage(raw, DefaultLimits()) }},
		{"ReadMessage", func() (Message, []byte, error) { return ReadMessage(bytes.NewReader(raw), DefaultLimits()) }},
	} {
		t.Run(decode.name, func(t *testing.T) {
			msg, payload, err := decode.fn()
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if msg.Kind != KindNotice || msg.Method != "plugin.stream.closed" {
				t.Fatalf("msg = %+v", msg)
			}
			if string(msg.Params) != `{"streamId":"st-1"}` {
				t.Fatalf("params = %s", msg.Params)
			}
			if string(payload) != "abc" {
				t.Fatalf("payload = %q", payload)
			}
		})
	}
}

func TestEncodeMessageValidation(t *testing.T) {
	tests := []struct {
		name    string
		msg     Message
		payload []byte
		limits  Limits
		code    string
	}{
		{
			name: "version-2",
			msg:  Message{V: 2, Kind: KindRequest, ID: "r-1", Method: "m"},
			code: "protocol.version_mismatch",
		},
		{
			name: "version-0",
			msg:  Message{V: 0, Kind: KindRequest, ID: "r-1", Method: "m"},
			code: "protocol.version_mismatch",
		},
		{
			name: "unknown-kind",
			msg:  Message{V: Version, Kind: "alien"},
			code: "protocol.unsupported",
		},
		{
			name: "empty-kind",
			msg:  Message{V: Version, Kind: ""},
			code: "protocol.unsupported",
		},
		{
			name:    "payload-too-large",
			msg:     Message{V: Version, Kind: KindRequest, ID: "r-1", Method: "m"},
			payload: make([]byte, 9),
			limits:  Limits{MaxHeader: 4096, MaxPayload: 8},
			code:    "protocol.bad_frame",
		},
		{
			name:   "header-too-large",
			msg:    Message{V: Version, Kind: KindRequest, ID: "r-1", Method: strings.Repeat("m", 1000)},
			limits: Limits{MaxHeader: 64, MaxPayload: 1024},
			code:   "protocol.bad_frame",
		},
		{
			name: "invalid-params-json",
			msg:  Message{V: Version, Kind: KindRequest, ID: "r-1", Method: "m", Params: json.RawMessage(`{not-json`)},
			code: "protocol.bad_frame",
		},
		{
			name: "unmarshalable-error-details",
			msg: Message{
				V: Version, Kind: KindResult, ID: "r-1", OK: boolPtr(false),
				Error: &Error{Code: "internal", Message: "x", Details: map[string]any{"bad": func() {}}},
			},
			code: "protocol.bad_frame",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			limits := tc.limits
			if limits == (Limits{}) {
				limits = DefaultLimits()
			}
			raw, err := EncodeMessage(tc.msg, tc.payload, limits)
			if err == nil {
				t.Fatalf("EncodeMessage succeeded with %d bytes, want error", len(raw))
			}
			if raw != nil {
				t.Fatalf("EncodeMessage returned partial frame %x with error", raw)
			}
			wantCode(t, err, tc.code)
		})
	}
}

func TestEncodeMessageZeroLimitsUseDefaults(t *testing.T) {
	// 非正限制回退到默认，避免零值 Limits 让 API 不可用。
	raw, err := EncodeMessage(Message{V: Version, Kind: KindNotice, Method: "m"}, []byte("ok"), Limits{})
	if err != nil {
		t.Fatalf("EncodeMessage with zero Limits: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("empty frame")
	}
	msg, payload, err := DecodeMessage(raw, Limits{})
	if err != nil {
		t.Fatalf("DecodeMessage with zero Limits: %v", err)
	}
	if msg.Method != "m" || string(payload) != "ok" {
		t.Fatalf("msg=%+v payload=%q", msg, payload)
	}
}

func TestDecodeFrameFormatErrors(t *testing.T) {
	defaultLimits := DefaultLimits()
	smallHeader := Limits{MaxHeader: 64, MaxPayload: 1024}
	smallPayload := Limits{MaxHeader: 4096, MaxPayload: 8}

	// readMode 描述同一条原始字节在 ReadMessage（字节流）下的预期：
	//   "code"  -> 与 DecodeMessage 相同的 protocol.* 错误
	//   "eof"   -> io.EOF
	//   "ueof"  -> io.ErrUnexpectedEOF
	//   "stream"-> ReadMessage 会先读到一条合法帧（流没有帧总长信息）
	badHeaders := []struct {
		name     string
		raw      []byte
		limits   Limits
		code     string
		readMode string
	}{
		{
			name:     "empty-frame",
			raw:      nil,
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "eof",
		},
		{
			name:     "shorter-than-length-field",
			raw:      []byte{0, 0, 1},
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "ueof",
		},
		{
			name:     "zero-header-length",
			raw:      []byte{0, 0, 0, 0},
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "header-length-over-limit",
			raw:      []byte{0, 0, 0, 200},
			limits:   smallHeader,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "truncated-header",
			raw:      append([]byte{0, 0, 0, 20}, []byte(`{"v":1}`)...),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "ueof",
		},
		{
			name:     "invalid-json",
			raw:      rawFrame([]byte(`{not-json`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "json-array",
			raw:      rawFrame([]byte(`[]`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "json-null",
			raw:      rawFrame([]byte(`null`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "json-string",
			raw:      rawFrame([]byte(`"hello"`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "non-utf8-header",
			raw:      rawFrame([]byte("{\"v\":1,\"kind\":\"request\",\"method\":\"\xff\"}"), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "version-mismatch",
			raw:      rawFrame([]byte(`{"v":2,"kind":"request","id":"r-1","method":"m"}`), nil),
			limits:   defaultLimits,
			code:     "protocol.version_mismatch",
			readMode: "code",
		},
		{
			name:     "missing-version",
			raw:      rawFrame([]byte(`{"kind":"request","id":"r-1","method":"m"}`), nil),
			limits:   defaultLimits,
			code:     "protocol.version_mismatch",
			readMode: "code",
		},
		{
			name:     "unknown-kind",
			raw:      rawFrame([]byte(`{"v":1,"kind":"pong"}`), nil),
			limits:   defaultLimits,
			code:     "protocol.unsupported",
			readMode: "code",
		},
		{
			name:     "missing-kind",
			raw:      rawFrame([]byte(`{"v":1}`), nil),
			limits:   defaultLimits,
			code:     "protocol.unsupported",
			readMode: "code",
		},
		{
			name:     "negative-payload-length",
			raw:      rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":-1}`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "payload-length-wrong-type",
			raw:      rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":"3"}`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "payload-length-over-limit",
			raw:      rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":9}`), make([]byte, 9)),
			limits:   smallPayload,
			code:     "protocol.bad_frame",
			readMode: "code",
		},
		{
			name:     "truncated-payload",
			raw:      rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":4}`), []byte("ab")),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "ueof",
		},
		{
			name:     "trailing-bytes",
			raw:      rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":2}`), []byte("abc")),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "stream",
		},
		{
			name:     "payload-claimed-but-absent",
			raw:      rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":1}`), nil),
			limits:   defaultLimits,
			code:     "protocol.bad_frame",
			readMode: "eof",
		},
	}

	for _, tc := range badHeaders {
		t.Run(tc.name, func(t *testing.T) {
			// DecodeMessage 针对完整内存帧，必须严格校验总长度。
			_, _, err := DecodeMessage(tc.raw, tc.limits)
			wantCode(t, err, tc.code)

			// ReadMessage 面对字节流：能判定的协议错误要报 protocol.*，帧内
			// 截断则是 io 错误；有尾随字节时它只读到本帧声明的长度。
			switch tc.readMode {
			case "code":
				_, _, err = ReadMessage(bytes.NewReader(tc.raw), tc.limits)
				wantCode(t, err, tc.code)
			case "eof":
				_, _, err = ReadMessage(bytes.NewReader(tc.raw), tc.limits)
				if !errors.Is(err, io.EOF) {
					t.Fatalf("ReadMessage: error = %v (%T), want io.EOF", err, err)
				}
				wantNoCodecRPCError(t, err)
			case "ueof":
				_, _, err = ReadMessage(bytes.NewReader(tc.raw), tc.limits)
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("ReadMessage: error = %v (%T), want io.ErrUnexpectedEOF", err, err)
				}
				wantNoCodecRPCError(t, err)
			case "stream":
				msg, payload, err := ReadMessage(bytes.NewReader(tc.raw), tc.limits)
				if err != nil {
					t.Fatalf("ReadMessage: %v", err)
				}
				if string(payload) != "ab" || msg.PayloadLength != 2 {
					t.Fatalf("ReadMessage: msg=%+v payload=%q, want declared 2 bytes", msg, payload)
				}
			default:
				t.Fatalf("unknown readMode %q", tc.readMode)
			}
		})
	}
}

func TestReadMessageTruncatedHeaderIsIOError(t *testing.T) {
	header := []byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":2}`)
	// 声明 L 比实际提供的头长 10 字节：DecodeMessage 判协议错误，ReadMessage
	// 读完已有字节后遇到 EOF，属于帧内截断。
	declared := uint32(len(header) + 10)
	raw := make([]byte, 4)
	raw[0] = byte(declared >> 24)
	raw[1] = byte(declared >> 16)
	raw[2] = byte(declared >> 8)
	raw[3] = byte(declared)
	raw = append(raw, header...)
	raw = append(raw, []byte("hi")...)

	_, _, err := DecodeMessage(raw, DefaultLimits())
	wantCode(t, err, "protocol.bad_frame")

	_, _, err = ReadMessage(bytes.NewReader(raw), DefaultLimits())
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadMessage: error = %v (%T), want io.ErrUnexpectedEOF", err, err)
	}
	wantNoCodecRPCError(t, err)
}

// wantNoCodecRPCError 断言 err 不是 *Error（用于 io 读取失败）。
func wantNoCodecRPCError(t *testing.T, err error) {
	t.Helper()
	var re *Error
	if errors.As(err, &re) {
		t.Fatalf("error = %v (%T) is *rpc.Error, want plain io error", err, err)
	}
}

func TestDecodeMessagePayloadIsACopy(t *testing.T) {
	payload := []byte("original")
	frame := rawFrame([]byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":8}`), payload)
	_, got, err := DecodeMessage(frame, DefaultLimits())
	if err != nil {
		t.Fatalf("DecodeMessage: %v", err)
	}
	if string(got) != "original" {
		t.Fatalf("payload = %q", got)
	}
	copy(payload, []byte("MUTATED!"))
	// frame 是独立构造的，但改 payload 切片不应影响 DecodeMessage 的结果。
	if string(got) != "original" {
		t.Fatalf("decoded payload aliases caller buffer: %q", got)
	}
	// 修改原帧的字节也不应影响已返回的 payload。
	frame[len(frame)-1] = 'X'
	if string(got) != "original" {
		t.Fatalf("decoded payload aliases frame buffer: %q", got)
	}
}

func TestPayloadSizeBoundaries(t *testing.T) {
	defaults := DefaultLimits()
	sizes := []int{0, 1, 1024, defaults.MaxPayload - 1, defaults.MaxPayload}
	for _, size := range sizes {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i * 31)
		}
		msg := Message{V: Version, Kind: KindRequest, ID: "r-1", Method: "plugin.request", Params: json.RawMessage(`{}`)}
		raw, err := EncodeMessage(msg, payload, defaults)
		if err != nil {
			t.Fatalf("EncodeMessage(payload=%d): %v", size, err)
		}
		decMsg, decPayload, err := DecodeMessage(raw, defaults)
		if err != nil {
			t.Fatalf("DecodeMessage(payload=%d): %v", size, err)
		}
		if decMsg.PayloadLength != size {
			t.Fatalf("payloadLength = %d, want %d", decMsg.PayloadLength, size)
		}
		if len(decPayload) != size || !bytes.Equal(decPayload, payload) {
			t.Fatalf("payload round trip failed for size %d", size)
		}

		// 同一帧用字节流读取也必须一致。
		readMsg, readPayload, err := ReadMessage(bytes.NewReader(raw), defaults)
		if err != nil {
			t.Fatalf("ReadMessage(payload=%d): %v", size, err)
		}
		if readMsg.PayloadLength != size || !bytes.Equal(readPayload, payload) {
			t.Fatalf("read round trip failed for size %d", size)
		}
	}

	// 超过默认 MaxPayload 必须拒绝，且不产生帧。
	tooBig := make([]byte, defaults.MaxPayload+1)
	raw, err := EncodeMessage(Message{V: Version, Kind: KindNotice, Method: "m"}, tooBig, defaults)
	if err == nil || raw != nil {
		t.Fatalf("oversized payload accepted: err=%v raw=%d", err, len(raw))
	}
	wantCode(t, err, "protocol.bad_frame")
}

func TestReadMessageStreamAndShortReads(t *testing.T) {
	var stream bytes.Buffer
	type frame struct {
		msg     Message
		payload []byte
	}
	okTrue := true
	frames := []frame{
		{Message{V: Version, Kind: KindRequest, ID: "r-1", Method: "a", Params: json.RawMessage(`{}`)}, []byte("first")},
		{Message{V: Version, Kind: KindResult, ID: "r-1", OK: &okTrue, Result: json.RawMessage(`{"ok":true}`)}, nil},
		{Message{V: Version, Kind: KindNotice, Method: "n"}, []byte{0, 255, 0, 255}},
	}
	for _, f := range frames {
		raw := mustEncodeFrame(t, f.msg, f.payload, DefaultLimits())
		stream.Write(raw)
	}

	// 每次只读 1 字节，模拟短读；连续帧必须逐个正确切分。
	r := &chunkedReader{r: bytes.NewReader(stream.Bytes()), max: 1}
	for i, want := range frames {
		msg, payload, err := ReadMessage(r, DefaultLimits())
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		checkMessageCore(t, want.msg, msg)
		if !bytes.Equal(payload, want.payload) {
			t.Fatalf("frame %d payload = %x, want %x", i, payload, want.payload)
		}
	}
	if _, _, err := ReadMessage(r, DefaultLimits()); !errors.Is(err, io.EOF) {
		t.Fatalf("after last frame: err = %v, want io.EOF", err)
	}
}

func TestReadMessageTruncatedFrames(t *testing.T) {
	okTrue := true
	full := mustEncodeFrame(t, Message{V: Version, Kind: KindResult, ID: "r-1", OK: &okTrue, Result: json.RawMessage(`{}`)}, []byte("payload"), DefaultLimits())
	headerLen := binary.BigEndian.Uint32(full[:4])

	tests := []struct {
		name string
		raw  []byte
	}{
		{"length-prefix-partial", full[:2]},
		{"header-partial", full[:4+int(headerLen)-1]},
		{"payload-partial", full[:len(full)-1]},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ReadMessage(bytes.NewReader(tc.raw), DefaultLimits())
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("error = %v (%T), want io.ErrUnexpectedEOF", err, err)
			}
			wantNoCodecRPCError(t, err)
		})
	}

	// 帧边界处直接 EOF。
	if _, _, err := ReadMessage(bytes.NewReader(nil), DefaultLimits()); !errors.Is(err, io.EOF) {
		t.Fatalf("empty reader: err = %v, want io.EOF", err)
	}
}

func TestReadMessageRejectsOversizedDeclaredLengthsBeforeReading(t *testing.T) {
	// 头长度超过上限：只给出 4 字节长度，ReadMessage 必须立即报协议错误，
	// 而不是继续阻塞等待根本不存在的头。
	raw := []byte{0x00, 0x01, 0x00, 0x01} // L = 65537
	_, _, err := ReadMessage(bytes.NewReader(raw), DefaultLimits())
	wantCode(t, err, "protocol.bad_frame")

	// payloadLength 超限：头完整但不给 payload；解码头后立即拒绝。
	header := []byte(`{"v":1,"kind":"result","id":"x","ok":true,"payloadLength":1048577}`)
	raw = rawFrame(header, nil)
	_, _, err = ReadMessage(bytes.NewReader(raw), DefaultLimits())
	wantCode(t, err, "protocol.bad_frame")
}

func TestWriteMessageShortWrites(t *testing.T) {
	okTrue := true
	msg := Message{V: Version, Kind: KindResult, ID: "r-1", OK: &okTrue, Result: json.RawMessage(`{"ok":true}`)}
	payload := []byte("short-write-payload")
	want := mustEncodeFrame(t, msg, payload, DefaultLimits())

	// 每次最多写 3 字节且返回 nil error：WriteMessage 必须循环写完。
	w := &shortWriter{max: 3}
	if err := WriteMessage(w, msg, payload, DefaultLimits()); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	if !bytes.Equal(w.buf.Bytes(), want) {
		t.Fatalf("written bytes differ from EncodeMessage output")
	}

	// 累计写 5 字节后失败：错误必须原样返回，且不是 *Error。
	boom := errors.New("boom")
	fw := &failWriter{err: boom, failAt: 5}
	err := WriteMessage(fw, msg, payload, DefaultLimits())
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want boom", err)
	}
	wantNoCodecRPCError(t, err)
	if fw.written != 5 {
		t.Fatalf("written = %d, want 5", fw.written)
	}

	// 写 0 字节且无错误：io.ErrShortWrite，而不是死循环。
	if err := WriteMessage(zeroWriter{}, msg, payload, DefaultLimits()); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("zero writer: err = %v, want io.ErrShortWrite", err)
	}

	// 编码失败时不得写出任何字节。
	var buf bytes.Buffer
	bad := Message{V: 99, Kind: KindNotice, Method: "m"}
	if err := WriteMessage(&buf, bad, nil, DefaultLimits()); err == nil {
		t.Fatal("WriteMessage succeeded for bad version")
	}
	if buf.Len() != 0 {
		t.Fatalf("WriteMessage wrote %d bytes before failing", buf.Len())
	}
}
