import { describe, expect, it } from 'vitest'
import { HosttermClient } from '../../src/capabilities/hostterm/client'
import { ClientError } from '../../src/protocol/errors'
import {
  ScriptedConnection,
  createFakeStream,
} from './support/capabilities'

describe('HosttermClient', () => {
  it('sends documented envelopes and maps all results', async () => {
    const connection = new ScriptedConnection()
    const hostterm = new HosttermClient(connection)
    const session = {
      instanceId: 'ht-1',
      source: 'tmux' as const,
      name: 'work',
      cwd: '/home/u/work',
      cols: 120,
      rows: 36,
      createdAtMs: 1_766_000_000_000,
      attachedClients: 1,
    }
    connection.enqueueOutcome({ result: { sessions: [session] }, streams: {} })
    await expect(hostterm.list()).resolves.toEqual({ sessions: [session] })

    const output = createFakeStream('st-out', 'server->client', 'hostterm.output')
    const input = createFakeStream('st-in', 'client->server', 'hostterm.input')
    connection.enqueueOutcome({
      result: { cols: 120, rows: 36, attachmentId: 'ha-1' },
      streams: { output, input },
    })
    const attached = await hostterm.attach('ht-1', { cols: 120, rows: 36, viewId: 'v-1' })
    expect(attached).toMatchObject({ cols: 120, rows: 36, attachmentId: 'ha-1' })
    expect(attached.output).toBe(output)
    expect(attached.input).toBe(input)

    connection.enqueueOutcome({ result: { cols: 100, rows: 30 }, streams: {} })
    await expect(hostterm.resize('ht-1', 'ha-1', 100, 30)).resolves.toEqual({
      cols: 100,
      rows: 30,
    })
    connection.enqueueOutcome({ result: { detached: true }, streams: {} })
    await expect(hostterm.detach('ht-1', 'ha-1')).resolves.toEqual({ detached: true })

    expect(connection.calls).toEqual([
      { capability: 'hostterm.v1', op: 'list' },
      {
        capability: 'hostterm.v1',
        op: 'attach',
        init: {
          instanceId: 'ht-1',
          viewId: 'v-1',
          params: { cols: 120, rows: 36 },
        },
      },
      {
        capability: 'hostterm.v1',
        op: 'resize',
        init: { instanceId: 'ht-1', params: { attachmentId: 'ha-1', cols: 100, rows: 30 } },
      },
      {
        capability: 'hostterm.v1',
        op: 'detach',
        init: { instanceId: 'ht-1', params: { attachmentId: 'ha-1' } },
      },
    ])
  })

  it('rejects malformed hostterm results as client.protocol_error', async () => {
    const connection = new ScriptedConnection()
    const hostterm = new HosttermClient(connection)
    connection.enqueueOutcome({ result: { sessions: [{ instanceId: 'ht-1', source: 'screen', name: 'x', cols: 80, rows: 24 }] }, streams: {} })
    await expect(hostterm.list()).resolves.toMatchObject({ sessions: [{ instanceId: 'ht-1' }] })

    connection.enqueueOutcome({ result: { sessions: [{ instanceId: 'ht-1', source: 'kitty', name: 'x', cols: 80, rows: 24 }] }, streams: {} })
    await expect(hostterm.list()).rejects.toBeInstanceOf(ClientError)

    connection.enqueueOutcome({ result: { cols: 80, rows: 24 }, streams: {} })
    await expect(hostterm.attach('ht-1')).rejects.toMatchObject({ code: 'client.protocol_error' })
  })
})
