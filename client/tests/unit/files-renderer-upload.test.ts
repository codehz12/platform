// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'

import { DEFAULT_LIMITS } from '../../src/protocol/limits'
import type { RendererRequestOutcome } from '../../src/renderers'
import {
  FakeRendererStream,
  FilesHarness,
  concatBytes,
  flushAsync,
  listOutcome,
  makeFile,
  sha256,
  waitFor,
  type FilesHarnessOptions,
  uploadOutcome,
} from './support/files-fakes'

const harnesses: FilesHarness[] = []

function setup(options: FilesHarnessOptions = {}): FilesHarness {
  const harness = new FilesHarness(options)
  harnesses.push(harness)
  return harness
}

afterEach(async () => {
  while (harnesses.length > 0) {
    const harness = harnesses.pop()
    if (harness) await harness.unmount()
  }
})

function limitsWithMaxPayload(maxPayload: number) {
  return { ...DEFAULT_LIMITS, maxPayload }
}

function commitOk(size: number, path: string): RendererRequestOutcome {
  return { result: { path, size, mtimeMs: 1 }, streams: {} }
}

const PAYLOAD = Uint8Array.from({ length: 10 }, (_, index) => index)

describe('FilesRenderer uploads', () => {
  it('waits for reconnect after the native file picker before starting an upload', async () => {
    const harness = setup({ target: 'src', connectionStatus: 'reconnecting' })
    const file = makeFile('after-picker.bin', PAYLOAD)
    let entries: unknown[] = []
    const stream = new FakeRendererStream('st-picker', 'client->server', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', entries, null)
      if (op === 'upload') return uploadOutcome('up-picker', 0, file.size, stream, 'src/after-picker.bin')
      if (op === 'uploadCommit') {
        entries = [{ name: 'after-picker.bin', kind: 'file', size: file.size, mtimeMs: 1 }]
        return commitOk(file.size, 'src/after-picker.bin')
      }
      throw new Error(`unexpected ${op}`)
    }

    await harness.mount()
    const upload = harness.renderer.uploadFiles([file])
    await flushAsync()
    expect(harness.requestsOf('upload')).toHaveLength(0)

    harness.connection.emit('ready')
    await waitFor(() => harness.requestsOf('upload').length === 1)
    await upload
    expect(harness.requestsOf('upload')).toHaveLength(1)
    expect(harness.requestsOf('upload')[0]?.init?.params).toMatchObject({
      path: 'src/after-picker.bin',
      size: file.size,
    })
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
  })

  it('chunks by maxPayload with SHA-256 digests and commits only after end + drain + refresh', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(3),
    })
    const file = makeFile('a.bin', PAYLOAD)
    let entries: unknown[] = []
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      eventLog: harness.events,
    })
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', entries, null)
      if (op === 'upload') {
        return uploadOutcome('up-1', 0, file.size, stream, 'src/a.bin')
      }
      if (op === 'uploadCommit') {
        entries = [{ name: 'a.bin', kind: 'file', size: file.size, mtimeMs: 1 }]
        return commitOk(file.size, 'src/a.bin')
      }
      throw new Error(`unexpected ${op}: ${JSON.stringify(init?.params)}`)
    }

    await harness.mount()
    await harness.renderer.uploadFiles([file])

    const uploadInit = harness.lastRequest('upload')?.init
    expect(uploadInit).toEqual({
      instanceId: 'fs-1',
      target: 'src',
      params: { path: 'src/a.bin', size: 10, overwrite: false },
    })
    expect(harness.lastRequest('uploadCommit')?.init).toEqual({
      instanceId: 'fs-1',
      target: 'src',
      params: { uploadId: 'up-1' },
    })

    expect(stream.writes.map((call) => call.payload.length)).toEqual([3, 3, 3, 1])
    expect(concatBytes(stream.writes.map((call) => call.payload))).toEqual(PAYLOAD)
    for (const call of stream.writes) {
      expect(call.digest).toMatch(/^[0-9a-f]{64}$/)
      expect(call.digest).toBe(sha256(call.payload))
    }
    expect(stream.endCalls).toBe(1)
    expect(stream.drainCalls).toBe(1)
    expect(stream.detachCalls).toBe(0)

    const ordered = harness.events.filter((event) =>
      ['write', 'end', 'drain', 'request:uploadCommit'].includes(event),
    )
    expect(ordered).toEqual([
      'write',
      'write',
      'write',
      'write',
      'end',
      'drain',
      'request:uploadCommit',
    ])
    expect(harness.requests.map((request) => request.op)).toEqual([
      'list',
      'upload',
      'uploadCommit',
      'list',
    ])
    expect(harness.lastRequest('list')?.init?.params).toEqual({ path: 'src' })
    expect(harness.entryNames()).toEqual(['a.bin'])
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.statusText()).toBe('已上传：a.bin')
    expect(harness.errorText()).toBe('')
  })

  it('shows sent/confirmed progress and does not commit until drain confirms', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('p.bin', new Uint8Array([1, 2, 3, 4]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      autoWrite: false,
      autoDrain: false,
      eventLog: harness.events,
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      if (op === 'uploadCommit') return commitOk(file.size, 'src/p.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()

    expect(stream.writes).toHaveLength(1)
    expect(stream.writes[0].settled).toBe(false)
    let row = harness.taskRows()[0]
    expect(row?.dataset.taskKind).toBe('upload')
    expect(row?.dataset.sent).toBe('0')
    expect(row?.dataset.confirmed).toBe('0')
    expect(row?.textContent).toContain('已发送 0/4 字节')

    stream.releaseWrite(0)
    await flushAsync()
    row = harness.taskRows()[0]
    expect(row?.dataset.sent).toBe('4')
    expect(row?.dataset.confirmed).toBe('0')
    expect(row?.textContent).toContain('已发送 4/4 字节')
    expect(stream.endCalls).toBe(1)
    expect(stream.drainCalls).toBe(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    expect(harness.events).not.toContain('request:uploadCommit')

    stream.emitAck(1, 4)
    row = harness.taskRows()[0]
    expect(row?.dataset.confirmed).toBe('4')
    expect(row?.textContent).toContain('已确认 4 字节')
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)

    stream.releaseDrain()
    await uploadPromise
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
    expect(harness.taskRows()).toHaveLength(0)
  })

  it('asks before overwriting on fs.exists and retries with overwrite=true', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(8),
    })
    const file = makeFile('exists.txt', new Uint8Array([9, 8, 7]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    let uploadCalls = 0
    let entries: unknown[] = [{ name: 'exists.txt', kind: 'file', size: 1, mtimeMs: 1 }]
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', entries, null)
      if (op === 'upload') {
        uploadCalls += 1
        if (uploadCalls === 1) {
          throw { code: 'fs.exists', message: 'already exists', retryable: false }
        }
        expect(init?.params).toMatchObject({ overwrite: true })
        return uploadOutcome('up-1', 0, file.size, stream, 'src/exists.txt')
      }
      if (op === 'uploadCommit') {
        entries = [{ name: 'exists.txt', kind: 'file', size: file.size, mtimeMs: 2 }]
        return commitOk(file.size, 'src/exists.txt')
      }
      throw new Error(`unexpected ${op}`)
    }
    harness.window.queueConfirm(true)
    await harness.mount()

    await harness.renderer.uploadFiles([file])

    const uploads = harness.requestsOf('upload')
    expect(uploads).toHaveLength(2)
    expect(uploads[0].init?.params).toEqual({
      path: 'src/exists.txt',
      size: 3,
      overwrite: false,
    })
    expect(uploads[1].init?.params).toEqual({
      path: 'src/exists.txt',
      size: 3,
      overwrite: true,
    })
    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.window.confirmCalls[0]).toContain('src/exists.txt')
    expect(stream.writes).toHaveLength(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
    expect(harness.entryNames()).toEqual(['exists.txt'])
    expect(harness.taskRows()).toHaveLength(0)
  })

  it('never overwrites when the user declines the conflict confirmation', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(8),
    })
    const file = makeFile('exists.txt', new Uint8Array([1]))
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        throw { code: 'fs.exists', message: 'already exists', retryable: false }
      }
      throw new Error(`unexpected ${op}`)
    }
    harness.window.queueConfirm(false)
    await harness.mount()

    await harness.renderer.uploadFiles([file])

    expect(harness.requestsOf('upload')).toHaveLength(1)
    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.statusText()).toContain('未覆盖')
  })

  it('resumes with uploadId and the server offset after onExpired, sending only later chunks to the new stream', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('r.bin', new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7]))
    const first = new FakeRendererStream('st-up-1', 'client->server', 'fs.chunk', {
      autoWrite: false,
      eventLog: harness.events,
    })
    const second = new FakeRendererStream('st-up-2', 'client->server', 'fs.chunk', {
      eventLog: harness.events,
    })
    let entries: unknown[] = []
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', entries, null)
      if (op === 'upload') {
        if (init?.params?.uploadId === undefined) {
          return uploadOutcome('up-1', 0, file.size, first, 'src/r.bin')
        }
        expect(init?.params).toEqual({
          path: 'src/r.bin',
          size: 8,
          overwrite: false,
          uploadId: 'up-1',
        })
        return uploadOutcome('up-1', 4, file.size, second, 'src/r.bin')
      }
      if (op === 'uploadCommit') {
        entries = [{ name: 'r.bin', kind: 'file', size: file.size, mtimeMs: 1 }]
        return commitOk(file.size, 'src/r.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    expect(first.writes).toHaveLength(1)
    first.releaseWrite(0)
    first.emitExpired({ code: 'stream.expired', message: 'expired', retryable: true })
    await uploadPromise

    expect(harness.requestsOf('upload')).toHaveLength(2)
    expect(first.writes).toHaveLength(1)
    expect(first.detachCalls).toBe(1)
    expect(second.writes.map((call) => call.payload)).toEqual([new Uint8Array([4, 5, 6, 7])])
    expect(second.writes[0].digest).toBe(sha256(new Uint8Array([4, 5, 6, 7])))
    expect(second.endCalls).toBe(1)
    expect(second.drainCalls).toBe(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
    expect(harness.requestsOf('uploadCommit')[0].init?.params).toEqual({
      uploadId: 'up-1',
    })
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.entryNames()).toEqual(['r.bin'])
  })

  it('resumes from the server offset after a write failure', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('w.bin', new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7]))
    const first = new FakeRendererStream('st-up-1', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    const second = new FakeRendererStream('st-up-2', 'client->server', 'fs.chunk')
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        if (init?.params?.uploadId === undefined) {
          return uploadOutcome('up-1', 0, file.size, first)
        }
        return uploadOutcome('up-1', 4, file.size, second)
      }
      if (op === 'uploadCommit') return commitOk(file.size, 'src/w.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    expect(first.writes).toHaveLength(1)
    first.releaseWrite(0)
    await flushAsync()
    expect(first.writes).toHaveLength(2)
    first.failWrite(1, new Error('connection lost'))
    await uploadPromise

    const uploads = harness.requestsOf('upload')
    expect(uploads).toHaveLength(2)
    expect(uploads[1].init?.params).toMatchObject({
      uploadId: 'up-1',
      size: 8,
      overwrite: false,
    })
    expect(first.detachCalls).toBe(1)
    expect(second.writes.map((call) => call.payload)).toEqual([new Uint8Array([4, 5, 6, 7])])
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
    expect(harness.taskRows()).toHaveLength(0)
  })

  it('resumes after uploadCommit reports fs.size_mismatch, then commits successfully', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('s.bin', new Uint8Array([1, 2, 3, 4]))
    const first = new FakeRendererStream('st-up-1', 'client->server', 'fs.chunk')
    const second = new FakeRendererStream('st-up-2', 'client->server', 'fs.chunk')
    let uploadCalls = 0
    let commitCalls = 0
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        uploadCalls += 1
        if (uploadCalls === 1) return uploadOutcome('up-1', 0, file.size, first)
        expect(init?.params).toMatchObject({ uploadId: 'up-1' })
        return uploadOutcome('up-1', 0, file.size, second)
      }
      if (op === 'uploadCommit') {
        commitCalls += 1
        if (commitCalls === 1) {
          throw { code: 'fs.size_mismatch', message: 'missing bytes', retryable: true }
        }
        return commitOk(file.size, 'src/s.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    await harness.renderer.uploadFiles([file])

    expect(harness.requestsOf('upload')).toHaveLength(2)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(2)
    expect(first.writes).toHaveLength(1)
    expect(second.writes).toHaveLength(1)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.errorText()).toBe('')
  })

  it('keeps fs.size_mismatch visible when the recovery attempt later fails', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('s.bin', new Uint8Array([1, 2, 3, 4]))
    const first = new FakeRendererStream('st-up-1', 'client->server', 'fs.chunk')
    let uploadCalls = 0
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        uploadCalls += 1
        if (uploadCalls === 1) return uploadOutcome('up-1', 0, file.size, first)
        throw { code: 'fs.upload_mismatch', message: 'params differ', retryable: false }
      }
      if (op === 'uploadCommit') {
        throw { code: 'fs.size_mismatch', message: 'missing bytes', retryable: true }
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    await harness.renderer.uploadFiles([file])

    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('fs.size_mismatch')
    expect(row?.textContent).toContain('fs.upload_mismatch')
    expect(row?.textContent).toContain('params differ')
  })

  it('fails an upload with a malformed result and detaches the returned stream', async () => {
    const harness = setup({ target: 'src' })
    const file = makeFile('bad-result.bin', new Uint8Array([1]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        return { result: { uploadId: 'up-1' }, streams: { data: stream } }
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    await harness.renderer.uploadFiles([file])

    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    expect(stream.detachCalls).toBe(1)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('格式异常')
  })

  it('reports fs.hash_mismatch on commit without automatically restarting', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(8),
    })
    const file = makeFile('h.bin', new Uint8Array([1, 2, 3]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      if (op === 'uploadCommit') {
        throw { code: 'fs.hash_mismatch', message: 'digest mismatch', retryable: false }
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    await harness.renderer.uploadFiles([file])

    expect(harness.requestsOf('upload')).toHaveLength(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
    expect(harness.requestsOf('list')).toHaveLength(1)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('fs.hash_mismatch')
    expect(row?.textContent).toContain('digest mismatch')
    expect(row?.querySelector('button[data-action="dismiss-task"]')).not.toBeNull()
    expect(harness.window.confirmCalls).toHaveLength(0)
    expect(harness.errorText()).toBe('')
  })

  it.each([
    { code: 'fs.upload_not_found', message: 'upload gone' },
    { code: 'fs.upload_mismatch', message: 'parameters differ' },
  ])('reports $code when a resume request fails', async ({ code, message }) => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('n.bin', new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        if (init?.params?.uploadId !== undefined) {
          throw { code, message, retryable: false }
        }
        return uploadOutcome('up-1', 0, file.size, stream)
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    stream.releaseWrite(0)
    stream.emitExpired({ code: 'stream.expired', message: 'expired', retryable: true })
    await uploadPromise

    expect(harness.requestsOf('upload')).toHaveLength(2)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain(code)
    expect(row?.textContent).toContain(message)
  })

  it('starts uploads from the toolbar through host.files.pick({multiple:true})', async () => {
    const fileA = makeFile('one.txt', new Uint8Array([1, 1, 1]))
    const fileB = makeFile('two.txt', new Uint8Array([2, 2, 2]))
    const streamA = new FakeRendererStream('st-a', 'client->server', 'fs.chunk')
    const streamB = new FakeRendererStream('st-b', 'client->server', 'fs.chunk')
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(8),
      pick: async () => [fileA, fileB],
    })
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        return init?.params?.path === 'src/one.txt'
          ? uploadOutcome('up-a', 0, fileA.size, streamA, 'src/one.txt')
          : uploadOutcome('up-b', 0, fileB.size, streamB, 'src/two.txt')
      }
      if (op === 'uploadCommit') return commitOk(3, 'src/x.txt')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    harness.click('upload')
    await waitFor(
      () =>
        harness.requestsOf('uploadCommit').length === 2 &&
        harness.taskRows().length === 0,
      50,
      'toolbar uploads did not complete',
    )

    expect(harness.pickCalls).toEqual([{ multiple: true }])
    expect(harness.requestsOf('upload').map((r) => r.init?.params?.path)).toEqual([
      'src/one.txt',
      'src/two.txt',
    ])
    expect(streamA.writes).toHaveLength(1)
    expect(streamB.writes).toHaveLength(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(2)
    expect(harness.errorText()).toBe('')
  })

  it('shows a Host API pick error without creating upload tasks', async () => {
    const harness = setup({
      target: 'src',
      pick: async () => {
        throw { code: 'host.unavailable', message: 'picker unavailable', retryable: false }
      },
    })
    await harness.mount()
    harness.click('upload')
    await flushAsync()

    expect(harness.pickCalls).toEqual([{ multiple: true }])
    expect(harness.requestsOf('upload')).toHaveLength(0)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.errorText()).toContain('host.unavailable')
    expect(harness.errorText()).toContain('picker unavailable')
  })

  it('cancels an upload: detaches the stream, calls uploadCancel and stops the runner', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('c.bin', new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      autoWrite: false,
      eventLog: harness.events,
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      if (op === 'uploadCancel') return { result: {}, streams: {} }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    expect(harness.taskRows()).toHaveLength(1)
    expect(harness.button('cancel-task')).toBeDefined()

    harness.click('cancel-task')
    await flushAsync()
    await uploadPromise

    expect(harness.requestsOf('uploadCancel')).toHaveLength(1)
    expect(harness.requestsOf('uploadCancel')[0].init?.params).toEqual({
      uploadId: 'up-1',
    })
    expect(stream.detachCalls).toBe(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.statusText()).toBe('已取消上传')
    expect(harness.errorText()).toBe('')
    const detachIndex = harness.events.indexOf('detach')
    const cancelIndex = harness.events.indexOf('request:uploadCancel')
    expect(detachIndex).toBeGreaterThanOrEqual(0)
    expect(cancelIndex).toBeGreaterThan(detachIndex)
  })

  it('skips uploadCancel when the connection is not ready, but still stops locally', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('c.bin', new Uint8Array([0, 1, 2, 3]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    harness.connection.emit('reconnecting')
    harness.click('cancel-task')
    await flushAsync()
    await uploadPromise

    expect(harness.requestsOf('uploadCancel')).toHaveLength(0)
    expect(stream.detachCalls).toBe(1)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.statusText()).toContain('保留期')
  })

  it('detaches and cancels a late upload-start response after the user already cancelled', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('late.bin', new Uint8Array([1, 2, 3, 4]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    let resolveUpload!: (outcome: RendererRequestOutcome) => void
    const pendingUpload = new Promise<RendererRequestOutcome>((resolve) => {
      resolveUpload = resolve
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return pendingUpload
      if (op === 'uploadCancel') return { result: {}, streams: {} }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    expect(harness.requestsOf('upload')).toHaveLength(1)
    harness.click('cancel-task')
    await flushAsync()
    await uploadPromise
    // uploadId was not known at cancel time.
    expect(harness.requestsOf('uploadCancel')).toHaveLength(0)

    resolveUpload(uploadOutcome('up-late', 0, file.size, stream, 'src/late.bin'))
    await waitFor(
      () => harness.requestsOf('uploadCancel').length === 1,
      50,
      'late upload was not cancelled on the server',
    )

    expect(harness.requestsOf('uploadCancel')[0].init?.params).toEqual({
      uploadId: 'up-late',
    })
    expect(stream.detachCalls).toBe(1)
    expect(harness.taskRows()).toHaveLength(0)
  })

  it('cancels a late upload-start response with uploadCancel after a confirmed unmount', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('late-unmount.bin', new Uint8Array([1, 2, 3, 4]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    let resolveUpload!: (outcome: RendererRequestOutcome) => void
    const pendingUpload = new Promise<RendererRequestOutcome>((resolve) => {
      resolveUpload = resolve
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return pendingUpload
      if (op === 'uploadCancel') return { result: {}, streams: {} }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    harness.window.queueConfirm(true)
    await harness.renderer.unmount()
    await uploadPromise
    expect(harness.requestsOf('uploadCancel')).toHaveLength(0)

    resolveUpload(
      uploadOutcome('up-late', 0, file.size, stream, 'src/late-unmount.bin'),
    )
    await waitFor(
      () => harness.requestsOf('uploadCancel').length === 1,
      50,
      'late upload after unmount was not cancelled on the server',
    )

    expect(harness.requestsOf('uploadCancel')[0].init?.params).toEqual({
      uploadId: 'up-late',
    })
    expect(stream.detachCalls).toBe(1)
    expect(harness.container.childNodes).toHaveLength(0)
  })

  it('cancels on unmount only after confirmation, detaching streams and calling uploadCancel', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('u.bin', new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      if (op === 'uploadCancel') return { result: {}, streams: {} }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()
    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    harness.window.queueConfirm(true)

    await harness.renderer.unmount()
    await uploadPromise

    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.window.confirmCalls[0]).toContain('上传')
    expect(harness.requestsOf('uploadCancel')).toHaveLength(1)
    expect(harness.requestsOf('uploadCancel')[0].init?.params).toEqual({
      uploadId: 'up-1',
    })
    expect(stream.detachCalls).toBe(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    expect(harness.connection.listenerCount()).toBe(0)
    expect(harness.container.childNodes).toHaveLength(0)
    expect(harness.renderer.getCurrentPath()).toBe('')
  })

  it('on a declined unmount confirmation, still cancels locally without uploadCancel', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('u.bin', new Uint8Array([0, 1, 2, 3]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()
    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    harness.window.queueConfirm(false)

    await harness.renderer.unmount()
    await uploadPromise

    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.requestsOf('uploadCancel')).toHaveLength(0)
    expect(stream.detachCalls).toBe(1)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(0)
    expect(harness.container.childNodes).toHaveLength(0)
  })

  it('runs multiple upload tasks independently without blocking each other', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const fileA = makeFile('a.bin', new Uint8Array([1, 1, 1, 1]))
    const fileB = makeFile('b.bin', new Uint8Array([2, 2, 2, 2]))
    const streamA = new FakeRendererStream('st-a', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    const streamB = new FakeRendererStream('st-b', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        return init?.params?.path === 'src/a.bin'
          ? uploadOutcome('up-a', 0, fileA.size, streamA, 'src/a.bin')
          : uploadOutcome('up-b', 0, fileB.size, streamB, 'src/b.bin')
      }
      if (op === 'uploadCommit') return commitOk(4, 'src/x.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([fileA, fileB])
    let settled = false
    void uploadPromise.then(() => {
      settled = true
    })
    await flushAsync()

    expect(harness.requestsOf('upload')).toHaveLength(2)
    expect(streamA.writes).toHaveLength(1)
    expect(streamB.writes).toHaveLength(1)
    expect(harness.taskRows()).toHaveLength(2)

    streamA.releaseWrite(0)
    await flushAsync()
    expect(settled).toBe(false)
    let remaining = harness.taskRows()
    expect(remaining).toHaveLength(1)
    expect(remaining[0].textContent).toContain('b.bin')

    streamB.releaseWrite(0)
    await uploadPromise
    remaining = harness.taskRows()
    expect(remaining).toHaveLength(0)
    expect(harness.requestsOf('uploadCommit')).toHaveLength(2)
  })

  it('retries a resume request after a transient connection loss and finishes from the server offset', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(4),
    })
    const file = makeFile('net.bin', new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7]))
    const first = new FakeRendererStream('st-up-1', 'client->server', 'fs.chunk', {
      autoWrite: false,
    })
    const second = new FakeRendererStream('st-up-2', 'client->server', 'fs.chunk')
    let uploadCalls = 0
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') {
        uploadCalls += 1
        if (uploadCalls === 1) return uploadOutcome('up-1', 0, file.size, first)
        if (uploadCalls === 2) {
          harness.connection.emit('reconnecting')
          throw {
            code: 'client.connection_lost',
            message: 'connection lost; request outcome is unknown',
            retryable: true,
          }
        }
        expect(init?.params).toMatchObject({ uploadId: 'up-1', overwrite: false })
        return uploadOutcome('up-1', 4, file.size, second)
      }
      if (op === 'uploadCommit') return commitOk(file.size, 'src/net.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await flushAsync()
    first.releaseWrite(0)
    first.emitExpired({ code: 'stream.expired', message: 'expired', retryable: true })
    await waitFor(
      () => harness.requestsOf('upload').length === 2,
      50,
      'resume request was not sent after stream expiry',
    )
    expect(harness.connection.status).toBe('reconnecting')
    harness.connection.emit('ready')
    await uploadPromise

    expect(harness.requestsOf('upload')).toHaveLength(3)
    expect(harness.requestsOf('upload')[1]?.init?.params).toMatchObject({
      uploadId: 'up-1',
    })
    expect(second.writes.map((call) => call.payload)).toEqual([new Uint8Array([4, 5, 6, 7])])
    expect(harness.requestsOf('uploadCommit')).toHaveLength(1)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.errorText()).toBe('')
  })

  it('retries uploadCommit after a transient connection loss with the same uploadId', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(8),
    })
    const file = makeFile('commit.bin', new Uint8Array([1, 2, 3]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    let commitCalls = 0
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      if (op === 'uploadCommit') {
        commitCalls += 1
        if (commitCalls === 1) {
          harness.connection.emit('reconnecting')
          throw {
            code: 'client.connection_lost',
            message: 'connection lost; request outcome is unknown',
            retryable: true,
          }
        }
        return commitOk(file.size, 'src/commit.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const uploadPromise = harness.renderer.uploadFiles([file])
    await waitFor(() => commitCalls === 1, 50, 'first commit was not sent')
    expect(harness.connection.status).toBe('reconnecting')
    harness.connection.emit('ready')
    await uploadPromise

    // Commit is idempotent server-side, so the data stream must not restart.
    expect(harness.requestsOf('upload')).toHaveLength(1)
    const commits = harness.requestsOf('uploadCommit')
    expect(commits).toHaveLength(2)
    expect(commits[1]?.init?.params).toEqual({ uploadId: 'up-1' })
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.errorText()).toBe('')
  })

  it('best-effort cancels server upload state when a task fails', async () => {
    const harness = setup({
      target: 'src',
      limits: limitsWithMaxPayload(8),
    })
    const file = makeFile('fail.bin', new Uint8Array([1, 2, 3]))
    const stream = new FakeRendererStream('st-up', 'client->server', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [], null)
      if (op === 'upload') return uploadOutcome('up-1', 0, file.size, stream)
      if (op === 'uploadCommit') {
        throw { code: 'fs.hash_mismatch', message: 'digest mismatch', retryable: false }
      }
      if (op === 'uploadCancel') return { result: {}, streams: {} }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    await harness.renderer.uploadFiles([file])
    await waitFor(
      () => harness.requestsOf('uploadCancel').length === 1,
      50,
      'failed upload left server state without best-effort cancel',
    )

    expect(harness.requestsOf('uploadCancel')[0]?.init?.params).toEqual({
      uploadId: 'up-1',
    })
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('fs.hash_mismatch')
    expect(harness.errorText()).toBe('')
  })

})
