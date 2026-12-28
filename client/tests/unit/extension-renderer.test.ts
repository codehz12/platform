// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  createRendererRegistry,
} from '../../src/renderers'
import {
  ExtensionRenderer,
  type ExtensionFetch,
} from '../../src/renderers/extension'
import { createTerminalContext, flushTasks } from './support/terminal'

const EXT_ID = 'dev.example.echo'
const RESOURCE_PATH = '/extensions/dev.example.echo/1.0.0/abc123/client/extension.json'

interface MountedExtension {
  renderer: ExtensionRenderer
  container: HTMLElement
  fixture: ReturnType<typeof createTerminalContext>
  clipboardWrites: string[]
  fetches: Array<{ input: string; init?: RequestInit }>
}

const mounted: MountedExtension[] = []

afterEach(async () => {
  while (mounted.length > 0) {
    const item = mounted.pop()
    if (item) {
      await item.renderer.unmount()
      item.container.remove()
    }
  }
  document.body.replaceChildren()
  vi.useRealTimers()
})

function descriptor(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    extensionId: EXT_ID,
    pluginId: EXT_ID,
    name: 'Echo',
    version: '1.0.0',
    mode: 'declarative',
    entry: 'client/extension.json',
    resourceVersion: 'abc123',
    resourcePath: RESOURCE_PATH,
    clientApi: '>=1 <2',
    clientHostApi: ['clipboard.write'],
    capabilities: ['echo.v1'],
    ...overrides,
  }
}

function makeResponse(text: string, ok = true): Response {
  return {
    ok,
    text: async () => text,
  } as unknown as Response
}

interface MountOptions {
  extensionId?: string
  list?: () => unknown[]
  descriptors?: unknown[]
  resourceText?: string
  fetch?: ExtensionFetch
  pollIntervalMs?: number
  clipboardWrite?: (text: string) => Promise<void>
}

async function mountExtension(options: MountOptions = {}): Promise<MountedExtension> {
  const clipboardWrites: string[] = []
  const fetches: Array<{ input: string; init?: RequestInit }> = []
  const list = options.list ?? (() => options.descriptors ?? [])
  const fetchWrapped: ExtensionFetch = async (input, init) => {
    fetches.push({ input, init })
    if (options.fetch !== undefined) return options.fetch(input, init)
    return makeResponse(options.resourceText ?? '')
  }
  const fixture = createTerminalContext({
    viewId: 'view-ext',
    clipboard: {
      readText: async () => '',
      writeText:
        options.clipboardWrite ??
        (async (text: string) => {
          clipboardWrites.push(text)
        }),
    },
    request: (call) => {
      if (call.capability === 'platform.v1' && call.op === 'extensions.list') {
        return { result: { extensions: list() }, streams: {} }
      }
      throw new Error(`unexpected request ${call.capability}/${call.op}`)
    },
  })
  const container = document.createElement('div')
  document.body.append(container)
  const renderer = new ExtensionRenderer({
    fetch: fetchWrapped,
    pollIntervalMs: options.pollIntervalMs ?? 0,
  })
  await renderer.mount(container, fixture.ctx, {
    capability: 'extension.v1',
    instanceId: options.extensionId ?? EXT_ID,
  })
  const result = { renderer, container, fixture, clipboardWrites, fetches }
  mounted.push(result)
  return result
}

function errorElement(container: HTMLElement): HTMLElement {
  const error = container.querySelector<HTMLElement>('.extension-error')
  if (error === null) throw new Error('missing .extension-error')
  return error
}

function contentChildren(container: HTMLElement): Element[] {
  return Array.from(container.querySelectorAll('.extension-content > *'))
}

const DECLARATIVE_DOC = {
  schemaVersion: 1,
  title: 'Echo <b>Title</b>',
  blocks: [
    { type: 'heading', text: '<img src=x onerror=alert(1)>' },
    { type: 'text', text: 'plain & text' },
    { type: 'list', items: ['one', 'two <script>alert(1)</script>'] },
    { type: 'table', columns: ['A', 'B'], rows: [['x', 'y']] },
    { type: 'status', text: 'warn <b>text</b>', tone: 'warn' },
    {
      type: 'button',
      label: '复制',
      action: { type: 'copyText', text: 'copied <script>text</script>' },
    },
  ],
}

