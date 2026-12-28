import type { ProtoError } from './types'

/**
 * Marker for unfinished code paths (kept for tests/tools). P0 production
 * paths should not use it; messages start with `not implemented: `.
 */
export class NotImplementedError extends Error {
  constructor(what: string) {
    super(`not implemented: ${what}`)
    this.name = 'NotImplementedError'
  }
}

export function notImplemented(what: string): never {
  throw new NotImplementedError(what)
}

/**
 * Local connection-layer error. Server errors keep their original
 * `ProtoError` shape; locally generated failures use the `client.` prefix
 * (see design/client/connection.md “本地错误”).
 */
export class ClientError extends Error implements ProtoError {
  readonly code: string
  readonly retryable: boolean
  readonly details?: Record<string, unknown>

  constructor(
    code: string,
    message: string,
    retryable = false,
    details?: Record<string, unknown>,
  ) {
    super(message)
    this.name = 'ClientError'
    this.code = code
    this.retryable = retryable
    this.details = details
  }
}

export const CLIENT_ERROR_CODES = {
  notConnected: 'client.not_connected',
  connectionLost: 'client.connection_lost',
  timeout: 'client.timeout',
  protocolError: 'client.protocol_error',
  tls: 'client.tls',
} as const

export type ClientErrorCode = (typeof CLIENT_ERROR_CODES)[keyof typeof CLIENT_ERROR_CODES]

/**
 * Wire-level protocol error codes used by the frame codec and by the
 * connection layer when a peer violates the envelope rules. They are stable
 * `ProtoError.code` strings (design/protocol/README.md §7), not local
 * `client.*` errors.
 */
export const PROTOCOL_ERROR_CODES = {
  badFrame: 'protocol.bad_frame',
  versionMismatch: 'protocol.version_mismatch',
  unsupported: 'protocol.unsupported',
} as const

export type ProtocolErrorCode = (typeof PROTOCOL_ERROR_CODES)[keyof typeof PROTOCOL_ERROR_CODES]

/**
 * Error raised by `encodeFrame`/`decodeFrame`. It is a `ClientError` (so it
 * implements `ProtoError` and satisfies `isProtoError`) whose `code` is the
 * specific protocol code, letting callers tell a malformed frame from a
 * version mismatch or an unknown message kind. `retryable` is always false:
 * retrying the same bytes can never succeed.
 */
export class FrameCodecError extends ClientError {
  constructor(code: string, message: string, details?: Record<string, unknown>) {
    super(code, message, false, details)
    this.name = 'FrameCodecError'
  }
}

export function frameCodecError(
  code: ProtocolErrorCode,
  message: string,
  details?: Record<string, unknown>,
): FrameCodecError {
  return new FrameCodecError(code, message, details)
}

export function isProtoError(value: unknown): value is ProtoError {
  if (typeof value !== 'object' || value === null) return false
  const candidate = value as Partial<ProtoError>
  return (
    typeof candidate.code === 'string' &&
    typeof candidate.message === 'string' &&
    typeof candidate.retryable === 'boolean'
  )
}
