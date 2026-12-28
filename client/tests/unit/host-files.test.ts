import { afterEach, describe, expect, it, vi } from 'vitest'
import { BrowserFiles, NATIVE_SAVE_CHUNK_SIZE, type BlobUrlApi, type NativeSaveBridge } from '../../src/host/files'
import { rejectionOf } from './support/capabilities'

function namedError(name: string, message = 'files failure'): Error {
  const error = new Error(message)
  error.name = name
  return error
}

function fakeFile(name: string): File {
  return { name, size: 3, type: 'text/plain' } as unknown as File
}

type Listener = () => void

class FakeNode {
  hidden = false
  style: Record<string, string> = {}
  parentNode: FakeBody | null = null
  innerHTMLWrites = 0
  private inner = ''
  readonly tag: string

  constructor(tag: string) {
    this.tag = tag
  }

  get innerHTML(): string {
    return this.inner
  }

  set innerHTML(value: string) {
    this.innerHTMLWrites += 1
    this.inner = value
  }

  click(): void {
    // Subclasses override this to simulate selection/download behavior.
  }

  remove(): void {
    this.parentNode?.removeChild(this)
  }
}

class FakeBody {
  readonly children: FakeNode[] = []

  appendChild<T extends FakeNode>(node: T): T {
    this.children.push(node)
    node.parentNode = this
    return node
  }

  removeChild(node: FakeNode): FakeNode {
    const index = this.children.indexOf(node)
    if (index >= 0) this.children.splice(index, 1)
    node.parentNode = null
    return node
  }
}

class FakeInput extends FakeNode {
  type = ''
  multiple = false
  accept = ''
  files: File[] | null = null
  value = ''
  clickCount = 0
  onClick?: () => void
  private readonly listeners = new Map<string, Set<Listener>>()

  constructor() {
    super('input')
  }

  override click(): void {
    this.clickCount += 1
    this.onClick?.()
  }

  addEventListener(type: string, listener: Listener): void {
    let set = this.listeners.get(type)
    if (set === undefined) {
      set = new Set()
      this.listeners.set(type, set)
    }
    set.add(listener)
  }

  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener)
  }

  dispatch(type: string): void {
    for (const listener of [...(this.listeners.get(type) ?? [])]) listener()
  }

  listenerCount(type: string): number {
    return this.listeners.get(type)?.size ?? 0
  }
}

class FakeAnchor extends FakeNode {
  href = ''
  download = ''
  clickCount = 0
  onClick?: () => void

  constructor() {
    super('a')
  }

  override click(): void {
    this.clickCount += 1
    this.onClick?.()
  }
}

class FakeDocument {
  readonly body = new FakeBody()
  readonly created: FakeNode[] = []
  failCreateFor: string | null = null
  onInputCreated?: (input: FakeInput) => void
  onAnchorCreated?: (anchor: FakeAnchor) => void

  createElement(tag: string): unknown {
    if (this.failCreateFor === tag) throw new Error(`cannot create ${tag}`)
    if (tag === 'input') {
      const element = new FakeInput()
      this.created.push(element)
      this.onInputCreated?.(element)
      return element
    }
    if (tag === 'a') {
      const element = new FakeAnchor()
      this.created.push(element)
      this.onAnchorCreated?.(element)
      return element
    }
    throw new Error(`unexpected element ${tag}`)
  }
}

class FakeWindow {
  private readonly listeners = new Map<string, Set<Listener>>()

  addEventListener(type: string, listener: Listener): void {
    let set = this.listeners.get(type)
    if (set === undefined) {
      set = new Set()
      this.listeners.set(type, set)
    }
    set.add(listener)
  }

  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener)
  }

  dispatch(type: string): void {
    for (const listener of [...(this.listeners.get(type) ?? [])]) listener()
  }

  listenerCount(type: string): number {
    return this.listeners.get(type)?.size ?? 0
  }
}

class FakeUrl implements BlobUrlApi {
  readonly created: Blob[] = []
  readonly revoked: string[] = []
  failCreate: Error | null = null

  createObjectURL(blob: Blob): string {
    if (this.failCreate) throw this.failCreate
    this.created.push(blob)
    return `blob:fake-${this.created.length}`
  }

  revokeObjectURL(url: string): void {
    this.revoked.push(url)
  }
}

