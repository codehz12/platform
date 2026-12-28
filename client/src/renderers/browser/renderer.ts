import type {
  Renderer,
  RendererConnectionState,
  RendererContext,
  ViewBinding,
} from '../types'
import {
  BrowserClient,
  BROWSER_MAX_HEIGHT,
  BROWSER_MAX_SCROLL,
  BROWSER_MAX_TEXT_LENGTH,
  BROWSER_MAX_WIDTH,
  BROWSER_MIN_HEIGHT,
  BROWSER_MIN_WIDTH,
  BROWSER_VIEWPORT_HEIGHT,
  BROWSER_VIEWPORT_WIDTH,
  isBrowserHttpUrl,
  type BrowserElement,
  type BrowserKey,
  type BrowserSnapshot,
} from '../../capabilities/browser/client'
import './browser.css'

const VISIBLE_ELEMENTS = 30
const RESIZE_DEBOUNCE_MS = 120
const RESIZE_MIN_DELTA_PX = 8
const WHEEL_DEBOUNCE_MS = 120
const SWIPE_THRESHOLD_PX = 16
const TAP_SLOP_PX = 10
const CLICK_SUPPRESSION_MS = 500

const KEY_BUTTONS: ReadonlyArray<{ label: string; key: BrowserKey; action: string }> = [
  { label: 'Enter', key: 'Enter', action: 'browser-key-enter' },
  { label: '退格', key: 'Backspace', action: 'browser-key-backspace' },
  { label: 'Tab', key: 'Tab', action: 'browser-key-tab' },
  { label: 'Esc', key: 'Escape', action: 'browser-key-escape' },
]

const EDITABLE_TAGS = new Set(['input', 'textarea', 'select'])
const EDITABLE_ROLES = new Set(['textbox', 'searchbox', 'combobox', 'spinbutton'])

export interface BrowserRendererOptions {
  /** Optional override for tests; otherwise the renderer wraps ctx.request. */
  clientFactory?: (ctx: RendererContext) => BrowserClient
}

interface ViewportSize {
  width: number
  height: number
}

interface DisplayRect {
  left: number
  top: number
  width: number
  height: number
}

interface ActiveGesture {
  source: 'pointer' | 'touch'
  pointerId?: number
  startX: number
  startY: number
  lastX: number
  lastY: number
}

type ComposerFocus = 'now' | 'after' | 'none'

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function errorCode(error: unknown): string | undefined {
  if (isRecord(error)) {
    const code = error.code
    if (typeof code === 'string' && code.length > 0) return code
  }
  return undefined
}

function errorText(error: unknown): string {
  const code = errorCode(error) ?? ''
  switch (code) {
    case 'browser.invalid_url':
      return '地址无效（仅支持 http/https）'
    case 'browser.navigation_failed':
      return '页面导航失败'
    case 'browser.unsupported_key':
      return '不支持的按键'
    case 'browser.timeout':
      return '浏览器操作超时'
    case 'browser.snapshot_too_large':
      return '页面截图过大，无法显示'
    case 'browser.launch_failed':
      return '浏览器启动失败'
    case 'browser.invalid_request':
      return '浏览器请求无效'
    case 'browser.not_ready':
      return '浏览器尚未就绪，请稍后重试'
    case 'capability.unavailable':
    case 'protocol.unsupported':
      return '浏览器不可用（服务端未启用 browser.v1）'
    case 'capability.unsupported':
      return '浏览器不可用'
    case 'client.connection_lost':
    case 'client.not_connected':
      return '连接已断开，请重试'
    case 'client.timeout':
      return '操作超时，请重试'
    case 'client.protocol_error':
      return '浏览器响应无效'
    default:
      return code.length > 0 ? `操作失败（${code}）` : '操作失败'
  }
}

function connectionStateText(state: RendererConnectionState): string {
  switch (state) {
    case 'connecting':
    case 'authenticating':
      return '正在连接浏览器…'
    case 'reconnecting':
      return '连接已断开，正在重新连接…；当前显示的是上次内容'
    case 'blocked':
      return '连接被阻断；当前显示的是上次内容'
    default:
      return '连接已断开；当前显示的是上次内容，重连后可继续操作'
  }
}

function clamp(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, value))
}

function isEditableElement(element: BrowserElement): boolean {
  return (
    EDITABLE_TAGS.has(element.tag.toLowerCase()) ||
    EDITABLE_ROLES.has(element.role.toLowerCase())
  )
}

function bytesToDataUrl(bytes: Uint8Array): string | undefined {
  try {
    let binary = ''
    const chunk = 0x8000
    for (let index = 0; index < bytes.length; index += chunk) {
      binary += String.fromCharCode(...bytes.subarray(index, index + chunk))
    }
    return `data:image/jpeg;base64,${btoa(binary)}`
  } catch {
    return undefined
  }
}

/**
 * Mobile-first semantic browser view (design/client/browser-view.md). The
 * server-side JPEG fills the screen exactly; taps map to snapshot coordinates,
 * swipes scroll/history, the wheel scrolls on desktop, and the composer and
 * elements list stay hidden until requested. It sends only protocol
 * operations through BrowserClient: no iframe, no innerHTML, no polling;
 * every server string is rendered with textContent.
 */
export class BrowserRenderer implements Renderer {
  readonly id = 'browser' as const

  private readonly clientFactory: (ctx: RendererContext) => BrowserClient
  private mounted = false
  private generation = 0
  private opSeq = 0
  private ctx?: RendererContext
  private client?: BrowserClient
  private connectionReady = false
  private busy = false
  private stale = false
  private snapshot?: BrowserSnapshot
  private objectUrl?: string
  private errorMessage?: string
  private viewportWidth = BROWSER_VIEWPORT_WIDTH
  private viewportHeight = BROWSER_VIEWPORT_HEIGHT

