import type { AuthClient } from './auth'
import {
  AuthClientImpl,
  clearPairingFragment,
  readPairingFragment,
  type HistoryLike,
  type LocationLike,
  type PairingFragmentTarget,
} from './auth'
import type { CapabilityClients } from './capabilities'
import { BrowserHostAPI, type HostAPI } from './host'
import {
  BrowserLayoutStore,
  type LayoutStore as LayoutPersistence,
} from './persistence'
import {
  createRendererRegistry,
  type RendererRegistry,
  type Unsubscribe,
} from './renderers'
import {
  createConnection,
  type Connection,
  type ConnectionOptions,
  type ConnectionState,
} from './transport'
import type { ProtoError } from './protocol/types'
import { clientErrorCode, clientErrorMessage } from './app/errors'
import { LocalLayoutStore } from './app/layout-store'
import { Shell } from './app/shell'
import {
  DEFAULT_DEVICE_NAME,
  PairingView,
  createStatusView,
  type StatusViewAction,
} from './app/startup-view'
import type { ShellUiPort } from './app/ui/shell-ui'
import { connectionStatusText } from './app/ui/status-bar'
import {
  WebTransferShareStore,
  takeWebDownloadFragment,
} from './app/web-transfer-share'
import { ClientUpdateMonitor } from './app/client-update'

/** Browser window surface main needs; tests inject a minimal object. */
export interface ClientWindowLike {
  location?: {
    protocol?: string
    host?: string
    pathname?: string
    search?: string
    hash?: string
  }
  history?: {
    state?: unknown
    replaceState(data: unknown, unused: string, url?: string | URL | null): void
  }
  addEventListener?(type: string, listener: () => void, options?: unknown): void
  removeEventListener?(type: string, listener: () => void, options?: unknown): void
}

export interface ClientApplication {
  readonly auth: AuthClient
  readonly connection: Connection
  readonly host: HostAPI
  readonly renderers: RendererRegistry
  readonly layout: LocalLayoutStore
  readonly shell: Shell
  /**
   * Starts the pairing/connection UI for `root` and mounts the Shell on the
   * first `ready`. It resolves once startup has kicked off (pairing/connecting
   * may still be in flight); status updates are delivered asynchronously.
   */
  start(root: HTMLElement): Promise<void>
  /**
   * Closes the application: unsubscribes main/Shell listeners, closes the
   * connection (timers/socket) and unmounts the Shell/Renderers. Idempotent.
   */
  close(): Promise<void>
}

export interface CreateClientApplicationOptions {
  /** Overrides the same-origin `wss://<host>/ws` derivation (tests/tools). */
  connectionUrl?: string
  clock?: () => number
  /** Test seam for deterministic view ids. */
  newViewId?: () => string
  /** Injected auth client (otherwise the browser AuthClientImpl is used). */
  authClient?: AuthClient
  /** Injected connection; skips createConnection entirely (tests/fakes). */
  connection?: Connection
  /** Test seam for createConnection; receives `autoConnect: false`. */
  connectionFactory?: (options: ConnectionOptions) => Connection
  /** Transport factory forwarded to createConnection. */
  transport?: ConnectionOptions['transport']
  /** Injected Host API (otherwise BrowserHostAPI). */
  host?: HostAPI
  /** Injected renderer registry (otherwise the two P0 built-ins). */
  renderers?: RendererRegistry
  /** Injected layout store; wins over layoutPersistence. */
  layout?: LocalLayoutStore
  /** Persistence adapter for LocalLayoutStore (default BrowserLayoutStore). */
  layoutPersistence?: LayoutPersistence
  /** Injected typed capability clients forwarded to the Shell. */
  capabilities?: CapabilityClients
  /** Injected Shell UI (otherwise the DOM ShellUi). */
  shellUi?: ShellUiPort
  /** Confirmation callback for the explicit "stop terminal" action. */
  confirm?: (message: string) => boolean
  /** Non-fatal local failure sink (layout persistence etc.). */
  onError?: (error: unknown) => void
  /**
   * Window-like pairing/unload target: only `location.hash` is read for the
   * pairing code, never the query string. Defaults to the global window.
   */
  window?: ClientWindowLike
  /** Device name proposed in the pairing form / used for fragment auto-pair. */
  defaultDeviceName?: string
}