class FakeNativeSaveBridge implements NativeSaveBridge {
  beginResult: unknown = 'save-1'
  finishResult: unknown = 'ok'
  readonly appendResults = new Map<number, unknown>()
  readonly chunks: Uint8Array[] = []
  readonly beginCalls: Array<{ name: string; mime: string; token: string }> = []
  readonly appendCalls: Array<{ saveId: string; base64Chunk: string; token: string }> = []
  readonly finishCalls: Array<{ saveId: string; token: string }> = []
  readonly cancelCalls: Array<{ saveId: string; token: string }> = []
  cancelThrows = false

  beginSave(name: string, mime: string, token: string): string {
    this.beginCalls.push({ name, mime, token })
    if (this.beginResult instanceof Error) throw this.beginResult
    return this.beginResult as string
  }

  appendSave(saveId: string, base64Chunk: string, token: string): string {
    const index = this.appendCalls.length
    this.appendCalls.push({ saveId, base64Chunk, token })
    this.chunks.push(Uint8Array.from(Buffer.from(base64Chunk, 'base64')))
    const configured = this.appendResults.get(index)
    if (configured instanceof Error) throw configured
    return (configured ?? 'ok') as string
  }

  finishSave(saveId: string, token: string): string {
    this.finishCalls.push({ saveId, token })
    if (this.finishResult instanceof Error) throw this.finishResult
    return this.finishResult as string
  }

  cancelSave(saveId: string, token: string): void {
    this.cancelCalls.push({ saveId, token })
    if (this.cancelThrows) throw new Error('cancel failed')
  }

  reassembled(): Uint8Array {
    const total = this.chunks.reduce((sum, chunk) => sum + chunk.length, 0)
    const result = new Uint8Array(total)
    let offset = 0
    for (const chunk of this.chunks) {
      result.set(chunk, offset)
      offset += chunk.length
    }
    return result
  }
}

function bytesOf(length: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(length)
  for (let index = 0; index < length; index += 1) {
    bytes[index] = (index * 31 + 7) & 0xff
  }
  return bytes
}

function stubNativeBridge(bridge: unknown, token: unknown): void {
  vi.stubGlobal('PlatformNative', bridge)
  vi.stubGlobal('__platformNativeToken', token)
}

function expectNoAnchorOrUrl(document: FakeDocument, url: FakeUrl): void {
  expect(document.created).toHaveLength(0)
  expect(document.body.children).toHaveLength(0)
  expect(url.created).toEqual([])
  expect(url.revoked).toEqual([])
}

async function nativeBridgeSaveError(run: () => Promise<unknown>): Promise<unknown> {
  const error = await rejectionOf(run)
  expect(error).toMatchObject({
    code: 'host.unavailable',
    details: { operation: 'files.save', reason: 'native_bridge_failed' },
  })
  return error
}

function asDocument(document: FakeDocument): Document {
  return document as unknown as Document
}

