import { describe, expect, it, vi } from 'vitest'
import { CLIENT_ERROR_CODES, ClientError } from '../../src/protocol/errors'
import type { RequestOutcome } from '../../src/transport/request-tracker'
import {
  buildPingSummary,
  connectionNetworkAdapter,
  ConnectionNetworkAdapter,
  createConnectionNetworkAdapter,
  parseServerConnectionStatus,
  type NetworkStats,
  type ServerConnectionStatus,
} from '../../src/transport/network'
import type {
  Connection,
  ConnectionState,
  Unsubscribe,
} from '../../src/transport/connection'
import type { ProtoError } from '../../src/protocol/types'

const VALID_STATUS: ServerConnectionStatus = {
  connectionId: 'conn-1',
  durationMs: 12_345,
  rxBytes: 1234,
  txBytes: 5678,
  rxFrames: 10,
  txFrames: 20,
  requests: 5,
  streamInBytes: 111,
  streamOutBytes: 222,
  serverTimeMs: 1_790_000_000_000,
}

function outcome(result: unknown): RequestOutcome {
  return { result, streams: {} }
}

function stats(overrides: Partial<NetworkStats> = {}): NetworkStats {
  return {
    status: 'ready',
    sessionId: 's-1',
    connectedAt: 1_000,
    durationMs: 250,
    reconnectCount: 2,
    bytesIn: 100,
    bytesOut: 200,
    framesIn: 3,
    framesOut: 4,
    pingSamplesMs: [10, 30],
    pingLost: 1,
    ...overrides,
  }
}

class FakeNetworkConnection implements Connection {
  status: ConnectionState = 'ready'
  readonly sessionId = 's-1'
  stats: NetworkStats = stats()
  nextResult: RequestOutcome = outcome({ ...VALID_STATUS })
  requestError: ProtoError | undefined
  pingResult = {
    count: 5,
    lost: 1,
    samplesMs: [10, 20, 30, 40],
    min: 10,
    max: 40,
    avg: 25,
    jitterMs: 10,
  }
  pingError: unknown
  readonly request = vi.fn(
    async (
      _capability: string,
      _op: string,
      _init?: unknown,
    ): Promise<RequestOutcome> => {
      if (this.requestError !== undefined) throw this.requestError
      return this.nextResult
    },
  )
  readonly pingServer = vi.fn(
    async (count = 5, _timeoutMs?: number): Promise<typeof this.pingResult> => {
      if (this.pingError !== undefined) throw this.pingError
      expect(count).toBe(5)
      return this.pingResult
    },
  )

  networkStats = vi.fn((): NetworkStats => this.stats)

  onStatusChange(_fn: (s: ConnectionState, err?: ProtoError) => void): Unsubscribe {
    return () => undefined
  }
}

function adapterWith(connection: FakeNetworkConnection = new FakeNetworkConnection()) {
  const adapter = createConnectionNetworkAdapter(connection)
  if (adapter === undefined) throw new Error('expected a network adapter')
  return { connection, adapter }
}

describe('parseServerConnectionStatus', () => {
  it('strictly accepts the exact ten-field result', () => {
    expect(parseServerConnectionStatus(outcome({ ...VALID_STATUS }))).toEqual(VALID_STATUS)
  })

  it.each([
    ['outcome not an object', null, undefined],
    ['result not an object', outcome(null), 'result'],
    ['result is an array', outcome([]), 'result'],
    ['missing field', outcome({ ...VALID_STATUS, requests: undefined }), 'requests'],
    ['unknown design-alias field', outcome({ ...VALID_STATUS, streamBytesIn: 1 }), 'streamBytesIn'],
    ['extra field', outcome({ ...VALID_STATUS, hostRoot: '/secret' }), 'hostRoot'],
    ['empty connectionId', outcome({ ...VALID_STATUS, connectionId: '' }), 'connectionId'],
    ['non-string connectionId', outcome({ ...VALID_STATUS, connectionId: 1 }), 'connectionId'],
    ['negative counter', outcome({ ...VALID_STATUS, rxBytes: -1 }), 'rxBytes'],
    ['fractional counter', outcome({ ...VALID_STATUS, durationMs: 1.5 }), 'durationMs'],
    ['string counter', outcome({ ...VALID_STATUS, txFrames: '20' }), 'txFrames'],
    ['non-finite counter', outcome({ ...VALID_STATUS, serverTimeMs: Number.NaN }), 'serverTimeMs'],
  ])('rejects %s', (_label, value, field) => {
    let caught: unknown
    try {
      parseServerConnectionStatus(value)
    } catch (error) {
      caught = error
    }
    expect(caught).toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
      retryable: false,
      details: {
        operation: 'platform.v1/connection.status',
        ...(field !== undefined ? { field } : {}),
      },
    })
  })
})

