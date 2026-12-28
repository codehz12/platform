import { describe, expect, it } from 'vitest'
import { WorkspacesClient } from '../../src/capabilities/workspaces/client'
import { ClientError } from '../../src/protocol/errors'
import {
  ScriptedConnection,
  rejectionOf,
} from './support/capabilities'

const HOME = {
  workspaceId: 'ws-home',
  label: 'Home',
  state: 'available' as const,
  scopes: ['fs.read', 'fs.write', 'pty.exec'],
}

const MISSING = {
  workspaceId: 'ws-legacy',
  label: 'Old',
  state: 'missing' as const,
  scopes: ['fs.read'],
}

function expectProtocolError(error: unknown): void {
  expect(error).toBeInstanceOf(ClientError)
  expect(error).toMatchObject({ code: 'client.protocol_error', retryable: false })
  expect((error as ClientError).details?.operation).toBe('platform.v1/workspaces.list')
}

describe('WorkspacesClient', () => {
  it('lists platform.v1 workspaces in server order and maps all fields', async () => {
    const connection = new ScriptedConnection()
    const workspaces = new WorkspacesClient(connection)
    connection.enqueueOutcome({ result: { workspaces: [HOME, MISSING] }, streams: {} })

    await expect(workspaces.list()).resolves.toEqual({ workspaces: [HOME, MISSING] })
    expect(connection.calls).toEqual([
      { capability: 'platform.v1', op: 'workspaces.list' },
    ])
  })

  it('accepts an empty workspace registry result', async () => {
    const connection = new ScriptedConnection()
    const workspaces = new WorkspacesClient(connection)
    connection.enqueueOutcome({ result: { workspaces: [] }, streams: {} })
    await expect(workspaces.list()).resolves.toEqual({ workspaces: [] })
  })

  it('rejects malformed workspace results as client.protocol_error', async () => {
    const cases: Array<[string, unknown]> = [
      ['missing result', { streams: {} }],
      ['workspaces not an array', { result: { workspaces: {} }, streams: {} }],
      ['item not an object', { result: { workspaces: [null] }, streams: {} }],
      [
        'missing workspaceId',
        { result: { workspaces: [{ label: 'Home', state: 'available', scopes: [] }] }, streams: {} },
      ],
      [
        'invalid workspaceId format',
        { result: { workspaces: [{ workspaceId: 'Home', label: 'Home', state: 'available', scopes: [] }] }, streams: {} },
      ],
      [
        'missing label',
        { result: { workspaces: [{ workspaceId: 'ws-home', state: 'available', scopes: [] }] }, streams: {} },
      ],
      [
        'empty label',
        { result: { workspaces: [{ workspaceId: 'ws-home', label: '', state: 'available', scopes: [] }] }, streams: {} },
      ],
      [
        'unknown state',
        { result: { workspaces: [{ workspaceId: 'ws-home', label: 'Home', state: 'broken', scopes: [] }] }, streams: {} },
      ],
      [
        'scopes not an array',
        { result: { workspaces: [{ workspaceId: 'ws-home', label: 'Home', state: 'available', scopes: 'fs.read' }] }, streams: {} },
      ],
      [
        'non-string scope',
        { result: { workspaces: [{ workspaceId: 'ws-home', label: 'Home', state: 'available', scopes: [1] }] }, streams: {} },
      ],
    ]
    for (const [name, outcome] of cases) {
      const connection = new ScriptedConnection()
      const client = new WorkspacesClient(connection)
      connection.enqueueOutcome(outcome as never)
      const error = await rejectionOf(() => client.list())
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error)
    }
  })
})
