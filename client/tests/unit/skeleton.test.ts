import { describe, expect, it } from 'vitest'
import {
  ClientError,
  NotImplementedError,
  isProtoError,
  notImplemented,
} from '../../src/protocol/errors'
import { decodeFrame, encodeFrame } from '../../src/protocol/frame-codec'
import { DEFAULT_LIMITS } from '../../src/protocol/limits'

describe('protocol skeleton (round 2 real codec)', () => {
  it('exposes the frozen default limits', () => {
    expect(DEFAULT_LIMITS).toEqual({
      maxHeader: 65_536,
      maxPayload: 65_536,
      streamWindow: 262_144,
      heartbeatIntervalMs: 30_000,
      heartbeatTimeoutMs: 10_000,
    })
  })

  it('round-trips a frame through the real codec instead of a placeholder', () => {
    const encoded = encodeFrame({ v: 1, kind: 'ping', requestId: 'r-1' })
    expect(decodeFrame(encoded)).toEqual({
      header: { v: 1, kind: 'ping', requestId: 'r-1' },
      payload: new Uint8Array(0),
    })

    let code: string | undefined
    try {
      decodeFrame(new Uint8Array())
    } catch (error) {
      if (isProtoError(error)) code = error.code
    }
    expect(code).toBe('protocol.bad_frame')
  })

  it('keeps local errors distinguishable from real results', () => {
    const error = new ClientError('client.timeout', 'request timed out', true, {
      outcome: 'unknown',
    })
    expect(error).toBeInstanceOf(Error)
    expect(error.code).toBe('client.timeout')
    expect(error.retryable).toBe(true)
    expect(isProtoError(error)).toBe(true)
    expect(isProtoError({ code: 'x' })).toBe(false)
  })

  it('keeps NotImplementedError for remaining placeholder leaves', () => {
    expect(() => notImplemented('some leaf')).toThrow(NotImplementedError)
    expect(() => notImplemented('some leaf')).toThrow('not implemented: some leaf')
  })
})