type ScreenKind = 'none' | 'pairing' | 'status' | 'authError' | 'shellError'

function defaultWindow(): ClientWindowLike | undefined {
  return typeof window !== 'undefined' ? (window as unknown as ClientWindowLike) : undefined
}

function resolveOriginForWindow(
  windowLike: ClientWindowLike | undefined,
): string | undefined {
  const location = windowLike?.location
  if (
    !location ||
    location.protocol !== 'https:' ||
    typeof location.host !== 'string' ||
    location.host.length === 0
  ) {
    return undefined
  }
  return `https://${location.host}`
}

function resolveLocationForUrl(
  windowLike: ClientWindowLike | undefined,
): { protocol: string; host: string } | undefined {
  const globalLocation =
    typeof location !== 'undefined'
      ? (location as unknown as ClientWindowLike['location'])
      : undefined
  const locationLike = windowLike?.location ?? globalLocation
  if (
    !locationLike ||
    typeof locationLike.protocol !== 'string' ||
    typeof locationLike.host !== 'string'
  ) {
    return undefined
  }
  return { protocol: locationLike.protocol, host: locationLike.host }
}

/**
 * The P0 entry is same-origin HTTPS; derive WSS /ws from it and refuse to
 * downgrade to plaintext when the page is not HTTPS (design decision 0002).
 */
export function resolveConnectionUrl(
  locationLike: Pick<Location, 'protocol' | 'host'> | undefined,
): string {
  if (!locationLike) {
    throw new Error('platform client requires a browser location')
  }
  if (locationLike.protocol !== 'https:') {
    throw new Error('platform client requires an HTTPS origin')
  }
  return `wss://${locationLike.host}/ws`
}

interface ControllerWindowOptions {
  window?: ClientWindowLike
  defaultDeviceName?: string
  webTransferShare?: WebTransferShareStore
}

/**
 * Startup controller: pairing form/auto-pair, connection status UI, blocked
 * error handling and the one-time Shell mount. It owns only UI orchestration
 * and subscriptions; auth/connection internals stay behind their frozen APIs.
 */
class ClientController {
  private readonly app: ClientApplication
  private readonly root: HTMLElement
  private readonly document: Document
  private readonly windowLike: ClientWindowLike | undefined
  private readonly defaultDeviceName: string
  private readonly webTransferShare: WebTransferShareStore

  private closed = false
  private shellMounted = false
  private shellMounting?: Promise<void>
  private screenKind: ScreenKind = 'none'
  private overlay?: HTMLElement
  private pairingView?: PairingView
  private pairingInFlight = false
  private statusUnsubscribe?: Unsubscribe
  private clientUpdate?: ClientUpdateMonitor
  private unloadHandler?: () => void
  private foregroundHandler?: () => void
  private foregroundNativeHandler?: () => void
  private shareHashHandler?: () => void
  private shareOpening = false
  private shareAttempted = false
  private lastAuthError: unknown
  private lastBlockedError: ProtoError | undefined

  constructor(
    app: ClientApplication,
    root: HTMLElement,
    options: ControllerWindowOptions,
  ) {
    this.app = app
    this.root = root
    this.document = root.ownerDocument
    this.windowLike = options.window ?? defaultWindow()
    this.defaultDeviceName = options.defaultDeviceName ?? DEFAULT_DEVICE_NAME
    this.webTransferShare = options.webTransferShare ?? new WebTransferShareStore()
  }

  async start(): Promise<void> {
    this.attachUnload()
    this.attachForeground()
    this.attachShareHashListener()
    this.attachClientUpdate()
    this.statusUnsubscribe = this.app.connection.onStatusChange((state, error) => {
      void this.handleStatusChange(state, error)
    })

    // Read the share fragment before the pairing code: the helper strips only
    // the `web-download` member and preserves any `#pair=` member for pairing.
    this.captureSharedWebDownload()
    const code = this.takePairingCode()
    if (code !== undefined) {
      const view = this.showPairing({
        title: '配对设备',
        description: '正在使用入口链接中的配对码配对；配对失败后可修改后重试。',
        code,
        deviceName: this.defaultDeviceName,
      })
      void this.beginPairing(code, this.defaultDeviceName, view)
      return
    }

    await this.initializeAuth()
  }

