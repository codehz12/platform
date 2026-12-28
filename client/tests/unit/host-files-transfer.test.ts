import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  BrowserFiles,
  NATIVE_TRANSFER_CHUNK_SIZE,
  type NativeSaveBridge,
  type NativeTransferBridge,
} from '../../src/host/files'
import { rejectionOf } from './support/capabilities'

class FakeTransferBridge implements NativeTransferBridge {
  beginResult: unknown = 'transfer-1'
  finishResult: unknown = 'ok'
  openResult: unknown = 'ok'
  readonly appendResults = new Map<number, unknown>()
  readonly chunks: Uint8Array[] = []
  readonly beginCalls: Array<{ name: string; mime: string; token: string }> = []
  readonly appendCalls: Array<{ id: string; base64Chunk: string; token: string }> = []
  readonly finishCalls: Array<{ id: string; token: string }> = []
  readonly cancelCalls: Array<{ id: string; token: string }> = []
  readonly openCalls: string[] = []
  cancelThrows = false

  beginTransfer(name: string, mime: string, token: string): string {
    this.beginCalls.push({ name, mime, token })
    if (this.beginResult instanceof Error) throw this.beginResult
    return this.beginResult as string
  }

  appendTransfer(id: string, base64Chunk: string, token: string): string {
    const index = this.appendCalls.length
    this.appendCalls.push({ id, base64Chunk, token })
    this.chunks.push(Uint8Array.from(Buffer.from(base64Chunk, 'base64')))
    const configured = this.appendResults.get(index)
    if (configured instanceof Error) throw configured
    return (configured ?? 'ok') as string
  }

  finishTransfer(id: string, token: string): string {
    this.finishCalls.push({ id, token })
    if (this.finishResult instanceof Error) throw this.finishResult
    return this.finishResult as string
  }

  cancelTransfer(id: string, token: string): void {
    this.cancelCalls.push({ id, token })
    if (this.cancelThrows) throw new Error('cancel failed')
  }

  openTransferBrowser(token: string): string {
    this.openCalls.push(token)
    if (this.openResult instanceof Error) throw this.openResult
    return this.openResult as string
  }
}

function bytesOf(length: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(length)
  for (let index = 0; index < length; index += 1) {
    bytes[index] = (index * 31 + 7) & 0xff
  }
  return bytes
}

const token = 'page-token-secret'

function stubNative(bridge: unknown, pageToken: unknown): void {
  vi.stubGlobal('PlatformNative', bridge)
  vi.stubGlobal('__platformNativeToken', pageToken)
}

function filesWithoutDom(): BrowserFiles {
  // No document/window/URL: transfer must never fall back to an anchor.
  return new BrowserFiles({ document: null, window: null, url: null })
}

