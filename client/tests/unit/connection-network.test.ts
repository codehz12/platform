import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { AuthClient, AuthState } from '../../src/auth/auth-client'
import { CLIENT_ERROR_CODES } from '../../src/protocol/errors'
import { decodeFrame, encodeFrame } from '../../src/protocol/frame-codec'
import { DEFAULT_LIMITS } from '../../src/protocol/limits'
import type { Header, Limits, ProtoError } from '../../src/protocol/types'
import {
  ConnectionImpl,
  type ConnectionOptions,
  type ConnectionState,
} from '../../src/transport/connection'
import type { Transport } from '../../src/transport/ws-transport'

class FakeAuth implements AuthClient {
  deviceId: string | undefined = 'dev-1'
  token = 'token-1'
  ensureToken = vi.fn(
    async (): Promise<{ token: string; expiresAtMs: number }> => ({
      token: this.token,
      expiresAtMs: 0,
    }),
  )
  invalidateToken = vi.fn((): void => undefined)
  readDeviceId = vi.fn((): string | undefined => this.deviceId)
  pair = vi.fn(async (_code: string, _deviceName: string): Promise<void> => undefined)
  state = vi.fn((): AuthState => 'ready')
}

class FakeTransport implements Transport {
  readonly sent: Uint8Array[] = []
  readonly closeCalls: Array<{ code: number; reason: string }> = []
  private readonly openListeners = new Set<() => void>()
  private readonly messageListeners = new Set<(data: Uint8Array | string) => void>()
  private readonly closeListeners = new Set<(code: number, reason: string) => void>()
  private readonly errorListeners = new Set<(error: unknown) => void>()

  send = vi.fn((data: Uint8Array): void => {
    this.sent.push(data)
  })

  close = vi.fn((code = 1000, reason = ''): void => {
    this.closeCalls.push({ code, reason })
  })

  onOpen(fn: () => void): () => void {
    this.openListeners.add(fn)
    return () => {
      this.openListeners.delete(fn)
    }
  }

  onMessage(fn: (data: Uint8Array | string) => void): () => void {
    this.messageListeners.add(fn)
    return () => {
      this.messageListeners.delete(fn)
    }
  }

  onClose(fn: (code: number, reason: string) => void): () => void {
    this.closeListeners.add(fn)
    return () => {
      this.closeListeners.delete(fn)
    }
  }

  onError(fn: (error: unknown) => void): () => void {
    this.errorListeners.add(fn)
    return () => {
      this.errorListeners.delete(fn)
    }
  }

  emitOpen(): void {
    for (const fn of [...this.openListeners]) fn()
  }

  emitMessage(data: Uint8Array | string): void {
    for (const fn of [...this.messageListeners]) fn(data)
  }

  emitHeader(header: Header, payload?: Uint8Array): void {
    this.emitMessage(encodeFrame(header, payload, DEFAULT_LIMITS))
  }

  emitClose(code: number, reason = ''): void {
    for (const fn of [...this.closeListeners]) fn(code, reason)
  }
}

interface Harness {
  connection: ConnectionImpl
  transports: FakeTransport[]
  statuses: Array<{ state: ConnectionState; error?: ProtoError }>
}

const connections: ConnectionImpl[] = []

function createHarness(overrides: Partial<ConnectionOptions> = {}): Harness {
  const transports: FakeTransport[] = []
  const statuses: Array<{ state: ConnectionState; error?: ProtoError }> = []
  const connection = new ConnectionImpl({
    url: 'wss://example.test/ws',
    auth: new FakeAuth(),
    autoConnect: false,
    random: () => 0.5,
    transport: () => {
      const transport = new FakeTransport()
      transports.push(transport)
      return transport
    },
    ...overrides,
  })
  connections.push(connection)
  connection.onStatusChange((state, error) => {
    statuses.push(error === undefined ? { state } : { state, error })
  })
  return { connection, transports, statuses }
}

async function flush(): Promise<void> {
  for (let i = 0; i < 10; i += 1) await Promise.resolve()
}