describe('ExtensionRenderer declarative mode', () => {
  it('fetches with locked options, renders validated blocks as text, sets title and copies with clipboard permission', async () => {
    const m = await mountExtension({
      descriptors: [descriptor()],
      resourceText: JSON.stringify(DECLARATIVE_DOC),
    })
    expect(m.fixture.requests).toHaveLength(1)
    expect(m.fixture.requests[0]).toMatchObject({
      capability: 'platform.v1',
      op: 'extensions.list',
    })
    expect(m.fixture.titles).toEqual([{ viewId: 'view-ext', title: 'Echo <b>Title</b>' }])
    expect(m.fetches).toEqual([
      {
        input: RESOURCE_PATH,
        init: {
          credentials: 'omit',
          cache: 'force-cache',
          referrerPolicy: 'no-referrer',
        },
      },
    ])
    expect(errorElement(m.container).hidden).toBe(true)
    expect(contentChildren(m.container)).toHaveLength(DECLARATIVE_DOC.blocks.length)

    const heading = m.container.querySelector('h2')
    expect(heading?.textContent).toBe('<img src=x onerror=alert(1)>')
    expect(m.container.querySelector('.extension-text')?.textContent).toBe('plain & text')
    expect(Array.from(m.container.querySelectorAll('.extension-list li')).map((li) => li.textContent)).toEqual([
      'one',
      'two <script>alert(1)</script>',
    ])
    expect(Array.from(m.container.querySelectorAll('.extension-table th')).map((th) => th.textContent)).toEqual(['A', 'B'])
    expect(Array.from(m.container.querySelectorAll('.extension-table td')).map((td) => td.textContent)).toEqual(['x', 'y'])
    const status = m.container.querySelector<HTMLElement>('.extension-status')
    expect(status?.textContent).toBe('warn <b>text</b>')
    expect(status?.dataset.tone).toBe('warn')
    expect(m.container.querySelector('img')).toBeNull()
    expect(m.container.querySelector('script')).toBeNull()
    expect(m.container.querySelector('b')).toBeNull()

    const button = m.container.querySelector<HTMLButtonElement>('.extension-button-action')
    expect(button?.textContent).toBe('复制')
    expect(button?.disabled).toBe(false)
    button?.click()
    await flushTasks()
    expect(m.clipboardWrites).toEqual(['copied <script>text</script>'])
    expect(m.container.querySelector('.extension-action-status')?.textContent).toBe('已复制')
  })

  it('disables a copy button and shows the unauthorized hint without clipboard.write', async () => {
    const m = await mountExtension({
      descriptors: [descriptor({ clientHostApi: ['other.api'] })],
      resourceText: JSON.stringify(DECLARATIVE_DOC),
    })
    const button = m.container.querySelector<HTMLButtonElement>('.extension-button-action')
    expect(button?.disabled).toBe(true)
    const hint = m.container.querySelector('.extension-hint')
    expect(hint?.textContent).toBe('客户端未授权 clipboard.write')
    button?.click()
    await flushTasks()
    expect(m.clipboardWrites).toEqual([])
  })

  it('shows a visible error and keeps content empty for unknown or invalid declarative documents', async () => {
    const invalidDocuments: Array<[string, string]> = [
      ['unknown block', JSON.stringify({ schemaVersion: 1, blocks: [{ type: 'html', text: 'x' }] })],
      ['unknown action', JSON.stringify({ schemaVersion: 1, blocks: [{ type: 'button', label: 'x', action: { type: 'openUrl', url: 'https://evil' } }] })],
      ['bad tone', JSON.stringify({ schemaVersion: 1, blocks: [{ type: 'status', text: 'x', tone: 'danger' }] })],
      ['string too long', JSON.stringify({ schemaVersion: 1, blocks: [{ type: 'text', text: 'x'.repeat(8193) }] })],
      ['too many blocks', JSON.stringify({ schemaVersion: 1, blocks: Array.from({ length: 201 }, () => ({ type: 'text', text: 'x' })) })],
      ['invalid JSON', '{not json'],
      ['wrong schema', JSON.stringify({ schemaVersion: 2, blocks: [] })],
      ['row width mismatch', JSON.stringify({ schemaVersion: 1, blocks: [{ type: 'table', columns: ['a', 'b'], rows: [['x']] }] })],
    ]
    for (const [name, text] of invalidDocuments) {
      const m = await mountExtension({ descriptors: [descriptor()], resourceText: text })
      const err = errorElement(m.container)
      expect(err.hidden, name).toBe(false)
      expect(err.textContent, name).toBe('扩展内容无效')
      expect(contentChildren(m.container), name).toHaveLength(0)
    }
  })

  it('reports missing extensions and resource failures visibly without mounting content', async () => {
    const missing = await mountExtension({ descriptors: [], resourceText: '' })
    expect(errorElement(missing.container).hidden).toBe(false)
    expect(errorElement(missing.container).textContent).toBe('扩展不可用')
    expect(contentChildren(missing.container)).toHaveLength(0)
    expect(missing.fetches).toHaveLength(0)

    const failed = await mountExtension({
      descriptors: [descriptor()],
      fetch: async () => makeResponse('', false),
    })
    expect(errorElement(failed.container).textContent).toBe('扩展资源加载失败')
    expect(contentChildren(failed.container)).toHaveLength(0)

    const thrown = await mountExtension({
      descriptors: [descriptor()],
      fetch: async () => {
        throw new Error('network down')
      },
    })
    expect(errorElement(thrown.container).textContent).toBe('扩展资源加载失败')
    expect(contentChildren(thrown.container)).toHaveLength(0)

    const oversized = await mountExtension({
      descriptors: [descriptor()],
      resourceText: 'x'.repeat(1024 * 1024 + 1),
    })
    expect(errorElement(oversized.container).textContent).toBe('扩展资源加载失败')
    expect(contentChildren(oversized.container)).toHaveLength(0)
  })

  it('accepts a missing name and title, and allows a status block without tone', async () => {
    const noName = descriptor()
    delete noName.name
    const m = await mountExtension({
      descriptors: [noName],
      resourceText: JSON.stringify({
        schemaVersion: 1,
        blocks: [{ type: 'status', text: 'info default' }],
      }),
    })
    const status = m.container.querySelector<HTMLElement>('.extension-status')
    expect(status?.dataset.tone).toBe('info')
    if (errorElement(m.container).hidden !== true) throw new Error('unexpected error')
    expect(m.fixture.titles).toEqual([])
  })
})