  /** Tears down UI subscriptions/listeners; connection/shell close is app.close(). */
  dispose(): void {
    if (this.closed) return
    this.closed = true
    this.detachUnload()
    this.detachForeground()
    this.detachShareHashListener()
    this.clientUpdate?.dispose()
    this.clientUpdate = undefined
    this.webTransferShare.clear()
    this.statusUnsubscribe?.()
    this.statusUnsubscribe = undefined
    this.clearOverlay()
    this.pairingView = undefined
    if (!this.shellMounted) {
      this.root.replaceChildren()
    }
  }

  /** Clears any remaining DOM after the Shell has been unmounted by app.close(). */
  clearRoot(): void {
    this.root.replaceChildren()
    this.overlay = undefined
  }

  // --- auth / pairing --------------------------------------------------------

  private async initializeAuth(): Promise<void> {
    try {
      await this.app.auth.initialize?.()
    } catch (error) {
      this.lastAuthError = error
    }
    if (this.closed) return
    this.evaluateAuth()
  }

  private evaluateAuth(): void {
    const state = this.app.auth.state()
    if (state === 'ready') {
      this.lastAuthError = undefined
      this.showConnectingScreen()
      this.connect()
      return
    }
    if (state === 'revoked') {
      this.showPairing({
        title: '设备已被撤销',
        description: '此设备已被服务端撤销，请重新配对后再连接。',
        ...(this.lastAuthError !== undefined
          ? { initialError: clientErrorMessage(this.lastAuthError) }
          : {}),
      })
      return
    }
    if (state === 'unpaired') {
      this.showPairing({
        title: '配对设备',
        description: '请输入服务端生成的配对码，为此浏览器登记一台设备。',
        ...(this.lastAuthError !== undefined
          ? { initialError: clientErrorMessage(this.lastAuthError) }
          : {}),
      })
      return
    }
    this.showAuthError()
  }

  private async retryAuth(): Promise<void> {
    this.lastAuthError = undefined
    try {
      await this.app.auth.initialize?.()
    } catch (error) {
      this.lastAuthError = error
    }
    if (this.closed) return
    if (this.app.auth.state() === 'error') {
      this.showAuthError()
      return
    }
    this.evaluateAuth()
  }

  private showAuthError(): void {
    this.screenKind = 'authError'
    const message =
      this.lastAuthError !== undefined
        ? clientErrorMessage(this.lastAuthError)
        : '设备认证状态异常，请重试或重新配对。'
    const element = createStatusView(this.document, {
      title: '认证失败',
      message,
      tone: 'error',
      actions: [
        {
          label: '重试',
          action: 'retry-auth',
          onSelect: () => {
            void this.retryAuth()
          },
        },
        {
          label: '重新配对',
          action: 'show-pairing',
          onSelect: () => {
            this.showPairing({
              title: '配对设备',
              description: '重新配对会在此浏览器生成新的设备密钥。',
            })
          },
          secondary: true,
        },
      ],
    })
    this.setScreen(element, this.shellMounted)
  }

  private showPairing(options: {
    title: string
    description?: string
    code?: string
    deviceName?: string
    initialError?: string
  }): PairingView {
    const view = new PairingView(this.document, {
      title: options.title,
      ...(options.description !== undefined ? { description: options.description } : {}),
      ...(options.code !== undefined ? { initialCode: options.code } : {}),
      ...(options.deviceName !== undefined ? { initialDeviceName: options.deviceName } : {}),
      ...(options.initialError !== undefined ? { initialError: options.initialError } : {}),
      onSubmit: (code, deviceName) => {
        void this.submitPairing(code, deviceName, view)
      },
    })
    if (options.initialError !== undefined) view.setError(options.initialError)
    this.pairingView = view
    this.screenKind = 'pairing'
    this.setScreen(view.element, this.shellMounted)
    return view
  }

