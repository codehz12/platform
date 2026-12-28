/**
 * Protocol v0 (wire version 1) envelope and stream types.
 *
 * Field names follow design/protocol/README.md. The kernel understands the
 * envelope, routing, streams, seq/ack, version and permissions only; the
 * payload stays opaque to both kernel and connection layer.
 */

export const PROTOCOL_VERSION = 1 as const

export type Kind =
  | 'hello'
  | 'welcome'
  | 'request'
  | 'result'
  | 'frame'
  | 'ack'
  | 'ping'
  | 'pong'

export type Mode = 'delta' | 'snapshot' | 'reset' | 'end'

export type Direction = 'server->client' | 'client->server'

/** `welcome.limits`, five fields frozen by the protocol contract. */
export interface Limits {
  maxHeader: number
  maxPayload: number
  streamWindow: number
  heartbeatIntervalMs: number
  heartbeatTimeoutMs: number
}

/** Plain JSON error object; server errors are passed through unchanged. */
export interface ProtoError {
  code: string
  message: string
  retryable: boolean
  details?: Record<string, unknown>
}

export interface StreamDescriptor {
  streamId: string
  direction: Direction
  content: string
  ack: 'cumulative'
}

/** `hello.auth` for the P0 device-token authentication scheme. */
export interface HelloAuth {
  deviceId: string
  token: string
}

/**
 * Common envelope. All fields except `v` and `kind` are optional at the type
 * level; per-kind required fields and size limits are checked by the codec /
 * connection layer (round 2+).
 */
export interface Header {
  v: number
  kind: Kind
  sessionId?: string
  requestId?: string
  capability?: string
  op?: string
  instanceId?: string
  viewId?: string
  target?: string
  /** P1 workspace selection/routing id (top-level envelope; never in params). */
  workspaceId?: string
  plugin?: string
  idempotencyKey?: string
  streamId?: string
  seq?: number
  mode?: Mode
  content?: string
  digest?: string
  params?: Record<string, unknown>
  result?: Record<string, unknown>
  ok?: boolean
  error?: ProtoError
  auth?: Record<string, unknown>
  client?: Record<string, unknown>
  server?: Record<string, unknown>
  capabilities?: string[]
  role?: string
  accessMode?: string
  limits?: Limits
}

export interface FrameMessage {
  header: Header
  payload: Uint8Array
}
