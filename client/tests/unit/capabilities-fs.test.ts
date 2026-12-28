import { describe, expect, it } from 'vitest'
import {
  FsClient,
  type FsEntry,
  type FsListParams,
  type FsUploadParams,
} from '../../src/capabilities/fs/client'
import { ClientError } from '../../src/protocol/errors'
import type { ProtoError } from '../../src/protocol/types'
import type { RequestOutcome } from '../../src/transport/connection'
import {
  ScriptedConnection,
  createFakeStream,
  rejectionOf,
} from './support/capabilities'

const INSTANCE = { instanceId: 'fs-1', label: 'workspace' }
const FILE_ENTRY: FsEntry = {
  name: 'main.c',
  kind: 'file',
  size: 1024,
  mtimeMs: 1_766_000_000_000,
}
const DIR_ENTRY: FsEntry = {
  name: 'include',
  kind: 'dir',
  mtimeMs: 1_766_000_000_100,
}

const SHA = 'a'.repeat(64)

function setup(): { connection: ScriptedConnection; fs: FsClient } {
  const connection = new ScriptedConnection()
  return { connection, fs: new FsClient(connection) }
}

function expectProtocolError(error: unknown, operation: string): void {
  expect(error).toBeInstanceOf(ClientError)
  expect(error).toMatchObject({ code: 'client.protocol_error', retryable: false })
  expect((error as ClientError).details?.operation).toBe(operation)
}

function listOutcome(result: Record<string, unknown>): RequestOutcome {
  return { result, streams: {} }
}

