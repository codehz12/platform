import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { AuthClient, AuthState } from '../../src/auth/auth-client'
import { CLIENT_ERROR_CODES, ClientError } from '../../src/protocol/errors'
import { decodeFrame, encodeFrame } from '../../src/protocol/frame-codec'
import { DEFAULT_LIMITS } from '../../src/protocol/limits'
import type { Header, Limits, ProtoError } from '../../src/protocol/types'
import {
  ConnectionImpl,
  type ConnectionOptions,
  type ConnectionState,
} from '../../src/transport/connection'
import type { EndInfo, IncomingFrame, StreamHandle } from '../../src/transport/stream'
import type { Transport } from '../../src/transport/ws-transport'

// ---------------------------------------------------------------------------
// Fakes and helpers
// ---------------------------------------------------------------------------

class FakeAuth implements AuthClient {
  deviceId: string | undefined = 'dev-1'
  token = 'token-1'
  ensureToken = vi.fn(
    async (): Promise<{ token: string; expiresAtMs: number }> => ({
      token: this.token,
      expiresAtMs: 0,
    }),
  )
  invalidateToken = vi.fn((): void => {
    this.token = 'token-refreshed'
  })
  readDeviceId = vi.fn((): string | undefined => this.deviceId)
  pair = vi.fn(async (_code: string, _deviceName: string): Promise<void> => undefined)
  state = vi.fn((): AuthState => 'ready')
}

class FakeTransport implements Transport {
  readonly sent: Uint8Array[] = []
  readonly closeCalls: Array<{ code: number; reason: string }> = []
  throwOnSend: Error | undefined
  private readonly openListeners = new Set<() => void>()
  private readonly messageListeners = new Set<(data: Uint8Array | string) => void>()
  private readonly closeListeners = new Set<(code: number, reason: string) => void>()
  private readonly errorListeners = new Set<(error: unknown) => void>()

