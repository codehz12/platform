// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import type {
  RendererConnectionState,
  RendererContext,
  RendererRequestInit,
  RendererRequestOutcome,
} from '../../src/renderers'
import { WebappRenderer } from '../../src/renderers/webapp'
import { createTestHost } from './support/fakes'
import { flushTasks } from './support/terminal'

const APP_ID = 'dsh'
const APP_ORIGIN = 'https://app.example.test:8443'
const TOKEN = 'bootstrap-token-secret'

interface RequestRecord {
  capability: string
  op: string
  init: RendererRequestInit | undefined
}

type RequestHandler = (
  capability: string,
  op: string,
  init: RendererRequestInit | undefined,
) => Promise<RendererRequestOutcome> | RendererRequestOutcome

function openResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    viewId: 'wa-view-1',
    appId: APP_ID,
    origin: APP_ORIGIN,
    bootstrapPath: '/__platform/bootstrap',
    appPath: '/',
    audience: APP_ORIGIN,
    token: TOKEN,
    expiresAtMs: 1_900_000_000_000,
    ...overrides,
  }
}

function listResult(state: 'ready' | 'unavailable' = 'ready'): Record<string, unknown> {
  return {
    apps: [{ appId: APP_ID, name: 'DSH Web', pluginId: 'dsh', state }],
  }
}

function createWebappContext(
  handler: RequestHandler,
  initialStatus: RendererConnectionState = 'ready',
) {
  let status = initialStatus
  const requests: RequestRecord[] = []
  const listeners = new Set<(state: RendererConnectionState) => void>()
  const ctx: RendererContext = {
    viewId: 'view-webapp',
    request: async (capability, op, init) => {
      requests.push({ capability, op, init })
      return await handler(capability, op, init)
    },
    host: createTestHost(),
    connection: {
      get status() {
        return status
      },
      limits: undefined,
      onStatusChange: (fn) => {
        listeners.add(fn)
        return () => listeners.delete(fn)
      },
    },
    lifecycle: { onVisibilityChange: () => () => undefined },
  }
  return {
    ctx,
    requests,
    setStatus(next: RendererConnectionState): void {
      status = next
      for (const fn of [...listeners]) fn(next)
    },
    listenerCount(): number {
      return listeners.size
    },
  }
}

const mounted: Array<{ renderer: WebappRenderer; container: HTMLElement }> = []

afterEach(async () => {
  while (mounted.length > 0) {
    const item = mounted.pop()
    if (item !== undefined) {
      await item.renderer.unmount()
      item.container.remove()
    }
  }
  document.body.replaceChildren()
  vi.useRealTimers()
})

async function mountRenderer(
  handler: RequestHandler,
  options: { status?: RendererConnectionState; handshakeTimeoutMs?: number } = {},
) {
  const fixture = createWebappContext(handler, options.status ?? 'ready')
  const container = document.createElement('div')
  document.body.append(container)
  const renderer = new WebappRenderer({
    handshakeTimeoutMs: options.handshakeTimeoutMs ?? 500,
  })
  await renderer.mount(container, fixture.ctx, {
    capability: 'webapp.v1',
    instanceId: APP_ID,
  })
  const item = { renderer, container }
  mounted.push(item)
  return { ...fixture, renderer, container }
}

function iframeOf(container: HTMLElement): HTMLIFrameElement {
  const iframe = container.querySelector<HTMLIFrameElement>('.webapp-frame')
  if (iframe === null) throw new Error('missing iframe')
  return iframe
}

function dispatchReady(iframe: HTMLIFrameElement, origin = APP_ORIGIN): void {
  window.dispatchEvent(
    new MessageEvent('message', {
      data: { type: 'platform.webapp.ready' },
      origin,
      source: iframe.contentWindow,
    }),
  )
}

function spyPostMessage(iframe: HTMLIFrameElement): ReturnType<typeof vi.fn> {
  const target = iframe.contentWindow
  if (target === null) throw new Error('missing iframe contentWindow')
  const spy = vi.fn()
  Object.defineProperty(target, 'postMessage', {
    configurable: true,
    value: spy,
  })
  return spy
}