  private abort?: AbortController
  private resizeObserver?: ResizeObserver
  private resizeTimer?: ReturnType<typeof setTimeout>
  private resizePending = false
  private wheelTimer?: ReturnType<typeof setTimeout>
  private wheelDelta = 0
  private suppressClickUntil = 0
  private gesture?: ActiveGesture
  private pointerGestureActive = false

  private composerOpen = false
  private elementsOpen = false
  private menuOpen = false
  private focusComposerWhenIdle = false

  private root?: HTMLElement
  private screen?: HTMLElement
  private urlInput?: HTMLInputElement
  private textInput?: HTMLInputElement
  private statusUrlEl?: HTMLElement
  private statusTitleEl?: HTMLElement
  private statusLoadingEl?: HTMLElement
  private statusTruncatedEl?: HTMLElement
  private errorEl?: HTMLElement
  private connectionEl?: HTMLElement
  private elementsPanel?: HTMLElement
  private elementsEl?: HTMLElement
  private elementsHintEl?: HTMLElement
  private composer?: HTMLElement
  private menu?: HTMLElement
  private menuButton?: HTMLButtonElement
  private image?: HTMLImageElement
  private actionButtons: HTMLButtonElement[] = []
  private elementButtons: HTMLButtonElement[] = []
  private unsubscribeConnection?: () => void

