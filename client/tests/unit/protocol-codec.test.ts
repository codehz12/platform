import { describe, expect, it } from 'vitest'
import {
  ClientError,
  FrameCodecError,
  PROTOCOL_ERROR_CODES,
  isProtoError,
} from '../../src/protocol/errors'
import { decodeFrame, encodeFrame } from '../../src/protocol/frame-codec'
import { DEFAULT_LIMITS } from '../../src/protocol/limits'
import { PROTOCOL_VERSION, type Header, type Limits } from '../../src/protocol/types'

const encoder = new TextEncoder()

/** Manually assemble a wire frame: 4-byte big-endian length + JSON + payload. */
function rawFrame(headerJson: string, payload: Uint8Array = new Uint8Array(0)): Uint8Array {
  const header = encoder.encode(headerJson)
  const raw = new Uint8Array(4 + header.length + payload.length)
  new DataView(raw.buffer).setUint32(0, header.length, false)
  raw.set(header, 4)
  raw.set(payload, 4 + header.length)
  return raw
}

function codeOf(fn: () => unknown): string | undefined {
  try {
    fn()
  } catch (error) {
    if (error instanceof FrameCodecError) return error.code
    if (isProtoError(error)) return error.code
    return undefined
  }
  return undefined
}

function expectCodecError(fn: () => unknown, code: string): FrameCodecError {
  let caught: unknown
  try {
    fn()
  } catch (error) {
    caught = error
  }
  expect(caught).toBeInstanceOf(FrameCodecError)
  expect(caught).toBeInstanceOf(ClientError)
  const error = caught as FrameCodecError
  expect(error.code).toBe(code)
  expect(error.retryable).toBe(false)
  expect(isProtoError(error)).toBe(true)
  return error
}