  send = vi.fn((data: Uint8Array): void => {
    if (this.throwOnSend !== undefined) throw this.throwOnSend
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

  emitError(error: unknown): void {
    for (const fn of [...this.errorListeners]) fn(error)
  }
}

interface Harness {
  connection: ConnectionImpl
  transports: FakeTransport[]
  auth: FakeAuth
  statuses: Array<{ state: ConnectionState; error?: ProtoError }>
}

const connections: ConnectionImpl[] = []

function createHarness(overrides: Partial<ConnectionOptions> = {}): Harness {
  const transports: FakeTransport[] = []
  const auth = new FakeAuth()
  const statuses: Array<{ state: ConnectionState; error?: ProtoError }> = []
  const connection = new ConnectionImpl({
    url: 'wss://example.test/ws',
    auth,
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
  return { connection, transports, auth, statuses }
}

async function flush(): Promise<void> {
  for (let i = 0; i < 10; i += 1) await Promise.resolve()
}

async function advance(ms: number): Promise<void> {
  await vi.advanceTimersByTimeAsync(ms)
}

interface WelcomeOverrides {
  sessionId?: string
  capabilities?: string[]
  limits?: Limits
}

function welcomeHeader(overrides: WelcomeOverrides = {}): Header {
  return {
    v: 1,
    kind: 'welcome',
    sessionId: overrides.sessionId ?? 's-1',
    capabilities: overrides.capabilities ?? ['pty.v1', 'fs.v1'],
    limits: overrides.limits ?? DEFAULT_LIMITS,
  }
}

async function connectAndOpen(h: Harness): Promise<FakeTransport> {
  h.connection.connect()
  const transport = h.transports[0]
  if (transport === undefined) throw new Error('connection did not create a transport')
  transport.emitOpen()
  await flush()
  return transport
}

async function establishReady(h: Harness, overrides: WelcomeOverrides = {}): Promise<FakeTransport> {
  const transport = await connectAndOpen(h)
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

function framesOnStream(
  transport: FakeTransport,
  streamId: string,
): Array<{ header: Header; payload: Uint8Array }> {
  return framesOfKind(transport, 'frame').filter(
    (frame) => frame.header.streamId === streamId,
  )
}

function acksOnStream(transport: FakeTransport, streamId: string): Header[] {
  return framesOfKind(transport, 'ack')
    .map((frame) => frame.header)
    .filter((header) => header.streamId === streamId)
}

function requestHeaders(transport: FakeTransport): Header[] {
  return framesOfKind(transport, 'request').map((frame) => frame.header)
}

const OUTPUT_STREAM = {
  streamId: 'st-out',
  direction: 'server->client',
  content: 'pty.output',
  ack: 'cumulative',
} as const
const INPUT_STREAM = {
  streamId: 'st-in',
  direction: 'client->server',
  content: 'pty.input',
  ack: 'cumulative',
} as const

function streamResultHeader(
  requestId: string,
  streams: Record<string, unknown>,
  sessionId = 's-1',
): Header {
  return {
    v: 1,
    kind: 'result',
    sessionId,
    requestId,
    ok: true,
    result: { streams },
  }
}

async function createStream(
  h: Harness,
  transport: FakeTransport,
  descriptor: Record<string, unknown>,
  key: string,
): Promise<{ requestId: string; handle: ReturnType<typeof getStream> }> {
  const pending = h.connection.request('pty.v1', 'attach', { params: { cols: 80, rows: 24 } })
  const request = requestHeaders(transport).at(-1)
  if (request?.requestId === undefined) throw new Error('request was not sent')
  const requestId = request.requestId
  const settled = pending.then(
    (outcome) => outcome,
    (error: unknown) => {
      throw error
    },
  )
  transport.emitHeader(streamResultHeader(requestId, { [key]: descriptor }))
  const outcome = await settled
  return { requestId, handle: getStream(outcome.streams[key]) }
}

function getStream(value: unknown): StreamHandle {
  return value as StreamHandle
}

function collectErrors(): { errors: ProtoError[] } {
  return { errors: [] }
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

describe('ConnectionImpl', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
  })

  afterEach(() => {
    for (const connection of connections.splice(0)) connection.close()
    vi.clearAllTimers()
    vi.useRealTimers()
  })

  it('auto-connects asynchronously by default without blocking construction', async () => {
    const transports: FakeTransport[] = []
    const connection = new ConnectionImpl({
      url: 'wss://example.test/ws',
      auth: new FakeAuth(),
      transport: () => {
        const transport = new FakeTransport()
        transports.push(transport)
        return transport
      },
      random: () => 0.5,
    })
    connections.push(connection)

    expect(connection.status).toBe('disconnected')
    expect(transports).toHaveLength(0)
    await flush()
    expect(transports).toHaveLength(1)
    expect(connection.status).toBe('connecting')
  })

  it('does not open a transport until connect() when autoConnect is false', async () => {
    const h = createHarness()
    await flush()
    expect(h.transports).toHaveLength(0)
    expect(h.connection.status).toBe('disconnected')
    await expect(h.connection.request('pty.v1', 'list')).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.notConnected,
    })
  })

  it('blocks when authentication fails before pairing and retries after connect()', async () => {
    const h = createHarness()
    h.auth.ensureToken.mockRejectedValueOnce(
      new ClientError('client.not_paired', 'device is not paired'),
    )
    h.connection.connect()
    const first = h.transports[0]!
    first.emitOpen()
    await flush()
    expect(h.connection.status).toBe('blocked')
    expect(h.statuses.at(-1)?.error).toMatchObject({ code: 'client.not_paired' })
    expect(framesOfKind(first, 'hello')).toHaveLength(0)

    // The app pairs the device and explicitly retries: blocked -> connecting.
    h.connection.connect()
    expect(h.connection.status).toBe('connecting')
    expect(h.transports).toHaveLength(2)
    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    expect(framesOfKind(second, 'hello')).toHaveLength(1)
    second.emitHeader(welcomeHeader())
    await flush()
    expect(h.connection.status).toBe('ready')
  })

  it('performs hello/welcome and reports connecting -> authenticating -> ready', async () => {
    const h = createHarness()
    expect(h.connection.status).toBe('disconnected')

    h.connection.connect()
    expect(h.connection.status).toBe('connecting')
    expect(await h.connection.request('pty.v1', 'list').catch((e: unknown) => e)).toMatchObject({
      code: CLIENT_ERROR_CODES.notConnected,
    })

    const transport = h.transports[0]!
    transport.emitOpen()
    expect(h.connection.status).toBe('authenticating')
    await flush()

    const hello = framesOfKind(transport, 'hello')[0]!
    expect(hello.header).toMatchObject({
      v: 1,
      kind: 'hello',
      auth: { deviceId: 'dev-1', token: 'token-1' },
      capabilities: ['pty.v1', 'fs.v1', 'hostterm.v1'],
      client: { name: 'platform-web', version: '0.1.1' },
    })
    expect(hello.payload).toHaveLength(0)
    expect(h.auth.ensureToken).toHaveBeenCalledTimes(1)

    await expect(h.connection.request('pty.v1', 'list')).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.notConnected,
    })

    transport.emitHeader(welcomeHeader())
    expect(h.connection.status).toBe('ready')
    expect(h.connection.sessionId).toBe('s-1')
    expect(h.connection.limits).toEqual(DEFAULT_LIMITS)
    expect(h.statuses.map((entry) => entry.state)).toEqual([
      'connecting',
      'authenticating',
      'ready',
    ])
    expect(h.statuses.every((entry) => entry.error === undefined)).toBe(true)

    let extraCalls = 0
    const unsubscribe = h.connection.onStatusChange(() => {
      extraCalls += 1
    })
    unsubscribe()
    h.connection.close()
    expect(extraCalls).toBe(0)
  })

