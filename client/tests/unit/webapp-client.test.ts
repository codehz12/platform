import { describe, expect, it } from 'vitest'
import { WebappClient } from '../../src/capabilities/webapp'
import { ScriptedConnection, rejectionOf } from './support/capabilities'
import { ClientError } from '../../src/protocol/errors'

function openResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    viewId: 'wa-view-1',
    appId: 'dsh',
    origin: 'https://app.example.test:8443',
    bootstrapPath: '/__platform/bootstrap',
    appPath: '/',
    audience: 'https://app.example.test:8443',
    token: 'bootstrap-token-secret',
    expiresAtMs: 1_900_000_000_000,
    ...overrides,
  }
}

function scripted() {
  const connection = new ScriptedConnection()
  return { connection, client: new WebappClient(connection) }
}

describe('WebappClient', () => {
  it('lists apps and validates ready/unavailable states', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome({
      result: {
        apps: [
          { appId: 'dsh', name: 'DSH Web', pluginId: 'dsh', state: 'ready' },
          { appId: 'other', name: '', pluginId: 'other', state: 'unavailable', workspaceId: 'ws-1' },
        ],
      },
      streams: {},
    })
    await expect(client.list()).resolves.toEqual({
      apps: [
        { appId: 'dsh', name: 'DSH Web', pluginId: 'dsh', state: 'ready' },
        { appId: 'other', name: '', pluginId: 'other', state: 'unavailable', workspaceId: 'ws-1' },
      ],
    })
    expect(connection.calls).toEqual([{ capability: 'webapp.v1', op: 'list' }])
  })

  it('opens and renews with validated results and passes params', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome({ result: openResult(), streams: {} })
    connection.enqueueOutcome({ result: openResult({ viewId: 'wa-view-1', token: 'rotated' }), streams: {} })
    await expect(client.open('dsh')).resolves.toMatchObject({ viewId: 'wa-view-1', appId: 'dsh' })
    await expect(client.renew('wa-view-1')).resolves.toMatchObject({ viewId: 'wa-view-1', token: 'rotated' })
    expect(connection.calls).toEqual([
      { capability: 'webapp.v1', op: 'open', init: { params: { appId: 'dsh' } } },
      { capability: 'webapp.v1', op: 'renew', init: { params: { viewId: 'wa-view-1' } } },
    ])
  })

  it('closes a view and validates the boolean result', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome({ result: { closed: true }, streams: {} })
    await expect(client.close('wa-view-1')).resolves.toEqual({ closed: true })
    expect(connection.calls[0]).toMatchObject({
      capability: 'webapp.v1',
      op: 'close',
      init: { params: { viewId: 'wa-view-1' } },
    })
  })

  it('rejects malformed open results without exposing the token', async () => {
    const bad = [
      { origin: 'http://app.example.test' },
      { origin: 'https://user@app.example.test' },
      { origin: 'https://app.example.test/path' },
      { origin: 'https://app.example.test/' },
      { audience: 'https://other.example.test' },
      { bootstrapPath: '//evil.example/path' },
      { bootstrapPath: '/ok\\path' },
      { bootstrapPath: 'relative' },
      { appPath: '/bad?x=1' },
      { token: '' },
      { viewId: '' },
      { expiresAtMs: 'soon' },
      { appId: 'other' },
    ]
    for (const patch of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome({ result: openResult(patch), streams: {} })
      const error = await rejectionOf(() => client.open('dsh'))
      expect(error).toBeInstanceOf(ClientError)
      expect((error as ClientError).code).toBe('client.protocol_error')
      expect(String((error as ClientError).message)).not.toContain('bootstrap-token-secret')
    }
  })

  it('rejects malformed list entries and mismatched renew view ids', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome({ result: { apps: [{ appId: 'dsh', name: 'DSH', pluginId: 'dsh', state: 'broken' }] }, streams: {} })
    await expect(client.list()).rejects.toMatchObject({ code: 'client.protocol_error' })

    connection.enqueueOutcome({ result: openResult({ viewId: 'other-view' }), streams: {} })
    await expect(client.renew('wa-view-1')).rejects.toMatchObject({ code: 'client.protocol_error' })
  })

  it('propagates server errors unchanged', async () => {
    const { connection, client } = scripted()
    const serverError = new ClientError('webapp.unavailable', 'DSH is unavailable', true)
    connection.enqueueError(serverError)
    await expect(client.list()).rejects.toBe(serverError)
  })

  it('rejects empty identifiers before sending a request', async () => {
    const { connection, client } = scripted()
    await expect(client.open('')).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.renew('')).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.close('')).rejects.toMatchObject({ code: 'client.protocol_error' })
    expect(connection.calls).toEqual([])
  })
})
