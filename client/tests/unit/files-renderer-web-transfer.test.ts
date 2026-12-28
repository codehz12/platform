// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'

import { WebTransferShareStore } from '../../src/app/web-transfer-share'
import type { RendererIncomingFrame } from '../../src/renderers'
import type { FsEntry } from '../../src/renderers/files/parse'
import {
  FakeRendererStream,
  FilesHarness,
  bytes,
  downloadOutcome,
  flushAsync,
  listOutcome,
  sha256,
  waitFor,
  type FilesHarnessOptions,
  type FilesRequestHandler,
} from './support/files-fakes'

const harnesses: FilesHarness[] = []

function setup(options: FilesHarnessOptions = {}): FilesHarness {
  const harness = new FilesHarness({ target: 'src', ...options })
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

function dirEntry(name: string): FsEntry {
  return { name, kind: 'dir', mtimeMs: 1_766_000_000_000 }
}

function validFrame(seq: number, payload: Uint8Array): RendererIncomingFrame {
  return {
    seq,
    mode: 'delta',
    content: 'fs.chunk',
    payload,
    digest: sha256(payload),
  }
}

function listWith(entries: FsEntry[], rest: FilesRequestHandler): FilesRequestHandler {
  return (capability, op, init) => {
    if (capability === 'fs.v1' && op === 'list') {
      return listOutcome(String(init?.params?.path ?? ''), entries, null)
    }
    return rest(capability, op, init)
  }
}

function downloadStream(
  name: string,
  size: number,
): { stream: FakeRendererStream; request: FilesRequestHandler } {
  const stream = new FakeRendererStream('st-transfer', 'server->client', 'fs.chunk')
  return {
    stream,
    request: listWith([fileEntry(name, size)], (capability, op) => {
      if (capability === 'fs.v1' && op === 'download') {
        return downloadOutcome(size, 1_700_000_000_000, stream, `src/${name}`)
      }
      throw new Error(`unexpected request ${capability}/${op}`)
    }),
  }
}

describe('FilesRenderer native web transfer', () => {
  it('gates 发送到网页/打开取送网页 on nativeTransferAvailable without changing existing actions', async () => {
    const entries = [fileEntry('file.bin', 4), dirEntry('docs')]

    const withoutBridge = setup({
      request: listWith(entries, () => {
        throw new Error('unexpected request')
      }),
    })
    await withoutBridge.mount()
    expect(withoutBridge.button('web-download')?.textContent).toBe('从网页取回')
    expect(withoutBridge.button('open-transfer-browser')?.hidden).toBe(true)
    expect(withoutBridge.button('send-to-web', 'file.bin')).toBeUndefined()
    expect(withoutBridge.button('download', 'file.bin')?.textContent).toBe('下载')

    const unavailable = setup({
      nativeTransfer: { available: false },
      request: listWith(entries, () => {
        throw new Error('unexpected request')
      }),
    })
    await unavailable.mount()
    expect(unavailable.button('open-transfer-browser')?.hidden).toBe(true)
    expect(unavailable.button('send-to-web', 'file.bin')).toBeUndefined()
    expect(unavailable.button('send-to-web', 'docs')).toBeUndefined()

    const available = setup({
      nativeTransfer: {},
      request: listWith(entries, () => {
        throw new Error('unexpected request')
      }),
    })
    await available.mount()
    expect(available.button('open-transfer-browser')?.hidden).toBe(false)
    const send = available.button('send-to-web', 'file.bin')
    expect(send?.textContent).toBe('发送到网页')
    expect(send?.dataset.entry).toBe('file.bin')
    expect(send?.dataset.path).toBe('src/file.bin')
    expect(available.button('send-to-web', 'docs')).toBeUndefined()
    expect(available.button('download', 'file.bin')?.textContent).toBe('下载')
  })

  it('renames only the web-fetch panel text and keeps its action names/selectors', async () => {
    const harness = setup({
      capabilities: ['fs.v1', 'webtask.v1'],
      request: listWith([], () => {
        throw new Error('unexpected request')
      }),
    })
    await harness.mount()
    expect(harness.button('web-download')?.textContent).toBe('从网页取回')
    harness.click('web-download')
    const panel = harness.container.querySelector<HTMLElement>('.webtask-panel')
    expect(panel?.hidden).toBe(false)
    expect(panel?.getAttribute('aria-label')).toBe('从网页取回')
    expect(panel?.querySelector('.webtask-title')?.textContent).toBe('从网页取回')
    expect(panel?.querySelector<HTMLInputElement>('[data-role="webtask-url"]')?.getAttribute('aria-label')).toBe(
      '取回地址（http/https）',
    )
    expect(harness.button('webtask-download')?.textContent).toBe('取回')
    expect(harness.button('webtask-cancel')?.textContent).toBe('取消取回')
  })

  it('streams a workspace file, stages it once, opens the transfer page and does not save a duplicate', async () => {
    const { stream, request } = downloadStream('file.bin', 5)
    const harness = setup({ nativeTransfer: {}, request })
    await harness.mount()

    harness.click('send-to-web', 'file.bin')
    await flushAsync()

    expect(harness.requestsOf('download')).toHaveLength(1)
    expect(harness.lastRequest('download')?.init).toEqual({
      instanceId: 'fs-1',
      target: 'src',
      params: { path: 'src/file.bin', offset: 0 },
    })
    let row = harness.taskRows()[0]
    expect(row?.dataset.taskKind).toBe('download')
    expect(row?.dataset.taskMode).toBe('transfer')
    expect(row?.textContent).toContain('发送到网页中 file.bin')
    expect(row?.textContent).toContain('已接收 0/5 字节')
    expect(harness.saved).toEqual([])
    expect(harness.stagedTransfers).toEqual([])

    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    stream.emitAck(1, 2)
    row = harness.taskRows()[0]
    expect(row?.dataset.received).toBe('2')
    expect(row?.dataset.confirmed).toBe('2')
    expect(row?.textContent).toContain('发送到网页中')
    expect(row?.textContent).toContain('已接收 2/5 字节')
    expect(row?.textContent).toContain('已确认 2 字节')

    await stream.emitFrame(validFrame(2, bytes(3, 4, 5)))
    stream.emitAck(2, 5)
    stream.emitEnded()
    await waitFor(
      () => harness.stagedTransfers.length === 1 && harness.taskRows().length === 0,
      100,
      'transfer staging was not completed',
    )

    expect(harness.stagedTransfers).toHaveLength(1)
    expect(harness.stagedTransfers[0].name).toBe('file.bin')
    expect(harness.stagedTransfers[0].blob.size).toBe(5)
    expect(
      new Uint8Array(await harness.stagedTransfers[0].blob.arrayBuffer()),
    ).toEqual(new Uint8Array([1, 2, 3, 4, 5]))
    expect(harness.transferBrowserOpens).toBe(1)
    expect(harness.saved).toEqual([])
    expect(harness.requestsOf('download')).toHaveLength(1)
    expect(harness.requestsOf('upload')).toEqual([])
    expect(harness.statusText()).toBe('已发送到网页：file.bin')
    expect(harness.errorText()).toBe('')
  })

  it('cancels an in-flight stream without staging or opening the transfer page', async () => {
    const { stream, request } = downloadStream('cancel.bin', 5)
    const harness = setup({ nativeTransfer: {}, request })
    await harness.mount()

    harness.click('send-to-web', 'cancel.bin')
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    expect(harness.taskRows()).toHaveLength(1)

    harness.click('cancel-task')
    await waitFor(() => harness.taskRows().length === 0, 100, 'task not cancelled')
    await flushAsync()

    expect(harness.statusText()).toBe('已取消发送到网页')
    expect(harness.stagedTransfers).toEqual([])
    expect(harness.transferBrowserOpens).toBe(0)
    expect(harness.saved).toEqual([])
    expect(stream.detachCalls).toBeGreaterThan(0)
  })

  it('does not stage or open when the native bridge disappears before the download completes', async () => {
    let available = true
    const { stream, request } = downloadStream('gone.bin', 2)
    const harness = setup({
      nativeTransfer: { available: () => available },
      request,
    })
    await harness.mount()

    harness.click('send-to-web', 'gone.bin')
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2)))
    stream.emitAck(1, 2)
    available = false
    stream.emitEnded()
    await waitFor(
      () => harness.taskRows()[0]?.dataset.taskStatus === 'error',
      100,
      'unavailable bridge failure not surfaced',
    )

    expect(harness.taskRows()[0]?.textContent).toContain('当前环境不支持发送到网页')
    expect(harness.stagedTransfers).toEqual([])
    expect(harness.transferBrowserOpens).toBe(0)
    expect(harness.saved).toEqual([])
  })

  it('does not open the transfer page when staging fails and reports the failure in the task row', async () => {
    const { stream, request } = downloadStream('fails.bin', 4)
    const harness = setup({
      nativeTransfer: {
        stage: async () => {
          throw new Error('staging exploded')
        },
      },
      request,
    })
    await harness.mount()

    harness.click('send-to-web', 'fails.bin')
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2, 3, 4)))
    stream.emitAck(1, 4)
    stream.emitEnded()
    await waitFor(
      () => harness.taskRows()[0]?.dataset.taskStatus === 'error',
      100,
      'staging failure not surfaced',
    )

    const row = harness.taskRows()[0]
    expect(row?.textContent).toContain('发送到网页失败')
    expect(row?.textContent).toContain('staging exploded')
    expect(harness.transferBrowserOpens).toBe(0)
    expect(harness.stagedTransfers).toHaveLength(1)
    expect(harness.saved).toEqual([])
  })

  it('does not open the transfer page when cancellation happens while staging is pending', async () => {
    let releaseStage: (() => void) | undefined
    const stageGate = new Promise<void>((resolve) => {
      releaseStage = resolve
    })
    const { stream, request } = downloadStream('staging.bin', 3)
    const harness = setup({
      nativeTransfer: {
        stage: () => stageGate,
      },
      request,
    })
    await harness.mount()

    harness.click('send-to-web', 'staging.bin')
    await flushAsync()
    await stream.emitFrame(validFrame(1, bytes(1, 2, 3)))
    stream.emitAck(1, 3)
    stream.emitEnded()
    await waitFor(
      () => harness.stagedTransfers.length === 1,
      100,
      'staging did not start',
    )
    expect(harness.taskRows()).toHaveLength(1)

    harness.click('cancel-task')
    await waitFor(() => harness.taskRows().length === 0, 100, 'task not cancelled')
    releaseStage?.()
    await flushAsync()
    await new Promise((resolve) => setTimeout(resolve, 0))

    expect(harness.statusText()).toBe('已取消发送到网页')
    expect(harness.transferBrowserOpens).toBe(0)
    expect(harness.saved).toEqual([])
  })

  it('refuses to send or open when the native bridge is unavailable', async () => {
    const { stream, request } = downloadStream('nobridge.bin', 2)
    const harness = setup({ nativeTransfer: { available: false }, request })
    await harness.mount()

    harness.click('open-transfer-browser')
    await flushAsync()
    expect(harness.transferBrowserOpens).toBe(0)
    expect(harness.errorText()).toContain('当前环境不支持取送网页')

    harness.renderer.sendEntryToWeb(fileEntry('nobridge.bin', 2))
    await flushAsync()
    expect(harness.errorText()).toContain('当前环境不支持发送到网页')
    expect(harness.requestsOf('download')).toHaveLength(0)
    expect(harness.stagedTransfers).toEqual([])
    expect(harness.transferBrowserOpens).toBe(0)
    expect(stream.detachCalls).toBe(0)
  })

  it('opens the transfer browser from the toolbar without staging anything', async () => {
    const harness = setup({
      nativeTransfer: {},
      request: listWith([fileEntry('file.bin', 4)], () => {
        throw new Error('unexpected request')
      }),
    })
    await harness.mount()

    harness.click('open-transfer-browser')
    await flushAsync()

    expect(harness.transferBrowserOpens).toBe(1)
    expect(harness.stagedTransfers).toEqual([])
    expect(harness.requestsOf('download')).toEqual([])
    expect(harness.saved).toEqual([])
    expect(harness.statusText()).toBe('已打开取送网页')
  })

  it('reports an open-transfer-browser failure in the error area', async () => {
    const harness = setup({
      nativeTransfer: {
        open: async () => {
          throw new Error('open transfer browser failed')
        },
      },
      request: listWith([], () => {
        throw new Error('unexpected request')
      }),
    })
    await harness.mount()

    harness.click('open-transfer-browser')
    await waitFor(
      () => harness.errorText().includes('open transfer browser failed'),
      100,
      'open failure not shown',
    )
    expect(harness.transferBrowserOpens).toBe(1)
  })
})