function asWindow(windowLike: FakeWindow): Window {
  return windowLike as unknown as Window
}

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('BrowserFiles.pick', () => {
  it('selects files through a hidden input and cleans up DOM and listeners', async () => {
    const document = new FakeDocument()
    const windowLike = new FakeWindow()
    const files = new BrowserFiles({
      document: asDocument(document),
      window: asWindow(windowLike),
      focusFallbackMs: 5,
    })
    const selected = [fakeFile('a.txt'), fakeFile('b.txt')]
    document.onInputCreated = (input) => {
      input.onClick = () => {
        input.files = selected
        input.dispatch('change')
      }
    }

    await expect(files.pick({ multiple: true, accept: '.txt' })).resolves.toEqual(selected)

    const input = document.created[0] as FakeInput
    expect(input.type).toBe('file')
    expect(input.multiple).toBe(true)
    expect(input.accept).toBe('.txt')
    expect(input.hidden).toBe(true)
    expect(input.style.display).toBe('none')
    expect(input.clickCount).toBe(1)
    expect(input.parentNode).toBeNull()
    expect(document.body.children).toHaveLength(0)
    expect(input.listenerCount('change')).toBe(0)
    expect(input.listenerCount('cancel')).toBe(0)
    expect(windowLike.listenerCount('focus')).toBe(0)
    expect(input.innerHTMLWrites).toBe(0)

    document.onInputCreated = (secondInput) => {
      secondInput.onClick = () => {
        secondInput.files = [selected[0] as File]
        secondInput.dispatch('change')
      }
    }
    await expect(files.pick({})).resolves.toEqual([selected[0]])
    const second = document.created[1] as FakeInput
    expect(second.multiple).toBe(false)
    expect(second.accept).toBe('')
  })

  it('resolves an empty selection when the cancel event fires', async () => {
    const document = new FakeDocument()
    const files = new BrowserFiles({ document: asDocument(document), window: null })
    document.onInputCreated = (input) => {
      input.onClick = () => input.dispatch('cancel')
    }

    await expect(files.pick({})).resolves.toEqual([])
    const input = document.created[0] as FakeInput
    expect(input.clickCount).toBe(1)
    expect(input.parentNode).toBeNull()
    expect(document.body.children).toHaveLength(0)
    expect(input.listenerCount('change')).toBe(0)
    expect(input.listenerCount('cancel')).toBe(0)
  })

  it('falls back to window focus plus a timeout when cancel is not emitted', async () => {
    vi.useFakeTimers()
    const document = new FakeDocument()
    const windowLike = new FakeWindow()
    const files = new BrowserFiles({
      document: asDocument(document),
      window: asWindow(windowLike),
      focusFallbackMs: 25,
    })

    const pending = files.pick({})
    let settled = false
    void pending.then(() => {
      settled = true
    })
    windowLike.dispatch('focus')
    await vi.advanceTimersByTimeAsync(24)
    expect(settled).toBe(false)
    await vi.advanceTimersByTimeAsync(1)
    await expect(pending).resolves.toEqual([])

    expect(windowLike.listenerCount('focus')).toBe(0)
    expect(document.body.children).toHaveLength(0)
    expect((document.created[0] as FakeInput).listenerCount('change')).toBe(0)
  })

  it('keeps a selection when change arrives before the focus fallback timer', async () => {
    vi.useFakeTimers()
    const document = new FakeDocument()
    const windowLike = new FakeWindow()
    const files = new BrowserFiles({
      document: asDocument(document),
      window: asWindow(windowLike),
      focusFallbackMs: 25,
    })
    const selected = [fakeFile('chosen.txt')]

    const pending = files.pick({})
    const input = document.created[0] as FakeInput
    windowLike.dispatch('focus')
    input.files = selected
    input.dispatch('change')
    await expect(pending).resolves.toEqual(selected)
    await vi.advanceTimersByTimeAsync(50)

    expect(windowLike.listenerCount('focus')).toBe(0)
    expect(document.body.children).toHaveLength(0)
  })

  it('resolves globals lazily and reports unavailable DOM explicitly', async () => {
    const document = new FakeDocument()
    document.onInputCreated = (input) => {
      input.onClick = () => {
        input.files = [fakeFile('global.txt')]
        input.dispatch('change')
      }
    }
    vi.stubGlobal('document', document)
    vi.stubGlobal('window', null)
    const files = new BrowserFiles()
    await expect(files.pick({})).resolves.toEqual([fakeFile('global.txt')])

    const missingDocument = new BrowserFiles({ document: null })
    const missingError = await rejectionOf(() => missingDocument.pick({}))
    expect(missingError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.pick', reason: 'dom_unavailable' },
    })

    vi.stubGlobal('document', undefined)
    const noGlobal = new BrowserFiles()
    const globalError = await rejectionOf(() => noGlobal.pick({}))
    expect(globalError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.pick', reason: 'dom_unavailable' },
    })

    const broken = new FakeDocument()
    broken.failCreateFor = 'input'
    const brokenFiles = new BrowserFiles({ document: asDocument(broken), window: null })
    const brokenError = await rejectionOf(() => brokenFiles.pick({}))
    expect(brokenError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.pick', reason: 'browser_error' },
    })
  })

  it('reports click failures and still removes the hidden input', async () => {
    const document = new FakeDocument()
    const files = new BrowserFiles({ document: asDocument(document), window: null })
    document.onInputCreated = (input) => {
      input.onClick = () => {
        throw namedError('UnknownError', 'click blocked')
      }
    }

    const error = await rejectionOf(() => files.pick({}))
    expect(error).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.pick', reason: 'browser_error' },
    })
    const input = document.created[0] as FakeInput
    expect(input.parentNode).toBeNull()
    expect(document.body.children).toHaveLength(0)
    expect(input.listenerCount('change')).toBe(0)
    expect(input.listenerCount('cancel')).toBe(0)
  })
})