  private async submitPairing(
    code: string,
    deviceName: string,
    view: PairingView,
  ): Promise<void> {
    if (this.pairingInFlight) return
    if (code.length === 0) {
      view.setError('请输入配对码')
      return
    }
    await this.beginPairing(code, deviceName, view)
  }

  private async beginPairing(
    code: string,
    deviceName: string,
    view: PairingView,
  ): Promise<void> {
    if (this.pairingInFlight) return
    this.pairingInFlight = true
    view.setBusy(true)
    view.setError(undefined)

    try {
      await this.app.auth.pair(code, deviceName)
    } catch (error) {
      this.pairingInFlight = false
      if (this.closed) return
      view.setBusy(false)
      // The code stays only in the password input for an explicit retry; it is
      // never logged, persisted or placed in the URL/title.
      view.setError(clientErrorMessage(error))
      return
    }

    this.pairingInFlight = false
    if (this.closed) return
    view.setBusy(false)

    if (this.app.auth.state() !== 'ready') {
      view.setError('配对未完成：设备尚未进入就绪状态，请重试。')
      return
    }

    try {
      // pair() has already completed the device registration; any token in
      // memory belongs to the previous (or no) device binding and must go.
      this.app.auth.invalidateToken()
    } catch (error) {
      view.setError(clientErrorMessage(error))
      return
    }
    view.clearCode()
    this.lastAuthError = undefined
    this.lastBlockedError = undefined
    if (this.pairingView === view) this.pairingView = undefined

    if (this.shellMounted) {
      this.screenKind = 'status'
      this.clearOverlay()
    } else {
      this.showConnectingScreen()
    }
    this.connect()
  }

  private takePairingCode(): string | undefined {
    const target = this.pairingTarget()
    if (!target) return undefined
    const code = readPairingFragment(target.location.hash)
    if (code === undefined) {
      // Remove even an unusable `#pair=` fragment so it is not kept in history.
      if (target.location.hash === '#pair' || target.location.hash.startsWith('#pair=')) {
        try {
          clearPairingFragment(target.history, target.location, target.history.state)
        } catch {
          // Clearing the fragment is best-effort; never log or persist it.
        }
      }
      return undefined
    }
    try {
      clearPairingFragment(target.history, target.location, target.history.state)
    } catch {
      // Pairing can still proceed; the code is never logged/persisted by us.
    }
    return code
  }

  private pairingTarget(): PairingFragmentTarget | undefined {
    const windowLike = this.windowLike
    const location = windowLike?.location
    const history = windowLike?.history
    if (!location || !history || typeof history.replaceState !== 'function') return undefined
    if (
      typeof location.pathname !== 'string' ||
      typeof location.search !== 'string' ||
      typeof location.hash !== 'string'
    ) {
      return undefined
    }
    return {
      location: location as LocationLike,
      history: history as HistoryLike,
    }
  }

  // --- share-target URL (native Android ACTION_SEND) -------------------------

  private attachShareHashListener(): void {
    const windowLike = this.windowLike
    if (!windowLike || typeof windowLike.addEventListener !== 'function') return
    const handler = (): void => {
      this.captureSharedWebDownload()
      void this.openPendingSharedWebDownload()
    }
    this.shareHashHandler = handler
    windowLike.addEventListener('hashchange', handler)
  }

  private detachShareHashListener(): void {
    const windowLike = this.windowLike
    const handler = this.shareHashHandler
    if (!windowLike || !handler) return
    windowLike.removeEventListener?.('hashchange', handler)
    this.shareHashHandler = undefined
  }

  /**
   * Read `#web-download=<url>`, clear that fragment member via replaceState
   * (preserving any `#pair=` member), and keep the valid http/https URL in
   * memory. Nothing is logged, persisted, or sent over the network here.
   */
  private captureSharedWebDownload(): void {
    const target = this.pairingTarget()
    if (!target) return
    const url = takeWebDownloadFragment(target)
    if (url === undefined) return
    this.webTransferShare.setPendingWebDownload(url)
    this.shareAttempted = false
  }