describe('FilesRenderer shared web-download URL', () => {
  it('opens the 从网页取回 panel prefilled from the pending share URL without probing it', async () => {
    const share = new WebTransferShareStore()
    const url = 'https://example.com/shared.zip?token=a%26b'
    share.setPendingWebDownload(url)
    const harness = setup({
      capabilities: ['fs.v1', 'webtask.v1'],
      webTransferShare: share,
      request: listWith([], () => {
        throw new Error('unexpected request')
      }),
    })
    await harness.mount()

    const panel = harness.container.querySelector<HTMLElement>('.webtask-panel')
    expect(panel?.hidden).toBe(false)
    const input = harness.container.querySelector<HTMLInputElement>(
      '[data-role="webtask-url"]',
    )
    expect(input?.value).toBe(url)
    expect(
      harness.container.querySelector('.webtask-status')?.textContent,
    ).toContain('已填入分享的 URL')
    expect(share.peekWebDownload()).toBeUndefined()
    expect(harness.requestsOf('probe')).toEqual([])
    expect(harness.requests.filter((request) => request.capability === 'webtask.v1')).toEqual(
      [],
    )

    // A second mount must not re-consume or re-open the same share URL.
    await harness.unmount()
    const second = setup({
      capabilities: ['fs.v1', 'webtask.v1'],
      webTransferShare: share,
      request: listWith([], () => {
        throw new Error('unexpected request')
      }),
    })
    await second.mount()
    expect(second.container.querySelector<HTMLElement>('.webtask-panel')?.hidden).toBe(true)
  })

  it('keeps the pending share URL when the server cannot open the panel', async () => {
    const share = new WebTransferShareStore()
    const url = 'https://example.com/needs-webtask.zip'
    share.setPendingWebDownload(url)
    const harness = setup({
      capabilities: ['fs.v1'],
      webTransferShare: share,
      request: listWith([], () => {
        throw new Error('unexpected request')
      }),
    })
    await harness.mount()

    expect(harness.container.querySelector<HTMLElement>('.webtask-panel')?.hidden).toBe(true)
    expect(share.peekWebDownload()).toBe(url)
    expect(harness.requestsOf('probe')).toEqual([])
    expect(
      harness.requests.filter((request) => request.capability === 'webtask.v1'),
    ).toEqual([])
  })
})