describe('frame codec', () => {
  it('round-trips every kind with binary payloads intact', () => {
    const cases: Array<{ header: Header; payload?: Uint8Array }> = [
      {
        header: {
          v: PROTOCOL_VERSION,
          kind: 'hello',
          auth: { deviceId: 'dev-1', token: 'tok' },
          client: { name: 'platform-web', version: '0.1.0' },
          capabilities: ['pty.v1', 'fs.v1'],
        },
      },
      {
        header: {
          v: 1,
          kind: 'welcome',
          sessionId: 's-1',
          server: { name: 'platformd', version: '0.1.0' },
          capabilities: ['pty.v1', 'fs.v1'],
          limits: DEFAULT_LIMITS,
        },
      },
      {
        header: {
          v: 1,
          kind: 'request',
          sessionId: 's-1',
          requestId: 'r-1',
          capability: 'fs.v1',
          op: 'write',
          instanceId: 'i-1',
          viewId: 'v-1',
          target: '/tmp/a',
          idempotencyKey: 'idem-1',
          params: { overwrite: true },
        },
        payload: new Uint8Array([0x00, 0xff, 0x7f, 0x80, 0x0a]),
      },
      {
        header: {
          v: 1,
          kind: 'result',
          sessionId: 's-1',
          requestId: 'r-1',
          ok: false,
          error: {
            code: 'fs.not_found',
            message: 'not found',
            retryable: false,
            details: { path: 'a' },
          },
        },
      },
      {
        header: {
          v: 1,
          kind: 'frame',
          sessionId: 's-1',
          streamId: 'st-1',
          seq: 42,
          mode: 'end',
          content: 'pty.output',
          digest: 'abc',
          error: { code: 'pty.exit', message: 'exit', retryable: false },
        },
        payload: new Uint8Array([0xde, 0xad, 0xbe, 0xef]),
      },
      { header: { v: 1, kind: 'ack', sessionId: 's-1', streamId: 'st-1', seq: 42 } },
      { header: { v: 1, kind: 'ping', requestId: 'hb-1' } },
      { header: { v: 1, kind: 'pong', sessionId: 's-1', requestId: 'hb-1' } },
    ]

    for (const { header, payload } of cases) {
      const encoded = encodeFrame(header, payload)
      const decoded = decodeFrame(encoded)
      expect(decoded.header).toEqual(header)
      expect(decoded.payload).toEqual(payload ?? new Uint8Array(0))
    }
  })

  it('matches the wire vector (length prefix + compact JSON + payload)', () => {
    // Same field order as the Go protocol.Header struct for this subset.
    const headerJson = '{"v":1,"kind":"ping","requestId":"hb-1"}'
    const payload = new Uint8Array([0x00, 0xff, 0x01])
    const header: Header = { v: 1, kind: 'ping', requestId: 'hb-1' }

    const expected = rawFrame(headerJson, payload)
    expect(encodeFrame(header, payload)).toEqual(expected)

    const decoded = decodeFrame(expected)
    expect(decoded.header).toEqual(header)
    expect(decoded.payload).toEqual(payload)
  })

  it('decodes a Go-shaped frame with unknown fields, ok:false and binary payload', () => {
    const payload = new Uint8Array([0x00, 0x01, 0xfe, 0xff])
    const raw = rawFrame(
      '{"v":1,"kind":"result","sessionId":"s-1","requestId":"r-9","ok":false,"error":{"code":"x.y","message":"m","retryable":false,"details":{"n":1}},"future":{"unknown":true}}',
      payload,
    )
    const decoded = decodeFrame(raw)
    expect(decoded.header.ok).toBe(false)
    expect(decoded.header.error).toEqual({
      code: 'x.y',
      message: 'm',
      retryable: false,
      details: { n: 1 },
    })
    expect((decoded.header as unknown as Record<string, unknown>).future).toEqual({
      unknown: true,
    })
    expect(decoded.payload).toEqual(payload)

    // The returned payload is a copy, not an alias into the input buffer.
    payload[0] = 0xaa
    expect(decoded.payload[0]).toBe(0x00)
  })

  it('decodes a frame that is a subarray view into a larger buffer', () => {
    const frame = encodeFrame({ v: 1, kind: 'ack', streamId: 's', seq: 3 })
    const backing = new Uint8Array(frame.length + 10)
    backing.set(frame, 5)
    const view = backing.subarray(5, 5 + frame.length)
    const decoded = decodeFrame(view)
    expect(decoded.header).toEqual({ v: 1, kind: 'ack', streamId: 's', seq: 3 })
    expect(decoded.payload).toEqual(new Uint8Array(0))
  })

  it('enforces maxHeader/maxPayload on both encode and decode, falling back on zero limits', () => {
    const header: Header = { v: 1, kind: 'ping' }
    const headerLength = encodeFrame(header).length - 4

    expect(() => encodeFrame(header, undefined, { ...DEFAULT_LIMITS, maxHeader: headerLength })).not.toThrow()
    expectCodecError(
      () => encodeFrame(header, undefined, { ...DEFAULT_LIMITS, maxHeader: headerLength - 1 }),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => encodeFrame(header, new Uint8Array(5), { ...DEFAULT_LIMITS, maxPayload: 4 }),
      PROTOCOL_ERROR_CODES.badFrame,
    )

    // Limits <= 0 mean "use the default" (matches Go effectiveLimits).
    expect(() => encodeFrame(header, undefined, { ...DEFAULT_LIMITS, maxHeader: 0 })).not.toThrow()
    expect(decodeFrame(encodeFrame(header), { ...DEFAULT_LIMITS, maxHeader: 0 })).toBeTruthy()

    const raw = rawFrame('{"v":1,"kind":"ping"}', new Uint8Array([1, 2, 3]))
    expectCodecError(
      () => decodeFrame(raw, { ...DEFAULT_LIMITS, maxPayload: 2 }),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    const tooLongHeader = new Uint8Array(4 + headerLength + 1)
    new DataView(tooLongHeader.buffer).setUint32(0, headerLength + 1, false)
    expectCodecError(
      () => decodeFrame(tooLongHeader, { ...DEFAULT_LIMITS, maxHeader: headerLength }),
      PROTOCOL_ERROR_CODES.badFrame,
    )
  })

  it('rejects truncated, empty, oversized and trailing-data frames as protocol.bad_frame', () => {
    const valid = encodeFrame({ v: 1, kind: 'ping' })
    expectCodecError(() => decodeFrame(new Uint8Array(0)), 'protocol.bad_frame')
    expectCodecError(() => decodeFrame(new Uint8Array([0, 0, 0])), 'protocol.bad_frame')
    expectCodecError(() => decodeFrame(valid.subarray(0, valid.length - 1)), 'protocol.bad_frame')

    // A length prefix larger than the remaining bytes.
    const badLength = new Uint8Array(4)
    new DataView(badLength.buffer).setUint32(0, 99, false)
    expectCodecError(() => decodeFrame(badLength), 'protocol.bad_frame')

    // JSON with a second value after the header object.
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":1,"kind":"ping"}{"v":1,"kind":"ping"}')),
      'protocol.bad_frame',
    )
    // Non-object headers.
    for (const json of ['null', '[]', '"x"', '42', '']) {
      expectCodecError(() => decodeFrame(rawFrame(json)), 'protocol.bad_frame')
    }
    // Invalid UTF-8 inside the header bytes.
    const invalidUtf8 = new Uint8Array([0, 0, 0, 1, 0xff])
    expectCodecError(() => decodeFrame(invalidUtf8), 'protocol.bad_frame')
    // A UTF-8 BOM is not valid JSON whitespace (matches the Go decoder).
    const bomHeader = new Uint8Array([0xef, 0xbb, 0xbf, 0x7b, 0x7d])
    const bomFrame = new Uint8Array(4 + bomHeader.length)
    new DataView(bomFrame.buffer).setUint32(0, bomHeader.length, false)
    bomFrame.set(bomHeader, 4)
    expectCodecError(() => decodeFrame(bomFrame), 'protocol.bad_frame')
  })

  it('maps envelope violations to protocol codes', () => {
    expectCodecError(
      () => decodeFrame(rawFrame('{"kind":"ping"}')),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":0,"kind":"ping"}')),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":1}')),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":1,"kind":""}')),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":"1","kind":"ping"}')),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":1.5,"kind":"ping"}')),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":2,"kind":"ping"}')),
      PROTOCOL_ERROR_CODES.versionMismatch,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":-1,"kind":"ping"}')),
      PROTOCOL_ERROR_CODES.versionMismatch,
    )
    expectCodecError(
      () => decodeFrame(rawFrame('{"v":1,"kind":"notice"}')),
      PROTOCOL_ERROR_CODES.unsupported,
    )
    expect(codeOf(() => decodeFrame(rawFrame('{"v":1,"kind":"notice"}')))).toBe(
      'protocol.unsupported',
    )
  })

  it('validates the envelope on encode as well', () => {
    expectCodecError(
      () => encodeFrame({ v: 0, kind: 'ping' } as Header),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => encodeFrame({ v: 2, kind: 'ping' } as Header),
      PROTOCOL_ERROR_CODES.versionMismatch,
    )
    expectCodecError(
      () => encodeFrame({ v: 1, kind: '' } as unknown as Header),
      PROTOCOL_ERROR_CODES.badFrame,
    )
    expectCodecError(
      () => encodeFrame({ v: 1, kind: 'notice' } as unknown as Header),
      PROTOCOL_ERROR_CODES.unsupported,
    )
  })

  it('does not mutate the caller payload or header', () => {
    const payload = new Uint8Array([1, 2, 3])
    const header: Header = { v: 1, kind: 'frame', streamId: 'st', seq: 1, mode: 'delta' }
    const encoded = encodeFrame(header, payload)
    expect(payload).toEqual(new Uint8Array([1, 2, 3]))
    expect(header).toEqual({ v: 1, kind: 'frame', streamId: 'st', seq: 1, mode: 'delta' })
    payload[0] = 9
    expect(decodeFrame(encoded).payload).toEqual(new Uint8Array([1, 2, 3]))
  })

  it('keeps malformed limits/unknown fields out of the literal comparison', () => {
    const limits: Limits = { ...DEFAULT_LIMITS, heartbeatIntervalMs: 1 }
    const raw = rawFrame(
      '{"v":1,"kind":"welcome","sessionId":"s","capabilities":["pty.v1"],"limits":{"maxHeader":1,"maxPayload":1,"streamWindow":1,"heartbeatIntervalMs":1,"heartbeatTimeoutMs":1}}',
    )
    const decoded = decodeFrame(raw, limits)
    expect(decoded.header.limits).toEqual({
      maxHeader: 1,
      maxPayload: 1,
      streamWindow: 1,
      heartbeatIntervalMs: 1,
      heartbeatTimeoutMs: 1,
    })
  })
})