  /**
   * Once paired + connected + shell-mounted, open a Files View for the pending
   * share URL. The URL itself is never an argument to a request: the Renderer
   * consumes it from the shared store after its initial listing. The attempt
   * is made once per captured URL; if opening fails the pending URL is kept
   * rather than dropped.
   */
  private async openPendingSharedWebDownload(): Promise<void> {
    if (this.closed || this.shareAttempted || this.shareOpening) return
    if (!this.shellMounted) return
    if (this.webTransferShare.peekWebDownload() === undefined) return
    if (this.app.auth.state() !== 'ready') return
    if (this.app.connection.status !== 'ready') return
    this.shareAttempted = true
    this.shareOpening = true
    try {
      await this.app.shell.openSharedWebDownload()
    } catch {
      // The Shell reports view-open failures through its UI; keep the URL.
    } finally {
      this.shareOpening = false
    }
  }

  // --- native client update (design/client/client-update.md) ----------------

  /**
   * Native-only update check. TWA/Chrome have no injected client identity, so
   * no request is made. Visibility, startup and connection-ready all trigger
   * the monitor, which fetches `/update.json` at most once per page.
   */
  private attachClientUpdate(): void {
    const document = this.document
    if (this.clientUpdate !== undefined) return
    const monitor = new ClientUpdateMonitor({
      document,
      origin: () => resolveOriginForWindow(this.windowLike),
    })
    this.clientUpdate = monitor
    void monitor.start().catch(() => {
      // The monitor already swallows fetch/parse failures; never block startup.
    })
  }

  // --- connection / shell mount ---------------------------------------------

  private connect(): void {
    const connection = this.app.connection
    try {
      connection.connect?.()
    } catch (error) {
      this.showBlockedError(error)
      return
    }
    if (connection.status === 'ready') {
      void this.mountShellOnce()
    }
  }

  private async handleStatusChange(
    state: ConnectionState,
    error?: ProtoError,
  ): Promise<void> {
    if (this.closed) return
    if (state === 'ready') {
      this.lastBlockedError = undefined
      await this.mountShellOnce()
      void this.clientUpdate?.check()
      void this.openPendingSharedWebDownload()
      return
    }
    // A ready event triggers an async Shell mount (layout load). Do not replace
    // root mid-mount; afterwards a blocked state is shown as an overlay while
    // the Shell stays mounted, and reconnect states defer to its StatusBar.
    if (this.shellMounting) {
      await this.shellMounting
      if (this.closed) return
    }
    if (state === 'blocked') {
      this.lastBlockedError = error
      this.showBlockedError(error)
      return
    }
    if (this.shellMounted) {
      // The Shell stays mounted; its StatusBar renders the state and renderers
      // handle stream recovery. Any blocked overlay from an earlier state goes.
      this.clearOverlay()
      return
    }
    if (this.shellMounting) return
    if (
      this.screenKind === 'pairing' ||
      this.screenKind === 'authError' ||
      this.screenKind === 'shellError'
    ) {
      return
    }
    this.renderConnectionState(state)
  }

  private showConnectingScreen(): void {
    if (this.shellMounted) {
      this.clearOverlay()
      return
    }
    this.screenKind = 'status'
    this.setScreen(
      createStatusView(this.document, {
        title: '连接平台',
        message: '连接中…',
      }),
      false,
    )
  }

  private renderConnectionState(state: ConnectionState): void {
    if (this.shellMounted) return
    this.screenKind = 'status'
    const actions: StatusViewAction[] =
      state === 'disconnected'
        ? [
            {
              label: '重试连接',
              action: 'retry-connection',
              onSelect: () => {
                void this.retryConnection()
              },
            },
          ]
        : []
    this.setScreen(
      createStatusView(this.document, {
        title: '连接平台',
        message: connectionStatusText(state),
        actions,
      }),
      false,
    )
  }

