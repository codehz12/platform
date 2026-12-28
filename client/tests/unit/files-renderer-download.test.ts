// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'

import type { RendererIncomingFrame } from '../../src/renderers'
import type { CryptoLike } from '../../src/renderers/files/crypto'
import type { FsEntry } from '../../src/renderers/files/parse'
import {
  FakeRendererStream,
  FilesHarness,
  bytes,
  downloadOutcome,
  filesTestCrypto,
  flushAsync,
  listOutcome,
  sha256,
  waitFor,
  type FilesHarnessOptions,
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

function fileEntry(name: string, size: number): FsEntry {
  return { name, kind: 'file', size, mtimeMs: 1_766_000_000_000 }
}

function frame(seq: number, payload: Uint8Array, digest?: string): RendererIncomingFrame {
  return {
    seq,
    mode: 'delta',
    content: 'fs.chunk',
    payload,
    ...(digest !== undefined ? { digest } : {}),
  }
}

function validFrame(seq: number, payload: Uint8Array): RendererIncomingFrame {
  return frame(seq, payload, sha256(payload))
}

describe('FilesRenderer downloads', () => {
  it('downloads via the entry button, verifies digests, reports ack progress, saves a Blob and cleans up', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('file.bin', 5)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') {
        return downloadOutcome(5, 1_700_000_000_000, stream, 'src/file.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    harness.click('download', 'file.bin')
    await flushAsync()

    expect(harness.requestsOf('download')).toHaveLength(1)
    expect(harness.requestsOf('download')[0].init).toEqual({
      instanceId: 'fs-1',
      target: 'src',
      params: { path: 'src/file.bin', offset: 0 },
    })
    expect(harness.taskRows()).toHaveLength(1)
    expect(harness.taskRows()[0].dataset.taskKind).toBe('download')

    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    stream.emitAck(1, 2)
    let row = harness.taskRows()[0]
    expect(row?.dataset.received).toBe('2')
    expect(row?.dataset.confirmed).toBe('2')
    expect(row?.textContent).toContain('已接收 2/5 字节')
    expect(row?.textContent).toContain('已确认 2 字节')
    expect(harness.saved).toHaveLength(0)

    await stream.emitFrame(validFrame(2, bytes(3, 4, 5)))
    stream.emitAck(2, 5)
    row = harness.taskRows()[0]
    expect(row?.dataset.received).toBe('5')
    expect(row?.dataset.confirmed).toBe('5')

    stream.emitEnded()
    await waitFor(
      () => harness.saved.length === 1 && harness.taskRows().length === 0,
      50,
      'download save was not triggered',
    )

    expect(harness.saved).toHaveLength(1)
    expect(harness.saved[0].name).toBe('file.bin')
    expect(harness.saved[0].blob.size).toBe(5)
    expect(new Uint8Array(await harness.saved[0].blob.arrayBuffer())).toEqual(
      new Uint8Array([1, 2, 3, 4, 5]),
    )
    expect(harness.statusText()).toBe('已保存：file.bin')
    expect(harness.errorText()).toBe('')
    expect(harness.requestsOf('download')).toHaveLength(1)
    expect(harness.requestsOf('upload')).toHaveLength(0)
  })

  it('resolves an incoming frame only after its digest has been verified and stored', async () => {
    const pendingDigests: Array<() => void> = []
    const gatedCrypto: CryptoLike = {
      subtle: {
        digest: (algorithm: string, data: Uint8Array): Promise<ArrayBuffer> => {
          const real = filesTestCrypto.subtle
          if (!real) return Promise.reject(new Error('no subtle crypto'))
          const result = real.digest(algorithm, data)
          return new Promise<ArrayBuffer>((resolve, reject) => {
            pendingDigests.push(() => {
              result.then(resolve, reject)
            })
          })
        },
      },
    }
    const harness = setup({ target: 'src', crypto: gatedCrypto })
    const entry = fileEntry('gated.bin', 4)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') return downloadOutcome(4, 1000, stream, 'src/gated.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    expect(harness.requestsOf('download')).toHaveLength(1)

    let frameSettled = false
    const framePromise = stream.emitFrame(validFrame(1, bytes(1, 2, 3, 4))) as Promise<void>
    void framePromise.then(() => {
      frameSettled = true
    })
    await flushAsync()
    expect(frameSettled).toBe(false)
    expect(pendingDigests).toHaveLength(1)
    // Not stored yet: the frame is still waiting for verification.
    expect(harness.taskRows()[0]?.dataset.received).toBe('0')

    pendingDigests.shift()?.()
    await framePromise
    await flushAsync()
    expect(frameSettled).toBe(true)
    expect(harness.taskRows()[0]?.dataset.received).toBe('4')

    stream.emitAck(1, 4)
    stream.emitEnded()
    await downloadPromise
    expect(harness.saved).toHaveLength(1)
    expect(new Uint8Array(await harness.saved[0].blob.arrayBuffer())).toEqual(
      new Uint8Array([1, 2, 3, 4]),
    )
  })

  it('rejects a bad frame digest without saving or acknowledging it', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('bad.bin', 4)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') return downloadOutcome(4, 1000, stream, 'src/bad.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await expect(
      stream.emitFrame(frame(1, bytes(1, 2, 3, 4), '0'.repeat(64))) as Promise<void>,
    ).rejects.toThrow('SHA-256')
    await downloadPromise

    expect(harness.saved).toHaveLength(0)
    expect(harness.taskRows()).toHaveLength(1)
    expect(harness.taskRows()[0].dataset.taskStatus).toBe('error')
    expect(harness.taskRows()[0].textContent).toContain('校验失败')
    expect(stream.detachCalls).toBe(1)
  })

  it('fails without saving when the frame count does not match the declared size', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('short.bin', 5)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') return downloadOutcome(5, 1000, stream, 'src/short.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2, 3, 4)))
    stream.emitAck(1, 4)
    stream.emitEnded()
    await downloadPromise

    expect(harness.saved).toHaveLength(0)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('大小不一致')
    expect(row?.textContent).toContain('已接收')
  })

  it('fails without saving when the end frame carries an error', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('end-error.bin', 2)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') return downloadOutcome(2, 1000, stream, 'src/end-error.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    stream.emitAck(1, 2)
    stream.emitEnded({
      error: { code: 'fs.io', message: 'read failed', retryable: true },
    })
    await downloadPromise

    expect(harness.saved).toHaveLength(0)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('fs.io')
    expect(row?.textContent).toContain('read failed')
  })

  it('resumes after onExpired with the received byte count as the new offset and saves the full file', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('resume.bin', 5)
    const first = new FakeRendererStream('st-down-1', 'server->client', 'fs.chunk')
    const second = new FakeRendererStream('st-down-2', 'server->client', 'fs.chunk')
    let downloadCalls = 0
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') {
        downloadCalls += 1
        if (downloadCalls === 1) {
          return downloadOutcome(5, 1000, first, 'src/resume.bin')
        }
        expect(init?.params).toEqual({ path: 'src/resume.bin', offset: 2 })
        return downloadOutcome(5, 1000, second, 'src/resume.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await first.emitFrame(validFrame(1, bytes(1, 2)))
    first.emitAck(1, 2)
    first.emitExpired({ code: 'stream.expired', message: 'expired', retryable: true })
    await waitFor(
      () => harness.requestsOf('download').length === 2,
      50,
      'download resume request was not issued',
    )
    await flushAsync()
    expect(first.detachCalls).toBe(1)

    await second.emitFrame(validFrame(1, bytes(3, 4, 5)))
    second.emitAck(1, 3)
    second.emitEnded()
    await downloadPromise

    expect(harness.requestsOf('download')).toHaveLength(2)
    expect(harness.saved).toHaveLength(1)
    expect(harness.saved[0].blob.size).toBe(5)
    expect(new Uint8Array(await harness.saved[0].blob.arrayBuffer())).toEqual(
      new Uint8Array([1, 2, 3, 4, 5]),
    )
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.errorText()).toBe('')
  })

  it('stops without splicing when the file changed across a resume and the user declines restarting', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('changed.bin', 5)
    const first = new FakeRendererStream('st-down-1', 'server->client', 'fs.chunk')
    const second = new FakeRendererStream('st-down-2', 'server->client', 'fs.chunk')
    let downloadCalls = 0
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') {
        downloadCalls += 1
        if (downloadCalls === 1) {
          return downloadOutcome(5, 1000, first, 'src/changed.bin')
        }
        expect(init?.params).toEqual({ path: 'src/changed.bin', offset: 2 })
        return downloadOutcome(6, 2000, second, 'src/changed.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    harness.window.queueConfirm(false)
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await first.emitFrame(validFrame(1, bytes(1, 2)))
    first.emitExpired({ code: 'stream.expired', message: 'expired', retryable: true })
    await downloadPromise

    expect(harness.requestsOf('download')).toHaveLength(2)
    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.window.confirmCalls[0]).toContain('文件已发生变化')
    expect(second.detachCalls).toBe(1)
    expect(harness.saved).toHaveLength(0)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('文件已发生变化')
    expect(harness.taskRows()).toHaveLength(1)
  })

  it('restarts from offset 0 when the user accepts re-downloading a changed file', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('changed.bin', 5)
    const first = new FakeRendererStream('st-down-1', 'server->client', 'fs.chunk')
    const second = new FakeRendererStream('st-down-2', 'server->client', 'fs.chunk')
    const third = new FakeRendererStream('st-down-3', 'server->client', 'fs.chunk')
    const offsets: number[] = []
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') {
        const offset = Number(init?.params?.offset)
        offsets.push(offset)
        if (offsets.length === 1) {
          return downloadOutcome(5, 1000, first, 'src/changed.bin')
        }
        if (offsets.length === 2) {
          expect(offset).toBe(2)
          return downloadOutcome(6, 2000, second, 'src/changed.bin')
        }
        expect(offset).toBe(0)
        return downloadOutcome(6, 2000, third, 'src/changed.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    harness.window.queueConfirm(true)
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await first.emitFrame(validFrame(1, bytes(1, 2)))
    first.emitExpired({ code: 'stream.expired', message: 'expired', retryable: true })
    await waitFor(
      () => harness.requestsOf('download').length === 3,
      50,
      'changed-file restart request was not issued',
    )
    await flushAsync()
    expect(offsets).toEqual([0, 2, 0])
    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(second.detachCalls).toBe(1)

    const newContent = new Uint8Array([9, 9, 9, 9, 9, 9])
    await third.emitFrame(validFrame(1, newContent.slice(0, 3)))
    await third.emitFrame(validFrame(2, newContent.slice(3)))
    third.emitAck(2, 6)
    third.emitEnded()
    await downloadPromise

    expect(harness.saved).toHaveLength(1)
    expect(harness.saved[0].blob.size).toBe(6)
    expect(new Uint8Array(await harness.saved[0].blob.arrayBuffer())).toEqual(newContent)
    expect(harness.taskRows()).toHaveLength(0)
  })

  it('cancels a download: detaches the stream, discards the buffer and never saves', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('cancel.bin', 4)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') return downloadOutcome(4, 1000, stream, 'src/cancel.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    expect(harness.taskRows()[0]?.dataset.received).toBe('2')

    harness.click('cancel-task')
    await flushAsync()
    await downloadPromise

    expect(stream.detachCalls).toBe(1)
    expect(harness.saved).toHaveLength(0)
    expect(harness.taskRows()).toHaveLength(0)
    expect(harness.statusText()).toBe('已取消下载')
    expect(harness.requestsOf('download')).toHaveLength(1)
  })

  it('detaches active download streams on unmount without saving or calling server cancel', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('unmount.bin', 4)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') return downloadOutcome(4, 1000, stream, 'src/unmount.bin')
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const downloadPromise = harness.renderer.downloadEntry(entry)
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    await harness.renderer.unmount()
    await downloadPromise

    expect(stream.detachCalls).toBe(1)
    expect(harness.saved).toHaveLength(0)
    expect(harness.container.childNodes).toHaveLength(0)
    expect(harness.connection.listenerCount()).toBe(0)
    expect(harness.window.confirmCalls).toHaveLength(0)
    expect(harness.requests.map((request) => request.op)).toEqual(['list', 'download'])
  })

  it('runs multiple downloads independently without blocking each other', async () => {
    const harness = setup({ target: 'src' })
    const entryA = fileEntry('a.bin', 2)
    const entryB = fileEntry('b.bin', 2)
    const streamA = new FakeRendererStream('st-down-a', 'server->client', 'fs.chunk')
    const streamB = new FakeRendererStream('st-down-b', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op, init) => {
      if (op === 'list') return listOutcome('src', [entryA, entryB], null)
      if (op === 'download') {
        return init?.params?.path === 'src/a.bin'
          ? downloadOutcome(2, 1000, streamA, 'src/a.bin')
          : downloadOutcome(2, 1000, streamB, 'src/b.bin')
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    const promiseA = harness.renderer.downloadEntry(entryA)
    const promiseB = harness.renderer.downloadEntry(entryB)
    let settledA = false
    void promiseA.then(() => {
      settledA = true
    })
    await flushAsync()
    expect(harness.requestsOf('download')).toHaveLength(2)
    expect(harness.taskRows()).toHaveLength(2)

    await streamB.emitFrame(validFrame(1, bytes(2, 2)))
    streamB.emitEnded()
    await promiseB
    expect(harness.saved).toHaveLength(1)
    expect(harness.saved[0].name).toBe('b.bin')
    expect(settledA).toBe(false)
    expect(harness.taskRows()).toHaveLength(1)

    await streamA.emitFrame(validFrame(1, bytes(1, 1)))
    streamA.emitEnded()
    await promiseA

    expect(harness.saved.map((saved) => saved.name)).toEqual(['b.bin', 'a.bin'])
    expect(harness.taskRows()).toHaveLength(0)
  })

  it('fails a download with a malformed result and detaches the returned stream', async () => {
    const harness = setup({ target: 'src' })
    const entry = fileEntry('malformed.bin', 2)
    const stream = new FakeRendererStream('st-down', 'server->client', 'fs.chunk')
    harness.requestHandler = (_capability, op) => {
      if (op === 'list') return listOutcome('src', [entry], null)
      if (op === 'download') {
        return { result: { path: 'src/malformed.bin', mtimeMs: 1000 }, streams: { data: stream } }
      }
      throw new Error(`unexpected ${op}`)
    }
    await harness.mount()

    await harness.renderer.downloadEntry(entry)

    expect(harness.saved).toHaveLength(0)
    expect(stream.detachCalls).toBe(1)
    const row = harness.taskRows()[0]
    expect(row?.dataset.taskStatus).toBe('error')
    expect(row?.textContent).toContain('格式异常')
  })
})
