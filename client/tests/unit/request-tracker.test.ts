import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ClientError, CLIENT_ERROR_CODES } from '../../src/protocol/errors'
import {
  DEFAULT_REQUEST_TIMEOUT_MS,
  RequestTrackerImpl,
  type PendingRequest,
  type RequestOutcome,
} from '../../src/transport/request-tracker'

function outcome(value: unknown): RequestOutcome {
  return { result: value, streams: {} }
}

describe('RequestTrackerImpl', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
  })
  afterEach(() => {
    vi.clearAllTimers()
    vi.useRealTimers()
  })

  it('allocates connection-unique r- ids and defaults the timeout to 30 s', () => {
    const tracker = new RequestTrackerImpl()
    const first = tracker.track('pty.v1', 'create', undefined, 0)
    const second = tracker.track('fs.v1', 'list', { idempotencyKey: 'idem' }, 123)

    expect(first.requestId).toMatch(/^r-\d+$/)
    expect(second.requestId).toMatch(/^r-\d+$/)
    expect(first.requestId).not.toBe(second.requestId)
    expect(first.capability).toBe('pty.v1')
    expect(first.op).toBe('create')
    expect(first.timeoutMs).toBe(DEFAULT_REQUEST_TIMEOUT_MS)
    expect(first.idempotencyKey).toBeUndefined()
    expect(second.timeoutMs).toBe(123)
    expect(second.idempotencyKey).toBe('idem')
    expect(tracker.size).toBe(2)
    expect(tracker.hasPending(first.requestId)).toBe(true)
  })

  it('resolves concurrent requests out of order and is idempotent', () => {
    const tracker = new RequestTrackerImpl()
    const first = tracker.track('a', 'one', undefined, 1000)
    const second = tracker.track('a', 'two', undefined, 1000)
    const firstResolve = vi.fn()
    const secondResolve = vi.fn()
    const originalFirst = first.resolve.bind(first)
    const originalSecond = second.resolve.bind(second)
    first.resolve = (o) => {
      firstResolve()
      originalFirst(o)
    }
    second.resolve = (o) => {
      secondResolve()
      originalSecond(o)
    }

    expect(tracker.resolve(second.requestId, outcome(2))).toBe(true)
    expect(tracker.resolve(first.requestId, outcome(1))).toBe(true)
    expect(tracker.resolve(first.requestId, outcome(99))).toBe(false)
    expect(tracker.resolve('r-missing', outcome(0))).toBe(false)
    expect(firstResolve).toHaveBeenCalledTimes(1)
    expect(secondResolve).toHaveBeenCalledTimes(1)
    expect(tracker.size).toBe(0)

    // A duplicate settle after resolve is ignored and cannot fire again.
    first.reject(new ClientError('x', 'y'))
    expect(firstResolve).toHaveBeenCalledTimes(1)

    // Timers were cleared: nothing fires later.
    vi.advanceTimersByTime(60_000)
    expect(tracker.size).toBe(0)
  })

  it('times out pending requests with client.timeout and outcome unknown, then clears the timer', () => {
    let now = 5_000
    const tracker = new RequestTrackerImpl(() => now)
    const resolved = vi.fn()
    const rejected = vi.fn()
    const pending = tracker.track('pty.v1', 'list', undefined, 100) as PendingRequest
    const originalResolve = pending.resolve.bind(pending)
    const originalReject = pending.reject.bind(pending)
    pending.resolve = (o) => {
      resolved()
      originalResolve(o)
    }
    pending.reject = (e) => {
      rejected(e)
      originalReject(e)
    }

    vi.advanceTimersByTime(99)
    expect(rejected).not.toHaveBeenCalled()
    now += 99
    vi.advanceTimersByTime(1)

    expect(rejected).toHaveBeenCalledTimes(1)
    const error = rejected.mock.calls[0]![0] as ClientError
    expect(error).toBeInstanceOf(ClientError)
    expect(error.code).toBe(CLIENT_ERROR_CODES.timeout)
    expect(error.retryable).toBe(true)
    expect(error.details).toMatchObject({
      outcome: 'unknown',
      requestId: pending.requestId,
      capability: 'pty.v1',
      op: 'list',
      timeoutMs: 100,
      deadlineAtMs: 5_100,
    })
    expect(tracker.size).toBe(0)

    // A late resolve/reject is ignored; advancing time does not fire again.
    expect(tracker.resolve(pending.requestId, outcome(1))).toBe(false)
    expect(tracker.reject(pending.requestId, error)).toBe(false)
    expect(resolved).not.toHaveBeenCalled()
    vi.advanceTimersByTime(10_000)
    expect(rejected).toHaveBeenCalledTimes(1)
  })

  it('remembers locally timed-out ids so late results can be ignored', () => {
    const tracker = new RequestTrackerImpl()
    const pending = tracker.track('pty.v1', 'list', undefined, 50)
    expect(tracker.consumeTimedOut(pending.requestId)).toBe(false)
    vi.advanceTimersByTime(50)
    expect(tracker.consumeTimedOut(pending.requestId)).toBe(true)
    expect(tracker.consumeTimedOut(pending.requestId)).toBe(false)
  })

  it('clears each timer when a request resolves or rejects early', () => {
    const tracker = new RequestTrackerImpl()
    const settled: Array<string> = []
    const a = tracker.track('a', 'one', undefined, 100)
    a.resolve = ((original) => (o: RequestOutcome) => {
      settled.push('a')
      original(o)
    })(a.resolve.bind(a))
    const b = tracker.track('a', 'two', undefined, 100)
    b.reject = ((original) => (e) => {
      settled.push('b')
      original(e)
    })(b.reject.bind(b))

    a.resolve(outcome('a'))
    b.reject(new ClientError('boom', 'x'))
    vi.advanceTimersByTime(1000)
    expect(settled).toEqual(['a', 'b'])
    expect(tracker.size).toBe(0)
  })

  it('rejectAll returns every rejected pending with the caller error and clears timers', () => {
    const tracker = new RequestTrackerImpl()
    const rejected: string[] = []
    const pendings: PendingRequest[] = []
    for (let i = 0; i < 3; i += 1) {
      const pending = tracker.track('pty.v1', `op-${i}`, undefined, 5000)
      const original = pending.reject.bind(pending)
      pending.reject = (e) => {
        rejected.push(pending.requestId)
        original(e)
      }
      pendings.push(pending)
    }

    const error = new ClientError(CLIENT_ERROR_CODES.connectionLost, 'lost', true, {
      outcome: 'unknown',
    })
    const all = tracker.rejectAll(error)
    expect(all).toEqual(pendings)
    expect(rejected).toEqual(pendings.map((p) => p.requestId))
    expect(tracker.size).toBe(0)
    expect(tracker.rejectAll(error)).toEqual([])

    vi.advanceTimersByTime(100_000)
    expect(rejected).toHaveLength(3)
  })

  it('clear drops pending requests and their timers without settling them', () => {
    const tracker = new RequestTrackerImpl()
    const resolved = vi.fn()
    const rejected = vi.fn()
    const pending = tracker.track('a', 'one', undefined, 50)
    const originalResolve = pending.resolve.bind(pending)
    const originalReject = pending.reject.bind(pending)
    pending.resolve = (o) => {
      resolved()
      originalResolve(o)
    }
    pending.reject = (e) => {
      rejected()
      originalReject(e)
    }

    tracker.clear()
    expect(tracker.size).toBe(0)
    expect(tracker.resolve(pending.requestId, outcome(1))).toBe(false)
    vi.advanceTimersByTime(10_000)
    expect(resolved).not.toHaveBeenCalled()
    expect(rejected).not.toHaveBeenCalled()
  })
})
