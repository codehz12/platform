import type {
  Renderer,
  RendererConnectionState,
  RendererContext,
  ViewBinding,
} from '../types'
import './webapp.css'

const WEBAPP_CAPABILITY = 'webapp.v1'
const DEFAULT_HANDSHAKE_TIMEOUT_MS = 12_000
const SANDBOX =
  'allow-scripts allow-same-origin allow-forms allow-downloads'
const READY_MESSAGE = 'platform.webapp.ready'
const TOKEN_MESSAGE = 'platform.webapp.token'

export interface WebappRendererOptions {
  /** How long to wait for the bootstrap page's ready message (default 12s). */
  handshakeTimeoutMs?: number
}

interface WebappInfo {
  appId: string
  name: string
  pluginId: string
  state: 'ready' | 'unavailable'
}

interface WebappOpenResult {
  viewId: string
  appId: string
  origin: string
  bootstrapPath: string
  appPath: string
  audience: string
  token: string
  expiresAtMs: number
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isCanonicalHttpsOrigin(value: string): boolean {
  let url: URL
  try {
    url = new URL(value)
  } catch {
    return false
  }
  if (url.protocol !== 'https:' || url.hostname === '') return false
  if (url.username !== '' || url.password !== '') return false
  if (url.pathname !== '/' || url.search !== '' || url.hash !== '') return false
  return value === url.origin
}

function isSafeWebappPath(value: string): boolean {
  if (!value.startsWith('/') || value.startsWith('//')) return false
  if (value.includes('\\') || value.includes('?') || value.includes('#')) return false
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) return false
  }
  return true
}

function invalidResponse(): never {
  throw new Error('应用响应无效')
}

function parseApps(result: unknown): WebappInfo[] {
  if (!isRecord(result) || !Array.isArray(result.apps)) invalidResponse()
  return result.apps.map((value) => {
    if (!isRecord(value)) invalidResponse()
    const appId = value.appId
    const name = value.name
    const pluginId = value.pluginId
    const state = value.state
    if (typeof appId !== 'string' || appId.length === 0) invalidResponse()
    if (typeof name !== 'string') invalidResponse()
    if (typeof pluginId !== 'string' || pluginId.length === 0) invalidResponse()
    if (state !== 'ready' && state !== 'unavailable') invalidResponse()
    return { appId, name, pluginId, state }
  })
}

function parseOpen(
  result: unknown,
  expected: { appId: string; viewId?: string },
): WebappOpenResult {
  if (!isRecord(result)) invalidResponse()
  const { viewId, appId, origin, bootstrapPath, appPath, audience, token, expiresAtMs } = result
  if (typeof viewId !== 'string' || viewId.length === 0) invalidResponse()
  if (typeof appId !== 'string' || appId.length === 0) invalidResponse()
  if (appId !== expected.appId) invalidResponse()
  if (expected.viewId !== undefined && viewId !== expected.viewId) invalidResponse()
  if (typeof origin !== 'string' || !isCanonicalHttpsOrigin(origin)) invalidResponse()
  if (typeof audience !== 'string' || audience !== origin) invalidResponse()
  if (typeof bootstrapPath !== 'string' || !isSafeWebappPath(bootstrapPath)) invalidResponse()
  if (typeof appPath !== 'string' || !isSafeWebappPath(appPath)) invalidResponse()
  if (typeof token !== 'string' || token.length === 0) invalidResponse()
  if (typeof expiresAtMs !== 'number' || !Number.isFinite(expiresAtMs)) invalidResponse()
  return { viewId, appId, origin, bootstrapPath, appPath, audience, token, expiresAtMs }
}

function errorText(error: unknown): string {
  if (isRecord(error)) {
    const code = typeof error.code === 'string' ? error.code : ''
    const message = typeof error.message === 'string' ? error.message : ''
    if (code.length > 0 && message.length > 0) return `${code}：${message}`
    if (code.length > 0) return code
    if (message.length > 0) return message
  }
  if (error instanceof Error && error.message.length > 0) return error.message
  return '应用加载失败'
}

/**
 * Webapp Renderer (design/client/webapp-view.md). The View binding's
 * instanceId is the stable appId; origin/token/viewId live only in this
 * Renderer instance and are never persisted in the layout or exposed in DOM.
 */