  it('correlates out-of-order results and carries the request envelope fields', async () => {
    const h = createHarness()
    const transport = await establishReady(h)

    const first = h.connection.request('pty.v1', 'create', {
      instanceId: 'i-1',
      viewId: 'v-1',
      target: 't-1',
      workspaceId: 'ws-1',
      params: { cwd: 'src' },
      idempotencyKey: 'idem-1',
    })
    const second = h.connection.request('fs.v1', 'list', {
      payload: new Uint8Array([0, 255, 1]),
      idempotencyKey: 'idem-2',
    })

    const requests = framesOfKind(transport, 'request')
    expect(requests).toHaveLength(2)
    const firstHeader = requests[0]!.header
    const secondHeader = requests[1]!.header
    expect(firstHeader.requestId).toMatch(/^r-\d+$/)
    expect(secondHeader.requestId).toMatch(/^r-\d+$/)
    expect(firstHeader.requestId).not.toBe(secondHeader.requestId)
    expect(firstHeader).toMatchObject({
      v: 1,
      kind: 'request',
      sessionId: 's-1',
      capability: 'pty.v1',
      op: 'create',
      instanceId: 'i-1',
      viewId: 'v-1',
      target: 't-1',
      workspaceId: 'ws-1',
      idempotencyKey: 'idem-1',
      params: { cwd: 'src' },
    })
    expect(firstHeader).not.toHaveProperty('plugin')
    expect(requests[1]!.payload).toEqual(new Uint8Array([0, 255, 1]))

    // Resolve the second request first; both promises still match by id.
    transport.emitHeader(
      {
        v: 1,
        kind: 'result',
        sessionId: 's-1',
        requestId: secondHeader.requestId,
        ok: true,
        result: { path: 'src' },
      },
      new Uint8Array([9, 8]),
    )
    transport.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId: firstHeader.requestId,
      ok: true,
      result: { instanceId: 'pty-1' },
    })

