import type { AuthClient } from '../auth/auth-client'
import {
  CLIENT_ERROR_CODES,
  ClientError,
  FrameCodecError,
  PROTOCOL_ERROR_CODES,
  isProtoError,
} from '../protocol/errors'
import { decodeFrame, encodeFrame } from '../protocol/frame-codec'
import { DEFAULT_LIMITS } from '../protocol/limits'
import {
  PROTOCOL_VERSION,
  type Direction,
  type Header,
  type Limits,
  type Mode,
  type ProtoError,
  type StreamDescriptor,
} from '../protocol/types'
import { HeartbeatImpl } from './heartbeat'
import {
  buildPingSummary,
  DEFAULT_PING_TIMEOUT_MS,
  MAX_PING_COUNT,
  type NetworkStats,
  type PingSummary,
} from './network'
import {
  DEFAULT_BACKOFF,
  ReconnectControllerImpl,
  type BackoffOptions,
} from './reconnect'
import {
  DEFAULT_REQUEST_TIMEOUT_MS,
  RequestTrackerImpl,
  type PendingRequest,
  type RequestInit,
  type RequestOutcome,
} from './request-tracker'
import type { EndInfo, IncomingFrame, StreamHandle } from './stream'
import {
  createWebSocketTransport,
  type Transport,
  type TransportFactory,
} from './ws-transport'

export type {
  EndInfo,
  IncomingFrame,
  StreamHandle,
} from './stream'
export type {
  PendingRequest,
  RequestInit,
  RequestOutcome,
  RequestTracker,
} from './request-tracker'
export type { Transport, TransportFactory } from './ws-transport'
export type {
  NetworkCounters,
  NetworkErrorSummary,
  NetworkProvider,
  NetworkSnapshot,
  NetworkStats,
  PingSummary,
  ServerConnectionStatus,
} from './network'

export type Unsubscribe = () => void

export type ConnectionState =
  | 'disconnected'
  | 'connecting'
  | 'authenticating'
  | 'ready'
  | 'reconnecting'
  | 'blocked'

/** Client capabilities this P0 build claims in `hello` (protocol §3). */
const CLIENT_CAPABILITIES: readonly string[] = ['pty.v1', 'fs.v1', 'hostterm.v1']
/** Capabilities the client requires the server to advertise in `welcome`. */
const DEFAULT_REQUIRED_CAPABILITIES: readonly string[] = ['pty.v1', 'fs.v1']
const CLIENT_INFO = { name: 'platform-web', version: '0.1.0' } as const
const DEFAULT_HANDSHAKE_TIMEOUT_MS = 15_000
/** Safety cap for queued frames with empty payloads; bytes are bounded by streamWindow. */
const MAX_QUEUED_FRAMES = 4096
const PLATFORM_CAPABILITY = 'platform.v1'
const EMPTY_PAYLOAD = new Uint8Array(0)

/**
 * The only interface Renderers/Shell use to send capability requests. The
 * concrete implementation owns the single WSS, requestId allocation and the
 * stream registry (design/client/connection.md).
 */
export interface Connection {
  readonly status: ConnectionState
  readonly sessionId?: string
  /** Limits learned from `welcome`; undefined before the handshake. */
  readonly limits?: Limits
  /** Capabilities advertised by the server in `welcome` (optional; older test doubles omit it). */
  readonly capabilities?: readonly string[]
  /** Optional welcome role (admin/operator); absent on older servers/test doubles. */
  readonly role?: string
  /** Optional owner-mode hint from welcome (e.g. "owner"); absent means managed mode. */
  readonly accessMode?: string
  onStatusChange(fn: (s: ConnectionState, err?: ProtoError) => void): Unsubscribe
  request(capability: string, op: string, init?: RequestInit): Promise<RequestOutcome>
  /**
   * Additive optional lifecycle helpers implemented by ConnectionImpl. The
   * frozen interface intentionally keeps the socket private; apps that own a
   * Connection can still start/retry after pairing or dispose it on unload.
   */
  connect?(): void
  close?(): void
  /**
   * Optional Wave 16 read-only metrics. Older fakes omit this method; callers
   * must feature-detect before using it. Returned arrays/objects are copies.
   */
  networkStats?(): NetworkStats
  /**
   * Optional active application-level ping. Sends `count` (1..10, default 5)
   * unique protocol ping frames and measures pong RTT. Default per-ping
   * timeout is 3 s. Missing pongs and disconnects are reported as lost in the
   * returned summary; disconnects do not reject an already-started batch.
   */
  pingServer?(count?: number, timeoutMs?: number): Promise<PingSummary>
}

export interface ConnectionOptions {
  url: string
  auth: AuthClient
  transport?: TransportFactory
  clock?: () => number
  /**
   * Start the handshake immediately after construction. Defaults to `true`;
   * tests can pass `false` and call `ConnectionImpl.connect()` explicitly.
   */
  autoConnect?: boolean
  /** Optional handshake/welcome timeout (0 disables). Defaults to 15 s. */
  handshakeTimeoutMs?: number
  /** Required `welcome.capabilities`; defaults to the two P0 capabilities. */
  requiredCapabilities?: readonly string[]
  /** Injectable jitter source for reconnect backoff (tests). */
  random?: () => number
  /** Injectable reconnect backoff parameters. */
  backoff?: BackoffOptions
}

/**
 * Factory returning a Connection without exposing the concrete class or its
 * socket/token. The instance starts connecting asynchronously unless
 * `autoConnect` is false.
 */
export function createConnection(opts: ConnectionOptions): Connection {
  return new ConnectionImpl(opts)
}

interface Link {
  readonly transport: Transport
  unsubs: Array<() => void>
  opened: boolean
  welcomed: boolean
  phase: 'connecting' | 'authenticating' | 'restoring' | 'ready'
  stopped: boolean
  handshakeTimer?: ReturnType<typeof setTimeout>
  heartbeat?: HeartbeatImpl
}

interface ActivePingResult {
  kind: 'pong' | 'timeout' | 'disconnect'
  rttMs?: number
}

interface ActivePing {
  readonly requestId: string
  readonly sentAt: number
  timer: ReturnType<typeof setTimeout>
  resolve: (result: ActivePingResult) => void
}

interface OutboundFrame {
  readonly seq: number
  readonly mode: Mode
  readonly payload: Uint8Array
  readonly digest?: string
}

interface CreditWaiter {
  resolve: () => void
  reject: (error: ProtoError) => void
}

interface DrainWaiter {
  resolve: () => void
  reject: (error: ProtoError) => void
}

interface StreamRecord {
  readonly id: string
  readonly direction: Direction
  readonly content: string
  state: 'open' | 'ended' | 'expired' | 'detached'
  // server->client
  appliedSeq: number
  nextSeq: number
  confirmedBytes: number
  queue: IncomingFrame[]
  queuedBytes: number
  heldFrames: IncomingFrame[]
  heldBytes: number
  handler?: (frame: IncomingFrame) => void | Promise<void>
  delivering: boolean
  inflight?: IncomingFrame
  endAccepted: boolean
  endedInfo?: EndInfo
  // client->server
  nextOutSeq: number
  ackedSeq: number
  unacked: OutboundFrame[]
  unackedBytes: number
  confirmedBytesOut: number
  endQueued: boolean
  endSeq?: number
  creditWaiters: CreditWaiter[]
  drainWaiters: DrainWaiter[]
  writeChain: Promise<void>
  // owner listeners
  endedListeners: Array<(end: EndInfo) => void>
  expiredListeners: Array<(error: ProtoError) => void>
  ackListeners: Array<(ackedSeq: number, confirmedBytes: number) => void>
  // per-link state
  linkReady: boolean
  terminalError?: ProtoError
  expiredNotified: boolean
  endedNotified: boolean
}

interface RetiredStream {
  readonly direction: Direction
  readonly appliedSeq: number
  readonly kind: 'ended' | 'expired' | 'detached'
}

function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  const maybe = timer as unknown as { unref?: () => void }
  maybe.unref?.()
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function messageOf(error: unknown): string {
  if (error instanceof Error) return error.message
  if (isRecord(error) && typeof error.message === 'string') return error.message
  return String(error)
}

/**
 * Keep only a bounded, single-line code/message pair for diagnostics. Details,
 * token-like values, URLs, IPs, local paths, control characters and raw
 * payloads never enter metrics.
 */