  constructor(options: BrowserRendererOptions = {}) {
    this.clientFactory =
      options.clientFactory ??
      ((ctx) =>
        new BrowserClient({
          request: (capability, op, init) => ctx.request(capability, op, init),
        }))
  }

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    _binding: ViewBinding,
  ): Promise<void> {
    if (this.mounted) throw new Error('browser renderer is already mounted')
    this.mounted = true
    this.generation += 1
    this.opSeq = 0
    this.ctx = ctx
    this.client = this.clientFactory(ctx)
    this.connectionReady = ctx.connection.status === 'ready'
    this.busy = false
    this.stale = false
    this.snapshot = undefined
    this.objectUrl = undefined
    this.errorMessage = undefined
    this.viewportWidth = BROWSER_VIEWPORT_WIDTH
    this.viewportHeight = BROWSER_VIEWPORT_HEIGHT
    this.resizePending = false
    this.resizeTimer = undefined
    this.wheelTimer = undefined
    this.wheelDelta = 0
    this.suppressClickUntil = 0
    this.gesture = undefined
    this.pointerGestureActive = false
    this.composerOpen = false
    this.elementsOpen = false
    this.menuOpen = false
    this.focusComposerWhenIdle = false

    const doc = container.ownerDocument
    const root = doc.createElement('div')
    root.className = 'browser-renderer browser-root'
    root.dataset.stale = 'false'

    const toolbar = doc.createElement('header')
    toolbar.className = 'browser-toolbar'

    const back = this.createButton(doc, '←', 'browser-back', {
      icon: true,
      ariaLabel: '后退',
    })
    const forward = this.createButton(doc, '→', 'browser-forward', {
      icon: true,
      ariaLabel: '前进',
    })
    const reload = this.createButton(doc, '⟳', 'browser-reload', {
      icon: true,
      ariaLabel: '刷新',
    })

    const urlInput = doc.createElement('input')
    urlInput.type = 'text'
    urlInput.className = 'browser-url-input browser-url'
    urlInput.setAttribute('aria-label', '页面地址')
    urlInput.setAttribute('placeholder', 'https://example.com')
    urlInput.setAttribute('inputmode', 'url')
    urlInput.setAttribute('autocapitalize', 'off')
    urlInput.setAttribute('enterkeyhint', 'go')
    urlInput.autocomplete = 'off'
    urlInput.spellcheck = false
    urlInput.dataset.role = 'browser-url'

    const go = this.createButton(doc, '前往', 'browser-go', { primary: true })
    const menuButton = this.createButton(doc, '☰', 'browser-menu', {
      icon: true,
      ariaLabel: '浏览器菜单',
    })
    menuButton.setAttribute('aria-haspopup', 'menu')
    menuButton.setAttribute('aria-expanded', 'false')

    const menu = doc.createElement('div')
    menu.className = 'browser-menu'
    menu.setAttribute('role', 'menu')
    menu.hidden = true
    const toggleElements = this.createButton(doc, '页面元素', 'browser-toggle-elements', {
      className: 'browser-menu-item',
    })
    toggleElements.setAttribute('role', 'menuitem')
    const toggleKeyboard = this.createButton(doc, '键盘输入', 'browser-toggle-keyboard', {
      className: 'browser-menu-item',
    })
    toggleKeyboard.setAttribute('role', 'menuitem')
    menu.append(toggleElements, toggleKeyboard)
    toolbar.append(back, forward, reload, urlInput, go, menuButton, menu)

    const status = doc.createElement('div')
    status.className = 'browser-status'
    status.setAttribute('role', 'status')
    const statusUrl = doc.createElement('span')
    statusUrl.className = 'browser-status-url'
    const statusTitle = doc.createElement('span')
    statusTitle.className = 'browser-status-title'
    const statusLoading = doc.createElement('span')
    statusLoading.className = 'browser-status-loading browser-loading'
    statusLoading.textContent = '加载中…'
    statusLoading.hidden = true
    const statusTruncated = doc.createElement('span')
    statusTruncated.className = 'browser-status-truncated browser-truncated'
    statusTruncated.hidden = true
    const errorEl = doc.createElement('span')
    errorEl.className = 'browser-status-error browser-error'
    errorEl.setAttribute('role', 'alert')
    errorEl.hidden = true
    status.append(statusUrl, statusTitle, statusLoading, statusTruncated, errorEl)

    const connectionEl = doc.createElement('div')
    connectionEl.className = 'browser-connection'
    connectionEl.setAttribute('role', 'status')
    connectionEl.hidden = true

    const body = doc.createElement('div')
    body.className = 'browser-body'
    const screen = doc.createElement('div')
    screen.className = 'browser-screen'
    const image = doc.createElement('img')
    image.className = 'browser-screenshot'
    image.alt = '浏览器截图'
    image.draggable = false
    screen.append(image)

    const elementsPanel = doc.createElement('aside')
    elementsPanel.className = 'browser-elements-panel'
    elementsPanel.hidden = true
    const elementsHeading = doc.createElement('div')
    elementsHeading.className = 'browser-elements-heading'
    const elementsTitle = doc.createElement('span')
    elementsTitle.className = 'browser-elements-title'
    elementsTitle.textContent = '页面元素'
    const elementsClose = this.createButton(doc, '×', 'browser-elements-close', {
      icon: true,
      ariaLabel: '关闭元素列表',
      className: 'browser-elements-close',
    })
    elementsHeading.append(elementsTitle, elementsClose)
    const elementsEl = doc.createElement('div')
    elementsEl.className = 'browser-elements'
    elementsEl.setAttribute('role', 'list')
    const elementsHint = doc.createElement('div')
    elementsHint.className = 'browser-elements-hint'
    elementsHint.hidden = true
    elementsPanel.append(elementsHeading, elementsEl, elementsHint)
    body.append(screen)

    const composer = doc.createElement('div')
    composer.className = 'browser-composer'
    composer.hidden = true
    const textInput = doc.createElement('input')
    textInput.type = 'text'
    textInput.className = 'browser-text-input browser-text'
    textInput.setAttribute('aria-label', '输入文本')
    textInput.setAttribute('placeholder', '输入要发送到页面的文本')
    textInput.setAttribute('autocapitalize', 'off')
    textInput.setAttribute('enterkeyhint', 'send')
    textInput.autocomplete = 'off'
    textInput.spellcheck = false
    textInput.dataset.role = 'browser-text'
    const typeButton = this.createButton(doc, '发送', 'browser-type', { primary: true })
    const keyButtons: HTMLButtonElement[] = []
    for (const keyButton of KEY_BUTTONS) {
      keyButtons.push(
        this.createButton(doc, keyButton.label, keyButton.action, { className: 'browser-key' }),
      )
    }
    const composerClose = this.createButton(doc, '×', 'browser-composer-close', {
      icon: true,
      ariaLabel: '关闭输入',
      className: 'browser-composer-close',
    })
    composer.append(textInput, typeButton, ...keyButtons, composerClose)

    root.append(toolbar, status, connectionEl, body, composer, elementsPanel)
    container.replaceChildren(root)

    this.root = root
    this.screen = screen
    this.urlInput = urlInput
    this.textInput = textInput
    this.statusUrlEl = statusUrl
    this.statusTitleEl = statusTitle
    this.statusLoadingEl = statusLoading
    this.statusTruncatedEl = statusTruncated
    this.errorEl = errorEl
    this.connectionEl = connectionEl
    this.elementsPanel = elementsPanel
    this.elementsEl = elementsEl
    this.elementsHintEl = elementsHint
    this.composer = composer
    this.menu = menu
    this.menuButton = menuButton
    this.image = image
    this.actionButtons = [...keyButtons, back, forward, reload, go, typeButton]
    this.elementButtons = []

    const abort = new AbortController()
    this.abort = abort
    const signal = abort.signal

    // Every control is guarded twice: DOM disabled plus a runtime busy/ready
    // check in execute(), so programmatic clicks cannot duplicate requests.
    go.addEventListener('click', () => this.navigateFromInput(), { signal })
    back.addEventListener(
      'click',
      () => {
        this.closeMenu()
        void this.runOperation((client) => client.back())
      },
      { signal },
    )
    forward.addEventListener(
      'click',
      () => {
        this.closeMenu()
        void this.runOperation((client) => client.forward())
      },
      { signal },
    )
    reload.addEventListener(
      'click',
      () => {
        this.closeMenu()
        void this.runOperation((client) => client.reload())
      },
      { signal },
    )
    menuButton.addEventListener(
      'click',
      (event) => {
        event.stopPropagation()
        this.toggleMenu()
      },
      { signal },
    )
    toggleElements.addEventListener(
      'click',
      (event) => {
        event.stopPropagation()
        this.toggleElements()
      },
      { signal },
    )
    toggleKeyboard.addEventListener(
      'click',
      (event) => {
        event.stopPropagation()
        this.toggleComposer()
      },
      { signal },
    )
    elementsClose.addEventListener('click', () => this.closeElements(), { signal })
    typeButton.addEventListener('click', () => this.typeFromInput(), { signal })
    composerClose.addEventListener('click', () => this.closeComposer(), { signal })
    for (const keyButton of KEY_BUTTONS) {
      const button = keyButtons.find((candidate) => candidate.dataset.action === keyButton.action)
      if (button === undefined) continue
      button.addEventListener(
        'click',
        () => {
          if (this.composerOpen) this.focusComposerWhenIdle = true
          void this.runOperation((client) => client.key(keyButton.key))
        },
        { signal },
      )
    }

    urlInput.addEventListener(
      'keydown',
      (event) => {
        // Keep typing/Escape local to the input instead of leaking into global
        // Shell shortcuts.
        event.stopPropagation()
        if (event.key === 'Escape') {
          event.preventDefault()
          this.dismissLocalSurfaces()
          return
        }
        if (event.key !== 'Enter' || event.isComposing) return
        event.preventDefault()
        this.navigateFromInput()
      },
      { signal },
    )
    textInput.addEventListener(
      'keydown',
      (event) => {
        event.stopPropagation()
        if (event.key === 'Escape') {
          event.preventDefault()
          this.dismissLocalSurfaces()
          return
        }
        if (event.key !== 'Enter' || event.isComposing) return
        event.preventDefault()
        this.typeFromInput()
      },
      { signal },
    )

    doc.addEventListener(
      'click',
      (event) => {
        if (!this.menuOpen) return
        const target = event.target
        if (
          target instanceof Node &&
          ((this.menu?.contains(target) ?? false) ||
            (this.menuButton?.contains(target) ?? false))
        ) {
          return
        }
        this.closeMenu()
      },
      { signal },
    )

    this.bindScreenInteractions(screen, signal)
    this.bindResizeHandling(screen, signal)

    this.unsubscribeConnection = ctx.connection.onStatusChange((state) => {
      this.handleConnectionState(state, this.generation)
    })

    this.render()
    if (!this.connectionReady) {
      this.showConnection(ctx.connection.status)
      this.renderControls()
      return
    }
    const initial = this.measureViewport()
    await this.runOperation((client) => client.resize(initial.width, initial.height))
  }

  async unmount(): Promise<void> {
    if (!this.mounted) return
    const client = this.client
    this.mounted = false
    this.generation += 1
    this.opSeq += 1
    this.unsubscribeConnection?.()
    this.unsubscribeConnection = undefined
    this.cancelResizeTimer()
    this.cancelWheelTimer()
    this.abort?.abort()
    this.abort = undefined
    this.resizeObserver?.disconnect()
    this.resizeObserver = undefined
    this.revokeObjectUrl()
    this.root?.remove()
    this.root = undefined
    this.screen = undefined
    this.urlInput = undefined
    this.textInput = undefined
    this.statusUrlEl = undefined
    this.statusTitleEl = undefined
    this.statusLoadingEl = undefined
    this.statusTruncatedEl = undefined
    this.errorEl = undefined
    this.connectionEl = undefined
    this.elementsPanel = undefined
    this.elementsEl = undefined
    this.elementsHintEl = undefined
    this.composer = undefined
    this.menu = undefined
    this.menuButton = undefined
    this.image = undefined
    this.actionButtons = []
    this.elementButtons = []
    this.ctx = undefined
    this.client = undefined
    this.connectionReady = false
    this.busy = false
    this.stale = false
    this.snapshot = undefined
    this.errorMessage = undefined
    this.wheelDelta = 0
    this.gesture = undefined
    this.pointerGestureActive = false
    this.resizePending = false
    this.composerOpen = false
    this.elementsOpen = false
    this.menuOpen = false
    this.focusComposerWhenIdle = false
    // Best effort: close is not awaited so closing a tab is never blocked by
    // a slow or dead connection.
    if (client !== undefined) {
      try {
        void client.close().catch(() => undefined)
      } catch {
        // The local View is gone; the server expires browser sessions.
      }
    }
  }

  private createButton(
    doc: Document,
    label: string,
    action: string,
    options: {
      primary?: boolean
      icon?: boolean
      className?: string
      ariaLabel?: string
    } = {},
  ): HTMLButtonElement {
    const button = doc.createElement('button')
    button.type = 'button'
    const classes = ['browser-button']
    if (options.icon === true) classes.push('browser-icon-button')
    if (options.primary === true) classes.push('browser-button-primary')
    if (options.className !== undefined) classes.push(options.className)
    button.className = classes.join(' ')
    button.dataset.action = action
    button.textContent = label
    if (options.ariaLabel !== undefined) {
      button.setAttribute('aria-label', options.ariaLabel)
      button.title = options.ariaLabel
    }
    return button
  }

  // --- Viewport measurement and resize -------------------------------------

  private measureViewport(): ViewportSize {
    let width = BROWSER_VIEWPORT_WIDTH
    let height = BROWSER_VIEWPORT_HEIGHT
    const screen = this.screen
    if (screen !== undefined) {
      let rectWidth = 0
      let rectHeight = 0
      try {
        const rect = screen.getBoundingClientRect()
        rectWidth = rect.width
        rectHeight = rect.height
      } catch {
        // Fall through to clientWidth/clientHeight and the default size.
      }
      const contentWidth = rectWidth > 0 ? rectWidth : screen.clientWidth
      const contentHeight = rectHeight > 0 ? rectHeight : screen.clientHeight
      if (contentWidth > 0) width = contentWidth
      if (contentHeight > 0) height = contentHeight
    }
    return {
      width: clamp(Math.round(width), BROWSER_MIN_WIDTH, BROWSER_MAX_WIDTH),
      height: clamp(Math.round(height), BROWSER_MIN_HEIGHT, BROWSER_MAX_HEIGHT),
    }
  }

  private bindResizeHandling(screen: HTMLElement, signal: AbortSignal): void {
    const win = screen.ownerDocument.defaultView
    const winWithObserver = win as
      | (Window & { ResizeObserver?: typeof ResizeObserver })
      | null
    const ResizeObserverCtor =
      winWithObserver?.ResizeObserver ??
      (globalThis as { ResizeObserver?: typeof ResizeObserver }).ResizeObserver
    if (typeof ResizeObserverCtor === 'function') {
      try {
        this.resizeObserver = new ResizeObserverCtor(() => {
          this.scheduleResizeCheck()
        })
        this.resizeObserver.observe(screen)
      } catch {
        this.resizeObserver = undefined
      }
    }
    if (win !== null) {
      win.addEventListener('resize', () => this.scheduleResizeCheck(), { signal })
    }
  }

  private scheduleResizeCheck(): void {
    if (!this.mounted) return
    if (this.resizeTimer !== undefined) clearTimeout(this.resizeTimer)
    this.resizeTimer = setTimeout(() => {
      this.resizeTimer = undefined
      this.checkViewportForResize()
    }, RESIZE_DEBOUNCE_MS)
  }

  private cancelResizeTimer(): void {
    if (this.resizeTimer !== undefined) {
      clearTimeout(this.resizeTimer)
      this.resizeTimer = undefined
    }
  }

  private viewportChanged(size: ViewportSize): boolean {
    return (
      Math.abs(size.width - this.viewportWidth) >= RESIZE_MIN_DELTA_PX ||
      Math.abs(size.height - this.viewportHeight) >= RESIZE_MIN_DELTA_PX
    )
  }

  private checkViewportForResize(): void {
    if (
      !this.mounted ||
      !this.connectionReady ||
      this.ctx?.connection.status !== 'ready'
    ) {
      return
    }
    const size = this.measureViewport()
    if (this.snapshot !== undefined && !this.viewportChanged(size)) return
    if (!this.canOperate()) {
      this.resizePending = true
      return
    }
    this.resizePending = false
    void this.runOperation((client) => client.resize(size.width, size.height))
  }

  // --- Direct manipulation -------------------------------------------------

  private bindScreenInteractions(screen: HTMLElement, signal: AbortSignal): void {
    screen.addEventListener(
      'click',
      (event) => {
        if (Date.now() < this.suppressClickUntil) {
          event.preventDefault()
          return
        }
        if (event.button !== 0) return
        this.closeMenu()
        this.handleTap(event.clientX, event.clientY)
      },
      { signal },
    )

    screen.addEventListener(
      'pointerdown',
      (event) => {
        if (this.gesture !== undefined) return
        if (event.pointerType === 'mouse' && event.button !== 0) return
        this.closeMenu()
        this.pointerGestureActive = true
        this.beginGesture('pointer', event.clientX, event.clientY, event.pointerId)
        try {
          screen.setPointerCapture?.(event.pointerId)
        } catch {
          // Pointer capture is a nicety; window-level availability is normal.
        }
      },
      { signal },
    )
    screen.addEventListener(
      'pointermove',
      (event) => {
        const gesture = this.gesture
        if (gesture === undefined || gesture.source !== 'pointer') {
          return
        }
        if (event.cancelable && event.pointerType !== 'mouse') event.preventDefault()
        this.moveGesture(event.clientX, event.clientY)
      },
      { signal },
    )
    screen.addEventListener(
      'pointerup',
      (event) => {
        if (!this.pointerGestureMatches(event)) return
        if (event.cancelable && event.pointerType !== 'mouse') event.preventDefault()
        const x = event.clientX
        const y = event.clientY
        try {
          screen.releasePointerCapture?.(event.pointerId)
        } catch {
          // Best effort.
        }
        this.pointerGestureActive = false
        this.finishGesture(x, y, 'pointer')
      },
      { signal },
    )
    screen.addEventListener(
      'pointercancel',
      (event) => {
        if (!this.pointerGestureMatches(event)) return
        this.pointerGestureActive = false
        this.cancelGesture('pointer')
      },
      { signal },
    )

    screen.addEventListener(
      'touchstart',
      (event) => {
        if (this.pointerGestureActive) return
        if (event.touches.length > 1) {
          this.cancelGesture('touch')
          return
        }
        if (this.gesture !== undefined) return
        const point = this.touchPoint(event, false)
        if (point === undefined) return
        event.preventDefault()
        this.closeMenu()
        this.beginGesture('touch', point.x, point.y)
      },
      { signal, passive: false },
    )
    screen.addEventListener(
      'touchmove',
      (event) => {
        if (this.pointerGestureActive) return
        const gesture = this.gesture
        if (gesture === undefined || gesture.source !== 'touch') return
        const point = this.touchPoint(event, false)
        if (point === undefined) return
        event.preventDefault()
        this.moveGesture(point.x, point.y)
      },
      { signal, passive: false },
    )
    screen.addEventListener(
      'touchend',
      (event) => {
        if (this.pointerGestureActive) return
        const gesture = this.gesture
        if (gesture === undefined || gesture.source !== 'touch') return
        const point = this.touchPoint(event, true)
        event.preventDefault()
        if (point === undefined) {
          this.cancelGesture('touch')
          return
        }
        this.finishGesture(point.x, point.y, 'touch')
      },
      { signal, passive: false },
    )
    screen.addEventListener(
      'touchcancel',
      () => {
        if (this.pointerGestureActive) return
        if (this.gesture?.source === 'touch') this.cancelGesture('touch')
      },
      { signal, passive: false },
    )

    screen.addEventListener(
      'wheel',
      (event) => {
        event.preventDefault()
        this.closeMenu()
        if (!this.canOperate()) return
        if (!Number.isFinite(event.deltaY) || event.deltaY === 0) return
        this.wheelDelta = clamp(
          this.wheelDelta + event.deltaY,
          -BROWSER_MAX_SCROLL * 4,
          BROWSER_MAX_SCROLL * 4,
        )
        this.scheduleWheelScroll()
      },
      { signal, passive: false },
    )
  }

  private touchPoint(
    event: TouchEvent,
    preferChanged: boolean,
  ): { x: number; y: number } | undefined {
    const lists = preferChanged
      ? [event.changedTouches, event.touches]
      : [event.touches, event.changedTouches]
    for (const list of lists) {
      if (list.length === 0) continue
      const touch = list[0]
      if (touch !== undefined) return { x: touch.clientX, y: touch.clientY }
    }
    return undefined
  }

  private pointerGestureMatches(_event: PointerEvent): boolean {
    return this.gesture?.source === 'pointer'
  }

  private beginGesture(
    source: 'pointer' | 'touch',
    x: number,
    y: number,
    pointerId?: number,
  ): void {
    if (this.gesture !== undefined) return
    this.gesture = { source, pointerId, startX: x, startY: y, lastX: x, lastY: y }
  }

  private moveGesture(x: number, y: number): void {
    const gesture = this.gesture
    if (gesture === undefined) return
    gesture.lastX = x
    gesture.lastY = y
  }

  private cancelGesture(source?: 'pointer' | 'touch'): void {
    if (source === undefined || this.gesture?.source === source) {
      this.gesture = undefined
    }
  }

  private dismissLocalSurfaces(): void {
    if (this.menuOpen) {
      this.closeMenu()
      return
    }
    if (this.elementsOpen) {
      this.closeElements()
      return
    }
    if (this.composerOpen) this.closeComposer()
  }

  private finishGesture(x: number, y: number, source: 'pointer' | 'touch'): void {
    const gesture = this.gesture
    if (gesture === undefined || gesture.source !== source) return
    this.gesture = undefined
    const dx = x - gesture.startX
    const dy = y - gesture.startY
    const absX = Math.abs(dx)
    const absY = Math.abs(dy)
    if (Math.max(absX, absY) >= SWIPE_THRESHOLD_PX) {
      this.suppressClickUntil = Date.now() + CLICK_SUPPRESSION_MS
      if (!this.canOperate()) return
      if (absX > absY) {
        // Swipe left moves forward, swipe right goes back.
        if (dx <= -SWIPE_THRESHOLD_PX) {
          void this.runOperation((client) => client.forward())
        } else if (dx >= SWIPE_THRESHOLD_PX) {
          void this.runOperation((client) => client.back())
        }
        return
      }
      // Finger up (dy < 0) scrolls the page down (positive protocol delta).
      const delta = clamp(Math.round(-dy), -BROWSER_MAX_SCROLL, BROWSER_MAX_SCROLL)
      if (delta !== 0) {
        void this.runOperation((client) => client.scroll(delta))
      }
      return
    }
    if (Math.max(absX, absY) < TAP_SLOP_PX) {
      this.suppressClickUntil = Date.now() + CLICK_SUPPRESSION_MS
      this.handleTap(x, y)
    }
  }

  private displayRect(): DisplayRect | undefined {
    const image = this.image
    if (image !== undefined) {
      try {
        const rect = image.getBoundingClientRect()
        if (rect.width > 0 && rect.height > 0) {
          return { left: rect.left, top: rect.top, width: rect.width, height: rect.height }
        }
      } catch {
        // Fall through to the screen rect.
      }
    }
    const screen = this.screen
    if (screen !== undefined) {
      try {
        const rect = screen.getBoundingClientRect()
        if (rect.width > 0 && rect.height > 0) {
          return { left: rect.left, top: rect.top, width: rect.width, height: rect.height }
        }
      } catch {
        // No measurable display area.
      }
    }
    return undefined
  }

  private handleTap(clientX: number, clientY: number): void {
    if (!this.canOperate()) return
    const snapshot = this.snapshot
    if (snapshot === undefined) return
    const rect = this.displayRect()
    if (rect === undefined) return
    const relativeX = (clientX - rect.left) / rect.width
    const relativeY = (clientY - rect.top) / rect.height
    if (relativeX < 0 || relativeX > 1 || relativeY < 0 || relativeY > 1) return
    const width = snapshot.width > 0 ? snapshot.width : this.viewportWidth
    const height = snapshot.height > 0 ? snapshot.height : this.viewportHeight
    if (width <= 0 || height <= 0) return
    const x = clamp(Math.round(relativeX * width), 0, width - 1)
    const y = clamp(Math.round(relativeY * height), 0, height - 1)
    const editable = this.findEditableElementAt(x, y)
    if (editable !== undefined) this.showComposer('after')
    void this.runOperation((client) => client.click(x, y))
  }

  private findEditableElementAt(x: number, y: number): BrowserElement | undefined {
    const elements = this.snapshot?.elements ?? []
    for (let index = elements.length - 1; index >= 0; index -= 1) {
      const element = elements[index]
      if (element === undefined || !isEditableElement(element)) continue
      if (
        x >= element.x &&
        x <= element.x + element.width &&
        y >= element.y &&
        y <= element.y + element.height
      ) {
        return element
      }
    }
    return undefined
  }

  private scheduleWheelScroll(): void {
    if (this.wheelTimer !== undefined) clearTimeout(this.wheelTimer)
    this.wheelTimer = setTimeout(() => {
      this.wheelTimer = undefined
      const delta = this.wheelDelta
      this.wheelDelta = 0
      if (!this.canOperate()) return
      const dy = clamp(Math.round(delta), -BROWSER_MAX_SCROLL, BROWSER_MAX_SCROLL)
      if (dy === 0) return
      void this.runOperation((client) => client.scroll(dy))
    }, WHEEL_DEBOUNCE_MS)
  }

  private cancelWheelTimer(): void {
    if (this.wheelTimer !== undefined) {
      clearTimeout(this.wheelTimer)
      this.wheelTimer = undefined
    }
  }

  // --- Composer / menu / drawers -------------------------------------------

  private renderChrome(): void {
    if (this.menu !== undefined) this.menu.hidden = !this.menuOpen
    if (this.menuButton !== undefined) {
      this.menuButton.setAttribute('aria-expanded', this.menuOpen ? 'true' : 'false')
    }
    if (this.elementsPanel !== undefined) this.elementsPanel.hidden = !this.elementsOpen
    if (this.composer !== undefined) this.composer.hidden = !this.composerOpen
    if (this.root !== undefined) {
      this.root.dataset.composer = this.composerOpen ? 'open' : 'closed'
      this.root.dataset.menu = this.menuOpen ? 'open' : 'closed'
      this.root.dataset.elements = this.elementsOpen ? 'open' : 'closed'
      // Keep the root-anchored drawer above the composer when both are open.
      const composerHeight =
        this.composerOpen && this.composer !== undefined ? this.composer.offsetHeight : 0
      this.root.style.setProperty('--browser-composer-height', `${composerHeight}px`)
    }
  }

  private toggleMenu(): void {
    if (!this.mounted) return
    this.menuOpen = !this.menuOpen
    this.renderChrome()
  }

  private closeMenu(): void {
    if (!this.menuOpen) return
    this.menuOpen = false
    this.renderChrome()
  }

  private toggleElements(): void {
    this.elementsOpen = !this.elementsOpen
    this.menuOpen = false
    if (this.elementsOpen) this.renderElements()
    this.renderChrome()
  }

  private closeElements(): void {
    this.elementsOpen = false
    this.renderChrome()
  }

  private showComposer(focus: ComposerFocus): void {
    this.composerOpen = true
    if (focus === 'now' || focus === 'after') this.focusComposerWhenIdle = true
    this.renderChrome()
    if (focus === 'now') this.focusComposerIfIdle()
  }

  private closeComposer(): void {
    this.composerOpen = false
    this.focusComposerWhenIdle = false
    this.renderChrome()
    this.textInput?.blur()
  }

  private toggleComposer(): void {
    this.menuOpen = false
    if (this.composerOpen) {
      this.closeComposer()
      return
    }
    this.showComposer('now')
  }

  private focusComposerIfIdle(): void {
    if (!this.focusComposerWhenIdle || !this.composerOpen) return
    if (!this.canOperate()) return
    this.focusComposerWhenIdle = false
    this.focusComposer()
  }

  private focusComposer(): void {
    const input = this.textInput
    if (input === undefined || input.disabled) return
    try {
      input.focus({ preventScroll: true })
    } catch {
      try {
        input.focus()
      } catch {
        // Focus support is environment-dependent (jsdom is best effort).
      }
    }
  }

  // --- Operations ----------------------------------------------------------

  private isCurrent(generation: number, seq: number): boolean {
    return this.mounted && generation === this.generation && seq === this.opSeq
  }

  private canOperate(): boolean {
    return (
      this.mounted &&
      this.connectionReady &&
      !this.busy &&
      this.ctx?.connection.status === 'ready'
    )
  }

  private handleConnectionState(state: RendererConnectionState, generation: number): void {
    if (!this.mounted || generation !== this.generation) return
    if (state !== 'ready') {
      const wasReady = this.connectionReady
      this.connectionReady = false
      if (wasReady) {
        // Invalidate an in-flight request; its result belongs to the old link.
        this.opSeq += 1
      }
      this.busy = false
      this.cancelResizeTimer()
      this.resizePending = false
      this.cancelWheelTimer()
      this.wheelDelta = 0
      if (this.snapshot !== undefined) this.stale = true
      this.showConnection(state)
      this.render()
      return
    }
    const wasReady = this.connectionReady
    this.connectionReady = true
    this.hideConnection()
    this.renderControls()
    if (!wasReady && this.mounted) {
      const size = this.measureViewport()
      if (this.snapshot === undefined) {
        void this.runOperation((client) => client.resize(size.width, size.height))
      } else if (this.viewportChanged(size)) {
        void this.runOperation((client) => client.resize(size.width, size.height))
      } else {
        // Use snapshot (not open) so a reconnect does not navigate an existing
        // session back to about:blank.
        void this.runOperation((client) => client.snapshot())
      }
    }
  }

  private runOperation(
    run: (client: BrowserClient) => Promise<BrowserSnapshot>,
    onSuccess?: () => void,
  ): Promise<void> {
    const client = this.client
    if (client === undefined || !this.canOperate()) return Promise.resolve()
    const generation = this.generation
    const seq = ++this.opSeq
    this.busy = true
    this.errorMessage = undefined
    this.renderControls()
    this.renderStatus()
    return (async () => {
      try {
        const snapshot = await run(client)
        if (!this.isCurrent(generation, seq)) return
        this.applySnapshot(snapshot)
        this.busy = false
        this.stale = false
        this.errorMessage = undefined
        this.render()
        onSuccess?.()
      } catch (error) {
        if (!this.isCurrent(generation, seq)) return
        this.busy = false
        if (this.snapshot !== undefined) this.stale = true
        this.errorMessage = errorText(error)
        this.render()
      }
      this.finishOperation()
    })()
  }

  private finishOperation(): void {
    if (!this.mounted) return
    this.focusComposerIfIdle()
    if (this.resizePending) {
      this.resizePending = false
      this.checkViewportForResize()
    }
  }

  private showLocalError(message: string): void {
    this.errorMessage = message
    this.renderStatus()
  }

  private navigateFromInput(): void {
    if (!this.canOperate()) return
    this.closeMenu()
    const raw = this.urlInput?.value ?? ''
    const url = raw.trim()
    if (!isBrowserHttpUrl(url)) {
      this.showLocalError('请输入有效的 http/https 地址')
      return
    }
    void this.runOperation((client) => client.navigate(url))
  }

  private typeFromInput(): void {
    if (!this.canOperate()) return
    const text = this.textInput?.value ?? ''
    if (text.length === 0) return
    if (text.length > BROWSER_MAX_TEXT_LENGTH) {
      this.showLocalError('输入文本过长（最多 4096 字符）')
      return
    }
    void this.runOperation(
      (client) => client.type(text),
      () => {
        if (this.textInput !== undefined) this.textInput.value = ''
        this.focusComposerWhenIdle = true
      },
    )
  }

  private applySnapshot(snapshot: BrowserSnapshot): void {
    const wasEmpty = this.snapshot === undefined
    this.snapshot = snapshot
    this.viewportWidth = snapshot.width
    this.viewportHeight = snapshot.height
    if (this.urlInput !== undefined) {
      // URL is a normal input value (never markup); refresh it on every
      // successful snapshot so it reflects the page the server actually has.
      this.urlInput.value = snapshot.url
    }
    if (this.image !== undefined) {
      const nextUrl = this.createScreenshotUrl(snapshot.screenshot)
      if (nextUrl !== undefined) {
        const previous = this.objectUrl
        this.objectUrl = nextUrl
        this.image.src = nextUrl
        this.revokeUrl(previous)
      }
    }
    this.renderElements()
    if (wasEmpty) {
      // Ensure the stale attribute reflects fresh data after the first load.
      this.stale = false
    }
  }

  private createScreenshotUrl(bytes: Uint8Array): string | undefined {
    if (typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function') {
      try {
        const buffer = new ArrayBuffer(bytes.byteLength)
        new Uint8Array(buffer).set(bytes)
        return URL.createObjectURL(new Blob([buffer], { type: 'image/jpeg' }))
      } catch {
        // Fall through to a data URL when the environment lacks Blob URLs.
      }
    }
    return bytesToDataUrl(bytes)
  }

  private revokeUrl(url: string | undefined): void {
    if (url === undefined || !url.startsWith('blob:')) return
    if (typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') {
      try {
        URL.revokeObjectURL(url)
      } catch {
        // Revocation is best effort; the browser releases it on unload.
      }
    }
  }

  private revokeObjectUrl(): void {
    this.revokeUrl(this.objectUrl)
    this.objectUrl = undefined
  }

  // --- Rendering -----------------------------------------------------------

  private render(): void {
    this.renderChrome()
    this.renderStatus()
    this.renderControls()
  }

  private renderStatus(): void {
    const snapshot = this.snapshot
    if (this.statusUrlEl !== undefined) {
      this.statusUrlEl.textContent = snapshot?.url ?? ''
    }
    if (this.statusTitleEl !== undefined) {
      this.statusTitleEl.textContent = snapshot?.title ?? ''
    }
    if (this.statusLoadingEl !== undefined) {
      this.statusLoadingEl.hidden = !this.busy
      this.statusLoadingEl.textContent = this.busy ? '加载中…' : ''
    }
    if (this.statusTruncatedEl !== undefined) {
      const elements = snapshot?.elements ?? []
      const truncated =
        snapshot !== undefined &&
        (snapshot.elementsTruncated || elements.length > VISIBLE_ELEMENTS)
      this.statusTruncatedEl.hidden = !truncated
      this.statusTruncatedEl.textContent = truncated
        ? elements.length > VISIBLE_ELEMENTS
          ? `仅显示前 ${VISIBLE_ELEMENTS} 个元素（共 ${elements.length} 个）`
          : '元素列表已截断'
        : ''
    }
    if (this.errorEl !== undefined) {
      const message = this.errorMessage ?? ''
      this.errorEl.textContent = message
      this.errorEl.hidden = message.length === 0
    }
    if (this.root !== undefined) {
      this.root.dataset.stale = this.stale ? 'true' : 'false'
    }
    if (this.elementsHintEl !== undefined) {
      const elements = snapshot?.elements ?? []
      let hint = ''
      if (snapshot !== undefined && elements.length === 0) {
        hint = '没有可点击的元素'
      } else if (elements.length > VISIBLE_ELEMENTS) {
        hint = `仅显示前 ${VISIBLE_ELEMENTS} 个元素`
      } else if (snapshot?.elementsTruncated === true) {
        hint = '元素列表已截断'
      }
      this.elementsHintEl.textContent = hint
      this.elementsHintEl.hidden = hint.length === 0
    }
  }

  private renderControls(): void {
    const disabled = !this.canOperate()
    for (const button of this.actionButtons) {
      button.disabled = disabled
    }
    for (const button of this.elementButtons) {
      button.disabled = disabled
    }
    if (this.urlInput !== undefined) this.urlInput.disabled = disabled
    if (this.textInput !== undefined) this.textInput.disabled = disabled
  }

  private renderElements(): void {
    const list = this.elementsEl
    if (list === undefined) return
    const doc = list.ownerDocument
    list.replaceChildren()
    this.elementButtons = []
    const elements = (this.snapshot?.elements ?? []).slice(0, VISIBLE_ELEMENTS)
    if (elements.length === 0) return
    const disabled = !this.canOperate()
    const signal = this.abort?.signal
    for (const element of elements) {
      const button = doc.createElement('button')
      button.type = 'button'
      button.className = 'browser-element'
      button.dataset.action = 'browser-element'
      button.dataset.elementId = String(element.id)
      button.textContent = `[${element.role}] ${element.name}`
      button.disabled = disabled
      button.addEventListener(
        'click',
        () => {
          this.clickElement(element)
        },
        signal !== undefined ? { signal } : undefined,
      )
      this.elementButtons.push(button)
      list.append(button)
    }
  }

  private clickElement(element: BrowserElement): void {
    if (!this.canOperate()) return
    this.closeMenu()
    if (isEditableElement(element)) this.showComposer('after')
    const x = element.x + element.width / 2
    const y = element.y + element.height / 2
    void this.runOperation((client) => client.click(x, y))
  }

  private showConnection(state: RendererConnectionState): void {
    if (this.connectionEl === undefined) return
    this.connectionEl.hidden = false
    this.connectionEl.textContent = connectionStateText(state)
  }

  private hideConnection(): void {
    if (this.connectionEl === undefined) return
    this.connectionEl.hidden = true
    this.connectionEl.textContent = ''
  }
}