export class WebappRenderer implements Renderer {
  readonly id = 'webapp' as const

  private readonly handshakeTimeoutMs: number
  private mounted = false
  private generation = 0
  private loadSeq = 0
  private ctx?: RendererContext
  private root?: HTMLElement
  private errorEl?: HTMLElement
  private connectionEl?: HTMLElement
  private loadingEl?: HTMLElement
  private surface?: HTMLElement
  private iframe?: HTMLIFrameElement
  private messageWindow?: Window
  private messageHandler?: (event: MessageEvent) => void
  private unsubscribeConnection?: () => void
  private handshakeTimer?: ReturnType<typeof setTimeout>
  private loadingTimer?: ReturnType<typeof setTimeout>
  private iframeLoads = 0
  private appId = ''
  private appName = ''
  private serverViewId?: string
  private origin?: string
  private token?: string
  private tokenSent = false

  constructor(options: WebappRendererOptions = {}) {
    const timeout = options.handshakeTimeoutMs ?? DEFAULT_HANDSHAKE_TIMEOUT_MS
    this.handshakeTimeoutMs =
      typeof timeout === 'number' && Number.isFinite(timeout) && timeout > 0
        ? timeout
        : DEFAULT_HANDSHAKE_TIMEOUT_MS
  }

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    binding: ViewBinding,
  ): Promise<void> {
    if (this.mounted) throw new Error('webapp renderer is already mounted')
    this.mounted = true
    this.ctx = ctx
    this.appId = binding.instanceId
    this.appName = binding.instanceId
    this.generation += 1
    this.loadSeq = 0
    const generation = this.generation

    const doc = container.ownerDocument
    const root = doc.createElement('div')
    root.className = 'webapp-renderer'
    const error = doc.createElement('div')
    error.className = 'webapp-error'
    error.setAttribute('role', 'alert')
    error.hidden = true
    const connection = doc.createElement('div')
    connection.className = 'webapp-connection'
    connection.setAttribute('role', 'status')
    connection.hidden = true
    const loading = doc.createElement('div')
    loading.className = 'webapp-loading'
    loading.setAttribute('role', 'status')
    loading.textContent = '正在加载应用…'
    loading.hidden = true
    const surface = doc.createElement('div')
    surface.className = 'webapp-surface'
    root.append(error, connection, loading, surface)
    container.replaceChildren(root)
    this.root = root
    this.errorEl = error
    this.connectionEl = connection
    this.loadingEl = loading
    this.surface = surface

    const win = doc.defaultView ?? (typeof window !== 'undefined' ? window : undefined)
    if (win !== undefined) {
      this.messageWindow = win
      this.messageHandler = (event: MessageEvent) => {
        this.handleMessage(event, generation)
      }
      win.addEventListener('message', this.messageHandler)
    }
    this.unsubscribeConnection = ctx.connection.onStatusChange((state) => {
      this.handleConnectionState(state, generation)
    })
    this.updateConnectionOverlay(ctx.connection.status)
    if (ctx.connection.status === 'ready') {
      await this.load(generation)
    }
  }

  async unmount(): Promise<void> {
    if (!this.mounted) return
    const ctx = this.ctx
    const viewId = this.serverViewId
    this.mounted = false
    this.generation += 1
    this.loadSeq += 1
    this.clearHandshakeTimer()
    this.clearLoadingFallback()
    this.hideLoading()
    this.unsubscribeConnection?.()
    this.unsubscribeConnection = undefined
    if (this.messageWindow !== undefined && this.messageHandler !== undefined) {
      this.messageWindow.removeEventListener('message', this.messageHandler)
    }
    this.messageWindow = undefined
    this.messageHandler = undefined
    this.removeIframe()
    this.serverViewId = undefined
    this.ctx = undefined
    this.root?.remove()
    this.root = undefined
    this.errorEl = undefined
    this.connectionEl = undefined
    this.surface = undefined
    if (ctx !== undefined && viewId !== undefined) {
      try {
        await ctx.request(WEBAPP_CAPABILITY, 'close', { params: { viewId } })
      } catch {
        // Closing the local view is best effort; the server expires sessions.
      }
    }
  }

  private stale(generation: number, seq?: number): boolean {
    if (!this.mounted || generation !== this.generation) return true
    return seq !== undefined && seq !== this.loadSeq
  }

  private handleConnectionState(state: RendererConnectionState, generation: number): void {
    if (this.stale(generation)) return
    if (state !== 'ready') {
      // Cancel an in-flight list/open and make the old iframe visibly inactive.
      this.loadSeq += 1
      this.clearHandshakeTimer()
      this.hideLoading()
      this.showConnection(state)
      return
    }
    this.hideConnection()
    void this.load(generation)
  }

  private async load(generation: number): Promise<void> {
    const ctx = this.ctx
    if (ctx === undefined) return
    const seq = ++this.loadSeq
    if (this.stale(generation, seq)) return
    if (ctx.connection.status !== 'ready') {
      this.showConnection(ctx.connection.status)
      return
    }
    this.hideConnection()
    this.clearError()
    // Never leave an old iframe running while resolving a new session.
    this.removeIframe()
    if (this.appId.length === 0) {
      this.showError('应用不可用')
      return
    }
    try {
      const listOutcome = await ctx.request(WEBAPP_CAPABILITY, 'list')
      if (this.stale(generation, seq)) return
      const apps = parseApps(listOutcome.result)
      const app = apps.find((candidate) => candidate.appId === this.appId)
      if (app === undefined || app.state !== 'ready') {
        await this.closeCurrentView()
        if (this.stale(generation, seq)) return
        this.showError('应用不可用')
        return
      }
      this.appName = app.name.length > 0 ? app.name : app.appId
      let opened: WebappOpenResult | undefined
      if (this.serverViewId !== undefined) {
        try {
          opened = await this.requestOpen(ctx, 'renew', {
            viewId: this.serverViewId,
            expectedViewId: this.serverViewId,
          })
        } catch {
          opened = undefined
        }
        if (this.stale(generation, seq)) return
      }
      if (opened === undefined) {
        opened = await this.requestOpen(ctx, 'open', {})
        if (this.stale(generation, seq)) return
      }
      this.applyOpen(opened, generation)
    } catch (error) {
      if (this.stale(generation, seq)) return
      if (ctx.connection.status !== 'ready') {
        this.showConnection(ctx.connection.status)
        return
      }
      this.showError(errorText(error))
    }
  }

  private async requestOpen(
    ctx: RendererContext,
    op: 'open' | 'renew',
    options: { viewId?: string; expectedViewId?: string },
  ): Promise<WebappOpenResult> {
    const params =
      op === 'renew'
        ? { viewId: options.viewId ?? '' }
        : { appId: this.appId }
    const outcome = await ctx.request(WEBAPP_CAPABILITY, op, { params })
    return parseOpen(outcome.result, {
      appId: this.appId,
      ...(options.expectedViewId !== undefined
        ? { viewId: options.expectedViewId }
        : {}),
    })
  }

  private applyOpen(result: WebappOpenResult, generation: number): void {
    if (this.stale(generation)) return
    this.removeIframe()
    this.serverViewId = result.viewId
    this.origin = result.origin
    this.token = result.token
    this.tokenSent = false
    this.hideConnection()
    this.clearError()
    const doc = this.surface?.ownerDocument
    if (doc === undefined || this.surface === undefined) return
    const iframe = doc.createElement('iframe')
    iframe.className = 'webapp-frame'
    iframe.setAttribute('sandbox', SANDBOX)
    iframe.setAttribute('referrerpolicy', 'no-referrer')
    iframe.setAttribute('title', this.appName.length > 0 ? this.appName : this.appId)
    iframe.src = result.origin + result.bootstrapPath
    this.iframe = iframe
    this.iframeLoads = 0
    iframe.addEventListener('load', () => {
      if (this.iframe !== iframe || this.stale(generation)) return
      this.iframeLoads += 1
      // Bootstrap load + the app document load. DSH's first bundle is several
      // MB, so keep the visible loading state until the app document loads.
      if (this.tokenSent && this.iframeLoads >= 2) this.hideLoading()
    })
    this.surface.replaceChildren(iframe)
    this.showLoading()
    this.armHandshakeTimer(generation)
  }

  private armHandshakeTimer(generation: number): void {
    this.clearHandshakeTimer()
    this.handshakeTimer = setTimeout(() => {
      if (this.stale(generation)) return
      this.handshakeTimer = undefined
      this.removeIframe()
      void this.closeCurrentView()
      this.showError('应用加载超时')
    }, this.handshakeTimeoutMs)
  }

  private clearHandshakeTimer(): void {
    if (this.handshakeTimer !== undefined) {
      clearTimeout(this.handshakeTimer)
      this.handshakeTimer = undefined
    }
  }

  private handleMessage(event: MessageEvent, generation: number): void {
    if (this.stale(generation)) return
    const iframe = this.iframe
    const origin = this.origin
    if (iframe === undefined || origin === undefined) return
    if (event.origin !== origin || event.source !== iframe.contentWindow) return
    if (!isRecord(event.data) || event.data.type !== READY_MESSAGE) return
    if (this.tokenSent) return
    const token = this.token
    const target = iframe.contentWindow
    if (token === undefined || token.length === 0 || target === null) return
    this.tokenSent = true
    this.clearHandshakeTimer()
    target.postMessage({ type: TOKEN_MESSAGE, token }, origin)
    // The bootstrap token is one-shot; do not keep it after handoff.
    this.token = undefined
    this.armLoadingFallback(generation)
  }

  private showLoading(): void {
    if (this.loadingEl !== undefined) this.loadingEl.hidden = false
  }

  private hideLoading(): void {
    this.clearLoadingFallback()
    if (this.loadingEl !== undefined) this.loadingEl.hidden = true
  }

  private armLoadingFallback(generation: number): void {
    this.clearLoadingFallback()
    this.loadingTimer = setTimeout(() => {
      if (this.stale(generation)) return
      this.loadingTimer = undefined
      this.hideLoading()
    }, 30_000)
  }

  private clearLoadingFallback(): void {
    if (this.loadingTimer !== undefined) {
      clearTimeout(this.loadingTimer)
      this.loadingTimer = undefined
    }
  }

  private removeIframe(): void {
    this.clearHandshakeTimer()
    this.hideLoading()
    this.iframeLoads = 0
    this.iframe?.remove()
    this.iframe = undefined
    this.token = undefined
    this.tokenSent = false
    this.origin = undefined
  }

  private async closeCurrentView(): Promise<void> {
    const ctx = this.ctx
    const viewId = this.serverViewId
    this.serverViewId = undefined
    this.removeIframe()
    if (ctx === undefined || viewId === undefined) return
    try {
      await ctx.request(WEBAPP_CAPABILITY, 'close', { params: { viewId } })
    } catch {
      // Best effort; the server expires abandoned view sessions.
    }
  }

  private updateConnectionOverlay(state: RendererConnectionState): void {
    if (state === 'ready') this.hideConnection()
    else this.showConnection(state)
  }

  private showConnection(state: RendererConnectionState): void {
    if (this.connectionEl === undefined) return
    this.connectionEl.hidden = false
    this.connectionEl.textContent =
      state === 'reconnecting'
        ? '连接已断开，正在重新连接…'
        : state === 'connecting' || state === 'authenticating'
          ? '正在连接应用…'
          : '连接已断开，等待重连…'
    if (this.iframe !== undefined) {
      this.iframe.setAttribute('inert', '')
      this.iframe.setAttribute('aria-hidden', 'true')
    }
  }

  private hideConnection(): void {
    if (this.connectionEl === undefined) return
    this.connectionEl.hidden = true
    this.connectionEl.textContent = ''
    if (this.iframe !== undefined) {
      this.iframe.removeAttribute('inert')
      this.iframe.removeAttribute('aria-hidden')
    }
  }

  private clearError(): void {
    if (this.errorEl === undefined) return
    this.errorEl.textContent = ''
    this.errorEl.hidden = true
  }

  private showError(message: string): void {
    this.hideLoading()
    if (this.errorEl === undefined) return
    this.errorEl.textContent = message
    this.errorEl.hidden = false
    this.hideConnection()
  }
}