  private showBlockedError(error: unknown): void {
    const code = clientErrorCode(error)
    if (code === 'client.not_paired') {
      this.showPairing({
        title: '需要配对',
        description: '当前设备尚未配对，请使用服务端生成的配对码完成配对。',
        ...(error !== undefined ? { initialError: clientErrorMessage(error) } : {}),
      })
      return
    }
    if (code === 'auth.revoked') {
      this.showPairing({
        title: '设备已被撤销',
        description: '此设备已被服务端撤销，请重新配对后再连接。',
        ...(error !== undefined ? { initialError: clientErrorMessage(error) } : {}),
      })
      return
    }
    this.renderBlockedStatus(error)
  }

  private renderBlockedStatus(error: unknown): void {
    this.screenKind = 'status'
    const detail =
      error === undefined || error === null ? '连接被阻止' : clientErrorMessage(error)
    const code = clientErrorCode(error)
    let hint = ''
    if (code === 'client.tls') {
      hint = '请确认通过受信任的 HTTPS 入口访问，客户端不会降级到明文连接。'
    } else if (code === 'permission.denied') {
      hint = '请检查入口源与访问权限后重试。'
    }
    const message = hint.length > 0 ? `${detail}（${hint}）` : detail
    const element = createStatusView(this.document, {
      title: '连接失败',
      message,
      tone: 'error',
      actions: [
        {
          label: '重试连接',
          action: 'retry-connection',
          onSelect: () => {
            void this.retryConnection()
          },
        },
        {
          label: '重新配对',
          action: 'show-pairing',
          onSelect: () => {
            this.showPairing({
              title: '配对设备',
              description: '重新配对会在此浏览器生成新的设备密钥。',
            })
          },
          secondary: true,
        },
      ],
    })
    this.setScreen(element, this.shellMounted)
  }

  private async retryConnection(): Promise<void> {
    const connection = this.app.connection
    if (typeof connection.connect !== 'function') {
      this.renderBlockedStatus(this.lastBlockedError)
      return
    }
    try {
      connection.connect()
    } catch (error) {
      this.renderBlockedStatus(error)
      return
    }
    if (connection.status === 'ready') {
      await this.mountShellOnce()
      return
    }
    if (connection.status === 'blocked') {
      this.renderBlockedStatus(this.lastBlockedError)
      return
    }
    if (this.shellMounted) {
      this.clearOverlay()
    } else {
      this.renderConnectionState(connection.status)
    }
  }

  private async mountShellOnce(): Promise<void> {
    if (this.closed) return
    if (this.shellMounted) {
      this.clearOverlay()
      return
    }
    if (this.shellMounting) {
      await this.shellMounting
      return
    }

    const task = (async () => {
      this.clearOverlay()
      this.root.replaceChildren()
      try {
        await this.app.shell.mount(this.root)
      } catch (error) {
        this.shellMounted = false
        this.renderShellMountError(error)
        return
      }
      if (this.closed) {
        try {
          await this.app.shell.unmount()
        } catch {
          // Closing already; preserve the close path.
        }
        return
      }
      this.shellMounted = true
      this.screenKind = 'none'
      this.pairingView = undefined
      this.lastAuthError = undefined
      this.lastBlockedError = undefined
      void this.openPendingSharedWebDownload()
    })()

    this.shellMounting = task
    try {
      await task
    } finally {
      if (this.shellMounting === task) this.shellMounting = undefined
    }
  }

  private renderShellMountError(error: unknown): void {
    this.screenKind = 'shellError'
    this.shellMounted = false
    const element = createStatusView(this.document, {
      title: '界面启动失败',
      message: `客户端界面加载失败：${clientErrorMessage(error)}`,
      tone: 'error',
      actions: [
        {
          label: '重试',
          action: 'retry-start',
          onSelect: () => {
            void this.retryShellMount()
          },
        },
      ],
    })
    this.setScreen(element, false)
  }

  private async retryShellMount(): Promise<void> {
    try {
      await this.app.shell.unmount()
    } catch {
      // The previous mount may be partial; still attempt a clean mount.
    }
    await this.mountShellOnce()
  }

  // --- screens / lifecycle ---------------------------------------------------

