import { describe, expect, it } from 'vitest'
import {
  PtyClient,
  type PtyCreateParams,
  type PtyInstanceInfo,
} from '../../src/capabilities/pty/client'
import { ClientError } from '../../src/protocol/errors'
import type { ProtoError } from '../../src/protocol/types'
import type { RequestOutcome } from '../../src/transport/connection'
import {
  ScriptedConnection,
  createFakeStream,
  rejectionOf,
} from './support/capabilities'

const RUNNING: PtyInstanceInfo = {
  instanceId: 'pty-1',
  state: 'running',
  cwd: 'src',
  cols: 80,
  rows: 24,
  createdAtMs: 1_766_000_000_000,
}

const RUNNING_TWO: PtyInstanceInfo = {
  instanceId: 'pty-2',
  state: 'running',
  cwd: '',
  cols: 100,
  rows: 30,
  createdAtMs: 1_766_000_000_100,
}

function setup(): { connection: ScriptedConnection; pty: PtyClient } {
  const connection = new ScriptedConnection()
  return { connection, pty: new PtyClient(connection) }
}

function expectProtocolError(error: unknown, operation: string): void {
  expect(error).toBeInstanceOf(ClientError)
  expect(error).toMatchObject({ code: 'client.protocol_error', retryable: false })
  expect((error as ClientError).details?.operation).toBe(operation)
}