describe('ConnectionNetworkAdapter', () => {
  it('is only created for Connections implementing networkStats and pingServer', () => {
    const legacy: Connection = {
      status: 'ready',
      onStatusChange: () => () => undefined,
      request: async () => outcome({}),
    }
    expect(createConnectionNetworkAdapter(legacy)).toBeUndefined()
    expect(connectionNetworkAdapter(legacy)).toBeUndefined()
    expect(createConnectionNetworkAdapter(new FakeNetworkConnection())).toBeInstanceOf(
      ConnectionNetworkAdapter,
    )
  })

  it('snapshots grouped local counters and the lifetime ping aggregate without requests', () => {
    const { connection, adapter } = adapterWith()
    const snapshot = adapter.snapshot()
    expect(snapshot).toEqual({
      status: 'ready',
      sessionId: 's-1',
      connectedAt: 1_000,
      durationMs: 250,
      reconnectCount: 2,
      stats: { bytesIn: 100, bytesOut: 200, framesIn: 3, framesOut: 4 },
      ping: {
        count: 3,
        lost: 1,
        samplesMs: [10, 30],
        min: 10,
        max: 30,
        avg: 20,
        jitterMs: 20,
      },
    })
    expect(snapshot).not.toHaveProperty('serverStatus')
    expect(snapshot).not.toHaveProperty('hostRoot')
    expect(connection.request).not.toHaveBeenCalled()
    expect(connection.pingServer).not.toHaveBeenCalled()

    // Returned arrays are copies: mutating them cannot corrupt connection stats.
    snapshot.ping.samplesMs.push(999)
    expect(connection.stats.pingSamplesMs).toEqual([10, 30])
    expect(adapter.snapshot().ping.samplesMs).toEqual([10, 30])
  })

  it('requests the exact connection.status op, strict-parses it, and caches it in snapshots', async () => {
    const { connection, adapter } = adapterWith()
    const status = await adapter.requestServerStatus()
    expect(status).toEqual(VALID_STATUS)
    expect(connection.request).toHaveBeenCalledTimes(1)
    expect(connection.request).toHaveBeenCalledWith(
      'platform.v1',
      'connection.status',
    )
    expect(adapter.snapshot().serverStatus).toEqual(VALID_STATUS)

    const updated = { ...VALID_STATUS, durationMs: 99 }
    connection.nextResult = outcome(updated)
    await expect(adapter.requestServerStatus()).resolves.toEqual(updated)
    expect(connection.request).toHaveBeenCalledTimes(2)
    expect(adapter.snapshot().serverStatus).toEqual(updated)
  })

  it('rejects malformed server status with a protocol error and keeps the last good result', async () => {
    const { connection, adapter } = adapterWith()
    await adapter.requestServerStatus()
    connection.nextResult = outcome({ ...VALID_STATUS, extra: 'nope' })
    await expect(adapter.requestServerStatus()).rejects.toMatchObject({
      code: CLIENT_ERROR_CODES.protocolError,
      details: { operation: 'platform.v1/connection.status', field: 'extra' },
    })
    expect(adapter.snapshot().serverStatus).toEqual(VALID_STATUS)
    expect(connection.request).toHaveBeenCalledTimes(2)
  })

  it('propagates unsupported/blocked request protocol errors unchanged', async () => {
    const { connection, adapter } = adapterWith()
    const unsupported = new ClientError(
      'capability.unsupported',
      'platform.v1/connection.status is not supported',
      false,
    )
    connection.requestError = unsupported
    await expect(adapter.requestServerStatus()).rejects.toBe(unsupported)
    expect(adapter.snapshot()).not.toHaveProperty('serverStatus')
  })

  it('pings through connection.pingServer(5) and returns the summary', async () => {
    const { connection, adapter } = adapterWith()
    await expect(adapter.ping()).resolves.toEqual(connection.pingResult)
    expect(connection.pingServer).toHaveBeenCalledTimes(1)
    expect(connection.pingServer).toHaveBeenCalledWith(5)
    expect(connection.request).not.toHaveBeenCalled()
  })

  it('propagates ping failures (for example a blocked/unsupported network path)', async () => {
    const { connection, adapter } = adapterWith()
    const blocked = new ClientError(
      CLIENT_ERROR_CODES.notConnected,
      'connection is not ready; request was not sent',
      true,
      { capability: 'platform.v1', op: 'connection.ping' },
    )
    connection.pingError = blocked
    await expect(adapter.ping()).rejects.toBe(blocked)
  })

  it('aggregates ping jitter only from consecutive samples', () => {
    expect(buildPingSummary(3, [10, 20, 40], 0)).toEqual({
      count: 3,
      lost: 0,
      samplesMs: [10, 20, 40],
      min: 10,
      max: 40,
      avg: 70 / 3,
      jitterMs: 15,
    })
    expect(buildPingSummary(1, [10], 0)).toEqual({
      count: 1,
      lost: 0,
      samplesMs: [10],
      min: 10,
      max: 10,
      avg: 10,
      jitterMs: 0,
    })
    expect(buildPingSummary(2, [], 2)).toEqual({ count: 2, lost: 2, samplesMs: [] })
  })
})
