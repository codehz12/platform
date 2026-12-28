// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type {
  RendererConnectionState,
  RendererContext,
  RendererRequestInit,
  RendererRequestOutcome,
} from '../../src/renderers'
import { BrowserRenderer } from '../../src/renderers/browser'
import { ClientError } from '../../src/protocol/errors'
import { createTestHost } from './support/fakes'

const JPEG = new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02])
const JPEG_B = new Uint8Array([0xff, 0xd8, 0xff, 0xe1, 0x03, 0x04])
const URL_A = 'https://example.test/'
const URL_B = 'https://example.test/next'

function element(index: number, overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: index,
    tag: 'button',
    role: 'button',
    name: `元素${index}`,
    x: 10,
    y: 20,
    width: 80,
    height: 30,
    ...overrides,
  }
}

function snapshotResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    url: URL_A,
    title: 'Example',
    width: 412,
    height: 732,
    elements: [
      element(1, { name: '登录' }),
      element(2, { tag: 'a', role: 'link', name: '帮助', x: 100, y: 200, width: 40, height: 20 }),
    ],
    elementsTruncated: false,
    ...overrides,
  }
}

function snapshotOutcome(
  result: Record<string, unknown> = snapshotResult(),
  payload: Uint8Array = JPEG,
): RendererRequestOutcome {
  return { result, payload, streams: {} }
}

interface RequestRecord {
  capability: string
  op: string
  init: RendererRequestInit | undefined
}

type Handler = (
  capability: string,
  op: string,
  init: RendererRequestInit | undefined,
) => Promise<RendererRequestOutcome> | RendererRequestOutcome

function createContext(handler: Handler, initialStatus: RendererConnectionState = 'ready') {
  let status = initialStatus
  const requests: RequestRecord[] = []
  const listeners = new Set<(state: RendererConnectionState) => void>()
  const ctx: RendererContext = {
    viewId: 'view-browser',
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
    ops: () => requests.map((record) => record.op),
    setStatus(next: RendererConnectionState): void {
      status = next
      for (const fn of [...listeners]) fn(next)
    },
    listenerCount(): number {
      return listeners.size
    },
  }
}

const mounted: Array<{ renderer: BrowserRenderer; container: HTMLElement }> = []
const originalCreateObjectURL = URL.createObjectURL
const originalRevokeObjectURL = URL.revokeObjectURL
let revoked: string[] = []
let originalWindowResizeObserver: unknown

function makeRect(left: number, top: number, width: number, height: number): DOMRect {
  return {
    left,
    top,
    width,
    height,
    right: left + width,
    bottom: top + height,
    x: left,
    y: top,
    toJSON: () => ({ left, top, width, height, right: left + width, bottom: top + height, x: left, y: top }),
  } as unknown as DOMRect
}

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = []
  readonly targets: Element[] = []
  disconnected = false
  private readonly callback: ResizeObserverCallback

  constructor(callback: ResizeObserverCallback) {
    this.callback = callback
    FakeResizeObserver.instances.push(this)
  }

  observe(target: Element): void {
    this.targets.push(target)
  }

  unobserve(): void {}

  disconnect(): void {
    this.disconnected = true
  }

  trigger(): void {
    this.callback([], this as unknown as ResizeObserver)
  }
}

const windowWithObserver = window as unknown as { ResizeObserver?: unknown }

beforeEach(() => {
  revoked = []
  originalWindowResizeObserver = windowWithObserver.ResizeObserver
  FakeResizeObserver.instances = []
  let sequence = 0
  Object.defineProperty(URL, 'createObjectURL', {
    configurable: true,
    writable: true,
    value: vi.fn(() => `blob:mock-${(sequence += 1)}`),
  })
  Object.defineProperty(URL, 'revokeObjectURL', {
    configurable: true,
    writable: true,
    value: vi.fn((url: string) => {
      revoked.push(url)
    }),
  })
})

afterEach(async () => {
  while (mounted.length > 0) {
    const item = mounted.pop()
    if (item !== undefined) {
      await item.renderer.unmount()
      item.container.remove()
    }
  }
  Object.defineProperty(URL, 'createObjectURL', {
    configurable: true,
    writable: true,
    value: originalCreateObjectURL,
  })
  Object.defineProperty(URL, 'revokeObjectURL', {
    configurable: true,
    writable: true,
    value: originalRevokeObjectURL,
  })
  if (originalWindowResizeObserver === undefined) {
    delete windowWithObserver.ResizeObserver
  } else {
    windowWithObserver.ResizeObserver = originalWindowResizeObserver
  }
  vi.useRealTimers()
  document.body.replaceChildren()
  vi.restoreAllMocks()
})

