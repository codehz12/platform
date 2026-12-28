import type { Direction, Mode, ProtoError } from '../protocol/types'

/**
 * One incoming stream frame as delivered to a StreamHandle owner. `mode`,
 * `content`, `payload`, `digest` and `error` are opaque to the connection
 * layer; the capability Renderer interprets them.
 */
export interface IncomingFrame {
  seq: number
  mode: Mode
  content: string
  payload: Uint8Array
  digest?: string
  error?: ProtoError
}

/** Final frame information passed to `onEnded` after `end` is acked. */
export interface EndInfo {
  seq: number
  content: string
  error?: ProtoError
  payload: Uint8Array
}

/**
 * Owner-facing handle for a single logical stream (frozen contract in
 * docs/impl/README.md and design/plan/client-implementation.md §3).
 */
export interface StreamHandle {
  readonly id: string
  readonly direction: Direction
  readonly content: string
  readonly state: 'open' | 'ended' | 'expired' | 'detached'

  onFrame(fn: (f: IncomingFrame) => void | Promise<void>): void
  onEnded(fn: (end: EndInfo) => void): void
  onExpired(fn: (e: ProtoError) => void): void
  onAck(fn: (ackedSeq: number, confirmedBytes: number) => void): void

  /**
   * For client->server streams: resolves once the frame is in the unacked
   * buffer, not when the server has applied it.
   */
  write(payload: Uint8Array, opts?: { digest?: string }): Promise<void>
  end(): Promise<void>
  /** Waits until every frame of this direction, including `end`, is acked. */
  drain(): Promise<void>
  /** Unsubscribes the stream without stopping the server-side instance. */
  detach(): Promise<void>
}