function errorText(container: HTMLElement): string {
  return container.querySelector<HTMLElement>('.webapp-error')?.textContent ?? ''
}

describe('WebappRenderer', () => {
  it('lists, opens, creates the sandboxed iframe and sends the token only after ready', async () => {
    const { requests, container } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') return { result: listResult(), streams: {} }
      if (op === 'open') return { result: openResult(), streams: {} }
      return { result: { closed: true }, streams: {} }
    })
    expect(requests.map((item) => item.op)).toEqual(['list', 'open'])
    const iframe = iframeOf(container)
    expect(iframe.src).toBe(`${APP_ORIGIN}/__platform/bootstrap`)
    expect(iframe.getAttribute('sandbox')).toBe(
      'allow-scripts allow-same-origin allow-forms allow-downloads',
    )
    expect(iframe.getAttribute('referrerpolicy')).toBe('no-referrer')
    expect(iframe.title).toBe('DSH Web')
    expect(container.innerHTML).not.toContain(TOKEN)
    expect(container.textContent).not.toContain(TOKEN)

    const post = spyPostMessage(iframe)
    dispatchReady(iframe)
    expect(post).toHaveBeenCalledTimes(1)
    expect(post).toHaveBeenCalledWith(
      { type: 'platform.webapp.token', token: TOKEN },
      APP_ORIGIN,
    )
    dispatchReady(iframe)
    expect(post).toHaveBeenCalledTimes(1)
    expect(container.innerHTML).not.toContain(TOKEN)
    expect(container.textContent).not.toContain(TOKEN)
  })

  it('keeps a visible loading state until the app document loads', async () => {
    const { container } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') return { result: listResult(), streams: {} }
      if (op === 'open') return { result: openResult(), streams: {} }
      return { result: { closed: true }, streams: {} }
    })
    const iframe = iframeOf(container)
    const loading = container.querySelector<HTMLElement>('.webapp-loading')
    expect(loading?.hidden).toBe(false)
    iframe.dispatchEvent(new Event('load'))
    dispatchReady(iframe)
    // Bootstrap document load plus ready is not enough: DSH's app bundle may
    // still be downloading.
    expect(loading?.hidden).toBe(false)
    iframe.dispatchEvent(new Event('load'))
    expect(loading?.hidden).toBe(true)
  })

  it('ignores ready messages from a wrong origin or source and times out without a token', async () => {
    vi.useFakeTimers()
    const { container, requests } = await mountRenderer(
      async (_cap, op) => {
        if (op === 'list') return { result: listResult(), streams: {} }
        if (op === 'open') return { result: openResult(), streams: {} }
        return { result: { closed: true }, streams: {} }
      },
      { handshakeTimeoutMs: 40 },
    )
    const iframe = iframeOf(container)
    const post = spyPostMessage(iframe)
    dispatchReady(iframe, 'https://evil.example.test')
    window.dispatchEvent(
      new MessageEvent('message', {
        data: { type: 'platform.webapp.ready' },
        origin: APP_ORIGIN,
        source: window,
      }),
    )
    expect(post).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(60)
    await Promise.resolve()
    expect(errorText(container)).toBe('应用加载超时')
    expect(container.querySelector('iframe')).toBeNull()
    expect(post).not.toHaveBeenCalled()
    expect(requests.map((item) => item.op)).toContain('close')
  })

  it('shows an error without creating an iframe when no app is registered', async () => {
    const { container, requests } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') return { result: { apps: [] }, streams: {} }
      throw new Error('should not open')
    })
    expect(requests.map((item) => item.op)).toEqual(['list'])
    expect(container.querySelector('iframe')).toBeNull()
    expect(errorText(container)).toBe('应用不可用')
  })

  it('shows unavailable without opening when list says the app is unavailable', async () => {
    const { container, requests } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') return { result: listResult('unavailable'), streams: {} }
      throw new Error('should not open')
    })
    expect(requests.map((item) => item.op)).toEqual(['list'])
    expect(container.querySelector('iframe')).toBeNull()
    expect(errorText(container)).toBe('应用不可用')
  })

  it('rejects an invalid open result before creating an iframe', async () => {
    const { container } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') return { result: listResult(), streams: {} }
      return { result: openResult({ origin: 'http://app.example.test' }), streams: {} }
    })
    expect(container.querySelector('iframe')).toBeNull()
    expect(errorText(container)).toContain('应用响应无效')
    expect(errorText(container)).not.toContain(TOKEN)
  })

  it('closes the server view and removes the iframe on unmount', async () => {
    const { container, renderer, requests, listenerCount } = await mountRenderer(
      async (_cap, op) => {
        if (op === 'list') return { result: listResult(), streams: {} }
        if (op === 'open') return { result: openResult(), streams: {} }
        return { result: { closed: true }, streams: {} }
      },
    )
    expect(listenerCount()).toBe(1)
    await renderer.unmount()
    expect(container.querySelector('iframe')).toBeNull()
    expect(listenerCount()).toBe(0)
    const close = requests.find((item) => item.op === 'close')
    expect(close?.init?.params).toEqual({ viewId: 'wa-view-1' })
  })

  it('shows a connection overlay and renews or reopens on reconnect', async () => {
    let renewFails = true
    const { container, setStatus, requests } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') return { result: listResult(), streams: {} }
      if (op === 'open') {
        return {
          result: openResult({ viewId: 'wa-view-1', token: 'open-token' }),
          streams: {},
        }
      }
      if (op === 'renew') {
        if (renewFails) throw new Error('webapp.view_not_found')
        return { result: openResult({ viewId: 'wa-view-1', token: 'renewed-token' }), streams: {} }
      }
      return { result: { closed: true }, streams: {} }
    })
    const firstIframe = iframeOf(container)
    setStatus('reconnecting')
    const overlay = container.querySelector<HTMLElement>('.webapp-connection')
    expect(overlay?.hidden).toBe(false)
    expect(firstIframe.hasAttribute('inert')).toBe(true)

    setStatus('ready')
    await flushTasks()
    const secondIframe = iframeOf(container)
    expect(secondIframe).not.toBe(firstIframe)
    expect(requests.map((item) => item.op)).toEqual(['list', 'open', 'list', 'renew', 'open'])
    expect(secondIframe.src).toBe(`${APP_ORIGIN}/__platform/bootstrap`)

    renewFails = false
    setStatus('reconnecting')
    setStatus('ready')
    await flushTasks()
    expect(requests.map((item) => item.op).slice(-2)).toEqual(['list', 'renew'])
    expect(iframeOf(container)).not.toBe(secondIframe)
  })

  it('marks an unavailable app on reconnect and closes the old session', async () => {
    let unavailable = false
    const { container, setStatus, requests } = await mountRenderer(async (_cap, op) => {
      if (op === 'list') {
        return { result: unavailable ? listResult('unavailable') : listResult(), streams: {} }
      }
      if (op === 'open') return { result: openResult(), streams: {} }
      return { result: { closed: true }, streams: {} }
    })
    expect(container.querySelector('iframe')).not.toBeNull()
    unavailable = true
    setStatus('reconnecting')
    setStatus('ready')
    await flushTasks()
    expect(container.querySelector('iframe')).toBeNull()
    expect(errorText(container)).toBe('应用不可用')
    expect(requests.some((item) => item.op === 'close')).toBe(true)
  })

  it('does not request list/open until a non-ready connection becomes ready', async () => {
    const { container, setStatus, requests } = await mountRenderer(
      async (_cap, op) => {
        if (op === 'list') return { result: listResult(), streams: {} }
        if (op === 'open') return { result: openResult(), streams: {} }
        return { result: { closed: true }, streams: {} }
      },
      { status: 'reconnecting' },
    )
    expect(requests).toEqual([])
    expect(container.querySelector('.webapp-connection')?.hasAttribute('hidden')).toBe(false)
    setStatus('ready')
    await flushTasks()
    expect(requests.map((item) => item.op)).toEqual(['list', 'open'])
    expect(container.querySelector('iframe')).not.toBeNull()
  })
})