describe('PtyClient', () => {
  it('sends the documented envelopes and maps every result', async () => {
    const { connection, pty } = setup()
    const output = createFakeStream('st-out', 'server->client', 'pty.output')
    const input = createFakeStream('st-in', 'client->server', 'pty.input')

    connection.enqueueOutcome({ result: { ...RUNNING }, streams: {} })
    await expect(pty.create({ cwd: 'src', cols: 80, rows: 24 })).resolves.toEqual(RUNNING)

    connection.enqueueOutcome({
      result: { instances: [RUNNING_TWO, RUNNING] },
      streams: {},
    })
    await expect(pty.list()).resolves.toEqual({ instances: [RUNNING_TWO, RUNNING] })

    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    const attached = await pty.attach('pty-1', { cols: 80, rows: 24, viewId: 'view-1' })
    expect(attached.cols).toBe(80)
    expect(attached.rows).toBe(24)
    expect(attached.output).toBe(output)
    expect(attached.input).toBe(input)

    connection.enqueueOutcome({ result: { cols: 100, rows: 30 }, streams: {} })
    await expect(pty.resize('pty-1', 100, 30)).resolves.toEqual({ cols: 100, rows: 30 })

    connection.enqueueOutcome({ result: { stopped: true }, streams: {} })
    await expect(pty.stop('pty-1')).resolves.toEqual({ stopped: true })

    expect(connection.calls).toEqual([
      {
        capability: 'pty.v1',
        op: 'create',
        init: { params: { cwd: 'src', cols: 80, rows: 24 } },
      },
      { capability: 'pty.v1', op: 'list' },
      {
        capability: 'pty.v1',
        op: 'attach',
        init: { instanceId: 'pty-1', viewId: 'view-1', params: { cols: 80, rows: 24 } },
      },
      {
        capability: 'pty.v1',
        op: 'resize',
        init: { instanceId: 'pty-1', params: { cols: 100, rows: 30 } },
      },
      { capability: 'pty.v1', op: 'stop', init: { instanceId: 'pty-1' } },
    ])
  })

  it('sends workspaceId at the envelope top level and maps optional instance workspace fields', async () => {
    const { connection, pty } = setup()
    const scoped = { ...RUNNING, workspaceId: 'ws-home' }
    connection.enqueueOutcome({ result: scoped, streams: {} })
    await expect(
      pty.create({ workspaceId: 'ws-home', cwd: 'src', cols: 80, rows: 24 }),
    ).resolves.toEqual(scoped)
    connection.enqueueOutcome({ result: { instances: [scoped, RUNNING] }, streams: {} })
    await expect(pty.list()).resolves.toEqual({ instances: [scoped, RUNNING] })
    expect(connection.calls).toEqual([
      {
        capability: 'pty.v1',
        op: 'create',
        init: { workspaceId: 'ws-home', params: { cwd: 'src', cols: 80, rows: 24 } },
      },
      { capability: 'pty.v1', op: 'list' },
    ])
  })

  it('sends only meaningful create fields and keeps viewId at the envelope level', async () => {
    const { connection, pty } = setup()
    connection.enqueueOutcome({ result: { ...RUNNING }, streams: {} })
    await pty.create()
    connection.enqueueOutcome({ result: { ...RUNNING }, streams: {} })
    await pty.create({
      cols: 90,
      cwd: undefined,
      instanceId: 'must-not-leak',
      extra: true,
    } as unknown as PtyCreateParams)

    const output = createFakeStream('st-out', 'server->client', 'pty.output')
    const input = createFakeStream('st-in', 'client->server', 'pty.input')
    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    await pty.attach('pty-1', { viewId: 'view-9' })
    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    await pty.attach('pty-1')

    expect(connection.calls).toEqual([
      { capability: 'pty.v1', op: 'create', init: { params: {} } },
      { capability: 'pty.v1', op: 'create', init: { params: { cols: 90 } } },
      {
        capability: 'pty.v1',
        op: 'attach',
        init: { instanceId: 'pty-1', viewId: 'view-9', params: {} },
      },
      {
        capability: 'pty.v1',
        op: 'attach',
        init: { instanceId: 'pty-1', params: {} },
      },
    ])
  })

  it('sends the optional restore hint only when it is snapshot/live', async () => {
    const { connection, pty } = setup()
    const output = createFakeStream('st-out', 'server->client', 'pty.output')
    const input = createFakeStream('st-in', 'client->server', 'pty.input')
    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    await pty.attach('pty-1', { restore: 'snapshot' })
    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    await pty.attach('pty-1', { restore: 'live' })
    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    await pty.attach('pty-1', { restore: 'ignored' as unknown as 'snapshot' })

    expect(connection.calls).toEqual([
      {
        capability: 'pty.v1',
        op: 'attach',
        init: { instanceId: 'pty-1', params: { restore: 'snapshot' } },
      },
      {
        capability: 'pty.v1',
        op: 'attach',
        init: { instanceId: 'pty-1', params: { restore: 'live' } },
      },
      {
        capability: 'pty.v1',
        op: 'attach',
        init: { instanceId: 'pty-1', params: {} },
      },
    ])
  })

  it('rejects malformed create and list results as client.protocol_error', async () => {
    const createOutcomes: Array<[string, unknown]> = [
      ['missing result', { streams: {} }],
      [
        'invalid workspaceId',
        {
          result: { ...RUNNING, workspaceId: 'Home' },
          streams: {},
        },
      ],
      ['null result', { result: null, streams: {} }],
      ['string result', { result: 'nope', streams: {} }],
      ['missing instanceId', { result: { ...RUNNING, instanceId: undefined }, streams: {} }],
      ['empty instanceId', { result: { ...RUNNING, instanceId: '' }, streams: {} }],
      ['state not running', { result: { ...RUNNING, state: 'stopped' }, streams: {} }],
      ['non-string cwd', { result: { ...RUNNING, cwd: 1 }, streams: {} }],
      ['non-number cols', { result: { ...RUNNING, cols: '80' }, streams: {} }],
      ['non-finite rows', { result: { ...RUNNING, rows: Number.NaN }, streams: {} }],
      ['missing createdAtMs', { result: { ...RUNNING, createdAtMs: undefined }, streams: {} }],
    ]
    for (const [name, outcome] of createOutcomes) {
      const { connection, pty } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() => pty.create())
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'pty.v1/create')
      expect(connection.calls, name).toHaveLength(1)
    }

    const listOutcomes: Array<[string, unknown]> = [
      ['missing instances', { result: {}, streams: {} }],
      ['instances not an array', { result: { instances: {} }, streams: {} }],
      ['instance not an object', { result: { instances: [null] }, streams: {} }],
      [
        'instance exited',
        { result: { instances: [{ ...RUNNING, state: 'exited' }] }, streams: {} },
      ],
      [
        'instance missing cwd',
        { result: { instances: [{ ...RUNNING, cwd: undefined }] }, streams: {} },
      ],
    ]
    for (const [name, outcome] of listOutcomes) {
      const { connection, pty } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() => pty.list())
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'pty.v1/list')
      expect(connection.calls, name).toHaveLength(1)
    }
  })

  it('rejects malformed attach streams and sizes without calling stream.attach', async () => {
    const output = createFakeStream('st-out', 'server->client', 'pty.output')
    const input = createFakeStream('st-in', 'client->server', 'pty.input')
    const wrongOutputDirection = createFakeStream('st-out', 'client->server', 'pty.output')
    const wrongOutputContent = createFakeStream('st-out', 'server->client', 'pty.input')
    const wrongInputDirection = createFakeStream('st-in', 'server->client', 'pty.input')
    const wrongInputContent = createFakeStream('st-in', 'client->server', 'pty.output')

    const cases: Array<[string, RequestOutcome]> = [
      [
        'missing cols',
        { result: { rows: 24 }, streams: { output, input } },
      ],
      [
        'non-number rows',
        { result: { cols: 80, rows: '24' }, streams: { output, input } },
      ],
      [
        'missing streams object',
        { result: { cols: 80, rows: 24 }, streams: undefined } as unknown as RequestOutcome,
      ],
      [
        'missing output stream',
        { result: { cols: 80, rows: 24 }, streams: { input } },
      ],
      [
        'missing input stream',
        { result: { cols: 80, rows: 24 }, streams: { output } },
      ],
      [
        'wrong output direction',
        { result: { cols: 80, rows: 24 }, streams: { output: wrongOutputDirection, input } },
      ],
      [
        'wrong output content',
        { result: { cols: 80, rows: 24 }, streams: { output: wrongOutputContent, input } },
      ],
      [
        'wrong input direction',
        { result: { cols: 80, rows: 24 }, streams: { output, input: wrongInputDirection } },
      ],
      [
        'wrong input content',
        { result: { cols: 80, rows: 24 }, streams: { output, input: wrongInputContent } },
      ],
    ]

    for (const [name, outcome] of cases) {
      const { connection, pty } = setup()
      connection.enqueueOutcome(outcome)
      const error = await rejectionOf(() => pty.attach('pty-1'))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'pty.v1/attach')
      // Only the attach request itself: the connection layer already attached
      // the new streams, so the capability client must not issue stream.attach.
      expect(connection.calls, name).toHaveLength(1)
      expect(connection.calls[0]?.op, name).toBe('attach')
    }
  })

  it('rejects malformed resize and stop results', async () => {
    const resizeCases: Array<[string, unknown]> = [
      ['missing cols', { result: { rows: 24 }, streams: {} }],
      ['non-number cols', { result: { cols: '80', rows: 24 }, streams: {} }],
      ['missing rows', { result: { cols: 80 }, streams: {} }],
    ]
    for (const [name, outcome] of resizeCases) {
      const { connection, pty } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() => pty.resize('pty-1', 80, 24))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'pty.v1/resize')
    }

    const stopCases: Array<[string, unknown]> = [
      ['missing stopped', { result: {}, streams: {} }],
      ['non-boolean stopped', { result: { stopped: 'true' }, streams: {} }],
    ]
    for (const [name, outcome] of stopCases) {
      const { connection, pty } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() => pty.stop('pty-1'))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'pty.v1/stop')
    }
  })

  it('rethrows server ProtoError unchanged for every operation and never retries', async () => {
    const methods: Array<[string, (pty: PtyClient) => Promise<unknown>]> = [
      ['create', (pty) => pty.create()],
      ['list', (pty) => pty.list()],
      ['attach', (pty) => pty.attach('pty-1')],
      ['resize', (pty) => pty.resize('pty-1', 80, 24)],
      ['stop', (pty) => pty.stop('pty-1')],
    ]

    for (const [op, run] of methods) {
      const { connection, pty } = setup()
      const serverError: ProtoError = {
        code: 'instance.not_found',
        message: 'terminal is gone',
        retryable: false,
        details: { instanceId: 'pty-1' },
      }
      connection.enqueueError(serverError)
      const error = await rejectionOf(() => run(pty))
      expect(error, op).toBe(serverError)
      expect(connection.calls, op).toHaveLength(1)
      expect(connection.calls[0], op).toMatchObject({ capability: 'pty.v1', op })
    }
  })
})
