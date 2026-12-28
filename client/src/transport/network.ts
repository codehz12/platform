import { CLIENT_ERROR_CODES, ClientError } from '../protocol/errors'
import type { RequestOutcome } from './request-tracker'
import type { Connection, ConnectionState } from './connection'

/** Maximum number of pings accepted by one `pingServer` call. */
export const MAX_PING_COUNT = 10
/** Default per-ping pong timeout used by `pingServer`. */
export const DEFAULT_PING_TIMEOUT_MS = 3_000
/** The status request always asks for the current connection only. */
export const CONNECTION_STATUS_CAPABILITY = 'platform.v1'
export const CONNECTION_STATUS_OP = 'connection.status'

/** Sanitized summary of the most recent connection-layer error. */
export interface NetworkErrorSummary {
  code: string
  message: string
}

/** Local (client-side) WebSocket traffic counters for the lifetime of this page. */
export interface NetworkCounters {
  bytesIn: number
  bytesOut: number
  framesIn: number
  framesOut: number
}

/**
 * Result of one active ping batch (or, in a provider snapshot, the lifetime
 * aggregate). `count` is the number of pings attempted, `samplesMs` holds one
 * RTT per received pong and `lost` counts timeouts/disconnects. Optional
 * statistics are omitted when there is no successful sample. `jitterMs` is the
 * mean absolute difference between consecutive RTT samples (0 with one sample).
 */
export interface PingSummary {
  count: number
  lost: number
  samplesMs: number[]
  min?: number
  max?: number
  avg?: number
  jitterMs?: number
}

/** Read-only current-connection counters returned by `connection.status`. */
export interface ServerConnectionStatus {
  connectionId: string
  durationMs: number
  rxBytes: number
  txBytes: number
  rxFrames: number
  txFrames: number
  requests: number
  streamInBytes: number
  streamOutBytes: number
  serverTimeMs: number
}

/**
 * Read-only metrics exposed by a Connection. Lifetime counters survive
 * reconnects; `connectedAt`/`durationMs` describe the current link only.
 * Older fake Connections may omit `networkStats`/`pingServer` entirely.
 */
export interface NetworkStats {
  status: ConnectionState
  sessionId?: string
  connectedAt?: number
  /** Current connected duration in ms; absent while not ready. */
  durationMs?: number
  lastError?: NetworkErrorSummary
  reconnectCount: number
  bytesIn: number
  bytesOut: number
  framesIn: number
  framesOut: number
  /** Successful active-ping RTT samples in ms (lifetime, newest last). */
  pingSamplesMs: number[]
  /** Active pings that timed out or were interrupted by a disconnect. */
  pingLost: number
  serverStatus?: ServerConnectionStatus
}

/** UI-facing snapshot; richer than `NetworkStats` (grouped counters/ping). */
export interface NetworkSnapshot {
  status: ConnectionState
  sessionId?: string
  connectedAt?: number
  durationMs?: number
  reconnectCount: number
  lastError?: NetworkErrorSummary
  stats: NetworkCounters
  ping: PingSummary
  serverStatus?: ServerConnectionStatus
}

/**
 * Narrow provider consumed by ManagementCenter. It only exposes counters and
 * pings; it never includes host paths, IPs, tokens or payload bytes.
 */
export interface NetworkProvider {
  snapshot(): NetworkSnapshot
  requestServerStatus(): Promise<ServerConnectionStatus>
  ping(): Promise<PingSummary>
}

/**
 * Aggregate helper shared by the connection and provider. Numbers are not
 * rounded so callers can decide how to display them.
 */
export function buildPingSummary(
  count: number,
  samplesMs: readonly number[],
  lost: number,
): PingSummary {
  const samples = [...samplesMs]
  const summary: PingSummary = { count, lost, samplesMs: samples }
  if (samples.length === 0) return summary
  let min = samples[0]!
  let max = samples[0]!
  let total = 0
  let jitterTotal = 0
  for (let index = 0; index < samples.length; index += 1) {
    const sample = samples[index]!
    total += sample
    if (sample < min) min = sample
    if (sample > max) max = sample
    if (index > 0) jitterTotal += Math.abs(sample - samples[index - 1]!)
  }
  summary.min = min
  summary.max = max
  summary.avg = total / samples.length
  summary.jitterMs = samples.length > 1 ? jitterTotal / (samples.length - 1) : 0
  return summary
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

const CONNECTION_STATUS_FIELDS = [
  'connectionId',
  'durationMs',
  'rxBytes',
  'txBytes',
  'rxFrames',
  'txFrames',
  'requests',
  'streamInBytes',
  'streamOutBytes',
  'serverTimeMs',
] as const

function statusProtocolError(message: string, field?: string): never {
  throw new ClientError(
    CLIENT_ERROR_CODES.protocolError,
    `${CONNECTION_STATUS_CAPABILITY}/${CONNECTION_STATUS_OP}: ${message}`,
    false,
    {
      operation: `${CONNECTION_STATUS_CAPABILITY}/${CONNECTION_STATUS_OP}`,
      ...(field !== undefined ? { field } : {}),
    },
  )
}

function requireStatusCount(record: Record<string, unknown>, key: string): number {
  const value = record[key]
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0) {
    statusProtocolError(`result field "${key}" must be a non-negative integer`, key)
  }
  return value
}