describe('BrowserFiles.save', () => {
  it('triggers a Blob download through a hidden anchor and revokes the URL', async () => {
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })
    const text = vi.fn(() => {
      throw new Error('blob content must not be read as text')
    })
    const arrayBuffer = vi.fn(() => {
      throw new Error('blob content must not be read')
    })
    const blob = {
      type: 'application/octet-stream',
      size: 3,
      text,
      arrayBuffer,
    } as unknown as Blob

    await files.save({ name: 'report.bin', blob })

    expect(url.created).toHaveLength(1)
    expect(url.created[0]).toBe(blob)
    expect(url.revoked).toEqual(['blob:fake-1'])
    const anchor = document.created[0] as FakeAnchor
    expect(anchor.tag).toBe('a')
    expect(anchor.href).toBe('blob:fake-1')
    expect(anchor.download).toBe('report.bin')
    expect(anchor.hidden).toBe(true)
    expect(anchor.style.display).toBe('none')
    expect(anchor.clickCount).toBe(1)
    expect(anchor.parentNode).toBeNull()
    expect(document.body.children).toHaveLength(0)
    expect(anchor.innerHTMLWrites).toBe(0)
    expect(text).not.toHaveBeenCalled()
    expect(arrayBuffer).not.toHaveBeenCalled()
  })

  it('uses the injected window URL when no url override is given', async () => {
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      window: { URL: url } as unknown as Window,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })
    const blob = { size: 1 } as unknown as Blob

    await files.save({ name: 'window.bin', blob })

    expect(url.created).toEqual([blob])
    expect(url.revoked).toEqual(['blob:fake-1'])
    expect((document.created[0] as FakeAnchor).clickCount).toBe(1)
  })

  it('resolves document and URL from globals lazily', async () => {
    const document = new FakeDocument()
    const url = new FakeUrl()
    vi.stubGlobal('document', document)
    vi.stubGlobal('URL', url)
    const files = new BrowserFiles({ anchorRemoveDelayMs: 0, revokeDelayMs: 0 })
    const blob = { size: 1 } as unknown as Blob

    await files.save({ name: 'global.bin', blob })

    expect(url.created).toEqual([blob])
    expect(url.revoked).toEqual(['blob:fake-1'])
    expect((document.created[0] as FakeAnchor).clickCount).toBe(1)
    expect(document.body.children).toHaveLength(0)
  })

  it('keeps the anchor and Blob URL alive briefly for Android/TWA downloads', async () => {
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 5,
      revokeDelayMs: 20,
    })
    const blob = { size: 1 } as unknown as Blob

    await files.save({ name: 'mobile.bin', blob })

    const anchor = document.created[0] as FakeAnchor
    expect(anchor.clickCount).toBe(1)
    expect(anchor.parentNode).not.toBeNull()
    expect(url.revoked).toEqual([])

    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(url.revoked).toEqual(['blob:fake-1'])
    expect(anchor.parentNode).toBeNull()
  })

  it('reports unavailable document/URL and invalid payloads explicitly', async () => {
    const blob = { size: 1 } as unknown as Blob
    const noDocument = new BrowserFiles({ document: null, url: new FakeUrl() })
    const noDocumentError = await rejectionOf(() =>
      noDocument.save({ name: 'a.txt', blob }),
    )
    expect(noDocumentError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'dom_unavailable' },
    })

    const noUrl = new BrowserFiles({ document: asDocument(new FakeDocument()), url: null })
    const noUrlError = await rejectionOf(() => noUrl.save({ name: 'a.txt', blob }))
    expect(noUrlError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'url_unavailable' },
    })

    const files = new BrowserFiles({
      document: asDocument(new FakeDocument()),
      url: new FakeUrl(),
    })
    const invalidFiles: unknown[] = [
      null,
      { name: 1, blob },
      { name: 'a.txt', blob: null },
    ]
    for (const invalid of invalidFiles) {
      const error = await rejectionOf(() =>
        files.save(invalid as { name: string; blob: Blob }),
      )
      expect(error).toMatchObject({
        code: 'host.unavailable',
        details: { operation: 'files.save', reason: 'invalid_payload' },
      })
    }
  })

  it('cleans up the anchor and URL when browser creation or click fails', async () => {
    const blob = { size: 1 } as unknown as Blob

    const creationDocument = new FakeDocument()
    const creationUrl = new FakeUrl()
    creationUrl.failCreate = namedError('UnknownError', 'create failed')
    const creationFiles = new BrowserFiles({
      document: asDocument(creationDocument),
      url: creationUrl,
    })
    const creationError = await rejectionOf(() =>
      creationFiles.save({ name: 'a.txt', blob }),
    )
    expect(creationError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'browser_error' },
    })
    expect(creationDocument.created).toHaveLength(0)
    expect(creationUrl.revoked).toEqual([])

    const clickDocument = new FakeDocument()
    const clickUrl = new FakeUrl()
    clickDocument.onAnchorCreated = (anchor) => {
      anchor.onClick = () => {
        throw namedError('UnknownError', 'click blocked')
      }
    }
    const clickFiles = new BrowserFiles({
      document: asDocument(clickDocument),
      url: clickUrl,
    })
    const clickError = await rejectionOf(() => clickFiles.save({ name: 'a.txt', blob }))
    expect(clickError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'files.save', reason: 'browser_error' },
    })
    expect(clickUrl.revoked).toEqual(['blob:fake-1'])
    expect(clickDocument.body.children).toHaveLength(0)
  })
})

