import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  computeBackoffDelay,
  DEFAULT_BACKOFF,
  ReconnectControllerImpl,
} from '../../src/transport/reconnect'

describe('computeBackoffDelay', () => {
  it('starts at 0.5 s and doubles with deterministic jitter', () => {
    const random = () => 0.5
    expect(computeBackoffDelay(0, DEFAULT_BACKOFF, random)).toBe(500)
    expect(computeBackoffDelay(1, DEFAULT_BACKOFF, random)).toBe(1000)
    expect(computeBackoffDelay(2, DEFAULT_BACKOFF, random)).toBe(2000)
    expect(computeBackoffDelay(3, DEFAULT_BACKOFF, random)).toBe(4000)
  })

  it('caps the base and the jittered delay at 30 s', () => {
    expect(computeBackoffDelay(10, DEFAULT_BACKOFF, () => 0.5)).toBe(30_000)
    expect(computeBackoffDelay(50, DEFAULT_BACKOFF, () => 0.5)).toBe(30_000)
    expect(computeBackoffDelay(10, DEFAULT_BACKOFF, () => 1)).toBe(30_000)
    expect(computeBackoffDelay(10, DEFAULT_BACKOFF, () => 0)).toBe(24_000)
  })

  it('applies +/-20% jitter and stays within [0, max]', () => {
    expect(computeBackoffDelay(0, DEFAULT_BACKOFF, () => 0)).toBe(400)
    expect(computeBackoffDelay(0, DEFAULT_BACKOFF, () => 1)).toBe(600)
    for (let i = 0; i < 100; i += 1) {
      const delay = computeBackoffDelay(5, DEFAULT_BACKOFF)
      expect(delay).toBeGreaterThanOrEqual(0)
      expect(delay).toBeLessThanOrEqual(30_000)
    }
  })

  it('treats invalid attempts/random values deterministically', () => {
    expect(computeBackoffDelay(-3, DEFAULT_BACKOFF, () => 0.5)).toBe(500)
    expect(computeBackoffDelay(Number.NaN, DEFAULT_BACKOFF, () => 0.5)).toBe(500)
    expect(computeBackoffDelay(0, DEFAULT_BACKOFF, () => Number.NaN)).toBe(500)
    expect(computeBackoffDelay(0, { initialDelayMs: 0, maxDelayMs: 30_000 })).toBe(0)
  })
})

describe('ReconnectControllerImpl', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
  })
  afterEach(() => {
    vi.clearAllTimers()
    vi.useRealTimers()
  })

  it('schedules a backoff attempt once and advances the attempt count', () => {
    const onAttempt = vi.fn()
    const controller = new ReconnectControllerImpl(onAttempt, DEFAULT_BACKOFF, () => 0.5)
    expect(controller.attempt).toBe(0)

    controller.schedule()
    vi.advanceTimersByTime(499)
    expect(onAttempt).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(onAttempt).toHaveBeenCalledTimes(1)
    expect(onAttempt).toHaveBeenLastCalledWith(0, 500)
    expect(controller.attempt).toBe(1)

    vi.advanceTimersByTime(5000)
    expect(onAttempt).toHaveBeenCalledTimes(1)
  })

  it('is idempotent while a timer is pending and doubles on the next schedule', () => {
    const onAttempt = vi.fn()
    const controller = new ReconnectControllerImpl(onAttempt, DEFAULT_BACKOFF, () => 0.5)
    controller.schedule()
    controller.schedule()
    vi.advanceTimersByTime(500)
    expect(onAttempt).toHaveBeenCalledTimes(1)

    controller.schedule()
    vi.advanceTimersByTime(999)
    expect(onAttempt).toHaveBeenCalledTimes(1)
    vi.advanceTimersByTime(1)
    expect(onAttempt).toHaveBeenLastCalledWith(1, 1000)
    expect(controller.attempt).toBe(2)
  })

  it('cancel clears the pending attempt without changing progress', () => {
    const onAttempt = vi.fn()
    const controller = new ReconnectControllerImpl(onAttempt, DEFAULT_BACKOFF, () => 0.5)
    controller.schedule()
    controller.cancel()
    vi.advanceTimersByTime(60_000)
    expect(onAttempt).not.toHaveBeenCalled()
    expect(controller.attempt).toBe(0)
  })

  it('reset clears the timer and returns to attempt 0', () => {
    const onAttempt = vi.fn()
    const controller = new ReconnectControllerImpl(onAttempt, DEFAULT_BACKOFF, () => 0.5)
    controller.schedule()
    vi.advanceTimersByTime(500)
    expect(controller.attempt).toBe(1)

    controller.schedule()
    controller.reset()
    vi.advanceTimersByTime(60_000)
    expect(onAttempt).toHaveBeenCalledTimes(1)
    expect(controller.attempt).toBe(0)

    controller.schedule()
    vi.advanceTimersByTime(500)
    expect(onAttempt).toHaveBeenLastCalledWith(0, 500)
  })

  it('retryNow dispatches immediately instead of waiting for the timer', () => {
    const onAttempt = vi.fn()
    const controller = new ReconnectControllerImpl(onAttempt, DEFAULT_BACKOFF, () => 0.5)
    controller.schedule()
    controller.retryNow()
    expect(onAttempt).toHaveBeenCalledTimes(1)
    expect(onAttempt).toHaveBeenLastCalledWith(0, 0)
    expect(controller.attempt).toBe(1)

    vi.advanceTimersByTime(60_000)
    expect(onAttempt).toHaveBeenCalledTimes(1)
  })
})