async function mountRenderer(
  handler: Handler,
  options: {
    status?: RendererConnectionState
    screenRect?: { left?: number; top?: number; width: number; height: number }
    observer?: boolean
  } = {},
) {
  if (options.screenRect !== undefined) {
    const screenRect = options.screenRect
    const original = HTMLElement.prototype.getBoundingClientRect
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(
      function (this: HTMLElement) {
        if (this.classList.contains('browser-screen')) {
          return makeRect(
            screenRect.left ?? 0,
            screenRect.top ?? 0,
            screenRect.width,
            screenRect.height,
          )
        }
        return original.call(this)
      },
    )
  }
  if (options.observer === true) {
    windowWithObserver.ResizeObserver = FakeResizeObserver
  }
  const fixture = createContext(handler, options.status ?? 'ready')
  const container = document.createElement('div')
  document.body.append(container)
  const renderer = new BrowserRenderer()
  await renderer.mount(container, fixture.ctx, {
    capability: 'browser.v1',
    instanceId: 'browser',
  })
  mounted.push({ renderer, container })
  return { ...fixture, renderer, container }
}

function echoResizeHandler(
  extra: (op: string, init: RendererRequestInit | undefined) => RendererRequestOutcome | undefined = () => undefined,
): Handler {
  return (_capability, op, init) => {
    const handled = extra(op, init)
    if (handled !== undefined) return handled
    if (op === 'resize') {
      const params = init?.params ?? {}
      const width = typeof params.width === 'number' ? params.width : 412
      const height = typeof params.height === 'number' ? params.height : 732
      return snapshotOutcome(snapshotResult({ width, height }))
    }
    return snapshotOutcome(snapshotResult())
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for browser renderer')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

async function waitForIdle(container: HTMLElement): Promise<void> {
  await waitFor(
    () =>
      container.querySelector<HTMLButtonElement>('[data-action="browser-reload"]')?.disabled ===
      false,
  )
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function stubRect(
  element: Element,
  rect: { left: number; top: number; width: number; height: number },
): void {
  Object.defineProperty(element, 'getBoundingClientRect', {
    configurable: true,
    value: () => makeRect(rect.left, rect.top, rect.width, rect.height),
  })
}

function errorText(container: HTMLElement): string {
  return container.querySelector<HTMLElement>('.browser-error')?.textContent ?? ''
}

function imageOf(container: HTMLElement): HTMLImageElement {
  const image = container.querySelector<HTMLImageElement>('.browser-screenshot')
  if (image === null) throw new Error('missing screenshot image')
  return image
}

function screenOf(container: HTMLElement): HTMLElement {
  const screen = container.querySelector<HTMLElement>('.browser-screen')
  if (screen === null) throw new Error('missing browser screen')
  return screen
}

function touchAt(
  target: EventTarget,
  type: 'touchstart' | 'touchmove' | 'touchend' | 'touchcancel',
  x: number,
  y: number,
): TouchEvent {
  const touch = {
    clientX: x,
    clientY: y,
    pageX: x,
    pageY: y,
    screenX: x,
    screenY: y,
    identifier: 1,
    target,
  } as unknown as Touch
  const active = type === 'touchend' || type === 'touchcancel' ? [] : [touch]
  const event = new TouchEvent(type, {
    bubbles: true,
    cancelable: true,
    touches: active,
    targetTouches: active,
    changedTouches: [touch],
  })
  target.dispatchEvent(event)
  return event
}

function pointerAt(
  target: EventTarget,
  type: 'pointerdown' | 'pointermove' | 'pointerup' | 'pointercancel',
  x: number,
  y: number,
  pointerId = 7,
): PointerEvent {
  const event = new PointerEvent(type, {
    bubbles: true,
    cancelable: true,
    clientX: x,
    clientY: y,
    pointerId,
    pointerType: 'touch',
    isPrimary: true,
    button: 0,
    buttons: type === 'pointerup' ? 0 : 1,
  })
  target.dispatchEvent(event)
  return event
}

function wheelAt(target: EventTarget, deltaY: number): WheelEvent {
  const event = new WheelEvent('wheel', {
    bubbles: true,
    cancelable: true,
    deltaY,
  })
  target.dispatchEvent(event)
  return event
}

describe('BrowserRenderer', () => {
  it('resizes to the measured screen on mount and renders compact chrome with hidden panels', async () => {
    const result = snapshotResult({
      elements: Array.from({ length: 35 }, (_, index) => element(index + 1)),
    })
    const { requests, container, listenerCount } = await mountRenderer(() =>
      snapshotOutcome(result),
    )
    expect(requests).toEqual([
      { capability: 'browser.v1', op: 'resize', init: { params: { width: 412, height: 732 } } },
    ])
    expect(container.querySelector('.browser-status-url')?.textContent).toBe(URL_A)
    expect(container.querySelector('.browser-status-title')?.textContent).toBe('Example')
    expect(imageOf(container).src).toBe('blob:mock-1')
    const urlInput = container.querySelector<HTMLInputElement>('.browser-url-input')
    expect(urlInput?.value).toBe(URL_A)
    expect(urlInput?.dataset.role).toBe('browser-url')
    const buttons = container.querySelectorAll<HTMLButtonElement>('.browser-element')
    expect(buttons).toHaveLength(30)
    expect(buttons[0]?.textContent).toBe('[button] 元素1')
    expect(container.querySelector('.browser-elements-hint')?.textContent).toContain('前 30')
    expect(container.querySelector('.browser-status-truncated')?.textContent).toContain('共 35 个')
    expect(listenerCount()).toBe(1)

    // Optional surfaces start hidden: only the compact chrome is permanent.
    expect(container.querySelector<HTMLElement>('.browser-elements-panel')?.hidden).toBe(true)
    expect(container.querySelector<HTMLElement>('.browser-composer')?.hidden).toBe(true)
    expect(container.querySelector<HTMLElement>('.browser-menu')?.hidden).toBe(true)
    expect(container.querySelector('[data-action="browser-scroll-up"]')).toBeNull()
    expect(container.querySelector('[data-action="browser-scroll-down"]')).toBeNull()
    expect(container.querySelector('.browser-input-row')).toBeNull()

    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-go"]')?.textContent,
    ).toBe('前往')
    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-back"]')?.getAttribute(
        'aria-label',
      ),
    ).toBe('后退')
    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-forward"]')?.getAttribute(
        'aria-label',
      ),
    ).toBe('前进')
    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-reload"]')?.getAttribute(
        'aria-label',
      ),
    ).toBe('刷新')
    expect(
      container
        .querySelector<HTMLButtonElement>('[data-action="browser-menu"]')
        ?.getAttribute('aria-expanded'),
    ).toBe('false')
  })

  it.each([
    { width: 500, height: 900 },
    { width: 120, height: 100 },
    { width: 2000, height: 3000 },
  ])(
    'measures and clamps the screen before the initial $width x $height resize',
    async ({ width, height }) => {
      const { requests, renderer } = await mountRenderer(echoResizeHandler(), {
        screenRect: { width, height },
      })
      const expected = {
        width: Math.min(1024, Math.max(240, Math.round(width))),
        height: Math.min(1600, Math.max(240, Math.round(height))),
      }
      expect(requests[0]).toEqual({
        capability: 'browser.v1',
        op: 'resize',
        init: { params: expected },
      })
      await renderer.unmount()
    },
  )

  it('debounces resize observer/window changes by 120ms, applies the 8px threshold, and handles reconnect', async () => {
    const { requests, container, renderer, setStatus } = await mountRenderer(echoResizeHandler(), {
      observer: true,
    })
    const observer = FakeResizeObserver.instances[0]
    if (observer === undefined) throw new Error('ResizeObserver was not constructed')
    const screen = screenOf(container)
    expect(observer.targets).toContain(screen)
    expect(requests.filter((record) => record.op === 'resize')).toHaveLength(1)

    vi.useFakeTimers()
    stubRect(screen, { left: 0, top: 0, width: 700, height: 900 })
    observer.trigger()
    observer.trigger()
    vi.advanceTimersByTime(119)
    expect(requests.filter((record) => record.op === 'resize')).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    let resizes = requests.filter((record) => record.op === 'resize')
    expect(resizes).toHaveLength(2)
    expect(resizes[1]?.init?.params).toEqual({ width: 700, height: 900 })

    // A change under 8px in both axes is ignored.
    stubRect(screen, { left: 0, top: 0, width: 706, height: 904 })
    observer.trigger()
    vi.advanceTimersByTime(200)
    expect(requests.filter((record) => record.op === 'resize')).toHaveLength(2)

    // Window resize uses the same debounce.
    stubRect(screen, { left: 0, top: 0, width: 800, height: 1000 })
    window.dispatchEvent(new Event('resize'))
    vi.advanceTimersByTime(119)
    expect(requests.filter((record) => record.op === 'resize')).toHaveLength(2)
    await vi.advanceTimersByTimeAsync(1)
    resizes = requests.filter((record) => record.op === 'resize')
    expect(resizes).toHaveLength(3)
    expect(resizes[2]?.init?.params).toEqual({ width: 800, height: 1000 })

    // No resize while disconnected; reconnect resizes when the size changed.
    setStatus('reconnecting')
    stubRect(screen, { left: 0, top: 0, width: 900, height: 1100 })
    window.dispatchEvent(new Event('resize'))
    observer.trigger()
    vi.advanceTimersByTime(300)
    expect(requests.filter((record) => record.op === 'resize')).toHaveLength(3)
    expect(requests.some((record) => record.op === 'click')).toBe(false)

    setStatus('ready')
    await vi.advanceTimersByTimeAsync(0)
    resizes = requests.filter((record) => record.op === 'resize')
    expect(resizes).toHaveLength(4)
    expect(resizes[3]?.init?.params).toEqual({ width: 900, height: 1100 })

    // Reconnecting at the same size refreshes with snapshot, not resize.
    setStatus('reconnecting')
    setStatus('ready')
    await vi.advanceTimersByTimeAsync(0)
    expect(requests[requests.length - 1]?.op).toBe('snapshot')

    await renderer.unmount()
    expect(observer.disconnected).toBe(true)
    const countAfterUnmount = requests.length
    observer.trigger()
    window.dispatchEvent(new Event('resize'))
    vi.advanceTimersByTime(300)
    expect(requests.length).toBe(countAfterUnmount)
  })

  it('maps direct taps to snapshot width/height and replaces/revokes screenshot URLs', async () => {
    let count = 0
    const { requests, container } = await mountRenderer(() => {
      count += 1
      return snapshotOutcome(
        snapshotResult({ url: count > 1 ? URL_B : URL_A, width: 600, height: 900 }),
        count > 1 ? JPEG_B : JPEG,
      )
    })
    const image = imageOf(container)
    stubRect(image, { left: 10, top: 20, width: 600, height: 900 })
    image.dispatchEvent(
      new MouseEvent('click', { bubbles: true, clientX: 10 + 300, clientY: 20 + 450 }),
    )
    await waitFor(() => requests.some((record) => record.op === 'click'))
    const click = requests.find((record) => record.op === 'click')
    expect(click?.init?.params).toEqual({ x: 300, y: 450 })
    await waitFor(() => imageOf(container).src === 'blob:mock-2')
    expect(revoked).toContain('blob:mock-1')
    expect(container.querySelector<HTMLInputElement>('.browser-url-input')?.value).toBe(URL_B)

    await waitForIdle(container)
    const second = imageOf(container)
    stubRect(second, { left: 0, top: 0, width: 600, height: 900 })
    second.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 90, clientY: 180 }))
    await waitFor(() => requests.filter((record) => record.op === 'click').length === 2)
    expect(requests.filter((record) => record.op === 'click')[1]?.init?.params).toEqual({
      x: 90,
      y: 180,
    })
  })

  it('falls back to the screen rect for tap mapping when the image rect is unmeasurable', async () => {
    const { requests, container } = await mountRenderer(echoResizeHandler())
    const screen = screenOf(container)
    stubRect(screen, { left: 0, top: 0, width: 300, height: 600 })
    screen.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 150, clientY: 300 }))
    await waitFor(() => requests.some((record) => record.op === 'click'))
    expect(requests.find((record) => record.op === 'click')?.init?.params).toEqual({
      x: 206,
      y: 366,
    })
  })

  it('maps touch swipes to scroll/history, clamps scroll, blocks native scrolling, and suppresses click', async () => {
    const { requests, container } = await mountRenderer(echoResizeHandler())
    const screen = screenOf(container)

    // Swipe up => scroll down. The move event is not cancellable by the page.
    touchAt(screen, 'touchstart', 200, 500)
    const move = touchAt(screen, 'touchmove', 200, 400)
    const end = touchAt(screen, 'touchend', 200, 300)
    expect(move.defaultPrevented).toBe(true)
    expect(end.defaultPrevented).toBe(true)
    await waitFor(() => requests.some((record) => record.op === 'scroll'))
    expect(requests.find((record) => record.op === 'scroll')?.init?.params).toEqual({ dy: 200 })
    // The compatibility click after a swipe must not become a tap click.
    screen.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 200, clientY: 300 }))
    expect(requests.some((record) => record.op === 'click')).toBe(false)
    await waitForIdle(container)

    // Swipe left => forward, swipe right => back.
    touchAt(screen, 'touchstart', 300, 100)
    touchAt(screen, 'touchmove', 200, 100)
    touchAt(screen, 'touchend', 100, 100)
    await waitFor(() => requests.some((record) => record.op === 'forward'))
    await waitForIdle(container)

    touchAt(screen, 'touchstart', 100, 100)
    touchAt(screen, 'touchmove', 200, 100)
    touchAt(screen, 'touchend', 300, 100)
    await waitFor(() => requests.some((record) => record.op === 'back'))
    await waitForIdle(container)

    // Long downward swipe => negative scroll clamped to -2000.
    touchAt(screen, 'touchstart', 200, 0)
    touchAt(screen, 'touchmove', 200, 1500)
    touchAt(screen, 'touchend', 200, 3000)
    await waitFor(() =>
      requests.some((record) => record.op === 'scroll' && record.init?.params?.dy === -2000),
    )
    await waitForIdle(container)

    // A sub-threshold drag in the tap slop band is neither a scroll nor a click.
    const before = requests.length
    touchAt(screen, 'touchstart', 200, 200)
    touchAt(screen, 'touchmove', 200, 212)
    touchAt(screen, 'touchend', 200, 212)
    await new Promise((resolve) => setTimeout(resolve, 10))
    expect(requests.length).toBe(before)
  })

  it('maps pointer swipes to the same scroll and history operations', async () => {
    const { requests, container } = await mountRenderer(echoResizeHandler())
    const screen = screenOf(container)
    pointerAt(screen, 'pointerdown', 200, 500, 7)
    const move = pointerAt(screen, 'pointermove', 200, 300, 7)
    pointerAt(screen, 'pointerup', 200, 200, 7)
    expect(move.defaultPrevented).toBe(true)
    await waitFor(() =>
      requests.some((record) => record.op === 'scroll' && record.init?.params?.dy === 300),
    )
    await waitForIdle(container)

    pointerAt(screen, 'pointerdown', 300, 100, 7)
    pointerAt(screen, 'pointermove', 100, 100, 7)
    pointerAt(screen, 'pointerup', 50, 100, 7)
    await waitFor(() => requests.some((record) => record.op === 'forward'))
  })

  it('debounces and clamps wheel scrolling on desktop without native scrolling', async () => {
    const { requests, container } = await mountRenderer(echoResizeHandler())
    const screen = screenOf(container)
    vi.useFakeTimers()
    const first = wheelAt(screen, 120)
    wheelAt(screen, 80)
    wheelAt(screen, 3000)
    expect(first.defaultPrevented).toBe(true)
    expect(requests.some((record) => record.op === 'scroll')).toBe(false)
    vi.advanceTimersByTime(119)
    expect(requests.some((record) => record.op === 'scroll')).toBe(false)
    await vi.advanceTimersByTimeAsync(1)
    let scrolls = requests.filter((record) => record.op === 'scroll')
    expect(scrolls).toHaveLength(1)
    expect(scrolls[0]?.init?.params).toEqual({ dy: 2000 })

    wheelAt(screen, -5000)
    await vi.advanceTimersByTimeAsync(120)
    scrolls = requests.filter((record) => record.op === 'scroll')
    expect(scrolls).toHaveLength(2)
    expect(scrolls[1]?.init?.params).toEqual({ dy: -2000 })
  })

  it('auto-opens the composer when tapping an editable element and sends text and keys', async () => {
    const elements = [
      element(1, { name: '登录' }),
      element(2, {
        tag: 'input',
        role: 'textbox',
        name: '邮箱',
        x: 100,
        y: 300,
        width: 200,
        height: 40,
      }),
    ]
    const handler: Handler = (_capability, op, init) => {
      if (op === 'resize') {
        const params = init?.params ?? {}
        return snapshotOutcome(
          snapshotResult({
            width: typeof params.width === 'number' ? params.width : 412,
            height: typeof params.height === 'number' ? params.height : 732,
            elements,
          }),
        )
      }
      return snapshotOutcome(snapshotResult({ elements }))
    }
    const { requests, container } = await mountRenderer(handler)
    const composer = container.querySelector<HTMLElement>('.browser-composer')
    expect(composer?.hidden).toBe(true)
    const image = imageOf(container)
    stubRect(image, { left: 0, top: 0, width: 412, height: 732 })

    // A non-editable tap clicks the page but does not open the composer.
    image.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 50, clientY: 35 }))
    await waitFor(() => requests.some((record) => record.op === 'click'))
    await waitForIdle(container)
    expect(composer?.hidden).toBe(true)

    // A tap inside the input opens the composer and focuses its text field.
    image.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 200, clientY: 320 }))
    await waitFor(() => requests.filter((record) => record.op === 'click').length === 2)
    expect(composer?.hidden).toBe(false)
    const textInput = container.querySelector<HTMLInputElement>('.browser-text-input')
    if (textInput === null) throw new Error('missing composer input')
    await waitFor(() => document.activeElement === textInput)

    textInput.value = '你好'
    container.querySelector<HTMLButtonElement>('[data-action="browser-type"]')!.click()
    await waitFor(() => requests.some((record) => record.op === 'type'))
    expect(requests.find((record) => record.op === 'type')?.init?.params).toEqual({ text: '你好' })
    await waitFor(() => textInput.value === '')
    await waitForIdle(container)

    for (const [action, key] of [
      ['browser-key-enter', 'Enter'],
      ['browser-key-backspace', 'Backspace'],
      ['browser-key-tab', 'Tab'],
      ['browser-key-escape', 'Escape'],
    ] as const) {
      container.querySelector<HTMLButtonElement>(`[data-action="${action}"]`)!.click()
      await waitFor(() =>
        requests.some((record) => record.op === 'key' && record.init?.params?.key === key),
      )
      await waitForIdle(container)
    }

    container.querySelector<HTMLButtonElement>('[data-action="browser-composer-close"]')!.click()
    expect(composer?.hidden).toBe(true)
  })

  it('sends typed text on Enter and keeps input key events out of the shell', async () => {
    const { requests, container } = await mountRenderer(echoResizeHandler())
    const bubbleListener = vi.fn()
    container.addEventListener('keydown', bubbleListener)

    const urlInput = container.querySelector<HTMLInputElement>('.browser-url-input')!
    urlInput.value = URL_B
    const urlEnter = new KeyboardEvent('keydown', {
      key: 'Enter',
      bubbles: true,
      cancelable: true,
    })
    urlInput.dispatchEvent(urlEnter)
    expect(urlEnter.defaultPrevented).toBe(true)
    await waitFor(() => requests.some((record) => record.op === 'navigate'))
    expect(requests.find((record) => record.op === 'navigate')?.init?.params).toEqual({
      url: URL_B,
    })
    await waitForIdle(container)

    const escape = new KeyboardEvent('keydown', {
      key: 'Escape',
      bubbles: true,
      cancelable: true,
    })
    urlInput.dispatchEvent(escape)
    expect(escape.defaultPrevented).toBe(true)

    container.querySelector<HTMLButtonElement>('[data-action="browser-menu"]')!.click()
    container.querySelector<HTMLButtonElement>('[data-action="browser-toggle-keyboard"]')!.click()
    const textInput = container.querySelector<HTMLInputElement>('.browser-text-input')!
    textInput.value = 'hello'
    const textEnter = new KeyboardEvent('keydown', {
      key: 'Enter',
      bubbles: true,
      cancelable: true,
    })
    textInput.dispatchEvent(textEnter)
    expect(textEnter.defaultPrevented).toBe(true)
    await waitFor(() =>
      requests.some(
        (record) => record.op === 'type' && record.init?.params?.text === 'hello',
      ),
    )
    expect(bubbleListener).not.toHaveBeenCalled()
  })

  it('hides the elements drawer until toggled from the menu, clicks elements, and closes it', async () => {
    const elements = [
      element(1, { tag: 'button', role: 'button', name: '登录' }),
      element(2, {
        tag: 'textarea',
        role: 'textbox',
        name: '备注',
        x: 100,
        y: 200,
        width: 120,
        height: 60,
      }),
    ]
    const handler = echoResizeHandler((op, init) => {
      if (op === 'resize') {
        const params = init?.params ?? {}
        return snapshotOutcome(
          snapshotResult({
            width: typeof params.width === 'number' ? params.width : 412,
            height: typeof params.height === 'number' ? params.height : 732,
            elements,
          }),
        )
      }
      return snapshotOutcome(snapshotResult({ elements }))
    })
    const { requests, container } = await mountRenderer(handler)
    const panel = container.querySelector<HTMLElement>('.browser-elements-panel')
    const menu = container.querySelector<HTMLElement>('.browser-menu')
    const menuButton = container.querySelector<HTMLButtonElement>('[data-action="browser-menu"]')!
    expect(panel?.hidden).toBe(true)
    expect(menu?.hidden).toBe(true)

    menuButton.click()
    expect(menu?.hidden).toBe(false)
    expect(menuButton.getAttribute('aria-expanded')).toBe('true')
    container.querySelector<HTMLButtonElement>('[data-action="browser-toggle-elements"]')!.click()
    expect(panel?.hidden).toBe(false)
    expect(menu?.hidden).toBe(true)
    expect(menuButton.getAttribute('aria-expanded')).toBe('false')
    expect(container.querySelectorAll('.browser-element')).toHaveLength(2)

    // Non-editable element: sends click at its center, keeps the drawer open.
    container.querySelectorAll<HTMLButtonElement>('.browser-element')[0]!.click()
    await waitFor(() => requests.some((record) => record.op === 'click'))
    expect(requests.find((record) => record.op === 'click')?.init?.params).toEqual({ x: 50, y: 35 })
    expect(panel?.hidden).toBe(false)
    await waitForIdle(container)
    expect(container.querySelector<HTMLElement>('.browser-composer')?.hidden).toBe(true)

    // Editable element (inferred from tag/role): auto-opens the composer.
    const editable = container.querySelectorAll<HTMLButtonElement>('.browser-element')[1]!
    expect(editable.textContent).toBe('[textbox] 备注')
    editable.click()
    await waitFor(() => requests.filter((record) => record.op === 'click').length === 2)
    expect(requests.filter((record) => record.op === 'click')[1]?.init?.params).toEqual({
      x: 160,
      y: 230,
    })
    expect(container.querySelector<HTMLElement>('.browser-composer')?.hidden).toBe(false)

    container.querySelector<HTMLButtonElement>('[data-action="browser-elements-close"]')!.click()
    expect(panel?.hidden).toBe(true)
  })

  it('toggles the menu, closes it on outside clicks, and toggles the keyboard composer', async () => {
    const { container } = await mountRenderer(echoResizeHandler())
    const menu = container.querySelector<HTMLElement>('.browser-menu')!
    const menuButton = container.querySelector<HTMLButtonElement>('[data-action="browser-menu"]')!
    const toggleKeyboard = container.querySelector<HTMLButtonElement>(
      '[data-action="browser-toggle-keyboard"]',
    )!
    const composer = container.querySelector<HTMLElement>('.browser-composer')!

    menuButton.click()
    expect(menu.hidden).toBe(false)
    container.querySelector<HTMLElement>('.browser-status')!.dispatchEvent(
      new MouseEvent('click', { bubbles: true }),
    )
    expect(menu.hidden).toBe(true)

    menuButton.click()
    toggleKeyboard.click()
    expect(menu.hidden).toBe(true)
    expect(composer.hidden).toBe(false)
    const textInput = container.querySelector<HTMLInputElement>('.browser-text-input')!
    await waitFor(() => document.activeElement === textInput)

    menuButton.click()
    toggleKeyboard.click()
    expect(composer.hidden).toBe(true)
    expect(menu.hidden).toBe(true)

    menuButton.click()
    expect(menu.hidden).toBe(false)
    menuButton.click()
    expect(menu.hidden).toBe(true)
  })

  it('ignores screen/interaction while busy or while the connection is not ready', async () => {
    const slowReload = deferred<RendererRequestOutcome>()
    let blockReload = false
    const { requests, container, setStatus } = await mountRenderer(async (_cap, op) => {
      if (op === 'reload' && blockReload) return await slowReload.promise
      return snapshotOutcome()
    })
    await waitForIdle(container)
    blockReload = true
    container.querySelector<HTMLButtonElement>('[data-action="browser-reload"]')!.click()
    await waitFor(() => requests.filter((record) => record.op === 'reload').length === 1)
    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-reload"]')?.disabled,
    ).toBe(true)
    // Force events past the disabled attribute to prove runtime guards.
    container
      .querySelector<HTMLButtonElement>('[data-action="browser-reload"]')!
      .dispatchEvent(new MouseEvent('click', { bubbles: true }))
    container
      .querySelector<HTMLButtonElement>('[data-action="browser-back"]')!
      .dispatchEvent(new MouseEvent('click', { bubbles: true }))
    const image = imageOf(container)
    stubRect(image, { left: 0, top: 0, width: 412, height: 732 })
    image.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 100, clientY: 100 }))
    const screen = screenOf(container)
    touchAt(screen, 'touchstart', 200, 500)
    touchAt(screen, 'touchmove', 200, 300)
    touchAt(screen, 'touchend', 200, 200)
    expect(requests.filter((record) => record.op === 'reload')).toHaveLength(1)
    expect(requests.some((record) => record.op === 'back')).toBe(false)
    expect(requests.some((record) => record.op === 'click')).toBe(false)
    expect(requests.some((record) => record.op === 'scroll')).toBe(false)
    slowReload.resolve(snapshotOutcome())
    await waitForIdle(container)

    setStatus('reconnecting')
    expect(container.querySelector<HTMLElement>('.browser-connection')?.hidden).toBe(false)
    expect(container.querySelector<HTMLElement>('.browser-connection')?.textContent).toContain(
      '连接已断开',
    )
    const before = requests.length
    container
      .querySelector<HTMLButtonElement>('[data-action="browser-reload"]')!
      .dispatchEvent(new MouseEvent('click', { bubbles: true }))
    wheelAt(screen, 120)
    await new Promise((resolve) => setTimeout(resolve, 160))
    expect(requests.length).toBe(before)
  })

  it('retains the last screenshot on disconnect and refreshes with snapshot after reconnect', async () => {
    let request = 0
    const { requests, container, setStatus, listenerCount } = await mountRenderer(() => {
      request += 1
      return snapshotOutcome(
        snapshotResult(request > 1 ? { url: URL_B } : {}),
        request > 1 ? JPEG_B : JPEG,
      )
    })
    const firstSrc = imageOf(container).src
    setStatus('reconnecting')
    expect(imageOf(container).src).toBe(firstSrc)
    expect(container.querySelector<HTMLElement>('.browser-elements')?.children.length).toBe(2)
    expect(container.querySelector('.browser-renderer')?.getAttribute('data-stale')).toBe('true')
    expect(requests.map((record) => record.op)).toEqual(['resize'])

    setStatus('ready')
    await waitFor(() => requests.some((record) => record.op === 'snapshot'))
    await waitFor(() => imageOf(container).src === 'blob:mock-2')
    expect(container.querySelector<HTMLElement>('.browser-connection')?.hidden).toBe(true)
    expect(container.querySelector('.browser-renderer')?.getAttribute('data-stale')).toBe('false')
    expect(container.querySelector<HTMLInputElement>('.browser-url-input')?.value).toBe(URL_B)
    expect(listenerCount()).toBe(1)
  })

  it('does not request resize until a non-ready connection becomes ready', async () => {
    const { requests, container, setStatus } = await mountRenderer(() => snapshotOutcome(), {
      status: 'reconnecting',
    })
    expect(requests).toEqual([])
    expect(container.querySelector<HTMLElement>('.browser-connection')?.hidden).toBe(false)
    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-go"]')?.disabled,
    ).toBe(true)
    setStatus('ready')
    await waitFor(() => requests.some((record) => record.op === 'resize'))
    expect(requests.map((record) => record.op)).toEqual(['resize'])
    expect(requests[0]?.init?.params).toEqual({ width: 412, height: 732 })
    await waitFor(() => imageOf(container).src === 'blob:mock-1')
  })

  it('maps server and client error codes to readable Chinese messages while keeping data', async () => {
    let failure: unknown
    const { requests, container } = await mountRenderer((_cap, op) => {
      if (op === 'resize') return snapshotOutcome()
      if (failure !== undefined) throw failure
      return snapshotOutcome()
    })
    const cases: Array<[string, string]> = [
      ['browser.invalid_url', '地址无效'],
      ['browser.navigation_failed', '页面导航失败'],
      ['browser.unsupported_key', '不支持的按键'],
      ['browser.timeout', '浏览器操作超时'],
      ['browser.snapshot_too_large', '截图过大'],
      ['browser.launch_failed', '浏览器启动失败'],
      ['browser.invalid_request', '浏览器请求无效'],
      ['browser.not_ready', '浏览器尚未就绪'],
      ['capability.unavailable', '浏览器不可用'],
      ['client.connection_lost', '连接已断开'],
      ['client.protocol_error', '浏览器响应无效'],
    ]
    for (const [code, expected] of cases) {
      const beforeSrc = imageOf(container).src
      failure = new ClientError(code, 'server message must not be shown', true)
      const countBefore = requests.filter((record) => record.op === 'reload').length
      container.querySelector<HTMLButtonElement>('[data-action="browser-reload"]')!.click()
      await waitFor(
        () => requests.filter((record) => record.op === 'reload').length > countBefore,
      )
      await waitFor(() => errorText(container).includes(expected))
      expect(imageOf(container).src).toBe(beforeSrc)
      expect(container.querySelector<HTMLInputElement>('.browser-url-input')?.value).toBe(URL_A)
      expect(container.querySelectorAll('.browser-element')).toHaveLength(2)
      failure = undefined
      await waitForIdle(container)
      container.querySelector<HTMLButtonElement>('[data-action="browser-reload"]')!.click()
      await waitFor(() => errorText(container) === '')
      await waitForIdle(container)
    }
  })

  it('renders hostile server strings as text without HTML injection', async () => {
    const hostile =
      '<img src=x onerror="window.__browserXss=1"><script>window.__browserXss=2</script>'
    const { container } = await mountRenderer(() =>
      snapshotOutcome(
        snapshotResult({
          url: 'https://example.test/?q=<script>window.__browserXss=3</script>',
          title: hostile,
          elements: [element(1, { name: hostile, role: 'link', tag: 'a' })],
        }),
      ),
    )
    expect(container.querySelectorAll('script')).toHaveLength(0)
    expect(container.querySelectorAll('img')).toHaveLength(1)
    expect(container.querySelector('.browser-status-title')?.textContent).toBe(hostile)
    expect(container.querySelector('.browser-element')?.textContent).toContain(hostile)
    expect(container.querySelector<HTMLInputElement>('.browser-url-input')?.value).toContain(
      '<script>',
    )
    expect((window as unknown as { __browserXss?: number }).__browserXss).toBeUndefined()
    expect(
      container.querySelector<HTMLButtonElement>('[data-action="browser-element"]'),
    ).not.toBeNull()
  })

  it('still sends best-effort close, disconnects observers, and cleans up on unmount', async () => {
    const pendingClose = deferred<RendererRequestOutcome>()
    const { renderer, container, requests, listenerCount } = await mountRenderer(
      async (_cap, op) => {
        if (op === 'close') return await pendingClose.promise
        return snapshotOutcome()
      },
      { observer: true },
    )
    const observer = FakeResizeObserver.instances[0]
    const src = imageOf(container).src
    vi.useFakeTimers()
    await renderer.unmount()
    expect(requests.some((record) => record.op === 'close')).toBe(true)
    expect(listenerCount()).toBe(0)
    expect(container.querySelector('.browser-renderer')).toBeNull()
    expect(revoked).toContain(src)
    expect(observer?.disconnected).toBe(true)
    vi.advanceTimersByTime(1000)
    pendingClose.resolve({ result: { closed: true }, streams: {} })
    await Promise.resolve()
  })
})