describe('BrowserFiles.save native Android bridge', () => {
  const token = 'page-token-secret'

  it('streams a multi-chunk Blob as standard base64 without creating an anchor or Blob URL', async () => {
    const bridge = new FakeNativeSaveBridge()
    bridge.beginResult = 'save-42'
    stubNativeBridge(bridge, token)
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })
    const original = bytesOf(NATIVE_SAVE_CHUNK_SIZE * 2 + 17)
    const blob = new Blob([original], { type: 'image/png' })

    await files.save({ name: 'photo.png', blob })

    expect(bridge.beginCalls).toEqual([{ name: 'photo.png', mime: 'image/png', token }])
    expect(bridge.appendCalls).toHaveLength(3)
    for (const call of bridge.appendCalls) {
      expect(call.saveId).toBe('save-42')
      expect(call.token).toBe(token)
      expect(call.base64Chunk.startsWith('data:')).toBe(false)
      expect(Buffer.from(call.base64Chunk, 'base64').toString('base64')).toBe(
        call.base64Chunk,
      )
    }
    expect(bridge.reassembled()).toEqual(original)
    expect(bridge.finishCalls).toEqual([{ saveId: 'save-42', token }])
    expect(bridge.cancelCalls).toEqual([])
    expectNoAnchorOrUrl(document, url)
  })

  it('saves a small Blob without needing document or URL APIs', async () => {
    const bridge = new FakeNativeSaveBridge()
    stubNativeBridge(bridge, token)
    const files = new BrowserFiles({ document: null, url: null, window: null })
    const blob = new Blob(['hello'], { type: 'text/plain' })

    await files.save({ name: 'hello.txt', blob })

    expect(bridge.beginCalls).toEqual([
      { name: 'hello.txt', mime: 'text/plain', token },
    ])
    expect(bridge.appendCalls).toEqual([
      { saveId: 'save-1', base64Chunk: 'aGVsbG8=', token },
    ])
    expect(bridge.finishCalls).toEqual([{ saveId: 'save-1', token }])
    expect(bridge.cancelCalls).toEqual([])
  })

  it('finishes an empty Blob with no append calls and falls back to the generic MIME', async () => {
    const bridge = new FakeNativeSaveBridge()
    stubNativeBridge(bridge, token)
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })

    await files.save({ name: 'empty.bin', blob: new Blob([]) })

    expect(bridge.beginCalls).toEqual([
      { name: 'empty.bin', mime: 'application/octet-stream', token },
    ])
    expect(bridge.appendCalls).toEqual([])
    expect(bridge.finishCalls).toEqual([{ saveId: 'save-1', token }])
    expect(bridge.cancelCalls).toEqual([])
    expectNoAnchorOrUrl(document, url)
  })

  it('keeps the anchor path when the token is missing, empty, or not a string', async () => {
    const badTokens: unknown[] = [undefined, '', 42, null, { token }]
    for (const badToken of badTokens) {
      const bridge = new FakeNativeSaveBridge()
      stubNativeBridge(bridge, badToken)
      const document = new FakeDocument()
      const url = new FakeUrl()
      const files = new BrowserFiles({
        document: asDocument(document),
        url,
        anchorRemoveDelayMs: 0,
        revokeDelayMs: 0,
      })
      const blob = { size: 1 } as unknown as Blob

      await files.save({ name: 'fallback.bin', blob })

      expect(bridge.beginCalls).toEqual([])
      expect(bridge.appendCalls).toEqual([])
      expect(bridge.finishCalls).toEqual([])
      expect(bridge.cancelCalls).toEqual([])
      expect(url.created).toEqual([blob])
      expect(url.revoked).toEqual(['blob:fake-1'])
      expect((document.created[0] as FakeAnchor).clickCount).toBe(1)
      expect(document.body.children).toHaveLength(0)
    }
  })

  it('resolves the bridge and token from a separate window global', async () => {
    const bridge = new FakeNativeSaveBridge()
    vi.stubGlobal('window', {
      PlatformNative: bridge,
      __platformNativeToken: token,
    })
    const files = new BrowserFiles({ document: null, url: null })

    await files.save({
      name: 'window.bin',
      blob: new Blob(['ok'], { type: 'text/plain' }),
    })

    expect(bridge.beginCalls).toEqual([
      { name: 'window.bin', mime: 'text/plain', token },
    ])
    expect(bridge.appendCalls).toHaveLength(1)
    expect(bridge.finishCalls).toHaveLength(1)
  })

  it('keeps the anchor path when the native bridge is missing', async () => {
    vi.stubGlobal('__platformNativeToken', token)
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })
    const blob = { size: 1 } as unknown as Blob

    await files.save({ name: 'no-bridge.bin', blob })

    expect(url.created).toEqual([blob])
    expect(url.revoked).toEqual(['blob:fake-1'])
    expect((document.created[0] as FakeAnchor).clickCount).toBe(1)
  })

  it('keeps the anchor path when the bridge object is incomplete or invalid', async () => {
    const throwingBridge = {
      get beginSave(): never {
        throw new Error('bridge getter failed')
      },
      appendSave: vi.fn(),
      finishSave: vi.fn(),
      cancelSave: vi.fn(),
    }
    const invalidBridges: unknown[] = [
      () => undefined,
      null,
      'PlatformNative',
      { beginSave: vi.fn(), appendSave: vi.fn(), finishSave: vi.fn() },
      {
        beginSave: vi.fn(),
        appendSave: 'not-a-function',
        finishSave: vi.fn(),
        cancelSave: vi.fn(),
      },
      throwingBridge,
    ]
    for (const bridge of invalidBridges) {
      stubNativeBridge(bridge, token)
      const document = new FakeDocument()
      const url = new FakeUrl()
      const files = new BrowserFiles({
        document: asDocument(document),
        url,
        anchorRemoveDelayMs: 0,
        revokeDelayMs: 0,
      })
      const blob = { size: 1 } as unknown as Blob

      await files.save({ name: 'invalid-bridge.bin', blob })

      expect(url.created).toEqual([blob])
      expect(url.revoked).toEqual(['blob:fake-1'])
      expect((document.created[0] as FakeAnchor).clickCount).toBe(1)
    }
  })

  it('fails without an anchor when beginSave returns ERR or an invalid save id', async () => {
    for (const beginResult of ['ERR:invalid_token', '', undefined, 7] as unknown[]) {
      const bridge = new FakeNativeSaveBridge()
      bridge.beginResult = beginResult
      stubNativeBridge(bridge, token)
      const document = new FakeDocument()
      const url = new FakeUrl()
      const files = new BrowserFiles({
        document: asDocument(document),
        url,
        anchorRemoveDelayMs: 0,
        revokeDelayMs: 0,
      })

      const error = (await nativeBridgeSaveError(() =>
        files.save({ name: 'rejected.bin', blob: new Blob(['data']) }),
      )) as Error & { details?: unknown }

      expect((error as { details?: unknown }).details).toEqual({
        operation: 'files.save',
        reason: 'native_bridge_failed',
      })
      expect(error.message).not.toContain(token)
      expect(JSON.stringify(error.details)).not.toContain(token)
      expect(bridge.beginCalls).toHaveLength(1)
      expect(bridge.appendCalls).toEqual([])
      expect(bridge.finishCalls).toEqual([])
      // No valid saveId exists, so there is nothing safe to cancel.
      expect(bridge.cancelCalls).toEqual([])
      expectNoAnchorOrUrl(document, url)
    }
  })

  it('cancels the partial native save when appendSave returns an error', async () => {
    const bridge = new FakeNativeSaveBridge()
    bridge.appendResults.set(1, 'ERR:write_failed')
    stubNativeBridge(bridge, token)
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })
    const blob = new Blob([bytesOf(NATIVE_SAVE_CHUNK_SIZE * 2 + 5)])

    const error = (await nativeBridgeSaveError(() =>
      files.save({ name: 'partial.bin', blob }),
    )) as Error & { details?: unknown }

    expect(error.details).toEqual({
      operation: 'files.save',
      reason: 'native_bridge_failed',
    })
    expect(error.message).not.toContain(token)
    expect(JSON.stringify(error.details)).not.toContain(token)
    expect(bridge.beginCalls).toHaveLength(1)
    expect(bridge.appendCalls).toHaveLength(2)
    expect(bridge.finishCalls).toEqual([])
    expect(bridge.cancelCalls).toEqual([{ saveId: 'save-1', token }])
    expectNoAnchorOrUrl(document, url)
  })

  it('cancels when finishSave fails and ignores a cancel failure', async () => {
    const bridge = new FakeNativeSaveBridge()
    bridge.finishResult = 'ERR:disk_full'
    bridge.cancelThrows = true
    stubNativeBridge(bridge, token)
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })

    await nativeBridgeSaveError(() =>
      files.save({ name: 'finish.bin', blob: new Blob(['data']) }),
    )

    expect(bridge.appendCalls).toHaveLength(1)
    expect(bridge.finishCalls).toEqual([{ saveId: 'save-1', token }])
    expect(bridge.cancelCalls).toEqual([{ saveId: 'save-1', token }])
    expectNoAnchorOrUrl(document, url)
  })

  it('treats thrown bridge failures as native_bridge_failed and never leaks the token', async () => {
    const phases = ['begin', 'append', 'finish'] as const
    for (const phase of phases) {
      const bridge = new FakeNativeSaveBridge()
      const thrown = new Error(`bridge exploded with ${token}`)
      if (phase === 'begin') bridge.beginResult = thrown
      if (phase === 'append') bridge.appendResults.set(0, thrown)
      if (phase === 'finish') bridge.finishResult = thrown
      stubNativeBridge(bridge, token)
      const document = new FakeDocument()
      const url = new FakeUrl()
      const files = new BrowserFiles({
        document: asDocument(document),
        url,
        anchorRemoveDelayMs: 0,
        revokeDelayMs: 0,
      })

      const error = (await nativeBridgeSaveError(() =>
        files.save({ name: 'throwing.bin', blob: new Blob(['data']) }),
      )) as Error & { details?: unknown }

      expect(error.message).not.toContain(token)
      expect(JSON.stringify(error.details)).not.toContain(token)
      if (phase === 'begin') {
        expect(bridge.cancelCalls).toEqual([])
        expect(bridge.appendCalls).toEqual([])
        expect(bridge.finishCalls).toEqual([])
      } else {
        expect(bridge.cancelCalls).toEqual([{ saveId: 'save-1', token }])
      }
      if (phase === 'append') expect(bridge.finishCalls).toEqual([])
      expectNoAnchorOrUrl(document, url)
    }
  })

  it('cancels a begun native save when reading the Blob fails', async () => {
    const bridge = new FakeNativeSaveBridge()
    bridge.beginResult = 'save-read'
    stubNativeBridge(bridge, token)
    const document = new FakeDocument()
    const url = new FakeUrl()
    const files = new BrowserFiles({
      document: asDocument(document),
      url,
      anchorRemoveDelayMs: 0,
      revokeDelayMs: 0,
    })
    const blob = {
      type: 'application/octet-stream',
      size: 4,
      slice: () => ({ arrayBuffer: () => Promise.reject(new Error('read failed')) }),
    } as unknown as Blob

    await nativeBridgeSaveError(() => files.save({ name: 'unreadable.bin', blob }))

    expect(bridge.appendCalls).toEqual([])
    expect(bridge.finishCalls).toEqual([])
    expect(bridge.cancelCalls).toEqual([{ saveId: 'save-read', token }])
    expectNoAnchorOrUrl(document, url)
  })
})