  private setScreen(element: HTMLElement, asOverlay: boolean): void {
    if (asOverlay) {
      this.clearOverlay()
      element.classList.add('bootstrap-overlay')
      this.overlay = element
      this.root.append(element)
      return
    }
    this.clearOverlay()
    this.root.replaceChildren(element)
  }

  private clearOverlay(): void {
    this.overlay?.remove()
    this.overlay = undefined
  }

  /** Reconnect immediately when the page becomes visible again. */
  private attachForeground(): void {
    const handler = (): void => {
      this.handleForeground(false)
    }
    this.foregroundHandler = handler
    this.document.addEventListener('visibilitychange', handler)
    this.windowLike?.addEventListener?.('pageshow', handler)
    this.windowLike?.addEventListener?.('focus', handler)
    this.windowLike?.addEventListener?.('online', handler)
    const windowWithHook = this.windowLike as
      | (ClientWindowLike & { __platformOnForeground?: () => void })
      | undefined
    if (windowWithHook !== undefined) {
      const nativeHandler = (): void => {
        this.handleForeground(true)
      }
      this.foregroundNativeHandler = nativeHandler
      windowWithHook.__platformOnForeground = nativeHandler
    }
  }

  private detachForeground(): void {
    const handler = this.foregroundHandler
    const nativeHandler = this.foregroundNativeHandler
    this.foregroundHandler = undefined
    this.foregroundNativeHandler = undefined
    if (handler !== undefined) {
      this.document.removeEventListener('visibilitychange', handler)
      this.windowLike?.removeEventListener?.('pageshow', handler)
      this.windowLike?.removeEventListener?.('focus', handler)
      this.windowLike?.removeEventListener?.('online', handler)
    }
    const windowWithHook = this.windowLike as
      | (ClientWindowLike & { __platformOnForeground?: () => void })
      | undefined
    if (
      windowWithHook !== undefined &&
      nativeHandler !== undefined &&
      windowWithHook.__platformOnForeground === nativeHandler
    ) {
      delete windowWithHook.__platformOnForeground
    }
  }

  private handleForeground(force: boolean): void {
    if (this.closed) return
    if (!force && this.document.visibilityState === 'hidden') return
    const status = this.app.connection.status
    if (status === 'disconnected' || status === 'reconnecting') {
      this.app.connection.connect?.()
    }
  }

  private attachUnload(): void {
    const windowLike = this.windowLike
    if (!windowLike || typeof windowLike.addEventListener !== 'function') return
    const handler = (): void => {
      void this.app.close()
    }
    this.unloadHandler = handler
    windowLike.addEventListener('pagehide', handler)
    windowLike.addEventListener('beforeunload', handler)
  }

  private detachUnload(): void {
    const windowLike = this.windowLike
    const handler = this.unloadHandler
    if (!windowLike || !handler) return
    windowLike.removeEventListener?.('pagehide', handler)
    windowLike.removeEventListener?.('beforeunload', handler)
    this.unloadHandler = undefined
  }
}

/**
 * Sole composition root: auth → connection, host, renderer registry, local
 * layout (with real browser persistence) and Shell. The connection is created
 * with `autoConnect: false`; the controller calls connect only once auth is
 * ready or after an explicit user retry. Nothing is started until `start()`.
 */