describe('FsClient', () => {
  it('maps P1 workspaceId and scopes on fs.instances while keeping the P0 shape accepted', async () => {
    const { connection, fs } = setup()
    const scoped = {
      instanceId: 'fs-home',
      label: 'Home',
      workspaceId: 'ws-home',
      scopes: ['fs.read', 'fs.write'],
    }
    connection.enqueueOutcome({ result: { instances: [scoped, INSTANCE] }, streams: {} })
    await expect(fs.instances()).resolves.toEqual({ instances: [scoped, INSTANCE] })
    expect(connection.calls).toEqual([{ capability: 'fs.v1', op: 'instances' }])
  })

  it('sends the documented envelopes, maps results, and leaves write payload untouched', async () => {
    const { connection, fs } = setup()
    const download = createFakeStream('st-dl', 'server->client', 'fs.chunk')
    const upload = createFakeStream('st-ul', 'client->server', 'fs.chunk')
    const payload = new Uint8Array([1, 2, 3])

    connection.enqueueOutcome({ result: { instances: [INSTANCE] }, streams: {} })
    await expect(fs.instances()).resolves.toEqual({ instances: [INSTANCE] })

    connection.enqueueOutcome({
      result: { path: 'src', entries: [FILE_ENTRY, DIR_ENTRY], nextCursor: 'cur-2' },
      streams: {},
    })
    await expect(
      fs.list('fs-1', { path: 'src', cursor: 'cur-1', limit: 50 }),
    ).resolves.toEqual({
      path: 'src',
      entries: [FILE_ENTRY, DIR_ENTRY],
      nextCursor: 'cur-2',
    })

    connection.enqueueOutcome({
      result: { path: 'src/a.txt', kind: 'file', size: 1024, mtimeMs: 1_766_000_000_000 },
      streams: {},
    })
    await expect(fs.stat('fs-1', { path: 'src/a.txt' })).resolves.toEqual({
      path: 'src/a.txt',
      kind: 'file',
      size: 1024,
      mtimeMs: 1_766_000_000_000,
    })

    connection.enqueueOutcome({
      result: {
        path: 'src/a.txt',
        size: 1234,
        mtimeMs: 1_766_000_000_000,
        offset: 4,
      },
      payload,
      streams: {},
    })
    const read = await fs.read('fs-1', { path: 'src/a.txt', offset: 4, limit: 8 })
    expect(read).toEqual({
      path: 'src/a.txt',
      size: 1234,
      mtimeMs: 1_766_000_000_000,
      offset: 4,
      payload,
    })
    expect(read.payload).toBe(payload)

    connection.enqueueOutcome({
      result: { path: 'src/a.txt', size: 3, mtimeMs: 1_766_000_000_000 },
      streams: {},
    })
    await expect(
      fs.write('fs-1', { path: 'src/a.txt', overwrite: false }, payload),
    ).resolves.toEqual({
      path: 'src/a.txt',
      size: 3,
      mtimeMs: 1_766_000_000_000,
    })

    connection.enqueueOutcome({ result: {}, streams: {} })
    await expect(fs.mkdir('fs-1', { path: 'src/new' })).resolves.toBeUndefined()

    connection.enqueueOutcome({ result: {}, streams: {} })
    await expect(
      fs.rename('fs-1', { from: 'src/a.txt', to: 'src/b.txt', overwrite: true }),
    ).resolves.toBeUndefined()

    connection.enqueueOutcome({ result: {}, streams: {} })
    await expect(
      fs.remove('fs-1', { path: 'src/old', recursive: true }),
    ).resolves.toBeUndefined()

    connection.enqueueOutcome({
      result: { path: 'src/a.txt', size: 1234, mtimeMs: 1_766_000_000_000 },
      streams: { data: download },
    })
    const downloaded = await fs.download('fs-1', { path: 'src/a.txt', offset: 10 })
    expect(downloaded.path).toBe('src/a.txt')
    expect(downloaded.size).toBe(1234)
    expect(downloaded.mtimeMs).toBe(1_766_000_000_000)
    expect(downloaded.data).toBe(download)

    connection.enqueueOutcome({
      result: {
        uploadId: 'up-1',
        path: 'src/up.bin',
        offset: 0,
        size: 3,
      },
      streams: { data: upload },
    })
    const uploaded = await fs.upload('fs-1', {
      path: 'src/up.bin',
      size: 3,
      sha256: SHA,
      overwrite: true,
      uploadId: 'up-1',
    })
    expect(uploaded.uploadId).toBe('up-1')
    expect(uploaded.path).toBe('src/up.bin')
    expect(uploaded.offset).toBe(0)
    expect(uploaded.size).toBe(3)
    expect(uploaded.data).toBe(upload)

    connection.enqueueOutcome({
      result: { path: 'src/up.bin', size: 3, mtimeMs: 1_766_000_000_000 },
      streams: {},
    })
    await expect(fs.uploadCommit('fs-1', { uploadId: 'up-1' })).resolves.toEqual({
      path: 'src/up.bin',
      size: 3,
      mtimeMs: 1_766_000_000_000,
    })

    connection.enqueueOutcome({ result: {}, streams: {} })
    await expect(fs.uploadCancel('fs-1', { uploadId: 'up-1' })).resolves.toBeUndefined()

    expect(connection.calls).toEqual([
      { capability: 'fs.v1', op: 'instances' },
      {
        capability: 'fs.v1',
        op: 'list',
        init: {
          instanceId: 'fs-1',
          params: { path: 'src', cursor: 'cur-1', limit: 50 },
        },
      },
      {
        capability: 'fs.v1',
        op: 'stat',
        init: { instanceId: 'fs-1', params: { path: 'src/a.txt' } },
      },
      {
        capability: 'fs.v1',
        op: 'read',
        init: {
          instanceId: 'fs-1',
          params: { path: 'src/a.txt', offset: 4, limit: 8 },
        },
      },
      {
        capability: 'fs.v1',
        op: 'write',
        init: {
          instanceId: 'fs-1',
          params: { path: 'src/a.txt', overwrite: false },
          payload,
        },
      },
      {
        capability: 'fs.v1',
        op: 'mkdir',
        init: { instanceId: 'fs-1', params: { path: 'src/new' } },
      },
      {
        capability: 'fs.v1',
        op: 'rename',
        init: {
          instanceId: 'fs-1',
          params: { from: 'src/a.txt', to: 'src/b.txt', overwrite: true },
        },
      },
      {
        capability: 'fs.v1',
        op: 'remove',
        init: {
          instanceId: 'fs-1',
          params: { path: 'src/old', recursive: true },
        },
      },
      {
        capability: 'fs.v1',
        op: 'download',
        init: { instanceId: 'fs-1', params: { path: 'src/a.txt', offset: 10 } },
      },
      {
        capability: 'fs.v1',
        op: 'upload',
        init: {
          instanceId: 'fs-1',
          params: {
            path: 'src/up.bin',
            size: 3,
            sha256: SHA,
            overwrite: true,
            uploadId: 'up-1',
          },
        },
      },
      {
        capability: 'fs.v1',
        op: 'uploadCommit',
        init: { instanceId: 'fs-1', params: { uploadId: 'up-1' } },
      },
      {
        capability: 'fs.v1',
        op: 'uploadCancel',
        init: { instanceId: 'fs-1', params: { uploadId: 'up-1' } },
      },
    ])

    expect(connection.calls[4]?.init?.payload).toBe(payload)
    expect(Array.from(payload)).toEqual([1, 2, 3])
  })

  it('keeps instanceId out of params and forwards only meaningful optional fields', async () => {
    const { connection, fs } = setup()
    const upload = createFakeStream('st-ul', 'client->server', 'fs.chunk')

    connection.enqueueOutcome(
      listOutcome({ path: 'src', entries: [], nextCursor: null }),
    )
    await fs.list('fs-1', {
      path: 'src',
      instanceId: 'must-not-leak',
      extra: true,
    } as unknown as FsListParams)

    connection.enqueueOutcome({
      result: { uploadId: 'up-1', path: 'src/up.bin', offset: 0, size: 0 },
      streams: { data: upload },
    })
    await fs.upload('fs-1', {
      path: 'src/up.bin',
      size: 0,
      sha256: undefined,
      overwrite: undefined,
      uploadId: undefined,
      instanceId: 'must-not-leak',
      extra: true,
    } as unknown as FsUploadParams)

    expect(connection.calls).toEqual([
      {
        capability: 'fs.v1',
        op: 'list',
        init: { instanceId: 'fs-1', params: { path: 'src' } },
      },
      {
        capability: 'fs.v1',
        op: 'upload',
        init: { instanceId: 'fs-1', params: { path: 'src/up.bin', size: 0 } },
      },
    ])
  })

  it('read keeps raw bytes and uses an empty Uint8Array when payload is absent', async () => {
    const { connection, fs } = setup()
    const result = { path: 'src/a.txt', size: 0, mtimeMs: 1, offset: 0 }

    connection.enqueueOutcome({ result, streams: {} })
    const empty = await fs.read('fs-1', { path: 'src/a.txt' })
    expect(empty.payload).toBeInstanceOf(Uint8Array)
    expect(empty.payload.byteLength).toBe(0)

    const bytes = new Uint8Array([0, 255, 10])
    connection.enqueueOutcome({ result, payload: bytes, streams: {} })
    const raw = await fs.read('fs-1', { path: 'src/a.txt' })
    expect(raw.payload).toBe(bytes)
    expect(Array.from(raw.payload)).toEqual([0, 255, 10])
  })

  it('returns void without requiring result fields for mkdir/rename/remove/uploadCancel', async () => {
    const { connection, fs } = setup()
    const operations: Array<() => Promise<void>> = [
      () => fs.mkdir('fs-1', { path: 'src/new' }),
      () => fs.rename('fs-1', { from: 'a', to: 'b' }),
      () => fs.remove('fs-1', { path: 'a' }),
      () => fs.uploadCancel('fs-1', { uploadId: 'up-1' }),
    ]
    for (const run of operations) {
      connection.enqueueOutcome({ result: null, streams: {} })
      await expect(run()).resolves.toBeUndefined()
    }
    expect(connection.calls).toHaveLength(4)
  })

  it('rejects malformed instances and list results as client.protocol_error', async () => {
    const instanceCases: Array<[string, unknown]> = [
      ['missing result', { streams: {} }],
      ['instances not an array', { result: { instances: {} }, streams: {} }],
      ['item not an object', { result: { instances: [null] }, streams: {} }],
      [
        'instanceId empty',
        { result: { instances: [{ instanceId: '', label: 'x' }] }, streams: {} },
      ],
      [
        'label missing',
        { result: { instances: [{ instanceId: 'fs-1' }] }, streams: {} },
      ],
      [
        'label non-string',
        { result: { instances: [{ instanceId: 'fs-1', label: 1 }] }, streams: {} },
      ],
      [
        'invalid workspaceId',
        {
          result: { instances: [{ instanceId: 'fs-1', label: 'x', workspaceId: 'ws-' }] },
          streams: {},
        },
      ],
      [
        'scopes not an array',
        {
          result: { instances: [{ instanceId: 'fs-1', label: 'x', workspaceId: 'ws-1', scopes: 'fs.read' }] },
          streams: {},
        },
      ],
      [
        'non-string scope',
        {
          result: { instances: [{ instanceId: 'fs-1', label: 'x', workspaceId: 'ws-1', scopes: ['fs.read', 2] }] },
          streams: {},
        },
      ],
    ]
    for (const [name, outcome] of instanceCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() => fs.instances())
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/instances')
      expect(connection.calls, name).toHaveLength(1)
    }

    const listCases: Array<[string, RequestOutcome]> = [
      ['path missing', listOutcome({ entries: [], nextCursor: null })],
      ['path non-string', listOutcome({ path: 1, entries: [], nextCursor: null })],
      ['entries not an array', listOutcome({ path: 'src', entries: {}, nextCursor: null })],
      ['entry not an object', listOutcome({ path: 'src', entries: [null], nextCursor: null })],
      [
        'entry name non-string',
        listOutcome({
          path: 'src',
          entries: [{ ...FILE_ENTRY, name: 1 }],
          nextCursor: null,
        }),
      ],
      [
        'entry kind unknown',
        listOutcome({
          path: 'src',
          entries: [{ ...FILE_ENTRY, kind: 'device' }],
          nextCursor: null,
        }),
      ],
      [
        'file size missing',
        listOutcome({
          path: 'src',
          entries: [{ name: 'a', kind: 'file', mtimeMs: 1 }],
          nextCursor: null,
        }),
      ],
      [
        'file size non-number',
        listOutcome({
          path: 'src',
          entries: [{ ...FILE_ENTRY, size: '1024' }],
          nextCursor: null,
        }),
      ],
      [
        'dir has size',
        listOutcome({
          path: 'src',
          entries: [{ ...DIR_ENTRY, size: 1 }],
          nextCursor: null,
        }),
      ],
      [
        'entry mtime non-number',
        listOutcome({
          path: 'src',
          entries: [{ ...FILE_ENTRY, mtimeMs: 'now' }],
          nextCursor: null,
        }),
      ],
      [
        'nextCursor missing',
        listOutcome({ path: 'src', entries: [], nextCursor: undefined }),
      ],
      [
        'nextCursor non-string',
        listOutcome({ path: 'src', entries: [], nextCursor: 1 }),
      ],
    ]
    for (const [name, outcome] of listCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome)
      const error = await rejectionOf(() => fs.list('fs-1', { path: 'src' }))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/list')
      expect(connection.calls, name).toHaveLength(1)
    }
  })

  it('rejects malformed stat/read/write/uploadCommit results', async () => {
    const statCases: Array<[string, unknown]> = [
      ['path missing', { result: { kind: 'file', mtimeMs: 1 }, streams: {} }],
      ['kind symlink', { result: { path: 'a', kind: 'symlink', mtimeMs: 1 }, streams: {} }],
      [
        'file size non-number',
        { result: { path: 'a', kind: 'file', size: '1', mtimeMs: 1 }, streams: {} },
      ],
      [
        'dir has size',
        { result: { path: 'a', kind: 'dir', size: 1, mtimeMs: 1 }, streams: {} },
      ],
      ['mtime missing', { result: { path: 'a', kind: 'dir' }, streams: {} }],
    ]
    for (const [name, outcome] of statCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() => fs.stat('fs-1', { path: 'a' }))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/stat')
    }

    const readBase = { path: 'a', size: 1, mtimeMs: 1, offset: 0 }
    const readCases: Array<[string, RequestOutcome]> = [
      ['path missing', { result: { ...readBase, path: undefined }, streams: {} }],
      ['size non-number', { result: { ...readBase, size: '1' }, streams: {} }],
      ['mtime non-number', { result: { ...readBase, mtimeMs: 'now' }, streams: {} }],
      ['offset non-number', { result: { ...readBase, offset: '0' }, streams: {} }],
      [
        'payload not bytes',
        {
          result: readBase,
          payload: 'text' as unknown as Uint8Array,
          streams: {},
        },
      ],
    ]
    for (const [name, outcome] of readCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome)
      const error = await rejectionOf(() => fs.read('fs-1', { path: 'a' }))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/read')
    }

    const writeBase = { path: 'a', size: 1, mtimeMs: 1 }
    const writeCases: Array<[string, unknown]> = [
      ['path missing', { result: { ...writeBase, path: undefined }, streams: {} }],
      ['size non-number', { result: { ...writeBase, size: '1' }, streams: {} }],
      ['mtime missing', { result: { path: 'a', size: 1 }, streams: {} }],
    ]
    for (const [name, outcome] of writeCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() =>
        fs.write('fs-1', { path: 'a' }, new Uint8Array([1])),
      )
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/write')
    }

    const commitBase = { path: 'a', size: 1, mtimeMs: 1 }
    const commitCases: Array<[string, unknown]> = [
      ['path missing', { result: { ...commitBase, path: undefined }, streams: {} }],
      ['size non-number', { result: { ...commitBase, size: '1' }, streams: {} }],
      ['mtime non-number', { result: { ...commitBase, mtimeMs: 'now' }, streams: {} }],
    ]
    for (const [name, outcome] of commitCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome as RequestOutcome)
      const error = await rejectionOf(() =>
        fs.uploadCommit('fs-1', { uploadId: 'up-1' }),
      )
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/uploadCommit')
    }
  })

  it('rejects malformed download/upload metadata and stream descriptors', async () => {
    const serverStream = createFakeStream('st-dl', 'server->client', 'fs.chunk')
    const clientStream = createFakeStream('st-ul', 'client->server', 'fs.chunk')
    const wrongDownloadDirection = createFakeStream('st-dl', 'client->server', 'fs.chunk')
    const wrongDownloadContent = createFakeStream('st-dl', 'server->client', 'fs.data')
    const wrongUploadDirection = createFakeStream('st-ul', 'server->client', 'fs.chunk')
    const wrongUploadContent = createFakeStream('st-ul', 'client->server', 'fs.data')

    const downloadResult = { path: 'a', size: 10, mtimeMs: 1 }
    const downloadCases: Array<[string, RequestOutcome]> = [
      [
        'missing data stream',
        { result: downloadResult, streams: {} },
      ],
      [
        'missing streams object',
        { result: downloadResult, streams: undefined } as unknown as RequestOutcome,
      ],
      [
        'wrong data direction',
        { result: downloadResult, streams: { data: wrongDownloadDirection } },
      ],
      [
        'wrong data content',
        { result: downloadResult, streams: { data: wrongDownloadContent } },
      ],
      [
        'path missing',
        { result: { size: 10, mtimeMs: 1 }, streams: { data: serverStream } },
      ],
      [
        'size non-number',
        { result: { path: 'a', size: '10', mtimeMs: 1 }, streams: { data: serverStream } },
      ],
      [
        'mtime missing',
        { result: { path: 'a', size: 10 }, streams: { data: serverStream } },
      ],
    ]
    for (const [name, outcome] of downloadCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome)
      const error = await rejectionOf(() => fs.download('fs-1', { path: 'a' }))
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/download')
      expect(connection.calls, name).toHaveLength(1)
    }

    const uploadResult = { uploadId: 'up-1', path: 'a', offset: 0, size: 10 }
    const uploadCases: Array<[string, RequestOutcome]> = [
      [
        'missing data stream',
        { result: uploadResult, streams: {} },
      ],
      [
        'missing streams object',
        { result: uploadResult, streams: undefined } as unknown as RequestOutcome,
      ],
      [
        'wrong data direction',
        { result: uploadResult, streams: { data: wrongUploadDirection } },
      ],
      [
        'wrong data content',
        { result: uploadResult, streams: { data: wrongUploadContent } },
      ],
      [
        'uploadId empty',
        { result: { ...uploadResult, uploadId: '' }, streams: { data: clientStream } },
      ],
      [
        'uploadId missing',
        { result: { ...uploadResult, uploadId: undefined }, streams: { data: clientStream } },
      ],
      [
        'path missing',
        { result: { ...uploadResult, path: undefined }, streams: { data: clientStream } },
      ],
      [
        'offset non-number',
        { result: { ...uploadResult, offset: '0' }, streams: { data: clientStream } },
      ],
      [
        'size missing',
        { result: { uploadId: 'up-1', path: 'a', offset: 0 }, streams: { data: clientStream } },
      ],
    ]
    for (const [name, outcome] of uploadCases) {
      const { connection, fs } = setup()
      connection.enqueueOutcome(outcome)
      const error = await rejectionOf(() =>
        fs.upload('fs-1', { path: 'a', size: 10 }),
      )
      expect(error, name).toBeInstanceOf(ClientError)
      expectProtocolError(error, 'fs.v1/upload')
      expect(connection.calls, name).toHaveLength(1)
    }
  })

  it('rethrows server ProtoError unchanged for every operation and never retries', async () => {
    const methods: Array<[string, (fs: FsClient) => Promise<unknown>]> = [
      ['instances', (fs) => fs.instances()],
      ['list', (fs) => fs.list('fs-1', { path: 'src' })],
      ['stat', (fs) => fs.stat('fs-1', { path: 'src' })],
      ['read', (fs) => fs.read('fs-1', { path: 'src' })],
      ['write', (fs) => fs.write('fs-1', { path: 'src' }, new Uint8Array([1]))],
      ['mkdir', (fs) => fs.mkdir('fs-1', { path: 'src' })],
      ['rename', (fs) => fs.rename('fs-1', { from: 'a', to: 'b' })],
      ['remove', (fs) => fs.remove('fs-1', { path: 'a' })],
      ['download', (fs) => fs.download('fs-1', { path: 'a' })],
      ['upload', (fs) => fs.upload('fs-1', { path: 'a', size: 1 })],
      ['uploadCommit', (fs) => fs.uploadCommit('fs-1', { uploadId: 'up-1' })],
      ['uploadCancel', (fs) => fs.uploadCancel('fs-1', { uploadId: 'up-1' })],
    ]

    for (const [op, run] of methods) {
      const { connection, fs } = setup()
      const serverError: ProtoError = {
        code: 'fs.not_found',
        message: 'path does not exist',
        retryable: false,
        details: { path: 'a' },
      }
      connection.enqueueError(serverError)
      const error = await rejectionOf(() => run(fs))
      expect(error, op).toBe(serverError)
      expect(connection.calls, op).toHaveLength(1)
      expect(connection.calls[0], op).toMatchObject({ capability: 'fs.v1', op })
    }
  })
})
