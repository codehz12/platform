import {
  CLIENT_ERROR_CODES,
  ClientError,
  isProtoError,
} from '../protocol/errors'
import type { ProtoError } from '../protocol/types'

/**
 * Idle ping/pong configuration derived from `welcome.limits`
 * (`heartbeatIntervalMs`, `heartbeatTimeoutMs`).
 */
export interface HeartbeatOptions {
  intervalMs: number
  timeoutMs: number
  sendPing: () => void
  onTimeout: (error: ProtoError) => void
}

export interface Heartbeat {
  start(): void
  stop(): void
  notePong(): void
  noteActivity(): void
}

/** Node's timers keep the process alive; browsers have no `unref`. */
function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  const maybe = timer as unknown as { unref?: () => void }
  maybe.unref?.()
}

function heartbeatTimeoutError(): ProtoError {
  return new ClientError(
    CLIENT_ERROR_CODES.timeout,
    'heartbeat timed out waiting for pong',
    true,
    { reason: 'heartbeat_timeout', outcome: 'unknown' },
  )
}

/**
 * Idle heartbeat: after `intervalMs` without activity send one ping, then
 * expect `notePong` (or fresh activity) within `timeoutMs`; otherwise report
 * `onTimeout` and stop. `start` is idempotent, `stop` clears every timer, and
 * the timeout fires at most once per start. Uses the standard timer functions
 * so tests can drive it with `vi.useFakeTimers()`.
 */
export class HeartbeatImpl implements Heartbeat {
  private readonly options: HeartbeatOptions
  private running = false
  private awaitingPong = false
  private idleTimer: ReturnType<typeof setTimeout> | undefined
  private pongTimer: ReturnType<typeof setTimeout> | undefined

  constructor(options: HeartbeatOptions) {
    this.options = options
  }

  start(): void {
    this.stop()
    this.running = true
    this.awaitingPong = false
    this.scheduleIdle()
  }

  stop(): void {
    this.running = false
    this.awaitingPong = false
    this.clearTimers()
  }

  notePong(): void {
    if (!this.running) return
    this.resetIdle()
  }

  noteActivity(): void {
    if (!this.running) return
    this.resetIdle()
  }

  private resetIdle(): void {
    this.clearTimers()
    this.awaitingPong = false
    this.scheduleIdle()
  }

  private scheduleIdle(): void {
    this.idleTimer = setTimeout(() => {
      this.idleTimer = undefined
      if (!this.running) return
      this.sendPingAndAwaitPong()
    }, this.options.intervalMs)
    unrefTimer(this.idleTimer)
  }

  private sendPingAndAwaitPong(): void {
    try {
      this.options.sendPing()
    } catch (error) {
      const protoError: ProtoError = isProtoError(error)
        ? error
        : new ClientError(
            CLIENT_ERROR_CODES.connectionLost,
            `heartbeat ping failed: ${error instanceof Error ? error.message : String(error)}`,
            true,
            { reason: 'heartbeat_ping_failed' },
          )
      this.stop()
      this.options.onTimeout(protoError)
      return
    }

    this.awaitingPong = true
    this.pongTimer = setTimeout(() => {
      this.pongTimer = undefined
      if (!this.running || !this.awaitingPong) return
      this.stop()
      this.options.onTimeout(heartbeatTimeoutError())
    }, this.options.timeoutMs)
    unrefTimer(this.pongTimer)
  }

  private clearTimers(): void {
    if (this.idleTimer !== undefined) {
      clearTimeout(this.idleTimer)
      this.idleTimer = undefined
    }
    if (this.pongTimer !== undefined) {
      clearTimeout(this.pongTimer)
      this.pongTimer = undefined
    }
  }
}
