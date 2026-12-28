/** Backoff starts at 500 ms, doubles per attempt, caps at 30 s (plus jitter). */
export const INITIAL_RECONNECT_DELAY_MS = 500
export const MAX_RECONNECT_DELAY_MS = 30_000

export interface BackoffOptions {
  initialDelayMs: number
  maxDelayMs: number
}

export const DEFAULT_BACKOFF: BackoffOptions = {
  initialDelayMs: INITIAL_RECONNECT_DELAY_MS,
  maxDelayMs: MAX_RECONNECT_DELAY_MS,
}

/** Node's timers keep the process alive; browsers have no `unref`. */
function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  const maybe = timer as unknown as { unref?: () => void }
  maybe.unref?.()
}

/**
 * Pure backoff calculation for `attempt` (0-based): `initial * 2^attempt`
 * capped at `maxDelayMs`, then +/-20% jitter, clamped to `[0, maxDelayMs]`.
 * With the default `random = Math.random` the first delay is 400–600 ms; an
 * injected `() => 0.5` makes it deterministic (exactly 500, 1000, 2000, ...).
 */
export function computeBackoffDelay(
  attempt: number,
  options: BackoffOptions = DEFAULT_BACKOFF,
  random: () => number = Math.random,
): number {
  const safeAttempt = Number.isFinite(attempt) ? Math.max(0, Math.floor(attempt)) : 0
  const base = Math.min(
    options.maxDelayMs,
    options.initialDelayMs * 2 ** Math.min(safeAttempt, 30),
  )
  if (!Number.isFinite(base) || base <= 0) return 0
  const rawRandom = random()
  const r = Number.isFinite(rawRandom) ? Math.min(1, Math.max(0, rawRandom)) : 0.5
  const jitter = base * 0.2 * (r * 2 - 1)
  return Math.max(0, Math.min(options.maxDelayMs, Math.round(base + jitter)))
}

export interface ReconnectController {
  readonly attempt: number
  schedule(): void
  cancel(): void
  reset(): void
  /** `online` / visibility recovery: try immediately instead of waiting. */
  retryNow(): void
}

/**
 * Schedules reconnect attempts. `attempt` counts attempts that have actually
 * been dispatched (0 while the first backoff is pending). `schedule` is
 * idempotent while a timer is pending; it computes the delay for the current
 * attempt and calls `onAttempt(attempt, delayMs)` when the timer fires.
 * `retryNow` cancels the pending timer and dispatches immediately with delay 0
 * (still counting the attempt). `reset` cancels and returns to attempt 0.
 */
export class ReconnectControllerImpl implements ReconnectController {
  private readonly onAttempt: (attempt: number, delayMs: number) => void
  private readonly options: BackoffOptions
  private readonly random: () => number
  private attemptCount = 0
  private timer: ReturnType<typeof setTimeout> | undefined

  constructor(
    onAttempt: (attempt: number, delayMs: number) => void,
    options: BackoffOptions = DEFAULT_BACKOFF,
    random: () => number = Math.random,
  ) {
    this.onAttempt = onAttempt
    this.options = options
    this.random = random
  }

  get attempt(): number {
    return this.attemptCount
  }

  schedule(): void {
    if (this.timer !== undefined) return
    const delayMs = computeBackoffDelay(this.attemptCount, this.options, this.random)
    const timer = setTimeout(() => {
      this.timer = undefined
      const attempt = this.attemptCount
      this.attemptCount += 1
      this.onAttempt(attempt, delayMs)
    }, delayMs)
    this.timer = timer
    unrefTimer(timer)
  }

  cancel(): void {
    if (this.timer !== undefined) {
      clearTimeout(this.timer)
      this.timer = undefined
    }
  }

  reset(): void {
    this.cancel()
    this.attemptCount = 0
  }

  retryNow(): void {
    this.cancel()
    const attempt = this.attemptCount
    this.attemptCount += 1
    this.onAttempt(attempt, 0)
  }
}
