import { describe, expect, it } from 'vitest'
import type { AuthClient } from '../../src/auth/auth-client'
import { FsClient } from '../../src/capabilities/fs/client'
import { PtyClient } from '../../src/capabilities/pty/client'
import { createConnection, type RequestOutcome } from '../../src/transport/connection'
import type { Transport } from '../../src/transport/ws-transport'
import {
  ScriptedConnection,
  createFakeStream,
  type RecordedCall,
} from './support/capabilities'

const RUNNING = {
  instanceId: 'pty-1',
  state: 'running' as const,
  cwd: 'src',
  cols: 80,
  rows: 24,
  createdAtMs: 1_766_000_000_000,
}

describe('capability -> Connection.request call chain', () => {
  it('PtyClient forwards every operation and maps real results', async () => {
    const connection = new ScriptedConnection()
    const pty = new PtyClient(connection)
    const output = createFakeStream('st-out', 'server->client', 'pty.output')
    const input = createFakeStream('st-in', 'client->server', 'pty.input')

    connection.enqueueOutcome({ result: { ...RUNNING }, streams: {} })
    await expect(pty.create({ cwd: 'src', cols: 100, rows: 30 })).resolves.toEqual(
      RUNNING,
    )
    connection.enqueueOutcome({ result: { instances: [RUNNING] }, streams: {} })
    await expect(pty.list()).resolves.toEqual({ instances: [RUNNING] })
    connection.enqueueOutcome({
      result: { cols: 80, rows: 24 },
      streams: { output, input },
    })
    await expect(
      pty.attach('pty-1', { cols: 80, rows: 24, viewId: 'view-1' }),
    ).resolves.toMatchObject({ cols: 80, rows: 24, output, input })
    connection.enqueueOutcome({ result: { cols: 120, rows: 40 }, streams: {} })
    await expect(pty.resize('pty-1', 120, 40)).resolves.toEqual({ cols: 120, rows: 40 })
    connection.enqueueOutcome({ result: { stopped: true }, streams: {} })
    await expect(pty.stop('pty-1')).resolves.toEqual({ stopped: true })

    expect(connection.calls).toEqual([
      {
        capability: 'pty.v1',
        op: 'create',
        init: { params: { cwd: 'src', cols: 100, rows: 30 } },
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
        init: { instanceId: 'pty-1', params: { cols: 120, rows: 40 } },
      },
      {
        capability: 'pty.v1',
        op: 'stop',
        init: { instanceId: 'pty-1' },
      },
    ])
  })

  it('FsClient forwards every operation with envelope instanceId and payload', async () => {
    const connection = new ScriptedConnection()
    const fs = new FsClient(connection)
    const payload = new Uint8Array([1, 2, 3])
    const download = createFakeStream('st-dl', 'server->client', 'fs.chunk')
    const upload = createFakeStream('st-ul', 'client->server', 'fs.chunk')

    const cases: Array<{
      run: () => Promise<unknown>
      outcome: RequestOutcome
      expected: unknown
      call: RecordedCall
    }> = [
      {
        run: () => fs.instances(),
        outcome: {
          result: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
          streams: {},
        },
        expected: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
        call: { capability: 'fs.v1', op: 'instances' },
      },
      {
        run: () => fs.list('fs-1', { path: 'src', limit: 50 }),
        outcome: {
          result: { path: 'src', entries: [], nextCursor: null },
          streams: {},
        },
        expected: { path: 'src', entries: [], nextCursor: null },
        call: {
          capability: 'fs.v1',
          op: 'list',
          init: { instanceId: 'fs-1', params: { path: 'src', limit: 50 } },
        },
      },
      {
        run: () => fs.stat('fs-1', { path: 'src/a.txt' }),
        outcome: {
          result: { path: 'src/a.txt', kind: 'file', size: 1, mtimeMs: 2 },
          streams: {},
        },
        expected: { path: 'src/a.txt', kind: 'file', size: 1, mtimeMs: 2 },
        call: {
          capability: 'fs.v1',
          op: 'stat',
          init: { instanceId: 'fs-1', params: { path: 'src/a.txt' } },
        },
      },
      {
        run: () => fs.read('fs-1', { path: 'src/a.txt', offset: 4, limit: 8 }),
        outcome: {
          result: {
            path: 'src/a.txt',
            size: 5,
            mtimeMs: 2,
            offset: 4,
          },
          payload,
          streams: {},
        },
        expected: {
          path: 'src/a.txt',
          size: 5,
          mtimeMs: 2,
          offset: 4,
          payload,
        },
        call: {
          capability: 'fs.v1',
          op: 'read',
          init: {
            instanceId: 'fs-1',
            params: { path: 'src/a.txt', offset: 4, limit: 8 },
          },
        },
      },
      {
        run: () => fs.write('fs-1', { path: 'src/a.txt', overwrite: false }, payload),
        outcome: {
          result: { path: 'src/a.txt', size: 3, mtimeMs: 2 },
          streams: {},
        },
        expected: { path: 'src/a.txt', size: 3, mtimeMs: 2 },
        call: {
          capability: 'fs.v1',
          op: 'write',
          init: {
            instanceId: 'fs-1',
            params: { path: 'src/a.txt', overwrite: false },
            payload,
          },
        },
      },
      {
        run: () => fs.mkdir('fs-1', { path: 'src/new' }),
        outcome: { result: {}, streams: {} },
        expected: undefined,
        call: {
          capability: 'fs.v1',
          op: 'mkdir',
          init: { instanceId: 'fs-1', params: { path: 'src/new' } },
        },
      },
      {
        run: () => fs.rename('fs-1', { from: 'src/a.txt', to: 'src/b.txt' }),
        outcome: { result: {}, streams: {} },
        expected: undefined,
        call: {
          capability: 'fs.v1',
          op: 'rename',
          init: {
            instanceId: 'fs-1',
            params: { from: 'src/a.txt', to: 'src/b.txt' },
          },
        },
      },
      {
        run: () => fs.remove('fs-1', { path: 'src/old', recursive: true }),
        outcome: { result: {}, streams: {} },
        expected: undefined,
        call: {
          capability: 'fs.v1',
          op: 'remove',
          init: {
            instanceId: 'fs-1',
            params: { path: 'src/old', recursive: true },
          },
        },
      },
      {
        run: () => fs.download('fs-1', { path: 'src/a.txt', offset: 10 }),
        outcome: {
          result: { path: 'src/a.txt', size: 3, mtimeMs: 2 },
          streams: { data: download },
        },
        expected: { path: 'src/a.txt', size: 3, mtimeMs: 2, data: download },
        call: {
          capability: 'fs.v1',
          op: 'download',
          init: { instanceId: 'fs-1', params: { path: 'src/a.txt', offset: 10 } },
        },
      },
      {
        run: () =>
          fs.upload('fs-1', {
            path: 'src/up.bin',
            size: 3,
            overwrite: true,
            uploadId: 'up-1',
          }),
        outcome: {
          result: { uploadId: 'up-1', path: 'src/up.bin', offset: 0, size: 3 },
          streams: { data: upload },
        },
        expected: {
          uploadId: 'up-1',
          path: 'src/up.bin',
          offset: 0,
          size: 3,
          data: upload,
        },
        call: {
          capability: 'fs.v1',
          op: 'upload',
          init: {
            instanceId: 'fs-1',
            params: { path: 'src/up.bin', size: 3, overwrite: true, uploadId: 'up-1' },
          },
        },
      },
      {
        run: () => fs.uploadCommit('fs-1', { uploadId: 'up-1' }),
        outcome: {
          result: { path: 'src/up.bin', size: 3, mtimeMs: 2 },
          streams: {},
        },
        expected: { path: 'src/up.bin', size: 3, mtimeMs: 2 },
        call: {
          capability: 'fs.v1',
          op: 'uploadCommit',
          init: { instanceId: 'fs-1', params: { uploadId: 'up-1' } },
        },
      },
      {
        run: () => fs.uploadCancel('fs-1', { uploadId: 'up-1' }),
        outcome: { result: {}, streams: {} },
        expected: undefined,
        call: {
          capability: 'fs.v1',
          op: 'uploadCancel',
          init: { instanceId: 'fs-1', params: { uploadId: 'up-1' } },
        },
      },
    ]

    for (const entry of cases) {
      connection.calls.length = 0
      connection.enqueueOutcome(entry.outcome)
      await expect(entry.run()).resolves.toEqual(entry.expected)
      expect(connection.calls).toEqual([entry.call])
    }
    expect(Array.from(payload)).toEqual([1, 2, 3])
  })

  it('Connection.request rejects client.not_connected before the handshake starts a transport', async () => {
    const transport: Transport = {
      send: () => {
        throw new Error('transport.send must not be reached before the handshake')
      },
      close: () => undefined,
      onOpen: () => () => undefined,
      onMessage: () => () => undefined,
      onClose: () => () => undefined,
      onError: () => () => undefined,
    }
    const auth: AuthClient = {
      readDeviceId: () => undefined,
      pair: async () => undefined,
      ensureToken: async () => ({ token: 'test-token', expiresAtMs: 0 }),
      invalidateToken: () => undefined,
      state: () => 'unpaired',
    }
    const transportUrls: string[] = []
    const connection = createConnection({
      url: 'wss://example.test/ws',
      auth,
      transport: (url) => {
        transportUrls.push(url)
        return transport
      },
      autoConnect: false,
    })

    expect(connection.status).toBe('disconnected')
    expect(transportUrls).toEqual([])
    await expect(connection.request('pty.v1', 'list')).rejects.toMatchObject({
      code: 'client.not_connected',
    })
    expect(transportUrls).toEqual([])
    expect(connection.status).toBe('disconnected')
  })
})
