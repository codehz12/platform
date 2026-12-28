import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { CLIENT_ERROR_CODES, ClientError } from '../../src/protocol/errors'
import { HeartbeatImpl, type HeartbeatOptions } from '../../src/transport/heartbeat'

function createHeartbeat(overrides: Partial<HeartbeatOptions> = {}) {
  const sendPing = vi.fn()
  const onTimeout = vi.fn()
  const heartbeat = new HeartbeatImpl({
    intervalMs: 1000,
    timeoutMs: 500,
    sendPing,
    onTimeout,
    ...overrides,
  })
  return { heartbeat, sendPing, onTimeout }
}

describe('HeartbeatImpl', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
  })
  afterEach(() => {
    vi.clearAllTimers()
    vi.useRealTimers()
  })

  it('sends a ping only after the idle interval and times out when no pong arrives', () => {
    const { heartbeat, sendPing, onTimeout } = createHeartbeat()
    heartbeat.start()
    vi.advanceTimersByTime(999)
    expect(sendPing).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(sendPing).toHaveBeenCalledTimes(1)
    expect(onTimeout).not.toHaveBeenCalled()

    vi.advanceTimersByTime(499)
    expect(onTimeout).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(onTimeout).toHaveBeenCalledTimes(1)
    const error = onTimeout.mock.calls[0]![0] as ClientError
    expect(error.code).toBe(CLIENT_ERROR_CODES.timeout)
    expect(error.details).toMatchObject({ reason: 'heartbeat_timeout', outcome: 'unknown' })

    // The timeout fires at most once; no timers are left behind.
    vi.advanceTimersByTime(10_000)
    expect(onTimeout).toHaveBeenCalledTimes(1)
    expect(sendPing).toHaveBeenCalledTimes(1)
  })

  it('resets on pong and schedules the next ping after another idle interval', () => {
    const { heartbeat, sendPing, onTimeout } = createHeartbeat()
    heartbeat.start()
    vi.advanceTimersByTime(1000)
    expect(sendPing).toHaveBeenCalledTimes(1)

    heartbeat.notePong()
    vi.advanceTimersByTime(500)
    expect(onTimeout).not.toHaveBeenCalled()
    expect(sendPing).toHaveBeenCalledTimes(1)
    vi.advanceTimersByTime(499)
    expect(sendPing).toHaveBeenCalledTimes(1)
    vi.advanceTimersByTime(1)
    expect(sendPing).toHaveBeenCalledTimes(2)
  })

  it('resets the idle timer on activity', () => {
    const { heartbeat, sendPing } = createHeartbeat()
    heartbeat.start()
    vi.advanceTimersByTime(600)
    heartbeat.noteActivity()
    vi.advanceTimersByTime(999)
    expect(sendPing).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(sendPing).toHaveBeenCalledTimes(1)
  })

  it('stop clears every timer (before and after a ping)', () => {
    const { heartbeat, sendPing, onTimeout } = createHeartbeat()
    heartbeat.start()
    vi.advanceTimersByTime(500)
    heartbeat.stop()
    vi.advanceTimersByTime(1000)
    expect(sendPing).not.toHaveBeenCalled()

    heartbeat.start()
    vi.advanceTimersByTime(1000)
    expect(sendPing).toHaveBeenCalledTimes(1)
    heartbeat.stop()
    vi.advanceTimersByTime(10_000)
    expect(onTimeout).not.toHaveBeenCalled()
  })

  it('start replaces the previous schedule instead of running two timers', () => {
    const { heartbeat, sendPing } = createHeartbeat()
    heartbeat.start()
    vi.advanceTimersByTime(500)
    heartbeat.start()
    vi.advanceTimersByTime(999)
    expect(sendPing).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(sendPing).toHaveBeenCalledTimes(1)
  })

  it('reports a failing ping as a timeout and stops', () => {
    const failure = new Error('socket closed')
    const { heartbeat, onTimeout } = createHeartbeat({
      sendPing: () => {
        throw failure
      },
    })
    heartbeat.start()
    vi.advanceTimersByTime(1000)
    expect(onTimeout).toHaveBeenCalledTimes(1)
    const error = onTimeout.mock.calls[0]![0] as ClientError
    expect(error.code).toBe(CLIENT_ERROR_CODES.connectionLost)
    vi.advanceTimersByTime(10_000)
    expect(onTimeout).toHaveBeenCalledTimes(1)
  })
})