/**
 * Strictly parse `platform.v1/connection.status`. Every field is required and
 * unknown fields are rejected; only non-negative safe integers are accepted
 * for counters and timestamps. Error messages never echo server values.
 */
export function parseServerConnectionStatus(outcome: unknown): ServerConnectionStatus {
  if (!isRecord(outcome)) {
    statusProtocolError('request outcome must be an object')
  }
  const result = outcome.result
  if (!isRecord(result)) {
    statusProtocolError('result must be an object', 'result')
  }
  const allowed = new Set<string>(CONNECTION_STATUS_FIELDS)
  for (const key of Object.keys(result)) {
    if (!allowed.has(key)) {
      statusProtocolError(`result field "${key}" is not recognized`, key)
    }
  }
  for (const key of CONNECTION_STATUS_FIELDS) {
    if (!(key in result)) {
      statusProtocolError(`result field "${key}" is missing`, key)
    }
  }
  const connectionId = result.connectionId
  if (typeof connectionId !== 'string' || connectionId.length === 0) {
    statusProtocolError('result field "connectionId" must be a non-empty string', 'connectionId')
  }
  return {
    connectionId,
    durationMs: requireStatusCount(result, 'durationMs'),
    rxBytes: requireStatusCount(result, 'rxBytes'),
    txBytes: requireStatusCount(result, 'txBytes'),
    rxFrames: requireStatusCount(result, 'rxFrames'),
    txFrames: requireStatusCount(result, 'txFrames'),
    requests: requireStatusCount(result, 'requests'),
    streamInBytes: requireStatusCount(result, 'streamInBytes'),
    streamOutBytes: requireStatusCount(result, 'streamOutBytes'),
    serverTimeMs: requireStatusCount(result, 'serverTimeMs'),
  }
}

function cloneServerStatus(status: ServerConnectionStatus): ServerConnectionStatus {
  return { ...status }
}

/**
 * Concrete provider over any Connection that implements the optional Wave 16
 * methods. Calls `connection.request('platform.v1', 'connection.status')` only
 * on explicit `requestServerStatus()` and `connection.pingServer(5)` only on
 * explicit `ping()`.
 */
export class ConnectionNetworkAdapter implements NetworkProvider {
  private readonly connection: Connection
  private readonly readStats: () => NetworkStats
  private readonly pingServer: (count?: number, timeoutMs?: number) => Promise<PingSummary>
  private lastServerStatus: ServerConnectionStatus | undefined

  constructor(
    connection: Connection,
    readStats: () => NetworkStats,
    pingServer: (count?: number, timeoutMs?: number) => Promise<PingSummary>,
  ) {
    this.connection = connection
    this.readStats = readStats
    this.pingServer = pingServer
  }

  snapshot(): NetworkSnapshot {
    const stats = this.readStats()
    const samples = [...stats.pingSamplesMs]
    const lost = stats.pingLost
    const serverStatus = this.lastServerStatus ?? stats.serverStatus
    return {
      status: stats.status,
      ...(stats.sessionId !== undefined ? { sessionId: stats.sessionId } : {}),
      ...(stats.connectedAt !== undefined ? { connectedAt: stats.connectedAt } : {}),
      ...(stats.durationMs !== undefined ? { durationMs: stats.durationMs } : {}),
      reconnectCount: stats.reconnectCount,
      ...(stats.lastError !== undefined ? { lastError: { ...stats.lastError } } : {}),
      stats: {
        bytesIn: stats.bytesIn,
        bytesOut: stats.bytesOut,
        framesIn: stats.framesIn,
        framesOut: stats.framesOut,
      },
      ping: buildPingSummary(samples.length + lost, samples, lost),
      ...(serverStatus !== undefined
        ? { serverStatus: cloneServerStatus(serverStatus) }
        : {}),
    }
  }

  async requestServerStatus(): Promise<ServerConnectionStatus> {
    const outcome: RequestOutcome = await this.connection.request(
      CONNECTION_STATUS_CAPABILITY,
      CONNECTION_STATUS_OP,
    )
    const parsed = parseServerConnectionStatus(outcome)
    this.lastServerStatus = parsed
    return cloneServerStatus(parsed)
  }

  async ping(): Promise<PingSummary> {
    return await this.pingServer(5)
  }
}

/**
 * Build a UI provider from a Connection. Connections without the optional
 * metrics/ping methods (older fakes or older bundles) yield `undefined`, which
 * makes the diagnostics section show “unavailable” without affecting other
 * tabs or blocks.
 */
export function createConnectionNetworkAdapter(
  connection: Connection,
): NetworkProvider | undefined {
  if (
    typeof connection.networkStats !== 'function' ||
    typeof connection.pingServer !== 'function'
  ) {
    return undefined
  }
  return new ConnectionNetworkAdapter(
    connection,
    connection.networkStats.bind(connection),
    connection.pingServer.bind(connection),
  )
}

/** Alias used by Shell injection. */
export const connectionNetworkAdapter = createConnectionNetworkAdapter