describe('ExtensionRenderer web mode', () => {
  it('mounts a sandboxed iframe and copies only from its own window and allowed message shape', async () => {
    const m = await mountExtension({
      descriptors: [descriptor({ mode: 'web', resourcePath: '/extensions/dev.example.web/1.0.0/def/client/index.html', name: 'Web' })],
    })
    expect(m.fetches).toHaveLength(0)
    const iframe = m.container.querySelector<HTMLIFrameElement>('.extension-surface iframe')
    if (iframe === null) throw new Error('missing iframe')
    expect(iframe.getAttribute('sandbox')).toBe('allow-scripts')
    expect(iframe.getAttribute('referrerpolicy')).toBe('no-referrer')
    expect(iframe.getAttribute('src')).toBe('/extensions/dev.example.web/1.0.0/def/client/index.html')
    expect(iframe.title).toBe('Web')

    const fakeWindow = {} as Window
    Object.defineProperty(iframe, 'contentWindow', { value: fakeWindow, configurable: true })
    const send = (data: unknown, source: unknown): void => {
      window.dispatchEvent(
        new MessageEvent('message', {
          data,
          source: source as MessageEventSource,
        }),
      )
    }
    send({ type: 'platform.extension.copyText', text: 'hello' }, fakeWindow)
    await flushTasks()
    expect(m.clipboardWrites).toEqual(['hello'])
    expect(m.container.querySelector('.extension-action-status')?.textContent).toBe('已复制')

    send({ type: 'platform.extension.copyText', text: 'wrong-source' }, {})
    send({ type: 'other', text: 'wrong-type' }, fakeWindow)
    send({ type: 'platform.extension.copyText', text: 5 }, fakeWindow)
    send({ type: 'platform.extension.copyText', text: 'x'.repeat(8193) }, fakeWindow)
    send(null, fakeWindow)
    await flushTasks()
    expect(m.clipboardWrites).toEqual(['hello'])
  })

  it('ignores copy bridges when clipboard.write is not authorized and shows clipboard failure status', async () => {
    const denied = await mountExtension({
      descriptors: [descriptor({ mode: 'web', resourcePath: '/extensions/dev.example.web/1.0.0/def/client/index.html', clientHostApi: [] })],
    })
    const deniedIframe = denied.container.querySelector<HTMLIFrameElement>('iframe')
    if (deniedIframe === null) throw new Error('missing iframe')
    const deniedWindow = {} as Window
    Object.defineProperty(deniedIframe, 'contentWindow', { value: deniedWindow, configurable: true })
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'platform.extension.copyText', text: 'nope' },
        source: deniedWindow as MessageEventSource,
      }),
    )
    await flushTasks()
    expect(denied.clipboardWrites).toEqual([])

    const failing = await mountExtension({
      descriptors: [descriptor({ mode: 'web', resourcePath: '/extensions/dev.example.web/1.0.0/def/client/index.html' })],
      clipboardWrite: async () => {
        throw new Error('denied')
      },
    })
    const failIframe = failing.container.querySelector<HTMLIFrameElement>('iframe')
    if (failIframe === null) throw new Error('missing iframe')
    const failWindow = {} as Window
    Object.defineProperty(failIframe, 'contentWindow', { value: failWindow, configurable: true })
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'platform.extension.copyText', text: 'hello' },
        source: failWindow as MessageEventSource,
      }),
    )
    await flushTasks()
    expect(failing.container.querySelector('.extension-action-status')?.textContent).toBe('复制失败：denied')
  })

  it('removes the message bridge on unmount', async () => {
    const m = await mountExtension({
      descriptors: [descriptor({ mode: 'web', resourcePath: '/extensions/dev.example.web/1.0.0/def/client/index.html' })],
    })
    const iframe = m.container.querySelector<HTMLIFrameElement>('iframe')
    if (iframe === null) throw new Error('missing iframe')
    const fakeWindow = {} as Window
    Object.defineProperty(iframe, 'contentWindow', { value: fakeWindow, configurable: true })
    const renderer = m.renderer
    await renderer.unmount()
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'platform.extension.copyText', text: 'after-unmount' },
        source: fakeWindow as MessageEventSource,
      }),
    )
    await flushTasks()
    expect(m.clipboardWrites).toEqual([])
  })
})

