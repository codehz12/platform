// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import {
  createBrowserTerminalSurface,
  type TerminalSurface,
} from '../../src/renderers/terminal'
import { utf8 } from './support/terminal'

const openSurfaces: TerminalSurface[] = []
const containers: HTMLElement[] = []
const restorers: Array<() => void> = []

function delay(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

function container(): HTMLElement {
  const element = document.createElement('div')
  document.body.appendChild(element)
  containers.push(element)
  return element
}

function makeSurface(target: HTMLElement): TerminalSurface {
  const surface = createBrowserTerminalSurface(target)
  openSurfaces.push(surface)
  return surface
}

function rowsText(target: HTMLElement): string {
  return target.querySelector('.xterm-rows')?.textContent ?? ''
}

function installLayoutPolyfill(): void {
  const widthDescriptor = Object.getOwnPropertyDescriptor(
    HTMLElement.prototype,
    'offsetWidth',
  )
  const heightDescriptor = Object.getOwnPropertyDescriptor(
    HTMLElement.prototype,
    'offsetHeight',
  )
  Object.defineProperty(HTMLElement.prototype, 'offsetWidth', {
    configurable: true,
    get(this: HTMLElement) {
      // xterm measures "W".repeat(32) in a .xterm-char-measure-element span
      // and divides the width by 32. jsdom has no layout engine, so provide
      // deterministic 10x17 character cells for the test.
      return this.classList?.contains('xterm-char-measure-element') ? 320 : 0
    },
  })
  Object.defineProperty(HTMLElement.prototype, 'offsetHeight', {
    configurable: true,
    get(this: HTMLElement) {
      return this.classList?.contains('xterm-char-measure-element') ? 17 : 0
    },
  })
  restorers.push(() => {
    if (widthDescriptor !== undefined) {
      Object.defineProperty(HTMLElement.prototype, 'offsetWidth', widthDescriptor)
    }
    if (heightDescriptor !== undefined) {
      Object.defineProperty(HTMLElement.prototype, 'offsetHeight', heightDescriptor)
    }
  })
}

function sizedContainer(
  initialWidth: number,
  initialHeight: number,
): { element: HTMLElement; resize: (width: number, height: number) => void } {
  const element = container()
  const state = { width: initialWidth, height: initialHeight }
  const apply = (): void => {
    element.style.width = `${state.width}px`
    element.style.height = `${state.height}px`
  }
  Object.defineProperty(element, 'clientWidth', {
    configurable: true,
    get: () => state.width,
  })
  Object.defineProperty(element, 'clientHeight', {
    configurable: true,
    get: () => state.height,
  })
  apply()
  return {
    element,
    resize(width: number, height: number): void {
      state.width = width
      state.height = height
      apply()
    },
  }
}

interface FakeResizeObserverInstance {
  readonly observed: Element[]
  disconnected: boolean
  trigger(): void
}

function installFakeResizeObserver(): {
  instances: FakeResizeObserverInstance[]
} {
  const instances: FakeResizeObserverInstance[] = []
  class FakeResizeObserver implements FakeResizeObserverInstance {
    observed: Element[] = []
    disconnected = false
    private readonly callback: ResizeObserverCallback

    constructor(callback: ResizeObserverCallback) {
      this.callback = callback
      instances.push(this)
    }

    observe(target: Element): void {
      this.observed.push(target)
    }

    unobserve(): void {
      // not needed by the surface, which only observes the container
    }

    disconnect(): void {
      this.disconnected = true
    }

    trigger(): void {
      this.callback([], this as unknown as ResizeObserver)
    }
  }

  const view = window as unknown as { ResizeObserver?: unknown }
  const previous = view.ResizeObserver
  view.ResizeObserver = FakeResizeObserver
  restorers.push(() => {
    if (previous === undefined) {
      delete view.ResizeObserver
    } else {
      view.ResizeObserver = previous
    }
  })
  return { instances }
}

afterEach(async () => {
  // Let xterm's viewport/rAF timers run before disposing; disposing during a
  // pending viewport timer would surface an xterm-internal exception in jsdom.
  await delay(50)
  for (const surface of openSurfaces.splice(0)) {
    try {
      surface.dispose()
    } catch {
      // tests may already have disposed it
    }
  }
  for (const restore of restorers.splice(0).reverse()) {
    try {
      restore()
    } catch {
      // best effort restore
    }
  }
  for (const element of containers.splice(0)) {
    element.remove()
  }
})

describe('createBrowserTerminalSurface (real xterm.js in jsdom)', () => {
  it('opens xterm, falls back to 80x24 without measurable layout and emits the initial size once', async () => {
    const target = container()
    const surface = makeSurface(target)

    expect(surface.cols).toBe(80)
    expect(surface.rows).toBe(24)
    expect(target.querySelector('.xterm')).not.toBeNull()
    expect(target.querySelector('.xterm-helper-textarea')).not.toBeNull()

    const sizes: Array<{ cols: number; rows: number }> = []
    surface.onResize((size) => sizes.push(size))
    expect(sizes).toEqual([{ cols: 80, rows: 24 }])

    surface.focus()
    expect(document.activeElement).toBe(
      target.querySelector('.xterm-helper-textarea'),
    )
  })

  it('resolves write only after xterm applies the bytes, clears the screen/scrollback and remains writable', async () => {
    const target = container()
    const surface = makeSurface(target)

    let settled = false
    const writing = Promise.resolve(
      surface.write(utf8('hello')),
    ).then(() => {
      settled = true
    })
    // xterm's write callback is asynchronous; resolving before it fires would
    // let the connection acknowledge data that was not applied yet.
    expect(settled).toBe(false)
    await writing
    expect(settled).toBe(true)
    await delay(30)
    expect(rowsText(target)).toContain('hello')

    await surface.clear()
    await delay(30)
    expect(rowsText(target)).not.toContain('hello')

    await surface.write(utf8('again'))
    await delay(30)
    expect(rowsText(target)).toContain('again')
  })

  it('passes raw output bytes as data, never as HTML', async () => {
    const target = container()
    const surface = makeSurface(target)
    await surface.write(utf8('<img src=x onerror="alert(1)">'))
    await delay(30)

    expect(target.querySelector('.xterm img')).toBeNull()
    expect(rowsText(target)).toContain('<img')
  })

  it('keeps multi-byte UTF-8 characters intact when they span write calls', async () => {
    const target = container()
    const surface = makeSurface(target)
    const bytes = utf8('中')
    expect(bytes.byteLength).toBe(3)

    await surface.write(bytes.slice(0, 1))
    await surface.write(bytes.slice(1, 2))
    await surface.write(bytes.slice(2))
    await delay(30)

    expect(rowsText(target)).toContain('中')
  })

  it('routes xterm input through onInput and OSC titles through onTitle', async () => {
    const target = container()
    const surface = makeSurface(target)
    const inputs: string[] = []
    const titles: string[] = []
    surface.onInput((data) => inputs.push(data))
    surface.onTitle((title) => titles.push(title))

    await surface.write(utf8('output only'))
    await delay(20)
    expect(inputs).toEqual([])

    surface.paste?.('ls')
    await delay(20)
    expect(inputs).toContain('ls')
    // xterm's paste emits onData; it does not locally echo into the buffer.
    expect(rowsText(target)).not.toContain('ls')

    await surface.write(utf8('\x1b]0;build shell\x07'))
    expect(titles).toContain('build shell')
  })

  it('disposes listeners/DOM and rejects writes after dispose; optional methods remain safe', async () => {
    const target = container()
    const surface = makeSurface(target)
    surface.onInput(() => undefined)
    surface.onTitle(() => undefined)
    surface.dispose()

    expect(target.querySelector('.xterm')).toBeNull()
    expect(target.children).toHaveLength(0)
    await expect(Promise.resolve(surface.write(utf8('x')))).rejects.toThrow(
      'disposed',
    )
    expect(() => surface.paste?.('x')).not.toThrow()
    expect(() => surface.clear()).not.toThrow()
    expect(() => surface.focus()).not.toThrow()
    expect(surface.getSelection?.()).toBe('')
  })

  it('uses the window resize fallback when ResizeObserver is unavailable and refits only on size changes', async () => {
    installLayoutPolyfill()
    const { element, resize } = sizedContainer(800, 400)
    const surface = makeSurface(element)
    const sizes: Array<{ cols: number; rows: number }> = []
    surface.onResize((size) => sizes.push(size))

    expect(sizes).toEqual([{ cols: 78, rows: 23 }])
    expect(surface.cols).toBe(78)
    expect(surface.rows).toBe(23)

    resize(500, 300)
    window.dispatchEvent(new Event('resize'))
    expect(sizes).toEqual([
      { cols: 78, rows: 23 },
      { cols: 48, rows: 17 },
    ])

    // Same container size: FitAddon does not resize xterm, so no event.
    window.dispatchEvent(new Event('resize'))
    expect(sizes).toHaveLength(2)
  })

  it('uses ResizeObserver when available, refits on observation and disconnects on dispose', async () => {
    installLayoutPolyfill()
    const fake = installFakeResizeObserver()
    const { element, resize } = sizedContainer(800, 400)
    const surface = makeSurface(element)
    const sizes: Array<{ cols: number; rows: number }> = []
    surface.onResize((size) => sizes.push(size))

    expect(fake.instances).toHaveLength(1)
    const observer = fake.instances[0]!
    expect(observer.observed).toEqual([element])
    expect(sizes).toEqual([{ cols: 78, rows: 23 }])

    resize(640, 340)
    observer.trigger()
    expect(sizes).toHaveLength(2)
    expect(sizes[1]?.cols).toBeLessThan(78)
    expect(sizes[1]?.rows).toBeLessThan(23)

    observer.trigger()
    expect(sizes).toHaveLength(2)

    await delay(50)
    surface.dispose()
    expect(observer.disconnected).toBe(true)
  })

  it('clamps fitted dimensions into the PTY range 1..1000', async () => {
    installLayoutPolyfill()
    const { element } = sizedContainer(20_000, 500)
    const surface = makeSurface(element)
    const sizes: Array<{ cols: number; rows: number }> = []
    surface.onResize((size) => sizes.push(size))

    expect(surface.cols).toBe(1000)
    expect(surface.rows).toBeGreaterThan(0)
    expect(surface.rows).toBeLessThanOrEqual(1000)
    expect(sizes[0]?.cols).toBe(1000)
  })
})
