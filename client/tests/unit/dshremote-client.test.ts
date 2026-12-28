import { describe, expect, it } from 'vitest'
import { DshRemoteClient } from '../../src/capabilities/dshremote'
import { ClientError } from '../../src/protocol/errors'
import { ScriptedConnection, rejectionOf } from './support/capabilities'

function session(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    sessionId: 'session-1',
    title: 'Build project',
    updatedAt: 1_790_000_000_000,
    running: true,
    blank: false,
    agentAvailable: true,
    formatStatus: 'current',
    parentSessionId: 'session-parent',
    origin: 'subagent',
    ...overrides,
  }
}

function listResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    sessions: [session()],
    total: 3,
    offset: 0,
    limit: 20,
    hasMore: true,
    nextOffset: 1,
    generatedAtMs: 1_790_000_000_100,
    ...overrides,
  }
}

function message(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    kind: 'assistant',
    seq: 2,
    time: 1_790_000_000_000,
    text: 'hello',
    truncated: false,
    toolName: 'bash',
    toolCalls: ['bash'],
    isError: false,
    attachments: { images: 1, files: 2 },
    ...overrides,
  }
}

function snapshotResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    sessionId: 'session-1',
    cursor: 42,
    hasMore: true,
    messages: [message()],
    omittedRecords: 1,
    truncated: false,
    generatedAtMs: 1_790_000_000_200,
    ...overrides,
  }
}

function scripted() {
  const connection = new ScriptedConnection()
  return { connection, client: new DshRemoteClient(connection) }
}

describe('DshRemoteClient', () => {
  it('lists sessions with validated fields and default/argument params', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome({ result: listResult(), streams: {} })
    await expect(client.list()).resolves.toMatchObject({
      total: 3,
      offset: 0,
      limit: 20,
      hasMore: true,
      nextOffset: 1,
      sessions: [
        {
          sessionId: 'session-1',
          title: 'Build project',
          running: true,
          blank: false,
          agentAvailable: true,
          parentSessionId: 'session-parent',
          origin: 'subagent',
        },
      ],
    })
    expect(connection.calls).toEqual([{ capability: 'dshremote.v1', op: 'sessions.list' }])

    connection.enqueueOutcome({ result: listResult(), streams: {} })
    await client.list(20, 0)
    expect(connection.calls.at(-1)).toEqual({
      capability: 'dshremote.v1',
      op: 'sessions.list',
      init: { params: { limit: 20, offset: 0 } },
    })
  })

  it('snapshots with validated message projection and requested session binding', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome({ result: snapshotResult(), streams: {} })
    await expect(client.snapshot('session-1', 20)).resolves.toMatchObject({
      sessionId: 'session-1',
      cursor: 42,
      hasMore: true,
      omittedRecords: 1,
      messages: [
        {
          kind: 'assistant',
          text: 'hello',
          toolCalls: ['bash'],
          attachments: { images: 1, files: 2 },
        },
      ],
    })
    expect(connection.calls[0]).toEqual({
      capability: 'dshremote.v1',
      op: 'sessions.snapshot',
      init: { params: { sessionId: 'session-1', maxMessages: 20 } },
    })
  })

  it('rejects malformed list results, unknown session fields and inconsistent pagination', async () => {
    const bad = [
      { sessions: 'no' },
      { sessions: [session({ sessionId: 'bad id' })] },
      { sessions: [session({ title: 1 })] },
      { sessions: [session({ updatedAt: 'now' })] },
      { sessions: [session({ running: 'yes' })] },
      { sessions: [session({ extra: true })] },
      { limit: 51 },
      { offset: -1 },
      { hasMore: false, nextOffset: 1 },
      { nextOffset: 0 },
      { generatedAtMs: 'soon' },
    ]
    for (const patch of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome({ result: listResult(patch), streams: {} })
      const error = await rejectionOf(() => client.list())
      expect(error).toBeInstanceOf(ClientError)
      expect((error as ClientError).code).toBe('client.protocol_error')
    }
  })

  it('rejects unknown kinds, malformed messages and mismatched snapshot sessions', async () => {
    const bad = [
      { sessionId: 'session-other' },
      { cursor: -1 },
      { hasMore: 1 },
      { messages: 'no' },
      { messages: [message({ kind: 'invented' })] },
      { messages: [message({ extra: 1 })] },
      { messages: [message({ seq: 1.5 })] },
      { messages: [message({ toolCalls: [1] })] },
      { messages: [message({ attachments: { images: 1, files: -1 } })] },
      { messages: [message({ attachments: { images: 1, files: 0, extra: 1 } })] },
      { generatedAtMs: 'soon' },
    ]
    for (const patch of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome({ result: snapshotResult(patch), streams: {} })
      const error = await rejectionOf(() => client.snapshot('session-1'))
      expect(error).toBeInstanceOf(ClientError)
      expect((error as ClientError).code).toBe('client.protocol_error')
    }
  })

  it('rejects invalid arguments before sending a request', async () => {
    const { connection, client } = scripted()
    await expect(client.list(0)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.list(20, -1)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.snapshot('')).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.snapshot('bad id')).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.snapshot('session-1', 51)).rejects.toMatchObject({
      code: 'client.protocol_error',
    })
    expect(connection.calls).toEqual([])
  })

  it('propagates server errors unchanged', async () => {
    const { connection, client } = scripted()
    const serverError = new ClientError('dshremote.unavailable', 'DSH unavailable', true)
    connection.enqueueError(serverError)
    await expect(client.list()).rejects.toBe(serverError)
  })
})