async function expectTransferFailure(
  run: () => Promise<unknown>,
): Promise<{ message: string; details: unknown }> {
  const error = (await rejectionOf(run)) as Error & { details?: unknown }
  expect(error).toMatchObject({
    code: 'host.unavailable',
    details: { operation: 'files.save', reason: 'native_transfer_failed' },
  })
  expect(error.message).not.toContain(token)
  expect(JSON.stringify(error.details)).not.toContain(token)
  return { message: error.message, details: error.details }
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('BrowserFiles native transfer availability', () => {
  it('requires the current frame bridge, a non-empty token and all transfer functions', () => {
    const bridge = new FakeTransferBridge()
    vi.stubGlobal('PlatformNative', bridge)
    expect(filesWithoutDom().nativeTransferAvailable()).toBe(false)

    for (const badToken of [undefined, '', 42, null, { token }]) {
      stubNative(bridge, badToken)
      expect(filesWithoutDom().nativeTransferAvailable()).toBe(false)
    }

    stubNative(bridge, token)
    expect(filesWithoutDom().nativeTransferAvailable()).toBe(true)

    for (const key of [
      'beginTransfer',
      'appendTransfer',
      'finishTransfer',
      'cancelTransfer',
      'openTransferBrowser',
    ] as const) {
      const partial = bridge as unknown as Record<string, unknown>
      const original = partial[key]
      partial[key] = 'not-a-function'
      stubNative(bridge, token)
      expect(filesWithoutDom().nativeTransferAvailable()).toBe(false)
      partial[key] = original
    }
  })

  it('does not consult top/parent and ignores a save-only bridge', () => {
    const parentBridge = new FakeTransferBridge()
    const saveOnly: NativeSaveBridge = {
      beginSave: () => 'save-1',
      appendSave: () => 'ok',
      finishSave: () => 'ok',
      cancelSave: () => undefined,
    }
    vi.stubGlobal('PlatformNative', undefined)
    vi.stubGlobal('__platformNativeToken', undefined)
    vi.stubGlobal('top', {
      PlatformNative: parentBridge,
      __platformNativeToken: token,
    })
    vi.stubGlobal('parent', {
      PlatformNative: parentBridge,
      __platformNativeToken: token,
    })
    expect(filesWithoutDom().nativeTransferAvailable()).toBe(false)

    stubNative(saveOnly, token)
    expect(filesWithoutDom().nativeTransferAvailable()).toBe(false)
  })
})

describe('BrowserFiles.stageForTransfer', () => {
  it('streams a multi-chunk Blob with 64 KiB chunks, standard base64 and no DOM fallback', async () => {
    const bridge = new FakeTransferBridge()
    bridge.beginResult = 'transfer-42'
    stubNative(bridge, token)
    const original = bytesOf(NATIVE_TRANSFER_CHUNK_SIZE * 2 + 17)
    const blob = new Blob([original], { type: 'image/png' })

    await filesWithoutDom().stageForTransfer({ name: 'photo.png', blob })

    expect(bridge.beginCalls).toEqual([
      { name: 'photo.png', mime: 'image/png', token },
    ])
    expect(bridge.appendCalls).toHaveLength(3)
    for (const call of bridge.appendCalls) {
      expect(call.id).toBe('transfer-42')
      expect(call.token).toBe(token)
      expect(call.base64Chunk.startsWith('data:')).toBe(false)
      expect(Buffer.from(call.base64Chunk, 'base64').toString('base64')).toBe(
        call.base64Chunk,
      )
    }
    expect(bridge.chunks.map((chunk) => chunk.length)).toEqual([
      NATIVE_TRANSFER_CHUNK_SIZE,
      NATIVE_TRANSFER_CHUNK_SIZE,
      17,
    ])
    const reassembled = new Uint8Array(
      bridge.chunks.reduce((sum, chunk) => sum + chunk.length, 0),
    )
    let offset = 0
    for (const chunk of bridge.chunks) {
      reassembled.set(chunk, offset)
      offset += chunk.length
    }
    expect(reassembled).toEqual(original)
    expect(bridge.finishCalls).toEqual([{ id: 'transfer-42', token }])
    expect(bridge.cancelCalls).toEqual([])
  })

  it('finishes an empty Blob without append calls and defaults the MIME type', async () => {
    const bridge = new FakeTransferBridge()
    stubNative(bridge, token)

    await filesWithoutDom().stageForTransfer({ name: 'empty.bin', blob: new Blob([]) })

    expect(bridge.beginCalls).toEqual([
      { name: 'empty.bin', mime: 'application/octet-stream', token },
    ])
    expect(bridge.appendCalls).toEqual([])
    expect(bridge.finishCalls).toEqual([{ id: 'transfer-1', token }])
    expect(bridge.cancelCalls).toEqual([])
  })

  it('rejects with host.unavailable without a bridge, token or complete bridge', async () => {
    const bridge = new FakeTransferBridge()
    stubNative(bridge, '')
    await expect(
      filesWithoutDom().stageForTransfer({
        name: 'a.bin',
        blob: new Blob(['x']),
      }),
    ).rejects.toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'native_transfer_unavailable' },
    })
    expect(bridge.beginCalls).toEqual([])

    stubNative({ ...bridge, openTransferBrowser: undefined }, token)
    await expect(
      filesWithoutDom().stageForTransfer({
        name: 'a.bin',
        blob: new Blob(['x']),
      }),
    ).rejects.toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'native_transfer_unavailable' },
    })
  })

  it('cancels a begun transfer when begin returns invalid/ERR or append/finish fails', async () => {
    for (const beginResult of ['ERR:invalid_token', '', undefined, 7] as unknown[]) {
      const bridge = new FakeTransferBridge()
      bridge.beginResult = beginResult
      stubNative(bridge, token)
      await expectTransferFailure(() =>
        filesWithoutDom().stageForTransfer({
          name: 'rejected.bin',
          blob: new Blob(['data']),
        }),
      )
      expect(bridge.beginCalls).toHaveLength(1)
      expect(bridge.appendCalls).toEqual([])
      expect(bridge.finishCalls).toEqual([])
      // No valid transfer id was issued, so there is nothing safe to cancel.
      expect(bridge.cancelCalls).toEqual([])
    }

    const appendBridge = new FakeTransferBridge()
    appendBridge.appendResults.set(1, 'ERR:write_failed')
    stubNative(appendBridge, token)
    await expectTransferFailure(() =>
      filesWithoutDom().stageForTransfer({
        name: 'partial.bin',
        blob: new Blob([bytesOf(NATIVE_TRANSFER_CHUNK_SIZE * 2 + 5)]),
      }),
    )
    expect(appendBridge.appendCalls).toHaveLength(2)
    expect(appendBridge.finishCalls).toEqual([])
    expect(appendBridge.cancelCalls).toEqual([{ id: 'transfer-1', token }])

    const finishBridge = new FakeTransferBridge()
    finishBridge.finishResult = 'ERR:disk_full'
    finishBridge.cancelThrows = true
    stubNative(finishBridge, token)
    await expectTransferFailure(() =>
      filesWithoutDom().stageForTransfer({ name: 'full.bin', blob: new Blob(['x']) }),
    )
    expect(finishBridge.finishCalls).toEqual([{ id: 'transfer-1', token }])
    expect(finishBridge.cancelCalls).toEqual([{ id: 'transfer-1', token }])
  })

  it('cancels a begun transfer when reading the Blob fails and maps thrown errors safely', async () => {
    const bridge = new FakeTransferBridge()
    bridge.beginResult = 'transfer-read'
    stubNative(bridge, token)
    const unreadable = {
      type: 'application/octet-stream',
      size: 4,
      slice: () => ({ arrayBuffer: () => Promise.reject(new Error('read failed')) }),
    } as unknown as Blob

    await expectTransferFailure(() =>
      filesWithoutDom().stageForTransfer({ name: 'unreadable.bin', blob: unreadable }),
    )
    expect(bridge.cancelCalls).toEqual([{ id: 'transfer-read', token }])

    const phases = ['begin', 'append', 'finish'] as const
    for (const phase of phases) {
      const throwingBridge = new FakeTransferBridge()
      const thrown = new Error(`bridge exploded with ${token}`)
      if (phase === 'begin') throwingBridge.beginResult = thrown
      if (phase === 'append') throwingBridge.appendResults.set(0, thrown)
      if (phase === 'finish') throwingBridge.finishResult = thrown
      stubNative(throwingBridge, token)

      await expectTransferFailure(() =>
        filesWithoutDom().stageForTransfer({
          name: 'throwing.bin',
          blob: new Blob(['data']),
        }),
      )
      if (phase === 'begin') {
        expect(throwingBridge.cancelCalls).toEqual([])
      } else {
        expect(throwingBridge.cancelCalls).toEqual([{ id: 'transfer-1', token }])
      }
    }
  })

  it('validates the payload before touching the bridge', async () => {
    const bridge = new FakeTransferBridge()
    stubNative(bridge, token)
    await expect(
      filesWithoutDom().stageForTransfer(
        { name: 7, blob: new Blob(['x']) } as unknown as { name: string; blob: Blob },
      ),
    ).rejects.toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'invalid_payload' },
    })
    expect(bridge.beginCalls).toEqual([])
  })
})