export function createClientApplication(
  options: CreateClientApplicationOptions = {},
): ClientApplication {
  const auth = options.authClient ?? new AuthClientImpl()
  const layout =
    options.layout ??
    new LocalLayoutStore({
      persistence: options.layoutPersistence ?? new BrowserLayoutStore(),
    })

  let connection = options.connection
  if (connection === undefined) {
    const connectionUrl =
      options.connectionUrl ?? resolveConnectionUrl(resolveLocationForUrl(options.window))
    const connectionOptions: ConnectionOptions = {
      url: connectionUrl,
      auth,
      autoConnect: false,
      ...(options.clock ? { clock: options.clock } : {}),
      ...(options.transport ? { transport: options.transport } : {}),
    }
    connection = (options.connectionFactory ?? createConnection)(connectionOptions)
  }
  const resolvedConnection: Connection = connection
  const renderers = options.renderers ?? createRendererRegistry()

  // The Host API needs a Shell title sink; Shell needs the Host API. Bind the
  // sink after construction, as main is the only place both are created.
  let shell: Shell | undefined
  const host =
    options.host ??
    new BrowserHostAPI({
      onSetTitle: (viewId, title) => {
        if (!shell) {
          throw new Error('shell is not initialized')
        }
        shell.setViewTitle(viewId, title)
      },
    })

  const webTransferShare = new WebTransferShareStore()
  shell = new Shell({
    connection: resolvedConnection,
    host,
    renderers,
    layout,
    ...(options.newViewId ? { newViewId: options.newViewId } : {}),
    ...(options.capabilities ? { capabilities: options.capabilities } : {}),
    ...(options.shellUi ? { ui: options.shellUi } : {}),
    ...(options.confirm ? { confirm: options.confirm } : {}),
    ...(options.onError ? { onError: options.onError } : {}),
    webTransferShare,
  })
  const resolvedShell = shell

  let controller: ClientController | undefined
  let started = false
  let closing: Promise<void> | undefined

  const application: ClientApplication = {
    auth,
    connection: resolvedConnection,
    host,
    renderers,
    layout,
    shell: resolvedShell,
    async start(root: HTMLElement): Promise<void> {
      if (started) {
        throw new Error('client application already started')
      }
      started = true
      const next = new ClientController(application, root, {
        ...(options.window !== undefined ? { window: options.window } : {}),
        ...(options.defaultDeviceName !== undefined
          ? { defaultDeviceName: options.defaultDeviceName }
          : {}),
        webTransferShare,
      })
      controller = next
      try {
        await next.start()
      } catch (error) {
        next.dispose()
        controller = undefined
        throw error
      }
    },
    async close(): Promise<void> {
      if (closing) return closing
      closing = (async () => {
        controller?.dispose()
        try {
          resolvedConnection.close?.()
        } catch {
          // Best-effort teardown.
        }
        try {
          await resolvedShell.unmount()
        } catch {
          // Closing must not reject because a Renderer failed to unmount.
        }
        controller?.clearRoot()
      })()
      return closing
    },
  }

  return application
}

function renderStartupError(
  root: HTMLElement,
  error: unknown,
  retry: () => void,
): void {
  const document = root.ownerDocument
  const screen = document.createElement('div')
  screen.className = 'bootstrap-screen bootstrap-error-screen'
  screen.setAttribute('role', 'alert')

  const title = document.createElement('h1')
  title.className = 'bootstrap-title'
  title.textContent = '客户端暂时不可用'

  const message = document.createElement('p')
  message.className = 'bootstrap-message'
  message.textContent = `启动失败：${clientErrorMessage(error)}`

  const button = document.createElement('button')
  button.type = 'button'
  button.className = 'primary'
  button.setAttribute('data-action', 'retry-start')
  button.textContent = '重试'
  button.addEventListener('click', () => {
    button.disabled = true
    retry()
  })

  const actions = document.createElement('div')
  actions.className = 'bootstrap-actions'
  actions.append(button)
  screen.append(title, message, actions)
  root.replaceChildren(screen)
}

/**
 * main → Shell entry used by index.html. It creates the application and starts
 * the pairing/connection UI; the Shell is mounted only after the connection is
 * ready. Failures are rendered as text (never HTML) with a retry entry.
 */
export async function startApplication(
  root: HTMLElement | null,
  options: CreateClientApplicationOptions = {},
): Promise<ClientApplication | undefined> {
  if (!root) return undefined

  let application: ClientApplication | undefined
  const launch = async (): Promise<ClientApplication | undefined> => {
    try {
      application ??= createClientApplication(options)
      await application.start(root)
      return application
    } catch (error) {
      if (application) {
        const failed = application
        application = undefined
        try {
          await failed.close()
        } catch {
          // Preserve the original startup error.
        }
      }
      renderStartupError(root, error, () => {
        void launch()
      })
      return undefined
    }
  }
  return launch()
}

if (typeof document !== 'undefined') {
  const root = document.getElementById('app')
  if (root) {
    void startApplication(root)
  }
}