describe('ExtensionRenderer polling and registry', () => {
  it('polls extensions.list and marks the view stale when the version or resource path changes', async () => {
    vi.useFakeTimers()
    let list: Record<string, unknown>[] = [descriptor()]
    const m = await mountExtension({
      list: () => list,
      resourceText: JSON.stringify(DECLARATIVE_DOC),
      pollIntervalMs: 50,
    })
    expect(contentChildren(m.container).length).toBeGreaterThan(0)
    const firstCount = m.fixture.requests.length

    list = [descriptor({ version: '2.0.0', resourcePath: '/extensions/dev.example.echo/2.0.0/new/client/extension.json' })]
    await vi.advanceTimersByTimeAsync(50)
    await Promise.resolve()
    expect(m.fixture.requests.length).toBe(firstCount + 1)
    expect(errorElement(m.container).hidden).toBe(false)
    expect(errorElement(m.container).textContent).toBe('扩展已更新或不可用，请重新打开视图')
    expect(contentChildren(m.container)).toHaveLength(0)
    const staleCount = m.fixture.requests.length
    await vi.advanceTimersByTimeAsync(500)
    expect(m.fixture.requests.length).toBe(staleCount)
  })

  it('polls extensions.list and marks the view stale when the extension is removed', async () => {
    vi.useFakeTimers()
    let list: Record<string, unknown>[] = [descriptor()]
    const m = await mountExtension({
      list: () => list,
      resourceText: JSON.stringify(DECLARATIVE_DOC),
      pollIntervalMs: 50,
    })
    list = []
    await vi.advanceTimersByTimeAsync(50)
    expect(errorElement(m.container).textContent).toBe('扩展已更新或不可用，请重新打开视图')
    expect(m.container.querySelector('.extension-content')?.children.length).toBe(0)
  })

  it('keeps content when polling returns the same version and resource path', async () => {
    vi.useFakeTimers()
    let list: Record<string, unknown>[] = [descriptor()]
    const m = await mountExtension({
      list: () => list,
      resourceText: JSON.stringify(DECLARATIVE_DOC),
      pollIntervalMs: 50,
    })
    const before = m.fixture.requests.length
    await vi.advanceTimersByTimeAsync(50)
    expect(m.fixture.requests.length).toBe(before + 1)
    expect(errorElement(m.container).hidden).toBe(true)
    expect(contentChildren(m.container).length).toBeGreaterThan(0)
    list = [descriptor()]
  })

  it('registers the extension renderer in the built-in registry', () => {
    const registry = createRendererRegistry()
    expect(registry.ids()).toEqual(['terminal', 'files', 'extension', 'webapp', 'dshremote', 'browser'])
    expect(registry.get('extension')).toBeDefined()
    expect(registry.create('extension')).toBeInstanceOf(ExtensionRenderer)
  })
})