async function advance(ms: number): Promise<void> {
  await vi.advanceTimersByTimeAsync(ms)
}

function welcomeHeader(overrides: { sessionId?: string; limits?: Limits } = {}): Header {
  return {
    v: 1,
    kind: 'welcome',
    sessionId: overrides.sessionId ?? 's-1',
    capabilities: ['pty.v1', 'fs.v1'],
    limits: overrides.limits ?? DEFAULT_LIMITS,
  }
}

async function establishReady(
  h: Harness,
  overrides: { sessionId?: string; limits?: Limits } = {},
): Promise<FakeTransport> {
  h.connection.connect()
  const transport = h.transports[0]
  if (transport === undefined) throw new Error('connection did not create a transport')
  transport.emitOpen()
  await flush()
  transport.emitHeader(welcomeHeader(overrides))
  await flush()
  expect(h.connection.status).toBe('ready')
  return transport
}

function framesOfKind(
  transport: FakeTransport,
  kind: Header['kind'],
): Array<{ header: Header; payload: Uint8Array }> {
  return transport.sent
    .map((raw) => decodeFrame(raw, DEFAULT_LIMITS))
    .filter((frame) => frame.header.kind === kind)
}

function pong(transport: FakeTransport, requestId: string, sessionId = 's-1'): void {
  transport.emitHeader({ v: 1, kind: 'pong', sessionId, requestId })
}

