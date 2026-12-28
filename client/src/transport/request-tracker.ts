import {
  CLIENT_ERROR_CODES,
  ClientError,
} from '../protocol/errors'
import type { ProtoError } from '../protocol/types'
import type { StreamHandle } from './stream'

/** Local soft timeout (design/client/connection.md §请求生命周期). */
export const DEFAULT_REQUEST_TIMEOUT_MS = 30_000

/**
 * Per-request options. `viewId` is an additive, optional extension of the
 * frozen RequestInit: the protocol envelope carries `viewId` so Renderer
 * requests can label their origin view (design/client/renderers/README.md).
 */
export interface RequestInit {
  viewId?: string
  instanceId?: string
  target?: string
  /** P1 workspace routing id; forwarded as top-level envelope.workspaceId. */
  workspaceId?: string
  params?: Record<string, unknown>
  payload?: Uint8Array
  idempotencyKey?: string
  timeoutMs?: number
}

export interface RequestOutcome {
  result: unknown
  payload?: Uint8Array
  streams: Record<string, StreamHandle>
}

/** A request awaiting its `result`; resolved exactly once. */
export interface PendingRequest {
  requestId: string
  capability: string
  op: string
  timeoutMs: number
  idempotencyKey?: string
  resolve(outcome: RequestOutcome): void
  reject(err: ProtoError): void
}

/**
 * Tracks requestId → PendingRequest. On disconnect every pending request is
 * rejected with `client.connection_lost` (outcome unknown); requests are never
 * replayed automatically.
 */
export interface RequestTracker {
  track(
    capability: string,
    op: string,
    init: RequestInit | undefined,
    timeoutMs: number,
  ): PendingRequest
  resolve(requestId: string, outcome: RequestOutcome): boolean
  reject(requestId: string, error: ProtoError): boolean
  rejectAll(error: ProtoError): PendingRequest[]
  clear(): void
}

interface TrackerEntry {
  readonly pending: PendingRequest
  timer: ReturnType<typeof setTimeout> | undefined
  settled: boolean
  readonly deadlineMs: number
}

/** Node's timers keep the process alive; browsers have no `unref`. */
function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  const maybe = timer as unknown as { unref?: () => void }
  maybe.unref?.()
}

/**
 * Concrete request tracker. Each request gets a connection-unique `r-N` id
 * and a local soft timeout. Settling (resolve/reject/timeout/clear) always
 * clears the timer and removes the entry, and is idempotent. Nothing here
 * re-sends a request: a late result for an id that was already settled is
 * simply not found (`resolve`/`reject` return false) and the connection layer
 * treats it as a protocol violation.
 */
export class RequestTrackerImpl implements RequestTracker {
  private readonly entries = new Map<string, TrackerEntry>()
  /** Recently timed-out ids: late results for them are ignored, not protocol errors. */
  private readonly timedOut = new Set<string>()
  private readonly clock: () => number
  private nextId = 0

  constructor(clock: () => number = Date.now) {
    this.clock = clock
  }

  get size(): number {
    return this.entries.size
  }

  /** True while `requestId` still maps to an unsettled pending request. */
  hasPending(requestId: string): boolean {
    return this.entries.has(requestId)
  }

  /**
   * Consume the tombstone of a request that timed out locally. The connection
   * layer uses this to discard a late `result` (the server may still have been
   * executing) without treating it as an unknown requestId. Bounded so it
   * cannot grow without limit.
   */
  consumeTimedOut(requestId: string): boolean {
    return this.timedOut.delete(requestId)
  }

  track(
    capability: string,
    op: string,
    init: RequestInit | undefined,
    timeoutMs: number,
  ): PendingRequest {
    const effectiveTimeout =
      Number.isFinite(timeoutMs) && timeoutMs > 0 ? timeoutMs : DEFAULT_REQUEST_TIMEOUT_MS
    const requestId = `r-${++this.nextId}`
    const deadlineMs = this.clock() + effectiveTimeout

    let entry: TrackerEntry
    const pending: PendingRequest = {
      requestId,
      capability,
      op,
      timeoutMs: effectiveTimeout,
      ...(init?.idempotencyKey !== undefined
        ? { idempotencyKey: init.idempotencyKey }
        : {}),
      resolve: (_outcome: RequestOutcome): void => {
        // Direct use only settles the entry; the tracker/connection layer
        // delivers outcomes through its own promise wrapper (which replaces
        // these two functions on the returned pending object).
        this.markSettled(entry)
      },
      reject: (_error: ProtoError): void => {
        this.markSettled(entry)
      },
    }

    entry = {
      pending,
      timer: undefined,
      settled: false,
      deadlineMs,
    }
    this.entries.set(requestId, entry)

    const timer = setTimeout(() => {
      if (entry.settled) return
      this.rememberTimedOut(requestId)
      const error = new ClientError(
        CLIENT_ERROR_CODES.timeout,
        `request ${capability}/${op} timed out after ${effectiveTimeout} ms`,
        true,
        {
          outcome: 'unknown',
          requestId,
          capability,
          op,
          timeoutMs: effectiveTimeout,
          deadlineAtMs: entry.deadlineMs,
        },
      )
      this.reject(requestId, error)
    }, effectiveTimeout)
    entry.timer = timer
    unrefTimer(timer)

    return pending
  }

  resolve(requestId: string, outcome: RequestOutcome): boolean {
    const entry = this.entries.get(requestId)
    if (!entry || entry.settled) return false
    if (!this.markSettled(entry)) return false
    entry.pending.resolve(outcome)
    return true
  }

  reject(requestId: string, error: ProtoError): boolean {
    const entry = this.entries.get(requestId)
    if (!entry || entry.settled) return false
    if (!this.markSettled(entry)) return false
    entry.pending.reject(error)
    return true
  }

  rejectAll(error: ProtoError): PendingRequest[] {
    const rejected: PendingRequest[] = []
    for (const entry of [...this.entries.values()]) {
      if (!this.markSettled(entry)) continue
      entry.pending.reject(error)
      rejected.push(entry.pending)
    }
    return rejected
  }

  clear(): void {
    for (const entry of this.entries.values()) {
      entry.settled = true
      if (entry.timer !== undefined) {
        clearTimeout(entry.timer)
        entry.timer = undefined
      }
    }
    this.entries.clear()
    this.timedOut.clear()
  }

  private rememberTimedOut(requestId: string): void {
    this.timedOut.add(requestId)
    while (this.timedOut.size > 1024) {
      const oldest = this.timedOut.values().next().value as string | undefined
      if (oldest === undefined) break
      this.timedOut.delete(oldest)
    }
  }

  /** Mark settled, remove from the map and clear the timer exactly once. */
  private markSettled(entry: TrackerEntry): boolean {
    if (entry.settled) return false
    entry.settled = true
    this.entries.delete(entry.pending.requestId)
    if (entry.timer !== undefined) {
      clearTimeout(entry.timer)
      entry.timer = undefined
    }
    return true
  }
}