function sanitizeNetworkError(error: ProtoError): { code: string; message: string } {
  const clean = (value: string, max: number): string =>
    value
      .replace(/[\u0000-\u001f\u007f]+/g, ' ')
      .trim()
      .replace(/\bwss?:\/\/[^\s]+/gi, '[url]')
      .replace(/\b(?:\d{1,3}\.){3}\d{1,3}\b/g, '[ip]')
      .replace(
        /(?:[A-Za-z]:\\|\/(?:home|Users|tmp|var|etc|opt|srv|root|mnt|Volumes|private)\/)[^\s"'`)]*/g,
        '[path]',
      )
      .replace(
        /\b(token|authorization|cookie|password|secret)\s*[:=]\s*\S+/gi,
        '$1=[redacted]',
      )
      .slice(0, max)
  const code = clean(error.code, 120)
  const message = clean(error.message, 300)
  return { code: code.length > 0 ? code : 'client.error', message }
}

function notConnectedError(status: ConnectionState, capability?: string, op?: string): ClientError {
  return new ClientError(
    CLIENT_ERROR_CODES.notConnected,
    'connection is not ready; request was not sent',
    true,
    {
      status,
      ...(capability !== undefined ? { capability } : {}),
      ...(op !== undefined ? { op } : {}),
    },
  )
}

function connectionLostError(reason?: string, extra?: Record<string, unknown>): ClientError {
  return new ClientError(
    CLIENT_ERROR_CODES.connectionLost,
    'connection lost; request outcome is unknown',
    true,
    {
      outcome: 'unknown',
      ...(reason !== undefined ? { reason } : {}),
      ...(extra ?? {}),
    },
  )
}

function protocolClientError(message: string, details?: Record<string, unknown>): ClientError {
  return new ClientError(CLIENT_ERROR_CODES.protocolError, message, false, details)
}

function streamClosedError(rec: StreamRecord): ProtoError {
  if (rec.state === 'expired' && rec.terminalError !== undefined) return rec.terminalError
  if (rec.state === 'detached') {
    return new ClientError('stream.closed', 'stream is detached', false, { streamId: rec.id })
  }
  if (rec.state === 'ended') {
    return new ClientError('stream.closed', 'stream is ended', false, { streamId: rec.id })
  }
  return new ClientError('stream.closed', 'stream is not open', false, { streamId: rec.id })
}

function streamDirectionError(rec: StreamRecord): ProtoError {
  return new ClientError(
    'stream.wrong_direction',
    `stream ${rec.id} is ${rec.direction}`,
    false,
    { streamId: rec.id, direction: rec.direction },
  )
}

/** Parse a server/local error object; unknown extra fields are preserved. */
function parseProtoError(raw: unknown): ProtoError | undefined {
  if (!isRecord(raw)) return undefined
  if (typeof raw.code !== 'string' || raw.code.length === 0) return undefined
  if (raw.message !== undefined && typeof raw.message !== 'string') return undefined
  if (raw.retryable !== undefined && typeof raw.retryable !== 'boolean') return undefined
  if (raw.details !== undefined && !isRecord(raw.details)) return undefined
  return {
    ...raw,
    code: raw.code,
    message: typeof raw.message === 'string' ? raw.message : raw.code,
    retryable: typeof raw.retryable === 'boolean' ? raw.retryable : false,
  } as ProtoError
}

function parseLimits(raw: unknown): Limits | undefined {
  if (!isRecord(raw)) return undefined
  const keys: Array<keyof Limits> = [
    'maxHeader',
    'maxPayload',
    'streamWindow',
    'heartbeatIntervalMs',
    'heartbeatTimeoutMs',
  ]
  const limits = {} as Limits
  for (const key of keys) {
    const value = raw[key]
    if (
      typeof value !== 'number' ||
      !Number.isFinite(value) ||
      !Number.isInteger(value) ||
      value <= 0
    ) {
      return undefined
    }
    limits[key] = value
  }
  return limits
}

function parseCapabilities(raw: unknown): string[] | undefined {
  if (!Array.isArray(raw)) return undefined
  if (!raw.every((value): value is string => typeof value === 'string')) return undefined
  return [...raw]
}

function sameLimits(a: Limits | undefined, b: Limits): boolean {
  if (a === undefined) return false
  return (
    a.maxHeader === b.maxHeader &&
    a.maxPayload === b.maxPayload &&
    a.streamWindow === b.streamWindow &&
    a.heartbeatIntervalMs === b.heartbeatIntervalMs &&
    a.heartbeatTimeoutMs === b.heartbeatTimeoutMs
  )
}

function sameStringSet(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false
  const set = new Set(a)
  return b.every((value) => set.has(value))
}

function parseStreamDescriptors(raw: unknown): Array<{ key: string; descriptor: StreamDescriptor }> {
  if (raw === undefined) return []
  if (!isRecord(raw)) throw new Error('streams must be an object')
  const entries: Array<{ key: string; descriptor: StreamDescriptor }> = []
  const seen = new Set<string>()
  for (const [key, value] of Object.entries(raw)) {
    if (!isRecord(value)) throw new Error(`stream descriptor ${key} must be an object`)
    const { streamId, direction, content, ack } = value
    if (typeof streamId !== 'string' || streamId.length === 0) {
      throw new Error(`stream descriptor ${key} is missing streamId`)
    }
    if (direction !== 'server->client' && direction !== 'client->server') {
      throw new Error(`stream descriptor ${key} has invalid direction`)
    }
    if (typeof content !== 'string' || content.length === 0) {
      throw new Error(`stream descriptor ${key} is missing content`)
    }
    if (ack !== 'cumulative') {
      throw new Error(`stream descriptor ${key} must use cumulative ack`)
    }
    if (seen.has(streamId)) throw new Error(`duplicate streamId ${streamId} in result.streams`)
    seen.add(streamId)
    entries.push({ key, descriptor: { streamId, direction, content, ack: 'cumulative' } })
  }
  return entries
}

/** Close codes from design/protocol/README.md §3 plus the normal 1000/1001. */
const CLOSE_ERROR_CODES: Readonly<Record<number, string>> = {
  4400: 'protocol.bad_frame',
  4401: 'auth.failed',
  4403: 'auth.revoked',
  4408: 'auth.expired',
  4426: 'protocol.version_mismatch',
  4429: 'auth.rate_limited',
  1008: 'permission.denied',
  1009: 'protocol.bad_frame',
}

function closeErrorFor(code: number, reason: string): ClientError {
  const trimmed = reason.trim()
  const errorCode = trimmed.length > 0 ? trimmed : (CLOSE_ERROR_CODES[code] ?? 'client.connection_lost')
  const retryable = code === 4408 || code === 4429
  return new ClientError(
    errorCode,
    `connection closed (code ${code}${trimmed.length > 0 ? `, reason ${trimmed}` : ''})`,
    retryable,
    {
      closeCode: code,
      ...(trimmed.length > 0 ? { reason: trimmed } : {}),
    },
  )
}

type CloseClassification =
  | { kind: 'normal' }
  | { kind: 'block' }
  | { kind: 'refresh' }
  | { kind: 'backoff' }
  | { kind: 'retry' }

function classifyClose(code: number): CloseClassification {
  if (code === 1000 || code === 1001) return { kind: 'normal' }
  if (
    code === 4400 ||
    code === 4401 ||
    code === 4403 ||
    code === 4426 ||
    code === 1008 ||
    code === 1009
  ) {
    // Unknown application codes in the reserved 4000-4999 range are treated
    // as permanent too: retrying the same authentication/handshake would loop.
    // 1009 (message too big) is also permanent for the current payload size:
    // reconnecting and resending the same frame would just close again.
    return { kind: 'block' }
  }
  if (code === 4408) return { kind: 'refresh' }
  if (code === 4429) return { kind: 'backoff' }
  if (code >= 4000 && code <= 4999) {
    const errorCode = CLOSE_ERROR_CODES[code]
    // A known code with a missing fallback would still stop; see handleClose.
    if (errorCode !== undefined) return { kind: 'block' }
    return { kind: 'block' }
  }
  return { kind: 'retry' }
}

function mapTransportError(error: unknown): ProtoError {
  if (isProtoError(error)) return error
  const message = messageOf(error)
  if (/certificate|tls|ssl|self[- ]signed|not trusted|trust/i.test(message)) {
    return new ClientError(CLIENT_ERROR_CODES.tls, `TLS error: ${message}`, false, {
      reason: 'tls',
    })
  }
  return new ClientError(
    CLIENT_ERROR_CODES.connectionLost,
    `transport error: ${message}`,
    true,
    { reason: 'transport_error', outcome: 'unknown' },
  )
}

/** Bridges PendingRequest callbacks to the promise returned to the caller. */
function waitForOutcome(pending: PendingRequest): Promise<RequestOutcome> {
  return new Promise<RequestOutcome>((resolve, reject) => {
    const settlePending = pending.resolve.bind(pending)
    const rejectPending = pending.reject.bind(pending)
    pending.resolve = (outcome: RequestOutcome): void => {
      settlePending(outcome)
      resolve(outcome)
    }
    pending.reject = (error: ProtoError): void => {
      rejectPending(error)
      reject(error)
    }
  })
}

interface LinkFailureOptions {
  error?: ProtoError
  retry: boolean
  immediate?: boolean
  closeTransport?: boolean
  closeCode?: number
  closeReason?: string
}

export class ConnectionImpl implements Connection {
  private readonly url: string
  private readonly auth: AuthClient
  private readonly transportFactory: TransportFactory
  private readonly autoConnect: boolean
  private readonly handshakeTimeoutMs: number
  private readonly requiredCapabilities: readonly string[]
  private readonly clock: () => number
  private readonly tracker: RequestTrackerImpl
  private readonly reconnect: ReconnectControllerImpl

  private state: ConnectionState = 'disconnected'
  private readonly statusListeners = new Set<(state: ConnectionState, error?: ProtoError) => void>()
  private link: Link | undefined
  private sessionIdValue: string | undefined
  private limitsValue: Limits | undefined
  private capabilitiesValue: string[] = []
  private roleValue?: string
  private accessModeValue?: string
  private closed = false
  private authRefreshUsed = false
  private pingCounter = 0
  private heartbeatPingId: string | undefined
  private readonly activePings = new Map<string, ActivePing>()

  // Wave 16 lifetime counters. They are intentionally not reset on reconnect
  // and are never persisted; connectedAt/duration describe the current link.
  private reconnectCountValue = 0
  private connectAttempts = 0
  private connectedAtValue: number | undefined
  private lastErrorValue: { code: string; message: string } | undefined
  private bytesInValue = 0
  private bytesOutValue = 0
  private framesInValue = 0
  private framesOutValue = 0
  private readonly pingSamplesMs: number[] = []
  private pingLostValue = 0

  private readonly streams = new Map<string, StreamRecord>()
  private readonly retired = new Map<string, RetiredStream>()
  private readonly deferredExpirations: Array<{ record: StreamRecord; error: ProtoError }> = []

  constructor(options: ConnectionOptions) {
    this.url = options.url
    this.auth = options.auth
    this.transportFactory = options.transport ?? createWebSocketTransport
    this.autoConnect = options.autoConnect ?? true
    this.handshakeTimeoutMs = options.handshakeTimeoutMs ?? DEFAULT_HANDSHAKE_TIMEOUT_MS
    this.requiredCapabilities = options.requiredCapabilities ?? DEFAULT_REQUIRED_CAPABILITIES
    const clock = options.clock ?? (() => Date.now())
    this.clock = clock
    this.tracker = new RequestTrackerImpl(clock)
    this.reconnect = new ReconnectControllerImpl(
      () => {
        this.beginConnect()
      },
      options.backoff ?? DEFAULT_BACKOFF,
      options.random ?? Math.random,
    )

    if (this.autoConnect) {
      // Do not block construction: the initial handshake starts on a microtask.
      queueMicrotask(() => {
        if (!this.closed && this.state === 'disconnected') this.connect()
      })
    }
  }

  get status(): ConnectionState {
    return this.state
  }

  get sessionId(): string | undefined {
    return this.sessionIdValue
  }

  get limits(): Limits | undefined {
    return this.limitsValue === undefined ? undefined : { ...this.limitsValue }
  }

  get capabilities(): readonly string[] {
    return [...this.capabilitiesValue]
  }

  get role(): string | undefined {
    return this.roleValue
  }

  get accessMode(): string | undefined {
    return this.accessModeValue
  }

  onStatusChange(fn: (s: ConnectionState, err?: ProtoError) => void): Unsubscribe {
    this.statusListeners.add(fn)
    return () => {
      this.statusListeners.delete(fn)
    }
  }

  /**
   * Start (or retry) the connection. Idempotent while a link exists; from
   * `blocked` it performs an explicit user/app retry and resets backoff.
   * Not part of the frozen `Connection` interface.
   */
  connect(): void {
    if (this.closed) return
    if (this.link !== undefined) return
    if (this.state === 'reconnecting') {
      this.reconnect.retryNow()
      return
    }
    if (this.state !== 'disconnected' && this.state !== 'blocked') return
    if (this.state === 'blocked') {
      this.reconnect.reset()
      this.authRefreshUsed = false
    }
    this.setStatus('connecting')
    this.beginConnect()
  }

  /**
   * Permanently stop this connection: timers, subscriptions, pending requests
   * and active streams are cleaned up and no reconnect is attempted. The
   * frozen `Connection` interface has no close method, so this is a concrete
   * class (test/app) extension.
   */
  close(): void {
    if (this.closed) return
    this.closed = true
    this.reconnect.cancel()
    this.reconnect.reset()
    this.heartbeatPingId = undefined
    this.cancelActivePings({ kind: 'disconnect' })
    const link = this.link
    if (link !== undefined) {
      this.teardownLink(link, {
        closeTransport: { code: 1000, reason: 'client closed' },
        pendingError: connectionLostError('closed'),
      })
    } else {
      this.rejectAllPending(connectionLostError('closed'))
    }
    this.setStatus('disconnected')
    this.flushDeferredExpirations()
    this.expireAllActiveStreams(
      new ClientError(
        CLIENT_ERROR_CODES.connectionLost,
        'connection closed',
        false,
        { reason: 'closed', outcome: 'unknown' },
      ),
    )
  }

  /** Alias for `close()`. */
  dispose(): void {
    this.close()
  }

  async request(
    capability: string,
    op: string,
    init: RequestInit = {},
  ): Promise<RequestOutcome> {
    if (
      this.closed ||
      this.state !== 'ready' ||
      this.link === undefined ||
      this.link.stopped ||
      !this.link.welcomed ||
      this.link.phase !== 'ready'
    ) {
      throw notConnectedError(this.state, capability, op)
    }
    return await this.sendRequest(capability, op, init)
  }

  // ---------------------------------------------------------------------------
  // Network metrics and active ping (Wave 16, optional interface extension)
  // ---------------------------------------------------------------------------

  networkStats(): NetworkStats {
    const connectedAt = this.connectedAtValue
    return {
      status: this.state,
      ...(this.sessionIdValue !== undefined ? { sessionId: this.sessionIdValue } : {}),
      ...(connectedAt !== undefined ? { connectedAt } : {}),
      ...(connectedAt !== undefined
        ? { durationMs: Math.max(0, this.clock() - connectedAt) }
        : {}),
      ...(this.lastErrorValue !== undefined
        ? { lastError: { ...this.lastErrorValue } }
        : {}),
      reconnectCount: this.reconnectCountValue,
      bytesIn: this.bytesInValue,
      bytesOut: this.bytesOutValue,
      framesIn: this.framesInValue,
      framesOut: this.framesOutValue,
      pingSamplesMs: [...this.pingSamplesMs],
      pingLost: this.pingLostValue,
    }
  }

  async pingServer(
    count: number = 5,
    timeoutMs: number = DEFAULT_PING_TIMEOUT_MS,
  ): Promise<PingSummary> {
    if (!Number.isInteger(count) || count < 1 || count > MAX_PING_COUNT) {
      throw protocolClientError('ping count must be an integer between 1 and 10', {
        reason: 'invalid_ping_count',
        count,
      })
    }
    if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
      throw protocolClientError('ping timeout must be a positive number of milliseconds', {
        reason: 'invalid_ping_timeout',
      })
    }
    if (!this.isReadyForPing()) {
      throw notConnectedError(this.state, PLATFORM_CAPABILITY, 'connection.ping')
    }

    const samples: number[] = []
    let lost = 0
    let disconnected = false
    for (let index = 0; index < count; index += 1) {
      if (disconnected || !this.isReadyForPing()) {
        // A disconnect interrupts the current batch: count this and all
        // remaining probes as lost instead of waiting for a reconnect.
        disconnected = true
        lost += 1
        this.pingLostValue += 1
        continue
      }
      const result = await this.sendActivePing(timeoutMs)
      if (result.kind === 'pong' && result.rttMs !== undefined) {
        samples.push(result.rttMs)
        this.pingSamplesMs.push(result.rttMs)
      } else {
        lost += 1
        this.pingLostValue += 1
        if (result.kind === 'disconnect') disconnected = true
      }
    }
    return buildPingSummary(count, samples, lost)
  }

  private isReadyForPing(): boolean {
    const link = this.link
    return (
      !this.closed &&
      this.state === 'ready' &&
      link !== undefined &&
      !link.stopped &&
      link.welcomed &&
      link.phase === 'ready'
    )
  }

  private sendActivePing(timeoutMs: number): Promise<ActivePingResult> {
    const link = this.link
    if (!this.isReadyForPing() || link === undefined) {
      return Promise.resolve({ kind: 'disconnect' })
    }
    const requestId = `ap-${++this.pingCounter}`
    const sentAt = this.clock()
    return new Promise<ActivePingResult>((resolve) => {
      const timer = setTimeout(() => {
        const entry = this.activePings.get(requestId)
        if (entry === undefined || entry.timer !== timer) return
        this.activePings.delete(requestId)
        entry.resolve({ kind: 'timeout' })
      }, timeoutMs)
      unrefTimer(timer)
      this.activePings.set(requestId, { requestId, sentAt, timer, resolve })
      const header: Header = {
        v: PROTOCOL_VERSION,
        kind: 'ping',
        requestId,
      }
      if (this.sessionIdValue !== undefined) header.sessionId = this.sessionIdValue
      if (!this.sendHeader(link, header)) {
        const current = this.activePings.get(requestId)
        if (current !== undefined) {
          this.activePings.delete(requestId)
          clearTimeout(current.timer)
          current.resolve({ kind: 'disconnect' })
        }
      }
    })
  }

  private cancelActivePings(result: ActivePingResult): void {
    const entries = [...this.activePings.values()]
    this.activePings.clear()
    for (const entry of entries) {
      clearTimeout(entry.timer)
      entry.resolve(result)
    }
  }

  // ---------------------------------------------------------------------------
  // Connection lifecycle
  // ---------------------------------------------------------------------------

  private setStatus(next: ConnectionState, error?: ProtoError): void {
    if (error !== undefined) this.lastErrorValue = sanitizeNetworkError(error)
    if (this.state === next) {
      if (next !== 'ready') this.connectedAtValue = undefined
      return
    }
    this.state = next
    if (next !== 'ready') this.connectedAtValue = undefined
    for (const fn of [...this.statusListeners]) {
      try {
        fn(next, error)
      } catch {
        // A status listener must not break the connection state machine.
      }
    }
  }

  private beginConnect(): void {
    if (this.closed || this.link !== undefined) return
    if (this.state !== 'connecting' && this.state !== 'reconnecting') return
    // The first attempt is not a reconnect; every later attempt (including a
    // retry after backoff or an explicit retry from blocked) is.
    if (this.connectAttempts > 0) this.reconnectCountValue += 1
    this.connectAttempts += 1
    // Stream tombstones belong to one WebSocket link; a fresh link starts clean.
    this.retired.clear()

    let transport: Transport
    try {
      transport = this.transportFactory(this.url)
    } catch (error) {
      const wrapped = isProtoError(error)
        ? error
        : new ClientError(
            CLIENT_ERROR_CODES.notConnected,
            `failed to create transport: ${messageOf(error)}`,
            false,
            { reason: 'transport_create' },
          )
      this.block(wrapped)
      return
    }

    const link: Link = {
      transport,
      unsubs: [],
      opened: false,
      welcomed: false,
      phase: 'connecting',
      stopped: false,
    }
    this.link = link

    try {
      link.unsubs.push(transport.onOpen(() => this.handleOpen(link)))
      link.unsubs.push(transport.onMessage((data) => this.handleMessage(link, data)))
      link.unsubs.push(transport.onClose((code, reason) => this.handleClose(link, code, reason)))
      link.unsubs.push(transport.onError((error) => this.handleError(link, error)))
    } catch (error) {
      const wrapped = new ClientError(
        CLIENT_ERROR_CODES.notConnected,
        `failed to subscribe to transport: ${messageOf(error)}`,
        false,
        { reason: 'transport_subscribe' },
      )
      this.teardownLink(link, {
        closeTransport: { code: 1000, reason: 'transport_subscribe' },
      })
      this.block(wrapped)
      return
    }

    // A fake/in-process transport may synchronously open, close or fail while
    // listeners are being attached; do not arm a timer for a dead link.
    if (this.link !== link || link.stopped) return

    if (this.handshakeTimeoutMs > 0) {
      const timer = setTimeout(() => {
        link.handshakeTimer = undefined
        if (this.link !== link || link.stopped) return
        const error = new ClientError(
          CLIENT_ERROR_CODES.timeout,
          'handshake timed out waiting for welcome',
          true,
          { reason: 'handshake_timeout', outcome: 'unknown' },
        )
        this.handleLinkFailure(link, {
          error,
          retry: true,
          closeTransport: true,
          closeCode: 1000,
          closeReason: 'handshake_timeout',
        })
      }, this.handshakeTimeoutMs)
      link.handshakeTimer = timer
      unrefTimer(timer)
    }
  }

  private handleOpen(link: Link): void {
    if (this.link !== link || link.stopped) return
    if (link.opened) return
    link.opened = true
    if (this.state === 'connecting') this.setStatus('authenticating')
    link.phase = 'authenticating'
    void this.authenticateAndHello(link)
  }

  private async authenticateAndHello(link: Link): Promise<void> {
    let token: string
    try {
      const authToken = await this.auth.ensureToken()
      if (this.link !== link || link.stopped) return
      token = authToken.token
    } catch (error) {
      if (this.link !== link || link.stopped) return
      this.handleAuthFailure(link, error)
      return
    }
    if (this.link !== link || link.stopped) return

    let deviceId: string | undefined
    try {
      deviceId = this.auth.readDeviceId()
    } catch (error) {
      this.handleAuthFailure(link, error)
      return
    }
    if (typeof deviceId !== 'string' || deviceId.length === 0) {
      this.handleAuthFailure(
        link,
        new ClientError('auth.failed', 'device is not paired', false, {
          reason: 'missing_device_id',
        }),
      )
      return
    }
    if (typeof token !== 'string' || token.length === 0) {
      this.handleAuthFailure(
        link,
        new ClientError('auth.failed', 'auth client returned no token', false, {
          reason: 'missing_token',
        }),
      )
      return
    }
    if (this.link !== link || link.stopped) return

    const hello: Header = {
      v: PROTOCOL_VERSION,
      kind: 'hello',
      auth: { deviceId, token },
      client: { ...CLIENT_INFO },
      capabilities: [...CLIENT_CAPABILITIES],
    }
    this.sendHeader(link, hello, EMPTY_PAYLOAD, DEFAULT_LIMITS)
  }

  private handleAuthFailure(link: Link, error: unknown): void {
    if (this.link !== link || link.stopped) return
    if (isProtoError(error)) {
      if (error.code === 'auth.rate_limited') {
        this.handleLinkFailure(link, {
          error,
          retry: true,
          closeTransport: true,
          closeCode: 1000,
          closeReason: error.code,
        })
        return
      }
      if (error.code === 'auth.expired' && this.consumeTokenRefresh()) {
        this.handleLinkFailure(link, {
          error,
          retry: true,
          immediate: true,
          closeTransport: true,
          closeCode: 1000,
          closeReason: error.code,
        })
        return
      }
      this.handleLinkFailure(link, {
        error,
        retry: false,
        closeTransport: true,
        closeCode: 1000,
        closeReason: error.code,
      })
      return
    }
    this.handleLinkFailure(link, {
      error: new ClientError(
        'auth.failed',
        `authentication failed: ${messageOf(error)}`,
        false,
        { reason: 'ensure_token' },
      ),
      retry: false,
      closeTransport: true,
      closeCode: 1000,
      closeReason: 'auth.failed',
    })
  }

  private consumeTokenRefresh(): boolean {
    if (this.authRefreshUsed) return false
    this.authRefreshUsed = true
    try {
      this.auth.invalidateToken()
    } catch {
      // ensureToken() below will be the authoritative failure path.
    }
    return true
  }

  private handleClose(link: Link, code: number, reason: string): void {
    if (this.link !== link || link.stopped) return
    const classification = classifyClose(code)
    if (classification.kind === 'normal') {
      this.teardownLink(link, {})
      this.enterReconnecting(undefined)
      this.reconnect.schedule()
      return
    }
    if (classification.kind === 'block') {
      this.teardownLink(link, {})
      this.block(closeErrorFor(code, reason))
      return
    }
    if (classification.kind === 'refresh') {
      const error = closeErrorFor(code, reason)
      this.teardownLink(link, {})
      if (this.consumeTokenRefresh()) {
        this.enterReconnecting(error)
        this.reconnect.retryNow()
      } else {
        this.block(error)
      }
      return
    }
    // 4429 rate limited or any other abnormal closure: back off and retry.
    const error = closeErrorFor(code, reason)
    this.teardownLink(link, {})
    this.enterReconnecting(error)
    this.reconnect.schedule()
  }

  private handleError(link: Link, error: unknown): void {
    if (this.link !== link || link.stopped) return
    const mapped = mapTransportError(error)
    if (mapped.code === CLIENT_ERROR_CODES.tls) {
      this.handleLinkFailure(link, {
        error: mapped,
        retry: false,
        closeTransport: true,
        closeCode: 1000,
        closeReason: 'client.tls',
      })
      return
    }
    this.handleLinkFailure(link, {
      error: mapped,
      retry: true,
      closeTransport: true,
      closeCode: 1000,
      closeReason: 'transport_error',
    })
  }

  private handleLinkFailure(link: Link, options: LinkFailureOptions): void {
    if (this.link !== link || link.stopped) return
    this.teardownLink(link, {
      ...(options.closeTransport
        ? {
            closeTransport: {
              code: options.closeCode ?? 1000,
              reason: options.closeReason ?? '',
            },
          }
        : {}),
    })
    if (!options.retry) {
      this.block(options.error ?? connectionLostError())
      return
    }
    this.enterReconnecting(options.error)
    if (options.immediate === true) this.reconnect.retryNow()
    else this.reconnect.schedule()
  }

  private enterReconnecting(error: ProtoError | undefined): void {
    this.setStatus('reconnecting', error)
  }

  private teardownLink(
    link: Link,
    options: {
      closeTransport?: { code: number; reason: string }
      pendingError?: ProtoError
    } = {},
  ): void {
    if (link.stopped) return
    link.stopped = true

    if (link.handshakeTimer !== undefined) {
      clearTimeout(link.handshakeTimer)
      link.handshakeTimer = undefined
    }
    if (link.heartbeat !== undefined) {
      link.heartbeat.stop()
      link.heartbeat = undefined
    }
    this.heartbeatPingId = undefined
    this.cancelActivePings({ kind: 'disconnect' })

    const unsubs = link.unsubs
    link.unsubs = []
    for (const unsub of unsubs) {
      try {
        unsub()
      } catch {
        // unsubscribe is best-effort during teardown
      }
    }
    if (this.link === link) this.link = undefined

    if (options.closeTransport !== undefined) {
      try {
        link.transport.close(options.closeTransport.code, options.closeTransport.reason)
      } catch {
        // the transport may already be closed; teardown still proceeds
      }
    }

    for (const rec of this.streams.values()) {
      rec.linkReady = false
    }
    this.retired.clear()
    this.rejectAllPending(options.pendingError ?? connectionLostError())
  }

  private rejectAllPending(error: ProtoError): void {
    this.tracker.rejectAll(error)
  }

  private block(error: ProtoError): void {
    this.reconnect.cancel()
    this.heartbeatPingId = undefined
    this.cancelActivePings({ kind: 'disconnect' })
    this.setStatus('blocked', error)
    this.flushDeferredExpirations()
    this.expireAllActiveStreams(error)
  }

  // ---------------------------------------------------------------------------
  // Handshake and messages
  // ---------------------------------------------------------------------------

  private handleMessage(link: Link, data: Uint8Array | string): void {
    if (this.link !== link || link.stopped) return
    if (typeof data === 'string') {
      this.protocolViolation(link, 'text frames are not allowed by the protocol', {
        reason: 'text_frame',
      })
      return
    }
    // Count actual binary WebSocket frames at the receive boundary, before
    // decode/validation. Text messages are not protocol frames and are not
    // counted. Payload bytes are never inspected or retained.
    this.framesInValue += 1
    this.bytesInValue += data.byteLength

    let frame: { header: Header; payload: Uint8Array }
    try {
      frame = decodeFrame(data, this.limitsValue ?? DEFAULT_LIMITS)
    } catch (error) {
      if (
        isProtoError(error) &&
        (error.code === PROTOCOL_ERROR_CODES.versionMismatch ||
          error.code === PROTOCOL_ERROR_CODES.unsupported)
      ) {
        this.handleLinkFailure(link, {
          error,
          retry: false,
          closeTransport: true,
          closeCode: error.code === PROTOCOL_ERROR_CODES.versionMismatch ? 4426 : 4400,
          closeReason: error.code,
        })
        return
      }
      this.protocolViolation(link, `invalid frame: ${messageOf(error)}`, {
        reason: isProtoError(error) ? error.code : 'decode',
      })
      return
    }

    const { header, payload } = frame
    // A pong is only liveness evidence when it matches the outstanding ping;
    // other inbound traffic resets the idle interval.
    if (link.heartbeat !== undefined && header.kind !== 'pong') {
      link.heartbeat.noteActivity()
    }

    if (header.kind === 'welcome') {
      if (link.welcomed) {
        this.protocolViolation(link, 'received a duplicate welcome', { reason: 'duplicate_welcome' })
        return
      }
      if (link.phase !== 'authenticating') {
        this.protocolViolation(link, 'received welcome before hello was sent', {
          reason: 'unexpected_welcome',
        })
        return
      }
      this.handleWelcome(link, header)
      return
    }

    if (!link.welcomed) {
      this.protocolViolation(link, `received ${header.kind} before welcome`, {
        reason: 'message_before_welcome',
      })
      return
    }

    if (
      header.sessionId !== undefined &&
      this.sessionIdValue !== undefined &&
      header.sessionId !== this.sessionIdValue
    ) {
      this.protocolViolation(link, 'frame sessionId does not match the negotiated session', {
        reason: 'session_mismatch',
      })
      return
    }

    switch (header.kind) {
      case 'result':
        this.handleResult(link, header, payload)
        return
      case 'frame':
        this.handleIncomingFrame(link, header, payload)
        return
      case 'ack':
        this.handleAck(link, header)
        return
      case 'ping':
        this.handlePing(link, header)
        return
      case 'pong':
        this.handlePong(link, header)
        return
      case 'hello':
      case 'request':
        this.protocolViolation(link, `unexpected ${header.kind} from server`, {
          reason: 'wrong_direction',
        })
        return
      default:
        // Unknown kinds are rejected by the codec's envelope validation.
        this.protocolViolation(link, 'unsupported message kind', { reason: 'unsupported' })
    }
  }

  private handleWelcome(link: Link, header: Header): void {
    const sessionId = header.sessionId
    if (typeof sessionId !== 'string' || sessionId.length === 0) {
      this.protocolViolation(link, 'welcome is missing sessionId', { reason: 'invalid_welcome' })
      return
    }
    const capabilities = parseCapabilities(header.capabilities)
    const role = typeof header.role === 'string' && header.role !== '' ? header.role : undefined
    const accessMode =
      typeof header.accessMode === 'string' && header.accessMode !== '' ? header.accessMode : undefined
    if (capabilities === undefined) {
      this.protocolViolation(link, 'welcome has an invalid capabilities list', {
        reason: 'invalid_welcome',
      })
      return
    }
    const limits = parseLimits(header.limits)
    if (limits === undefined) {
      this.protocolViolation(link, 'welcome is missing or has invalid limits', {
        reason: 'invalid_welcome',
      })
      return
    }

    const previousSessionId = this.sessionIdValue
    const previousLimits = this.limitsValue
    const previousCapabilities = this.capabilitiesValue
    const hadPreviousSession = previousSessionId !== undefined
    const sessionChanged = hadPreviousSession && previousSessionId !== sessionId
    const capabilitiesChanged =
      hadPreviousSession && !sameStringSet(previousCapabilities, capabilities)
    const limitsChanged = hadPreviousSession && !sameLimits(previousLimits, limits)
    const handshakeChanged = sessionChanged || capabilitiesChanged || limitsChanged

    this.sessionIdValue = sessionId
    this.limitsValue = limits
    this.capabilitiesValue = capabilities
    this.roleValue = role
    this.accessModeValue = accessMode
    link.welcomed = true
    link.phase = 'restoring'
    if (link.handshakeTimer !== undefined) {
      clearTimeout(link.handshakeTimer)
      link.handshakeTimer = undefined
    }

    const missing = this.requiredCapabilities.filter(
      (capability) => !capabilities.includes(capability),
    )
    if (missing.length > 0) {
      const error = new ClientError(
        'capability.unsupported',
        `server does not offer required capabilities: ${missing.join(', ')}`,
        false,
        { missing, advertised: capabilities },
      )
      this.handleLinkFailure(link, {
        error,
        retry: false,
        closeTransport: true,
        closeCode: 1000,
        closeReason: 'capability.unsupported',
      })
      return
    }

    if (handshakeChanged) {
      const reason = sessionChanged
        ? 'session_changed'
        : capabilitiesChanged
          ? 'capabilities_changed'
          : 'limits_changed'
      const error = new ClientError(
        'stream.expired',
        `connection handshake changed (${reason}); previous streams are invalid`,
        false,
        {
          reason,
          previousSessionId,
          sessionId,
        },
      )
      this.expireAllActiveStreams(error)
    }

    const active = [...this.streams.values()].filter((rec) => rec.state === 'open')
    for (const rec of active) {
      rec.linkReady = false
    }
    if (active.length === 0) {
      this.completeHandshake(link)
      return
    }
    void this.restoreStreams(link)
  }

  private completeHandshake(link: Link): void {
    if (this.link !== link || link.stopped) return
    link.phase = 'ready'
    this.connectedAtValue = this.clock()
    this.setStatus('ready')
    if (this.link !== link || link.stopped) return
    this.startHeartbeat(link)
    this.reconnect.reset()
    this.authRefreshUsed = false
    this.flushDeferredExpirations()
  }

  private async restoreStreams(link: Link): Promise<void> {
    try {
      const records = [...this.streams.values()].filter((rec) => rec.state === 'open')
      for (const rec of records) {
        if (this.link !== link || link.stopped || rec.state !== 'open') continue
        const cursor = rec.direction === 'server->client' ? rec.appliedSeq : rec.ackedSeq
        let outcome: RequestOutcome
        try {
          outcome = await this.sendRequest(PLATFORM_CAPABILITY, 'stream.attach', {
            params: { streamId: rec.id, cursor },
          })
        } catch (error) {
          if (this.link !== link || link.stopped) return
          if (rec.state === 'open') {
            this.expireStream(
              rec,
              isProtoError(error)
                ? error
                : new ClientError('client.protocol_error', 'stream.attach failed', false, {
                    reason: 'attach_failed',
                    streamId: rec.id,
                    message: messageOf(error),
                  }),
            )
          }
          continue
        }
        if (this.link !== link || link.stopped) return
        if (rec.state !== 'open') continue

        const result = outcome.result
        const fromSeq = isRecord(result) ? result.fromSeq : undefined
        if (
          typeof fromSeq !== 'number' ||
          !Number.isInteger(fromSeq) ||
          fromSeq < 0
        ) {
          this.protocolViolation(link, `stream.attach result for ${rec.id} is missing fromSeq`, {
            reason: 'invalid_attach_result',
          })
          return
        }
        const restoreError =
          rec.direction === 'server->client'
            ? this.restoreInboundStream(link, rec, fromSeq)
            : this.restoreOutboundStream(link, rec, fromSeq)
        if (restoreError !== undefined) this.expireStream(rec, restoreError)
      }
      if (this.link === link && !link.stopped) this.completeHandshake(link)
    } catch (error) {
      if (this.link === link && !link.stopped) {
        this.protocolViolation(link, `stream restoration failed: ${messageOf(error)}`, {
          reason: 'restore_failed',
        })
      }
    }
  }

  private restoreInboundStream(link: Link, rec: StreamRecord, fromSeq: number): ProtoError | undefined {
    if (fromSeq < 1 || fromSeq > rec.appliedSeq + 1) {
      return new ClientError(
        'stream.expired',
        `stream.attach returned an out-of-range fromSeq ${fromSeq} for stream ${rec.id}`,
        false,
        {
          reason: 'attach_cursor',
          streamId: rec.id,
          fromSeq,
          appliedSeq: rec.appliedSeq,
        },
      )
    }
    rec.queue = []
    rec.queuedBytes = 0
    rec.endAccepted = false
    rec.nextSeq = Math.max(
      fromSeq,
      rec.appliedSeq + 1,
      rec.inflight !== undefined ? rec.inflight.seq + 1 : 1,
    )
    rec.linkReady = true
    // Frames that arrived while the attach was in flight are processed after
    // the authoritative fromSeq is known.
    this.drainHeldFrames(link, rec)
    return undefined
  }

  private restoreOutboundStream(
    link: Link,
    rec: StreamRecord,
    fromSeq: number,
  ): ProtoError | undefined {
    if (fromSeq < rec.ackedSeq + 1 || fromSeq > rec.nextOutSeq) {
      return new ClientError(
        'stream.expired',
        `stream.attach returned an out-of-range fromSeq ${fromSeq} for stream ${rec.id}`,
        false,
        {
          reason: 'attach_cursor',
          streamId: rec.id,
          fromSeq,
          ackedSeq: rec.ackedSeq,
          nextOutSeq: rec.nextOutSeq,
        },
      )
    }

    let releasedBytes = 0
    while (rec.unacked.length > 0 && rec.unacked[0]!.seq < fromSeq) {
      const frame = rec.unacked.shift()!
      releasedBytes += frame.payload.length
    }
    if (releasedBytes > 0 || fromSeq > rec.ackedSeq + 1) {
      rec.unackedBytes = Math.max(0, rec.unackedBytes - releasedBytes)
      rec.confirmedBytesOut += releasedBytes
      const nextAcked = Math.max(rec.ackedSeq, fromSeq - 1)
      if (nextAcked > rec.ackedSeq) {
        rec.ackedSeq = nextAcked
        this.emitAck(rec, rec.ackedSeq, rec.confirmedBytesOut)
      }
      this.resolveCreditWaiters(rec)
    }
    rec.linkReady = true
    for (const frame of [...rec.unacked]) {
      if (this.link !== link) break
      if (rec.state !== 'open') return undefined
      if (!this.sendOutboundFrame(rec, frame)) break
    }
    this.maybeFinishOutbound(rec)
    return undefined
  }

  private protocolViolation(
    link: Link,
    message: string,
    details?: Record<string, unknown>,
  ): void {
    if (this.link !== link || link.stopped) return
    const error = protocolClientError(message, details)
    this.handleLinkFailure(link, {
      error,
      retry: true,
      closeTransport: true,
      closeCode: 4400,
      closeReason: 'protocol.bad_frame',
    })
  }

  private rejectPendingWithProtocolError(
    link: Link,
    requestId: string,
    message: string,
    reason: string,
  ): void {
    const error = protocolClientError(message, { requestId, reason })
    this.tracker.reject(requestId, error)
    this.protocolViolation(link, message, { reason })
  }

  // ---------------------------------------------------------------------------
  // Requests and results
  // ---------------------------------------------------------------------------

  private sendRequest(
    capability: string,
    op: string,
    init: RequestInit,
  ): Promise<RequestOutcome> {
    const link = this.link
    if (
      link === undefined ||
      link.stopped ||
      !link.welcomed ||
      (link.phase !== 'ready' && link.phase !== 'restoring')
    ) {
      return Promise.reject(notConnectedError(this.state, capability, op))
    }

    const timeoutMs = init.timeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS
    const pending = this.tracker.track(capability, op, init, timeoutMs)
    const promise = waitForOutcome(pending)

    const header: Header = {
      v: PROTOCOL_VERSION,
      kind: 'request',
      requestId: pending.requestId,
      capability,
      op,
    }
    if (this.sessionIdValue !== undefined) header.sessionId = this.sessionIdValue
    if (init.instanceId !== undefined) header.instanceId = init.instanceId
    if (init.viewId !== undefined) header.viewId = init.viewId
    if (init.target !== undefined) header.target = init.target
    if (init.workspaceId !== undefined) header.workspaceId = init.workspaceId
    if (init.idempotencyKey !== undefined) header.idempotencyKey = init.idempotencyKey
    if (init.params !== undefined) header.params = init.params

    const payload = init.payload ?? EMPTY_PAYLOAD
    let frame: Uint8Array
    try {
      frame = encodeFrame(header, payload, this.limitsValue ?? DEFAULT_LIMITS)
    } catch (error) {
      const codecError: ProtoError =
        error instanceof FrameCodecError
          ? error
          : new ClientError(
              CLIENT_ERROR_CODES.protocolError,
              `failed to encode request: ${messageOf(error)}`,
              false,
              { reason: 'encode_failed' },
            )
      this.tracker.reject(pending.requestId, codecError)
      return promise
    }

    const sent = this.sendEncoded(link, frame)
    if (!sent && this.tracker.hasPending(pending.requestId)) {
      this.tracker.reject(pending.requestId, connectionLostError('send_failed'))
    }
    return promise
  }

  private handleResult(link: Link, header: Header, payload: Uint8Array): void {
    const requestId = header.requestId
    if (typeof requestId !== 'string' || requestId.length === 0) {
      this.protocolViolation(link, 'result is missing requestId', { reason: 'invalid_result' })
      return
    }
    if (!this.tracker.hasPending(requestId)) {
      // A late result for a request that already timed out locally is dropped:
      // the caller was told the outcome is unknown, but the server may still
      // have been executing. Unknown and duplicate ids remain protocol errors.
      if (this.tracker.consumeTimedOut(requestId)) return
      this.protocolViolation(link, `result for unknown or duplicate requestId ${requestId}`, {
        reason: 'unknown_result',
        requestId,
      })
      return
    }
    if (typeof header.ok !== 'boolean') {
      this.rejectPendingWithProtocolError(
        link,
        requestId,
        'result is missing boolean ok',
        'invalid_result',
      )
      return
    }

    if (!header.ok) {
      const error = parseProtoError(header.error)
      if (error === undefined) {
        this.rejectPendingWithProtocolError(
          link,
          requestId,
          'result with ok:false is missing a valid error',
          'invalid_result',
        )
        return
      }
      if (!this.tracker.reject(requestId, error)) {
        this.protocolViolation(link, `duplicate result for ${requestId}`, {
          reason: 'duplicate_result',
          requestId,
        })
      }
      return
    }

    const result = header.result ?? {}
    if (!isRecord(result)) {
      this.rejectPendingWithProtocolError(
        link,
        requestId,
        'result.result must be an object',
        'invalid_result',
      )
      return
    }

    let descriptors: Array<{ key: string; descriptor: StreamDescriptor }>
    try {
      descriptors = parseStreamDescriptors(result.streams)
    } catch (error) {
      this.rejectPendingWithProtocolError(
        link,
        requestId,
        `invalid result.streams: ${messageOf(error)}`,
        'invalid_streams',
      )
      return
    }
    const duplicate = descriptors.find(({ descriptor }) => this.streams.has(descriptor.streamId))
    if (duplicate !== undefined) {
      this.rejectPendingWithProtocolError(
        link,
        requestId,
        `result.streams reuses active streamId ${duplicate.descriptor.streamId}`,
        'duplicate_stream',
      )
      return
    }

    const streams: Record<string, StreamHandle> = {}
    for (const { key, descriptor } of descriptors) {
      const created = this.createStream(descriptor)
      created.record.linkReady =
        link.phase === 'ready' && this.link === link && !link.stopped
      this.streams.set(descriptor.streamId, created.record)
      this.retired.delete(descriptor.streamId)
      streams[key] = created.handle
    }

    const outcome: RequestOutcome = { result, streams }
    if (payload.byteLength > 0) outcome.payload = payload
    if (!this.tracker.resolve(requestId, outcome)) {
      this.protocolViolation(link, `could not resolve pending request ${requestId}`, {
        reason: 'resolve_failed',
        requestId,
      })
    }
  }

  private handleAck(link: Link, header: Header): void {
    const streamId = header.streamId
    if (typeof streamId !== 'string' || streamId.length === 0) {
      this.protocolViolation(link, 'ack is missing streamId', { reason: 'invalid_ack' })
      return
    }
    const seq = header.seq
    if (typeof seq !== 'number' || !Number.isInteger(seq) || seq < 0) {
      this.protocolViolation(link, 'ack has an invalid seq', { reason: 'invalid_ack' })
      return
    }
    const rec = this.streams.get(streamId)
    if (rec === undefined) {
      if (this.retired.has(streamId)) return
      this.protocolViolation(link, `ack for unknown stream ${streamId}`, {
        reason: 'unknown_stream',
        streamId,
      })
      return
    }
    if (rec.state !== 'open') return
    if (rec.direction !== 'client->server') {
      this.protocolViolation(link, `ack for ${rec.direction} stream ${streamId}`, {
        reason: 'wrong_direction',
        streamId,
      })
      return
    }
    if (seq > rec.nextOutSeq - 1) {
      this.protocolViolation(
        link,
        `ack seq ${seq} exceeds last sent seq ${rec.nextOutSeq - 1} for stream ${streamId}`,
        { reason: 'ack_out_of_range', streamId, seq },
      )
      return
    }
    if (seq <= rec.ackedSeq) return

    let releasedBytes = 0
    while (rec.unacked.length > 0 && rec.unacked[0]!.seq <= seq) {
      const frame = rec.unacked.shift()!
      releasedBytes += frame.payload.length
    }
    rec.unackedBytes = Math.max(0, rec.unackedBytes - releasedBytes)
    rec.ackedSeq = seq
    rec.confirmedBytesOut += releasedBytes
    this.emitAck(rec, rec.ackedSeq, rec.confirmedBytesOut)
    this.resolveCreditWaiters(rec)
    this.maybeFinishOutbound(rec)
  }

  private maybeFinishOutbound(rec: StreamRecord): void {
    if (rec.state !== 'open') return
    if (rec.unacked.length === 0) {
      this.resolveDrainWaiters(rec)
    }
    if (rec.endQueued && rec.endSeq !== undefined && rec.ackedSeq >= rec.endSeq) {
      rec.state = 'ended'
      rec.linkReady = false
      this.streams.delete(rec.id)
      this.retired.set(rec.id, {
        direction: rec.direction,
        appliedSeq: rec.ackedSeq,
        kind: 'ended',
      })
      this.resolveDrainWaiters(rec)
    }
  }

  // ---------------------------------------------------------------------------
  // Streams
  // ---------------------------------------------------------------------------

  private createStream(descriptor: StreamDescriptor): { record: StreamRecord; handle: StreamHandle } {
    let record!: StreamRecord
    const handle: StreamHandle = {
      get id(): string {
        return record.id
      },
      get direction(): Direction {
        return record.direction
      },
      get content(): string {
        return record.content
      },
      get state(): StreamRecord['state'] {
        return record.state
      },
      onFrame: (fn: (frame: IncomingFrame) => void | Promise<void>): void => {
        record.handler = fn
        if (record.state === 'open' && record.queue.length > 0 && !record.delivering) {
          this.pumpStream(record)
        }
      },
      onEnded: (fn: (end: EndInfo) => void): void => {
        if (record.state === 'ended' && record.endedInfo !== undefined) {
          try {
            fn(record.endedInfo)
          } catch {
            // listener errors must not affect connection bookkeeping
          }
          return
        }
        if (record.state === 'open') record.endedListeners.push(fn)
      },
      onExpired: (fn: (error: ProtoError) => void): void => {
        if (record.state === 'expired' && record.terminalError !== undefined) {
          try {
            fn(record.terminalError)
          } catch {
            // listener errors must not affect connection bookkeeping
          }
          return
        }
        if (record.state === 'open') record.expiredListeners.push(fn)
      },
      onAck: (fn: (ackedSeq: number, confirmedBytes: number) => void): void => {
        record.ackListeners.push(fn)
      },
      write: (payload: Uint8Array, opts?: { digest?: string }): Promise<void> =>
        this.writeStream(record, payload, opts),
      end: (): Promise<void> => this.endStream(record),
      drain: (): Promise<void> => this.drainStream(record),
      detach: (): Promise<void> => this.detachStream(record),
    }
    record = {
      id: descriptor.streamId,
      direction: descriptor.direction,
      content: descriptor.content,
      state: 'open',
      appliedSeq: 0,
      nextSeq: 1,
      confirmedBytes: 0,
      queue: [],
      queuedBytes: 0,
      heldFrames: [],
      heldBytes: 0,
      delivering: false,
      endAccepted: false,
      nextOutSeq: 1,
      ackedSeq: 0,
      unacked: [],
      unackedBytes: 0,
      confirmedBytesOut: 0,
      endQueued: false,
      creditWaiters: [],
      drainWaiters: [],
      writeChain: Promise.resolve(),
      endedListeners: [],
      expiredListeners: [],
      ackListeners: [],
      linkReady: false,
      expiredNotified: false,
      endedNotified: false,
    }
    return { record, handle }
  }

  private handleIncomingFrame(link: Link, header: Header, payload: Uint8Array): void {
    const streamId = header.streamId
    if (typeof streamId !== 'string' || streamId.length === 0) {
      this.protocolViolation(link, 'frame is missing streamId', { reason: 'invalid_frame' })
      return
    }
    const seq = header.seq
    if (typeof seq !== 'number' || !Number.isInteger(seq) || seq < 1) {
      this.protocolViolation(link, 'frame has an invalid seq', {
        reason: 'invalid_frame',
        streamId,
      })
      return
    }

    let mode: Mode = 'delta'
    if (header.mode !== undefined) {
      if (
        header.mode !== 'delta' &&
        header.mode !== 'snapshot' &&
        header.mode !== 'reset' &&
        header.mode !== 'end'
      ) {
        this.protocolViolation(link, 'frame has an invalid mode', {
          reason: 'invalid_frame',
          streamId,
        })
        return
      }
      mode = header.mode
    }
    if (header.content !== undefined && typeof header.content !== 'string') {
      this.protocolViolation(link, 'frame has an invalid content', {
        reason: 'invalid_frame',
        streamId,
      })
      return
    }
    if (header.digest !== undefined && typeof header.digest !== 'string') {
      this.protocolViolation(link, 'frame has an invalid digest', {
        reason: 'invalid_frame',
        streamId,
      })
      return
    }
    let frameError: ProtoError | undefined
    if (header.error !== undefined) {
      frameError = parseProtoError(header.error)
      if (frameError === undefined) {
        this.protocolViolation(link, 'frame has an invalid error', {
          reason: 'invalid_frame',
          streamId,
        })
        return
      }
    }

    const rec = this.streams.get(streamId)
    if (rec === undefined) {
      const retired = this.retired.get(streamId)
      if (retired !== undefined) {
        if (
          retired.kind === 'ended' &&
          retired.direction === 'server->client' &&
          seq <= retired.appliedSeq
        ) {
          this.sendAck(streamId, retired.appliedSeq)
        }
        return
      }
      this.protocolViolation(link, `frame for unknown stream ${streamId}`, {
        reason: 'unknown_stream',
        streamId,
      })
      return
    }
    if (rec.state !== 'open') return
    if (rec.direction !== 'server->client') {
      this.protocolViolation(link, `server sent a frame on ${rec.direction} stream ${streamId}`, {
        reason: 'wrong_direction',
        streamId,
      })
      return
    }

    const frame: IncomingFrame = {
      seq,
      mode,
      content: header.content ?? rec.content,
      payload,
      ...(header.digest !== undefined ? { digest: header.digest } : {}),
      ...(frameError !== undefined ? { error: frameError } : {}),
    }

    if (!rec.linkReady) {
      if (link.phase === 'restoring') {
        this.holdRestoreFrame(rec, frame)
        return
      }
      // A frame after disconnect but before the next link is impossible on an
      // active link; treat it as a protocol violation.
      this.protocolViolation(link, `frame for unrestored stream ${streamId}`, {
        reason: 'stream_not_restored',
        streamId,
      })
      return
    }
    this.acceptInboundFrame(link, rec, frame)
  }

  private holdRestoreFrame(rec: StreamRecord, frame: IncomingFrame): void {
    const limits = this.limitsValue ?? DEFAULT_LIMITS
    if (
      rec.heldBytes + frame.payload.length > limits.streamWindow ||
      rec.heldFrames.length >= MAX_QUEUED_FRAMES
    ) {
      this.expireStream(
        rec,
        new ClientError('stream.expired', 'stream preprocessing queue overflow', false, {
          reason: 'queue_overflow',
          streamId: rec.id,
        }),
      )
      return
    }
    rec.heldFrames.push(frame)
    rec.heldBytes += frame.payload.length
  }

  private drainHeldFrames(link: Link, rec: StreamRecord): void {
    const held = rec.heldFrames
    rec.heldFrames = []
    rec.heldBytes = 0
    for (const frame of held) {
      if (this.link !== link || link.stopped || rec.state !== 'open') return
      this.acceptInboundFrame(link, rec, frame)
    }
  }

  private acceptInboundFrame(link: Link, rec: StreamRecord, frame: IncomingFrame): void {
    if (rec.state !== 'open') return
    if (frame.seq <= rec.appliedSeq) {
      this.sendAck(rec.id, rec.appliedSeq)
      return
    }
    if (frame.seq < rec.nextSeq) {
      // Already accepted (queued or currently being applied): ignore and
      // re-send the current cumulative ack; never ack an unapplied frame.
      this.sendAck(rec.id, rec.appliedSeq)
      return
    }
    if (frame.seq > rec.nextSeq) {
      this.protocolViolation(
        link,
        `stream ${rec.id} seq gap: expected ${rec.nextSeq}, got ${frame.seq}`,
        { reason: 'seq_gap', streamId: rec.id, expected: rec.nextSeq, got: frame.seq },
      )
      return
    }
    if (rec.endAccepted) {
      this.protocolViolation(link, `frame after end for stream ${rec.id}`, {
        reason: 'frame_after_end',
        streamId: rec.id,
      })
      return
    }
    const limits = this.limitsValue ?? DEFAULT_LIMITS
    if (
      rec.queuedBytes + frame.payload.length > limits.streamWindow ||
      rec.queue.length >= MAX_QUEUED_FRAMES
    ) {
      this.expireStream(
        rec,
        new ClientError('stream.expired', 'stream preprocessing queue overflow', false, {
          reason: 'queue_overflow',
          streamId: rec.id,
        }),
      )
      return
    }
    rec.queue.push(frame)
    rec.queuedBytes += frame.payload.length
    rec.nextSeq = frame.seq + 1
    if (frame.mode === 'end') rec.endAccepted = true
    this.pumpStream(rec)
  }

  private pumpStream(rec: StreamRecord): void {
    if (rec.delivering) return
    rec.delivering = true
    void (async () => {
      try {
        while (rec.state === 'open' && rec.handler !== undefined && rec.queue.length > 0) {
          const frame = rec.queue.shift()!
          rec.queuedBytes = Math.max(0, rec.queuedBytes - frame.payload.length)
          rec.inflight = frame
          try {
            await rec.handler(frame)
          } catch (error) {
            rec.inflight = undefined
            if (rec.state === 'open') {
              this.expireStream(
                rec,
                new ClientError('stream.expired', 'stream frame apply failed', false, {
                  reason: 'apply_failed',
                  streamId: rec.id,
                  seq: frame.seq,
                  message: messageOf(error),
                }),
              )
            }
            return
          }
          rec.inflight = undefined
          if (rec.state !== 'open') return

          rec.appliedSeq = Math.max(rec.appliedSeq, frame.seq)
          rec.nextSeq = Math.max(rec.nextSeq, rec.appliedSeq + 1)
          rec.confirmedBytes += frame.payload.length
          this.emitAck(rec, rec.appliedSeq, rec.confirmedBytes)
          if (rec.linkReady) this.sendAck(rec.id, rec.appliedSeq)

          if (frame.mode === 'end') {
            const endedInfo: EndInfo = {
              seq: frame.seq,
              content: frame.content,
              payload: frame.payload,
              ...(frame.error !== undefined ? { error: frame.error } : {}),
            }
            this.finishInboundEnd(rec, endedInfo)
            return
          }
        }
      } finally {
        rec.delivering = false
        if (rec.state === 'open' && rec.handler !== undefined && rec.queue.length > 0) {
          this.pumpStream(rec)
        }
      }
    })()
  }

  private finishInboundEnd(rec: StreamRecord, endedInfo: EndInfo): void {
    rec.state = 'ended'
    rec.linkReady = false
    rec.endedInfo = endedInfo
    rec.endAccepted = true
    rec.queue = []
    rec.queuedBytes = 0
    rec.heldFrames = []
    rec.heldBytes = 0
    this.streams.delete(rec.id)
    this.retired.set(rec.id, {
      direction: rec.direction,
      appliedSeq: rec.appliedSeq,
      kind: 'ended',
    })
    this.notifyEnded(rec)
  }

  private sendAck(streamId: string, seq: number): void {
    if (seq <= 0) return
    const link = this.link
    if (
      link === undefined ||
      link.stopped ||
      !link.welcomed ||
      (link.phase !== 'ready' && link.phase !== 'restoring')
    ) {
      return
    }
    const header: Header = {
      v: PROTOCOL_VERSION,
      kind: 'ack',
      streamId,
      seq,
    }
    if (this.sessionIdValue !== undefined) header.sessionId = this.sessionIdValue
    this.sendHeader(link, header)
  }

  private writeStream(
    rec: StreamRecord,
    payload: Uint8Array,
    opts?: { digest?: string },
  ): Promise<void> {
    if (rec.direction !== 'client->server') return Promise.reject(streamDirectionError(rec))
    if (rec.state !== 'open' || rec.endQueued) return Promise.reject(streamClosedError(rec))
    if (!(payload instanceof Uint8Array)) {
      return Promise.reject(
        new ClientError('client.protocol_error', 'stream payload must be a Uint8Array', false, {
          streamId: rec.id,
        }),
      )
    }
    const limits = this.limitsValue ?? DEFAULT_LIMITS
    if (payload.byteLength > limits.maxPayload) {
      return Promise.reject(
        new FrameCodecError(
          PROTOCOL_ERROR_CODES.badFrame,
          `stream payload length ${payload.byteLength} exceeds maxPayload ${limits.maxPayload}`,
          { streamId: rec.id, length: payload.byteLength, maxPayload: limits.maxPayload },
        ),
      )
    }
    if (payload.byteLength > limits.streamWindow) {
      return Promise.reject(
        new ClientError(
          CLIENT_ERROR_CODES.protocolError,
          `stream payload length ${payload.byteLength} exceeds streamWindow ${limits.streamWindow}`,
          false,
          { streamId: rec.id, length: payload.byteLength, streamWindow: limits.streamWindow },
        ),
      )
    }
    const bytes = payload.slice()
    const digest = opts?.digest
    const run = rec.writeChain.then(async () => {
      if (rec.state !== 'open' || rec.endQueued) throw streamClosedError(rec)
      await this.waitForOutboundCredit(rec, bytes.byteLength, false)
      if (rec.state !== 'open' || rec.endQueued) throw streamClosedError(rec)
      const seq = rec.nextOutSeq
      rec.nextOutSeq += 1
      const frame: OutboundFrame = {
        seq,
        mode: 'delta',
        payload: bytes,
        ...(digest !== undefined ? { digest } : {}),
      }
      rec.unacked.push(frame)
      rec.unackedBytes += bytes.byteLength
      if (rec.linkReady) this.sendOutboundFrame(rec, frame)
    })
    rec.writeChain = run.then(
      () => undefined,
      () => undefined,
    )
    return run
  }

  private endStream(rec: StreamRecord): Promise<void> {
    if (rec.direction !== 'client->server') return Promise.reject(streamDirectionError(rec))
    if (rec.state !== 'open' || rec.endQueued) return Promise.reject(streamClosedError(rec))
    const run = rec.writeChain.then(async () => {
      if (rec.state !== 'open' || rec.endQueued) throw streamClosedError(rec)
      await this.waitForOutboundCredit(rec, 0, true)
      if (rec.state !== 'open' || rec.endQueued) throw streamClosedError(rec)
      rec.endQueued = true
      const seq = rec.nextOutSeq
      rec.nextOutSeq += 1
      rec.endSeq = seq
      const frame: OutboundFrame = { seq, mode: 'end', payload: EMPTY_PAYLOAD }
      rec.unacked.push(frame)
      if (rec.linkReady) this.sendOutboundFrame(rec, frame)
    })
    rec.writeChain = run.then(
      () => undefined,
      () => undefined,
    )
    return run
  }

  private drainStream(rec: StreamRecord): Promise<void> {
    if (rec.direction !== 'client->server') return Promise.reject(streamDirectionError(rec))
    if (rec.state === 'expired') return Promise.reject(streamClosedError(rec))
    if (rec.state === 'detached') return Promise.reject(streamClosedError(rec))
    if (rec.state === 'ended') return Promise.resolve()
    if (rec.unacked.length === 0) return Promise.resolve()
    return new Promise<void>((resolve, reject) => {
      rec.drainWaiters.push({ resolve, reject })
    })
  }

  private detachStream(rec: StreamRecord): Promise<void> {
    if (rec.state !== 'open') return Promise.resolve()
    rec.state = 'detached'
    rec.linkReady = false
    this.streams.delete(rec.id)
    this.retired.set(rec.id, {
      direction: rec.direction,
      appliedSeq: rec.appliedSeq,
      kind: 'detached',
    })
    rec.queue = []
    rec.queuedBytes = 0
    rec.heldFrames = []
    rec.heldBytes = 0
    rec.unacked = []
    rec.unackedBytes = 0
    const error = new ClientError('stream.closed', 'stream detached', false, {
      streamId: rec.id,
    })
    this.rejectCreditWaiters(rec, error)
    this.rejectDrainWaiters(rec, error)
    if (this.state === 'ready' && this.link !== undefined && this.link.phase === 'ready') {
      void this.sendRequest(PLATFORM_CAPABILITY, 'stream.detach', {
        params: { streamId: rec.id },
      }).catch(() => undefined)
    }
    return Promise.resolve()
  }

  private async waitForOutboundCredit(
    rec: StreamRecord,
    bytes: number,
    forEnd: boolean,
  ): Promise<void> {
    for (;;) {
      if (rec.state !== 'open' || rec.endQueued) throw streamClosedError(rec)
      const window = (this.limitsValue ?? DEFAULT_LIMITS).streamWindow
      const fits = forEnd ? rec.unackedBytes < window : rec.unackedBytes + bytes <= window
      if (fits) return
      await new Promise<void>((resolve, reject) => {
        rec.creditWaiters.push({ resolve, reject })
      })
    }
  }

  private sendOutboundFrame(rec: StreamRecord, frame: OutboundFrame): boolean {
    const link = this.link
    if (link === undefined || !rec.linkReady) return false
    const header: Header = {
      v: PROTOCOL_VERSION,
      kind: 'frame',
      streamId: rec.id,
      seq: frame.seq,
      mode: frame.mode,
      content: rec.content,
    }
    if (this.sessionIdValue !== undefined) header.sessionId = this.sessionIdValue
    if (frame.digest !== undefined) header.digest = frame.digest
    return this.sendHeader(link, header, frame.payload)
  }

  private expireStream(rec: StreamRecord, error: ProtoError): void {
    if (rec.state !== 'open') return
    rec.state = 'expired'
    rec.linkReady = false
    rec.terminalError = error
    this.streams.delete(rec.id)
    this.retired.set(rec.id, {
      direction: rec.direction,
      appliedSeq: rec.appliedSeq,
      kind: 'expired',
    })
    rec.queue = []
    rec.queuedBytes = 0
    rec.heldFrames = []
    rec.heldBytes = 0
    rec.unacked = []
    rec.unackedBytes = 0
    this.rejectCreditWaiters(rec, error)
    this.rejectDrainWaiters(rec, error)
    if (this.state === 'reconnecting') {
      this.deferredExpirations.push({ record: rec, error })
    } else {
      this.notifyExpired(rec, error)
    }
  }

  private expireAllActiveStreams(error: ProtoError): void {
    for (const rec of [...this.streams.values()]) {
      this.expireStream(rec, error)
    }
  }

  private notifyExpired(rec: StreamRecord, error: ProtoError): void {
    if (rec.expiredNotified) return
    rec.expiredNotified = true
    for (const fn of [...rec.expiredListeners]) {
      try {
        fn(error)
      } catch {
        // listener errors must not affect connection bookkeeping
      }
    }
  }

  private notifyEnded(rec: StreamRecord): void {
    if (rec.endedNotified || rec.endedInfo === undefined) return
    rec.endedNotified = true
    for (const fn of [...rec.endedListeners]) {
      try {
        fn(rec.endedInfo)
      } catch {
        // listener errors must not affect connection bookkeeping
      }
    }
  }

  private flushDeferredExpirations(): void {
    const pending = this.deferredExpirations.splice(0, this.deferredExpirations.length)
    for (const { record, error } of pending) this.notifyExpired(record, error)
  }

  private emitAck(rec: StreamRecord, ackedSeq: number, confirmedBytes: number): void {
    for (const fn of [...rec.ackListeners]) {
      try {
        fn(ackedSeq, confirmedBytes)
      } catch {
        // listener errors must not affect connection bookkeeping
      }
    }
  }

  private resolveCreditWaiters(rec: StreamRecord): void {
    const waiters = rec.creditWaiters
    rec.creditWaiters = []
    for (const waiter of waiters) waiter.resolve()
  }

  private rejectCreditWaiters(rec: StreamRecord, error: ProtoError): void {
    const waiters = rec.creditWaiters
    rec.creditWaiters = []
    for (const waiter of waiters) waiter.reject(error)
  }

  private resolveDrainWaiters(rec: StreamRecord): void {
    const waiters = rec.drainWaiters
    rec.drainWaiters = []
    for (const waiter of waiters) waiter.resolve()
  }

  private rejectDrainWaiters(rec: StreamRecord, error: ProtoError): void {
    const waiters = rec.drainWaiters
    rec.drainWaiters = []
    for (const waiter of waiters) waiter.reject(error)
  }

  // ---------------------------------------------------------------------------
  // Heartbeat and outbound control frames
  // ---------------------------------------------------------------------------

  private startHeartbeat(link: Link): void {
    if (link.heartbeat !== undefined) {
      link.heartbeat.stop()
      link.heartbeat = undefined
    }
    const limits = this.limitsValue ?? DEFAULT_LIMITS
    const heartbeat = new HeartbeatImpl({
      intervalMs: limits.heartbeatIntervalMs,
      timeoutMs: limits.heartbeatTimeoutMs,
      sendPing: () => {
        this.sendHeartbeatPing(link)
      },
      onTimeout: (error) => {
        this.handleHeartbeatTimeout(link, error)
      },
    })
    link.heartbeat = heartbeat
    heartbeat.start()
  }

  private sendHeartbeatPing(link: Link): void {
    if (this.link !== link || link.stopped) return
    const requestId = `hb-${++this.pingCounter}`
    this.heartbeatPingId = requestId
    const header: Header = {
      v: PROTOCOL_VERSION,
      kind: 'ping',
      requestId,
    }
    if (this.sessionIdValue !== undefined) header.sessionId = this.sessionIdValue
    this.sendHeader(link, header)
  }

  private handlePing(link: Link, header: Header): void {
    if (header.requestId !== undefined && typeof header.requestId !== 'string') {
      this.protocolViolation(link, 'ping has an invalid requestId', { reason: 'invalid_ping' })
      return
    }
    const pong: Header = {
      v: PROTOCOL_VERSION,
      kind: 'pong',
    }
    if (this.sessionIdValue !== undefined) pong.sessionId = this.sessionIdValue
    if (header.requestId !== undefined) pong.requestId = header.requestId
    this.sendHeader(link, pong)
  }

  private handlePong(link: Link, header: Header): void {
    if (header.requestId !== undefined && typeof header.requestId !== 'string') {
      this.protocolViolation(link, 'pong has an invalid requestId', { reason: 'invalid_pong' })
      return
    }
    // Active pings have their own requestIds and entries. A pong for one of
    // them only settles that probe; it is never heartbeat liveness evidence.
    const active = header.requestId === undefined ? undefined : this.activePings.get(header.requestId)
    if (active !== undefined && header.requestId !== undefined) {
      this.activePings.delete(header.requestId)
      clearTimeout(active.timer)
      const rttMs = Math.max(0, this.clock() - active.sentAt)
      active.resolve({ kind: 'pong', rttMs })
      return
    }
    if (
      header.requestId === undefined ||
      header.requestId === this.heartbeatPingId
    ) {
      this.heartbeatPingId = undefined
      link.heartbeat?.notePong()
    }
  }

  private handleHeartbeatTimeout(link: Link, error: ProtoError): void {
    if (this.link !== link || link.stopped) return
    this.handleLinkFailure(link, {
      error,
      retry: true,
      closeTransport: true,
      closeCode: 1000,
      closeReason: 'heartbeat_timeout',
    })
  }

  // ---------------------------------------------------------------------------
  // Low-level frame sending
  // ---------------------------------------------------------------------------

  private sendHeader(
    link: Link,
    header: Header,
    payload: Uint8Array = EMPTY_PAYLOAD,
    limits?: Limits,
  ): boolean {
    if (this.link !== link || link.stopped) return false
    let frame: Uint8Array
    try {
      frame = encodeFrame(header, payload, limits ?? this.limitsValue ?? DEFAULT_LIMITS)
    } catch (error) {
      this.protocolViolation(link, `failed to encode ${header.kind} frame: ${messageOf(error)}`, {
        reason: 'encode_failed',
      })
      return false
    }
    return this.sendEncoded(link, frame)
  }

  private sendEncoded(link: Link, frame: Uint8Array): boolean {
    if (this.link !== link || link.stopped) return false
    try {
      link.transport.send(frame)
      this.framesOutValue += 1
      this.bytesOutValue += frame.byteLength
      return true
    } catch (error) {
      this.handleLinkFailure(link, {
        error: new ClientError(
          CLIENT_ERROR_CODES.connectionLost,
          `transport send failed: ${messageOf(error)}`,
          true,
          { reason: 'send_failed', outcome: 'unknown' },
        ),
        retry: true,
        closeTransport: true,
        closeCode: 1000,
        closeReason: 'send_failed',
      })
      return false
    }
  }
}

export { createWebSocketTransport }