describe('ConnectionImpl network metrics and active ping', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
    vi.setSystemTime(1_700_000_000_000)
  })

  afterEach(() => {
    for (const connection of connections.splice(0)) connection.close()
    vi.clearAllTimers()
    vi.useRealTimers()
  })

  it('counts actual binary frame bytes/frames at the send and receive boundaries', async () => {
    const h = createHarness()
    const baseline = h.connection.networkStats()
    expect(baseline).toMatchObject({
      status: 'disconnected',
      reconnectCount: 0,
      bytesIn: 0,
      bytesOut: 0,
      framesIn: 0,
      framesOut: 0,
      pingSamplesMs: [],
      pingLost: 0,
    })
    expect(baseline.connectedAt).toBeUndefined()
    expect(baseline.durationMs).toBeUndefined()

    const transport = await establishReady(h)
    const connectedAt = Date.now()
    const welcomeBytes = encodeFrame(welcomeHeader(), undefined, DEFAULT_LIMITS).byteLength
    let stats = h.connection.networkStats()
    expect(stats.status).toBe('ready')
    expect(stats.sessionId).toBe('s-1')
    expect(stats.connectedAt).toBe(connectedAt)
    expect(stats.durationMs).toBe(0)
    expect(stats.framesIn).toBe(1)
    expect(stats.bytesIn).toBe(welcomeBytes)
    expect(stats.framesOut).toBe(transport.sent.length)
    expect(stats.bytesOut).toBe(
      transport.sent.reduce((total, frame) => total + frame.byteLength, 0),
    )

    await advance(250)
    stats = h.connection.networkStats()
    expect(stats.durationMs).toBe(250)

    // Inbound binary frames are counted even when they are protocol pings;
    // the pong sent in response is counted at the outbound boundary too.
    const pingFrame = encodeFrame(
      { v: 1, kind: 'ping', sessionId: 's-1', requestId: 'srv-1' },
      undefined,
      DEFAULT_LIMITS,
    )
    const outBefore = stats.bytesOut
    const outFramesBefore = stats.framesOut
    transport.emitMessage(pingFrame)
    await flush()
    stats = h.connection.networkStats()
    expect(stats.framesIn).toBe(2)
    expect(stats.bytesIn).toBe(welcomeBytes + pingFrame.byteLength)
    expect(stats.framesOut).toBe(outFramesBefore + 1)
    expect(stats.bytesOut).toBeGreaterThan(outBefore)
    const pongs = framesOfKind(transport, 'pong')
    expect(pongs).toHaveLength(1)
    expect(pongs[0]!.header.requestId).toBe('srv-1')

    // Text frames are not protocol binary frames and are not counted.
    transport.emitMessage('not-a-frame')
    await flush()
    stats = h.connection.networkStats()
    expect(stats.status).toBe('reconnecting')
    expect(stats.framesIn).toBe(2)
  })

  it('measures sequential pong RTTs and reports min/max/avg/jitter', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.pingServer(2)
    let pings = framesOfKind(transport, 'ping')
    expect(pings).toHaveLength(1)
    expect(pings[0]!.header.requestId).toMatch(/^ap-/)
    expect(pings[0]!.header.sessionId).toBe('s-1')
    expect(pings[0]!.payload).toEqual(new Uint8Array(0))

    await advance(10)
    pong(transport, pings[0]!.header.requestId!)
    await flush()
    pings = framesOfKind(transport, 'ping')
    expect(pings).toHaveLength(2)
    expect(pings[1]!.header.requestId).not.toBe(pings[0]!.header.requestId)

    await advance(20)
    pong(transport, pings[1]!.header.requestId!)
    const summary = await pending
    expect(summary).toEqual({
      count: 2,
      lost: 0,
      samplesMs: [10, 20],
      min: 10,
      max: 20,
      avg: 15,
      jitterMs: 10,
    })
    const stats = h.connection.networkStats()
    expect(stats.pingSamplesMs).toEqual([10, 20])
    expect(stats.pingLost).toBe(0)
    expect(h.connection.status).toBe('ready')
  })

  it('counts timeouts as lost without dropping the link', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.pingServer(2, 100)
    expect(framesOfKind(transport, 'ping')).toHaveLength(1)
    await advance(100)
    await flush()
    expect(framesOfKind(transport, 'ping')).toHaveLength(2)
    await advance(100)
    const summary = await pending
    expect(summary).toEqual({ count: 2, lost: 2, samplesMs: [] })
    expect(summary).not.toHaveProperty('min')
    expect(summary).not.toHaveProperty('avg')
    expect(h.connection.status).toBe('ready')
    expect(h.connection.networkStats().pingLost).toBe(2)
    expect(h.connection.networkStats().pingSamplesMs).toEqual([])
  })

  it('rejects an invalid count/timeout and a ping before the link is ready', async () => {
    const h = createHarness()
    await expect(h.connection.pingServer()).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.notConnected,
    })
    await establishReady(h)
    await expect(h.connection.pingServer(0)).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
    await expect(h.connection.pingServer(11)).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
    await expect(h.connection.pingServer(1, 0)).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
  })

  it('keeps an active pong from satisfying a pending heartbeat ping', async () => {
    const h = createHarness()
    const limits: Limits = {
      ...DEFAULT_LIMITS,
      heartbeatIntervalMs: 1000,
      heartbeatTimeoutMs: 500,
    }
    const transport = await establishReady(h, { limits })
    await advance(1000)
    const heartbeat = framesOfKind(transport, 'ping')
    expect(heartbeat).toHaveLength(1)
    expect(heartbeat[0]!.header.requestId).toMatch(/^hb-/)

    const pending = h.connection.pingServer(1, 1000)
    const activePing = framesOfKind(transport, 'ping').at(-1)!
    expect(activePing.header.requestId).toMatch(/^ap-/)

    await advance(50)
    pong(transport, activePing.header.requestId!)
    await expect(pending).resolves.toMatchObject({
      count: 1,
      lost: 0,
      samplesMs: [50],
    })
    expect(h.connection.status).toBe('ready')
    await advance(449)
    expect(h.connection.status).toBe('ready')
    await advance(1)
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: CLIENT_ERROR_CODES.timeout,
    })
  })

  it('keeps a heartbeat pong from settling an active ping and an active timeout from dropping the link', async () => {
    const h = createHarness()
    const limits: Limits = {
      ...DEFAULT_LIMITS,
      heartbeatIntervalMs: 1000,
      heartbeatTimeoutMs: 500,
    }
    const transport = await establishReady(h, { limits })
    await advance(1000)
    const heartbeat = framesOfKind(transport, 'ping')[0]!
    expect(heartbeat.header.requestId).toMatch(/^hb-/)

    const pending = h.connection.pingServer(1, 300)
    await advance(50)
    pong(transport, heartbeat.header.requestId!)
    await flush()
    let settled = false
    void pending.then(() => {
      settled = true
    })
    await flush()
    expect(settled).toBe(false)
    expect(h.connection.status).toBe('ready')

    // Active ping times out at t=1300; the link stays ready and the heartbeat
    // schedules its next ping normally (t=2050) after the matching pong.
    await advance(250)
    const summary = await pending
    expect(summary).toEqual({ count: 1, lost: 1, samplesMs: [] })
    expect(h.connection.status).toBe('ready')
    await advance(749)
    expect(h.connection.status).toBe('ready')
    expect(framesOfKind(transport, 'ping')).toHaveLength(2)
    await advance(1)
    expect(framesOfKind(transport, 'ping')).toHaveLength(3)
  })

  it('counts a disconnect during ping as lost for the current and remaining probes', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.pingServer(3, 1000)
    expect(framesOfKind(transport, 'ping')).toHaveLength(1)
    transport.emitClose(1006)
    const summary = await pending
    expect(summary).toEqual({ count: 3, lost: 3, samplesMs: [] })
    expect(h.connection.status).toBe('reconnecting')
    expect(h.connection.networkStats().pingLost).toBe(3)
    expect(framesOfKind(transport, 'ping')).toHaveLength(1)
  })

  it('stores a bounded, redacted lastError code/message without details', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    transport.emitClose(1006, 'token=supersecret')
    const stats = h.connection.networkStats()
    expect(stats.lastError?.code).not.toContain('supersecret')
    expect(stats.lastError?.message).not.toContain('supersecret')
    expect(stats.lastError?.message).toContain('[redacted]')
    expect(stats.lastError?.message.length).toBeLessThanOrEqual(300)
  })

  it('increments reconnectCount, preserves lifetime counters, and resets connectedAt on reconnect', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    await advance(10)
    const firstPing = h.connection.pingServer(1, 1000)
    const pingFrame = framesOfKind(transport, 'ping')[0]!
    await advance(10)
    pong(transport, pingFrame.header.requestId!)
    await firstPing
    const before = h.connection.networkStats()
    expect(before.pingSamplesMs).toEqual([10])
    expect(before.connectedAt).toBeTypeOf('number')

    await advance(500)
    transport.emitClose(1006)
    let stats = h.connection.networkStats()
    expect(stats.status).toBe('reconnecting')
    expect(stats.connectedAt).toBeUndefined()
    expect(stats.durationMs).toBeUndefined()
    expect(stats.reconnectCount).toBe(0)
    expect(stats.lastError?.code).toBe(CLIENT_ERROR_CODES.connectionLost)
    expect(stats.bytesIn).toBe(before.bytesIn)
    expect(stats.framesOut).toBe(before.framesOut)
    expect(stats.pingSamplesMs).toEqual([10])

    await advance(500)
    const second = h.transports[1]
    expect(second).toBeDefined()
    second!.emitOpen()
    await flush()
    second!.emitHeader(welcomeHeader({ sessionId: 's-2' }))
    await flush()
    expect(h.connection.status).toBe('ready')

    stats = h.connection.networkStats()
    expect(stats.reconnectCount).toBe(1)
    expect(stats.sessionId).toBe('s-2')
    expect(stats.connectedAt).toBeGreaterThan(before.connectedAt!)
    expect(stats.durationMs).toBe(0)
    expect(stats.lastError?.code).toBe(CLIENT_ERROR_CODES.connectionLost)
    expect(stats.bytesIn).toBeGreaterThan(before.bytesIn)
    expect(stats.framesIn).toBeGreaterThan(before.framesIn)
    expect(stats.bytesOut).toBeGreaterThan(before.bytesOut)
    expect(stats.framesOut).toBeGreaterThan(before.framesOut)
    expect(stats.pingSamplesMs).toEqual([10])
    expect(stats.pingLost).toBe(0)
  })
})