describe('BrowserFiles.openNativeTransferBrowser', () => {
  it('calls openTransferBrowser with the page token', async () => {
    const bridge = new FakeTransferBridge()
    stubNative(bridge, token)

    await filesWithoutDom().openNativeTransferBrowser()

    expect(bridge.openCalls).toEqual([token])
  })

  it('maps non-ok results and thrown failures to host.unavailable without leaking the token', async () => {
    for (const result of ['ERR:invalid_token', 'ok ', '', undefined, 7] as unknown[]) {
      const bridge = new FakeTransferBridge()
      bridge.openResult = result
      stubNative(bridge, token)
      const error = (await rejectionOf(() =>
        filesWithoutDom().openNativeTransferBrowser(),
      )) as Error & { details?: unknown }
      expect(error).toMatchObject({
        code: 'host.unavailable',
        details: {
          operation: 'files.transfer.open',
          reason: 'native_transfer_open_failed',
        },
      })
      expect(error.message).not.toContain(token)
      expect(JSON.stringify(error.details)).not.toContain(token)
      expect(bridge.openCalls).toEqual([token])
    }

    const throwing = new FakeTransferBridge()
    throwing.openResult = new Error(`open failed with ${token}`)
    stubNative(throwing, token)
    const error = (await rejectionOf(() =>
      filesWithoutDom().openNativeTransferBrowser(),
    )) as Error & { details?: unknown }
    expect(error.details).toEqual({
      operation: 'files.transfer.open',
      reason: 'native_transfer_open_failed',
    })
    expect(error.message).not.toContain(token)
    expect(JSON.stringify(error.details)).not.toContain(token)
  })

  it('rejects when the bridge is missing or the token is invalid', async () => {
    const bridge = new FakeTransferBridge()
    for (const pageToken of [undefined, '', null, 42]) {
      stubNative(bridge, pageToken)
      await expect(filesWithoutDom().openNativeTransferBrowser()).rejects.toMatchObject({
        code: 'host.unavailable',
        details: {
          operation: 'files.transfer.open',
          reason: 'native_transfer_unavailable',
        },
      })
    }
    expect(bridge.openCalls).toEqual([])
  })
})