    const secondOutcome = await second
    expect(secondOutcome.result).toEqual({ path: 'src' })
    expect(secondOutcome.payload).toEqual(new Uint8Array([9, 8]))
    expect(secondOutcome.streams).toEqual({})
    const firstOutcome = await first
    expect(firstOutcome.result).toEqual({ instanceId: 'pty-1' })
    expect(firstOutcome.payload).toBeUndefined()
    expect(firstOutcome.streams).toEqual({})
    expect(h.connection.status).toBe('ready')
  })

  it('rejects with the server error object when ok is false and keeps the link ready', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.request('fs.v1', 'stat', { instanceId: 'fs-1' })
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )
    const requestId = requestHeaders(transport).at(-1)!.requestId!
    transport.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId,
      ok: false,
      error: {
        code: 'fs.not_found',
        message: 'missing',
        retryable: false,
        details: { path: 'x' },
      },
    })
    const error = await settled
    expect(error).toMatchObject({
      code: 'fs.not_found',
      message: 'missing',
      retryable: false,
      details: { path: 'x' },
    })
    expect(h.connection.status).toBe('ready')
    expect(h.statuses.at(-1)?.state).toBe('ready')
  })

  it('times out a request with client.timeout and outcome unknown without dropping the link', async () => {
    const h = createHarness()
    await establishReady(h)
    const pending = h.connection.request('pty.v1', 'list', { timeoutMs: 100 })
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )
    await advance(100)
    const error = await settled
    expect(error).toMatchObject({
      code: CLIENT_ERROR_CODES.timeout,
      retryable: true,
      details: { outcome: 'unknown' },
    })
    expect(h.connection.status).toBe('ready')
  })

  it('ignores a late result for a request that already timed out locally', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.request('pty.v1', 'list', { timeoutMs: 100 })
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )
    const requestId = requestHeaders(transport).at(-1)!.requestId!
    await advance(100)
    await settled
    expect(h.connection.status).toBe('ready')

    transport.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId,
      ok: true,
      result: {},
    })
    expect(h.connection.status).toBe('ready')
    expect(h.statuses.at(-1)?.error).toBeUndefined()
  })

  it('treats an unknown result id as a protocol error and fails pending requests with connection_lost', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.request('pty.v1', 'list')
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )
    transport.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId: 'r-unknown',
      ok: true,
      result: {},
    })
    const error = await settled
    expect(error).toMatchObject({
      code: CLIENT_ERROR_CODES.connectionLost,
      details: { outcome: 'unknown' },
    })
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
    expect(transport.closeCalls.at(-1)).toEqual({ code: 4400, reason: 'protocol.bad_frame' })
  })

  it('treats a duplicate result as a protocol error', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.request('pty.v1', 'list')
    const requestId = requestHeaders(transport).at(-1)!.requestId!
    const result: Header = {
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId,
      ok: true,
      result: {},
    }
    transport.emitHeader(result)
    await expect(pending).resolves.toBeDefined()
    expect(h.connection.status).toBe('ready')

    transport.emitHeader(result)
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
  })

  it('treats text frames as protocol errors', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    transport.emitMessage('not a binary frame')
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
  })

  it('rejects the pending request and reconnects when result.streams is malformed', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.request('pty.v1', 'attach')
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )
    const requestId = requestHeaders(transport).at(-1)!.requestId!
    transport.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId,
      ok: true,
      result: {
        streams: {
          output: { streamId: 'st-1', direction: 'sideways', content: 'x', ack: 'cumulative' },
        },
      },
    })
    const error = await settled
    expect(error).toMatchObject({ code: CLIENT_ERROR_CODES.protocolError })
    expect(h.connection.status).toBe('reconnecting')
  })

  it('fails every pending request with connection_lost on disconnect and never replays requests', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const pending = h.connection.request('pty.v1', 'create', { params: { cwd: 'src' } })
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )

    transport.emitClose(1006)
    const error = await settled
    expect(error).toMatchObject({
      code: CLIENT_ERROR_CODES.connectionLost,
      details: { outcome: 'unknown' },
    })
    expect(h.connection.status).toBe('reconnecting')

    await advance(500)
    expect(h.transports).toHaveLength(2)
    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    expect(framesOfKind(second, 'hello')).toHaveLength(1)
    expect(framesOfKind(second, 'request')).toHaveLength(0)
    expect(h.auth.ensureToken).toHaveBeenCalledTimes(2)

    second.emitHeader(welcomeHeader())
    await flush()
    expect(h.connection.status).toBe('ready')
    expect(framesOfKind(second, 'request')).toHaveLength(0)
  })

  it('refreshes the token once on 4408, retries immediately, and blocks if 4408 repeats', async () => {
    const h = createHarness()
    h.connection.connect()
    const first = h.transports[0]!
    first.emitOpen()
    await flush()
    expect(h.connection.status).toBe('authenticating')
    expect(framesOfKind(first, 'hello')).toHaveLength(1)

    first.emitClose(4408, 'auth.expired')
    expect(h.auth.invalidateToken).toHaveBeenCalledTimes(1)
    expect(h.connection.status).toBe('reconnecting')
    expect(h.transports).toHaveLength(2)

    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    expect(h.auth.ensureToken).toHaveBeenCalledTimes(2)
    expect(framesOfKind(second, 'hello')[0]!.header.auth).toEqual({
      deviceId: 'dev-1',
      token: 'token-refreshed',
    })

    second.emitClose(4408, 'auth.expired')
    expect(h.connection.status).toBe('blocked')
    expect(h.statuses.at(-1)?.error).toMatchObject({ code: 'auth.expired' })
    expect(h.auth.invalidateToken).toHaveBeenCalledTimes(1)
    await advance(60_000)
    expect(h.transports).toHaveLength(2)
  })

  it('recovers after a single token refresh on 4408', async () => {
    const h = createHarness()
    const first = await establishReady(h)
    first.emitClose(4408, 'auth.expired')
    expect(h.auth.invalidateToken).toHaveBeenCalledTimes(1)
    expect(h.transports).toHaveLength(2)
    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    expect(framesOfKind(second, 'hello')[0]!.header.auth).toEqual({
      deviceId: 'dev-1',
      token: 'token-refreshed',
    })
    second.emitHeader(welcomeHeader())
    await flush()
    expect(h.connection.status).toBe('ready')
    expect(h.auth.ensureToken).toHaveBeenCalledTimes(2)
  })

  it('backs off instead of retrying immediately on 4429', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    transport.emitClose(4429, 'auth.rate_limited')
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({ code: 'auth.rate_limited' })
    expect(h.transports).toHaveLength(1)

    await advance(499)
    expect(h.transports).toHaveLength(1)
    await advance(1)
    expect(h.transports).toHaveLength(2)
  })

  it.each([
    [4400, 'protocol.bad_frame'],
    [4401, 'auth.failed'],
    [4403, 'auth.revoked'],
    [4426, 'protocol.version_mismatch'],
    [1008, 'permission.denied'],
    [1009, 'protocol.bad_frame'],
  ])('stops retrying and blocks on close %i (%s)', async (code, reason) => {
    const h = createHarness()
    h.connection.connect()
    const transport = h.transports[0]!
    transport.emitOpen()
    await flush()
    transport.emitClose(code, reason)

    expect(h.connection.status).toBe('blocked')
    expect(h.statuses.at(-1)?.error).toMatchObject({ code: reason })
    expect(h.auth.invalidateToken).not.toHaveBeenCalled()
    await advance(60_000)
    expect(h.transports).toHaveLength(1)
  })

  it('falls back to the canonical error code when a close reason is empty', async () => {
    const h = createHarness()
    h.connection.connect()
    const transport = h.transports[0]!
    transport.emitOpen()
    await flush()
    transport.emitClose(4401, '')
    expect(h.connection.status).toBe('blocked')
    expect(h.statuses.at(-1)?.error).toMatchObject({ code: 'auth.failed' })
  })

  it.each([1000, 1001])('reconnects without an error on normal close %i', async (code) => {
    const h = createHarness()
    const transport = await establishReady(h)
    transport.emitClose(code, '')
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toBeUndefined()
    await advance(500)
    expect(h.transports).toHaveLength(2)
  })

  it('blocks when welcome omits a required capability', async () => {
    const h = createHarness()
    const transport = await connectAndOpen(h)
    transport.emitHeader(welcomeHeader({ capabilities: ['pty.v1'] }))
    expect(h.connection.status).toBe('blocked')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: 'capability.unsupported',
      details: { missing: ['fs.v1'] },
    })
  })

  it('rejects a welcome with an invalid limits object as a protocol error', async () => {
    const h = createHarness()
    const transport = await connectAndOpen(h)
    transport.emitHeader({
      v: 1,
      kind: 'welcome',
      sessionId: 's-1',
      capabilities: ['pty.v1', 'fs.v1'],
      limits: {
        maxHeader: DEFAULT_LIMITS.maxHeader,
        maxPayload: DEFAULT_LIMITS.maxPayload,
        streamWindow: DEFAULT_LIMITS.streamWindow,
        heartbeatIntervalMs: DEFAULT_LIMITS.heartbeatIntervalMs,
      } as unknown as Limits,
    })
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
  })

  it('registers result.streams handles, queues early frames, and acks only after async apply', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
    expect(output.state).toBe('open')
    expect(framesOfKind(transport, 'request').filter((f) => f.header.capability === 'platform.v1')).toHaveLength(0)

    // Frame arrives before onFrame is bound: queued, not applied, not acked.
    transport.emitHeader(
      {
        v: 1,
        kind: 'frame',
        sessionId: 's-1',
        streamId: 'st-out',
        seq: 1,
        mode: 'delta',
        content: 'pty.output',
      },
      new Uint8Array([65]),
    )

    const handled: IncomingFrame[] = []
    let release!: () => void
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    output.onFrame(async (frame) => {
      handled.push(frame)
      if (handled.length === 1) await gate
    })
    await flush()
    expect(handled).toHaveLength(1)
    expect(handled[0]!.payload).toEqual(new Uint8Array([65]))
    expect(acksOnStream(transport, 'st-out')).toHaveLength(0)

    release()
    await flush()
    expect(acksOnStream(transport, 'st-out').map((h) => h.seq)).toEqual([1])

    const ended: EndInfo[] = []
    let acksAtOnEnded = 0
    output.onEnded((end) => {
      ended.push(end)
      acksAtOnEnded = acksOnStream(transport, 'st-out').filter((h) => h.seq === 2).length
    })
    transport.emitHeader(
      {
        v: 1,
        kind: 'frame',
        sessionId: 's-1',
        streamId: 'st-out',
        seq: 2,
        mode: 'end',
        content: 'pty.output',
        error: { code: 'pty.exit', message: 'process exited', retryable: false },
      },
      new Uint8Array([66]),
    )
    await flush()

    expect(handled).toHaveLength(2)
    expect(handled[1]).toMatchObject({ seq: 2, mode: 'end' })
    expect(handled[1]!.error).toEqual({
      code: 'pty.exit',
      message: 'process exited',
      retryable: false,
    })
    expect(acksOnStream(transport, 'st-out').map((h) => h.seq)).toEqual([1, 2])
    expect(ended).toHaveLength(1)
    expect(ended[0]).toMatchObject({ seq: 2, content: 'pty.output' })
    expect(ended[0]!.error).toEqual({
      code: 'pty.exit',
      message: 'process exited',
      retryable: false,
    })
    expect(ended[0]!.payload).toEqual(new Uint8Array([66]))
    expect(acksAtOnEnded).toBe(1)
    expect(output.state).toBe('ended')
  })

  it('ignores duplicate frames (re-sending the ack) and treats a seq gap as a protocol error', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
    const received: number[] = []
    output.onFrame((frame) => {
      received.push(frame.seq)
    })

    transport.emitHeader({
      v: 1,
      kind: 'frame',
      sessionId: 's-1',
      streamId: 'st-out',
      seq: 1,
      mode: 'delta',
      content: 'pty.output',
    })
    await flush()
    expect(received).toEqual([1])
    expect(acksOnStream(transport, 'st-out').map((h) => h.seq)).toEqual([1])

    transport.emitHeader({
      v: 1,
      kind: 'frame',
      sessionId: 's-1',
      streamId: 'st-out',
      seq: 1,
      mode: 'delta',
      content: 'pty.output',
    })
    await flush()
    expect(received).toEqual([1])
    expect(acksOnStream(transport, 'st-out').map((h) => h.seq)).toEqual([1, 1])

    transport.emitHeader({
      v: 1,
      kind: 'frame',
      sessionId: 's-1',
      streamId: 'st-out',
      seq: 3,
      mode: 'delta',
      content: 'pty.output',
    })
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
    })
    expect(received).toEqual([1])
    expect(transport.closeCalls.at(-1)).toEqual({ code: 4400, reason: 'protocol.bad_frame' })
  })

  it('expires a stream when the bounded preprocessor queue overflows', async () => {
    const h = createHarness()
    const transport = await establishReady(h, {
      limits: { ...DEFAULT_LIMITS, streamWindow: 4 },
    })
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
    const { errors } = collectErrors()
    output.onExpired((error) => {
      errors.push(error)
    })

    transport.emitHeader(
      {
        v: 1,
        kind: 'frame',
        sessionId: 's-1',
        streamId: 'st-out',
        seq: 1,
        mode: 'delta',
        content: 'pty.output',
      },
      new Uint8Array([1, 2, 3]),
    )
    transport.emitHeader(
      {
        v: 1,
        kind: 'frame',
        sessionId: 's-1',
        streamId: 'st-out',
        seq: 2,
        mode: 'delta',
        content: 'pty.output',
      },
      new Uint8Array([4, 5, 6]),
    )

    expect(errors).toHaveLength(1)
    expect(errors[0]).toMatchObject({
      code: 'stream.expired',
      details: { reason: 'queue_overflow', streamId: 'st-out' },
    })
    expect(output.state).toBe('expired')
    expect(acksOnStream(transport, 'st-out')).toHaveLength(0)
    expect(h.connection.status).toBe('ready')
  })

  it('does not ack and expires the stream when the onFrame handler rejects', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
    const { errors } = collectErrors()
    output.onExpired((error) => {
      errors.push(error)
    })
    output.onFrame(async () => {
      throw new Error('apply exploded')
    })

    transport.emitHeader(
      {
        v: 1,
        kind: 'frame',
        sessionId: 's-1',
        streamId: 'st-out',
        seq: 1,
        mode: 'delta',
        content: 'pty.output',
      },
      new Uint8Array([7]),
    )
    await flush()

    expect(errors).toHaveLength(1)
    expect(errors[0]).toMatchObject({
      code: 'stream.expired',
      details: { reason: 'apply_failed', seq: 1 },
    })
    expect(output.state).toBe('expired')
    expect(acksOnStream(transport, 'st-out')).toHaveLength(0)
    expect(h.connection.status).toBe('ready')
  })

  it('supports client->server write window, ack release, end, drain and onAck progress', async () => {
    const h = createHarness()
    const transport = await establishReady(h, {
      limits: { ...DEFAULT_LIMITS, streamWindow: 4 },
    })
    const { handle: input } = await createStream(h, transport, INPUT_STREAM, 'input')
    const ackEvents: Array<[number, number]> = []
    input.onAck((seq, bytes) => {
      ackEvents.push([seq, bytes])
    })

    await input.write(new Uint8Array([1, 2]))
    await input.write(new Uint8Array([3, 4]))
    expect(framesOnStream(transport, 'st-in').map((f) => f.header.seq)).toEqual([1, 2])
    expect(framesOnStream(transport, 'st-in')[0]!.header).toMatchObject({
      kind: 'frame',
      streamId: 'st-in',
      seq: 1,
      mode: 'delta',
      content: 'pty.input',
    })

    let thirdDone = false
    const third = input.write(new Uint8Array([5, 6])).then(() => {
      thirdDone = true
    })
    await flush()
    expect(thirdDone).toBe(false)
    expect(framesOnStream(transport, 'st-in').map((f) => f.header.seq)).toEqual([1, 2])

    transport.emitHeader({ v: 1, kind: 'ack', sessionId: 's-1', streamId: 'st-in', seq: 1 })
    await flush()
    await third
    expect(thirdDone).toBe(true)
    expect(ackEvents).toEqual([[1, 2]])
    expect(framesOnStream(transport, 'st-in').map((f) => f.header.seq)).toEqual([1, 2, 3])

    // Window is full again (seq 2 + 3 = 4 bytes): end must wait for an ack.
    let endDone = false
    const endPromise = input.end().then(() => {
      endDone = true
    })
    await flush()
    expect(endDone).toBe(false)
    expect(framesOnStream(transport, 'st-in').map((f) => f.header.seq)).toEqual([1, 2, 3])

    transport.emitHeader({ v: 1, kind: 'ack', sessionId: 's-1', streamId: 'st-in', seq: 2 })
    await flush()
    await endPromise
    expect(endDone).toBe(true)
    const afterEnd = framesOnStream(transport, 'st-in')
    expect(afterEnd.map((f) => f.header.seq)).toEqual([1, 2, 3, 4])
    expect(afterEnd.at(-1)!.header.mode).toBe('end')
    expect(afterEnd.at(-1)!.payload).toHaveLength(0)

    const drainPromise = input.drain()
    await expect(input.write(new Uint8Array([7]))).rejects.toMatchObject({
      code: 'stream.closed',
    })
    transport.emitHeader({ v: 1, kind: 'ack', sessionId: 's-1', streamId: 'st-in', seq: 4 })
    await flush()
    await drainPromise
    expect(input.state).toBe('ended')
    expect(ackEvents).toEqual([
      [1, 2],
      [2, 4],
      [4, 6],
    ])
  })

  it('restores server->client streams with cursor=appliedSeq and delivers from fromSeq', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
    const received: number[] = []
    output.onFrame((frame) => {
      received.push(frame.seq)
    })
    for (const seq of [1, 2]) {
      transport.emitHeader(
        {
          v: 1,
          kind: 'frame',
          sessionId: 's-1',
          streamId: 'st-out',
          seq,
          mode: 'delta',
          content: 'pty.output',
        },
        new Uint8Array([seq]),
      )
    }
    await flush()
    expect(received).toEqual([1, 2])
    expect(acksOnStream(transport, 'st-out').map((h) => h.seq)).toEqual([1, 2])

    transport.emitClose(1006)
    await advance(500)
    expect(h.transports).toHaveLength(2)
    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    second.emitHeader(welcomeHeader())

    // The attach request is sent while status is still reconnecting.
    expect(h.connection.status).toBe('reconnecting')
    const attach = requestHeaders(second)
    expect(attach).toHaveLength(1)
    expect(attach[0]).toMatchObject({
      capability: 'platform.v1',
      op: 'stream.attach',
      params: { streamId: 'st-out', cursor: 2 },
    })

    // Attach result and the first resumed frame can arrive back-to-back
    // before the restoration promise resumes; the frame is held and then
    // delivered from the authoritative fromSeq.
    second.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId: attach[0]!.requestId!,
      ok: true,
      result: { attached: true, fromSeq: 3 },
    })
    second.emitHeader(
      {
        v: 1,
        kind: 'frame',
        sessionId: 's-1',
        streamId: 'st-out',
        seq: 3,
        mode: 'delta',
        content: 'pty.output',
      },
      new Uint8Array([3]),
    )
    await flush()

    expect(h.connection.status).toBe('ready')
    expect(received).toEqual([1, 2, 3])
    expect(acksOnStream(second, 'st-out').map((h) => h.seq)).toEqual([3])
  })

  it('restores client->server streams by resending frames with seq >= fromSeq and keeping end until acked', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: input } = await createStream(h, transport, INPUT_STREAM, 'input')
    const ackEvents: Array<[number, number]> = []
    input.onAck((seq, bytes) => {
      ackEvents.push([seq, bytes])
    })
    await input.write(new Uint8Array([1]))
    await input.write(new Uint8Array([2]))
    await input.end()
    const drainPromise = input.drain()
    expect(framesOnStream(transport, 'st-in').map((f) => f.header.seq)).toEqual([1, 2, 3])

    transport.emitClose(1006)
    await advance(500)
    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    second.emitHeader(welcomeHeader())
    const attach = requestHeaders(second)
    expect(attach).toHaveLength(1)
    expect(attach[0]).toMatchObject({
      capability: 'platform.v1',
      op: 'stream.attach',
      params: { streamId: 'st-in', cursor: 0 },
    })

    second.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId: attach[0]!.requestId!,
      ok: true,
      result: { attached: true, fromSeq: 2 },
    })
    await flush()

    expect(h.connection.status).toBe('ready')
    const resent = framesOnStream(second, 'st-in')
    expect(resent.map((f) => f.header.seq)).toEqual([2, 3])
    expect(resent.map((f) => f.header.mode)).toEqual(['delta', 'end'])
    expect(framesOnStream(second, 'st-in').some((f) => f.header.seq === 1)).toBe(false)
    expect(ackEvents).toEqual([[1, 1]])

    let drainDone = false
    void drainPromise.then(() => {
      drainDone = true
    })
    await flush()
    expect(drainDone).toBe(false)

    second.emitHeader({ v: 1, kind: 'ack', sessionId: 's-1', streamId: 'st-in', seq: 3 })
    await flush()
    await drainPromise
    expect(drainDone).toBe(true)
    expect(input.state).toBe('ended')
    expect(ackEvents).toEqual([
      [1, 1],
      [3, 2],
    ])
  })

  it.each(['stream.expired', 'stream.not_found'])(
    'marks a server->client stream expired when attach returns %s',
    async (code) => {
      const h = createHarness()
      const transport = await establishReady(h)
      const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
      const expired: ProtoError[] = []
      let statusAtExpiry: ConnectionState | undefined
      output.onExpired((error) => {
        expired.push(error)
        statusAtExpiry = h.connection.status
      })

      transport.emitClose(1006)
      await advance(500)
      const second = h.transports[1]!
      second.emitOpen()
      await flush()
      second.emitHeader(welcomeHeader())
      const attach = requestHeaders(second)[0]!
      second.emitHeader({
        v: 1,
        kind: 'result',
        sessionId: 's-1',
        requestId: attach.requestId!,
        ok: false,
        error: { code, message: 'gone', retryable: false },
      })
      await flush()

      expect(h.connection.status).toBe('ready')
      expect(output.state).toBe('expired')
      expect(expired).toHaveLength(1)
      expect(expired[0]).toMatchObject({ code })
      expect(statusAtExpiry).toBe('ready')
      await advance(10_000)
      expect(requestHeaders(second)).toHaveLength(1)
    },
  )

  it('drops the client->server buffer and rejects drain when attach says the stream expired', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: input } = await createStream(h, transport, INPUT_STREAM, 'input')
    await input.write(new Uint8Array([1, 2]))
    const drain = input.drain()
    const drainSettled = drain.then(
      () => undefined,
      (error: unknown) => error,
    )
    const expired: ProtoError[] = []
    input.onExpired((error) => {
      expired.push(error)
    })

    transport.emitClose(1006)
    await advance(500)
    const second = h.transports[1]!
    second.emitOpen()
    await flush()
    second.emitHeader(welcomeHeader())
    const attach = requestHeaders(second)[0]!
    second.emitHeader({
      v: 1,
      kind: 'result',
      sessionId: 's-1',
      requestId: attach.requestId!,
      ok: false,
      error: { code: 'stream.expired', message: 'gone', retryable: false },
    })
    await flush()

    expect(input.state).toBe('expired')
    expect(expired).toHaveLength(1)
    expect(await drainSettled).toMatchObject({ code: 'stream.expired' })
    expect(framesOnStream(second, 'st-in')).toHaveLength(0)
    expect(h.connection.status).toBe('ready')
  })

  it.each([
    {
      name: 'sessionId',
      overrides: { sessionId: 's-2' } as WelcomeOverrides,
      reason: 'session_changed',
    },
    {
      name: 'capabilities',
      overrides: { capabilities: ['pty.v1', 'fs.v1', 'extra.v1'] } as WelcomeOverrides,
      reason: 'capabilities_changed',
    },
    {
      name: 'limits',
      overrides: {
        limits: { ...DEFAULT_LIMITS, streamWindow: DEFAULT_LIMITS.streamWindow * 2 },
      } as WelcomeOverrides,
      reason: 'limits_changed',
    },
  ])(
    'drops active streams and notifies owners when $name changes on reconnect',
    async ({ overrides, reason }) => {
      const h = createHarness()
      const transport = await establishReady(h)
      const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
      const expired: ProtoError[] = []
      let statusAtExpiry: ConnectionState | undefined
      output.onExpired((error) => {
        expired.push(error)
        statusAtExpiry = h.connection.status
      })

      transport.emitClose(1006)
      await advance(500)
      const second = h.transports[1]!
      second.emitOpen()
      await flush()
      second.emitHeader(welcomeHeader(overrides))
      await flush()

      expect(h.connection.status).toBe('ready')
      expect(h.connection.sessionId).toBe(overrides.sessionId ?? 's-1')
      expect(h.connection.limits).toEqual(overrides.limits ?? DEFAULT_LIMITS)
      expect(requestHeaders(second)).toHaveLength(0)
      expect(output.state).toBe('expired')
      expect(expired).toHaveLength(1)
      expect(expired[0]).toMatchObject({
        code: 'stream.expired',
        details: { reason },
      })
      expect(statusAtExpiry).toBe('ready')
    },
  )

  it('sends a platform stream.detach request on detach and ignores late frames', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')

    await output.detach()
    expect(output.state).toBe('detached')
    const detachRequests = framesOfKind(transport, 'request').filter(
      (frame) => frame.header.capability === 'platform.v1',
    )
    expect(detachRequests).toHaveLength(1)
    expect(detachRequests[0]!.header).toMatchObject({
      capability: 'platform.v1',
      op: 'stream.detach',
      params: { streamId: 'st-out' },
    })

    transport.emitHeader({
      v: 1,
      kind: 'frame',
      sessionId: 's-1',
      streamId: 'st-out',
      seq: 1,
      mode: 'delta',
      content: 'pty.output',
    })
    expect(h.connection.status).toBe('ready')

    await output.detach()
    expect(
      framesOfKind(transport, 'request').filter(
        (frame) =>
          frame.header.capability === 'platform.v1' && frame.header.op === 'stream.detach',
      ),
    ).toHaveLength(1)
  })

  it('cleans up pending requests, streams and timers on close()', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    const { handle: output } = await createStream(h, transport, OUTPUT_STREAM, 'output')
    const expired: ProtoError[] = []
    output.onExpired((error) => {
      expired.push(error)
    })
    const pending = h.connection.request('pty.v1', 'list')
    const settled = pending.then(
      () => undefined,
      (error: unknown) => error,
    )

    h.connection.close()
    expect(h.connection.status).toBe('disconnected')
    expect(await settled).toMatchObject({
      code: CLIENT_ERROR_CODES.connectionLost,
      details: { outcome: 'unknown' },
    })
    expect(output.state).toBe('expired')
    expect(expired).toHaveLength(1)
    expect(expired[0]).toMatchObject({ code: CLIENT_ERROR_CODES.connectionLost })
    expect(vi.getTimerCount()).toBe(0)
  })

  it('sends heartbeat pings after limits.heartbeatIntervalMs and reconnects after no pong', async () => {
    const h = createHarness()
    const limits: Limits = {
      ...DEFAULT_LIMITS,
      heartbeatIntervalMs: 1000,
      heartbeatTimeoutMs: 500,
    }
    const transport = await establishReady(h, { limits })

    await advance(999)
    expect(framesOfKind(transport, 'ping')).toHaveLength(0)
    await advance(1)
    const pings = framesOfKind(transport, 'ping')
    expect(pings).toHaveLength(1)
    expect(pings[0]!.header.requestId).toBeTypeOf('string')
    expect(pings[0]!.header.sessionId).toBe('s-1')

    transport.emitHeader({
      v: 1,
      kind: 'pong',
      sessionId: 's-1',
      requestId: pings[0]!.header.requestId,
    })
    await advance(500)
    expect(h.connection.status).toBe('ready')
    await advance(500)
    expect(framesOfKind(transport, 'ping')).toHaveLength(2)

    await advance(499)
    expect(h.connection.status).toBe('ready')
    await advance(1)
    expect(h.connection.status).toBe('reconnecting')
    expect(h.statuses.at(-1)?.error).toMatchObject({ code: CLIENT_ERROR_CODES.timeout })
    expect(transport.closeCalls.at(-1)).toEqual({ code: 1000, reason: 'heartbeat_timeout' })
  })

  it('answers server pings with a pong carrying the same requestId', async () => {
    const h = createHarness()
    const transport = await establishReady(h)
    transport.emitHeader({
      v: 1,
      kind: 'ping',
      sessionId: 's-1',
      requestId: 'srv-1',
    })
    const pongs = framesOfKind(transport, 'pong')
    expect(pongs).toHaveLength(1)
    expect(pongs[0]!.header).toMatchObject({
      v: 1,
      kind: 'pong',
      sessionId: 's-1',
      requestId: 'srv-1',
    })
    expect(h.connection.status).toBe('ready')
  })
})
