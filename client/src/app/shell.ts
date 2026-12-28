import type { CapabilityClients, ExtensionInfo, FsInstance, WebappInfo, WorkspaceInfo } from '../capabilities'
import { createCapabilityClients } from '../capabilities'
import type { HostAPI } from '../host'
import {
  LAYOUT_SCHEMA_VERSION,
  type ViewBinding as LayoutViewBinding,
  type ViewDefinition,
} from '../persistence'
import type {
  RendererCapability,
  RendererId,
  RendererRegistry,
  Unsubscribe,
  WebTransferShare,
} from '../renderers'
import type { Connection, ConnectionState } from '../transport/connection'
import { connectionNetworkAdapter } from '../transport/network'
import { computeManagementAccess, managementReasonLabel, type ManagementAccess, type ManagementTab } from '../management'
import { ManagementCenter } from '../management'
import { clientErrorCode, clientErrorMessage } from './errors'
import { createLocalId } from './ids'
import { LocalLayoutStore, type LayoutLoadResult } from './layout-store'
import { ViewLifecycleBus } from './lifecycle'
import { FocusModel } from './ui/focus'
import { ShellUi, type ShellUiHandlers, type ShellUiPort, type TerminalInstanceEntry } from './ui/shell-ui'
import { collectViewIds, type SplitDirection } from './ui/split'
import { ViewHost } from './view-host'

export type ViewStatus = 'loading' | 'ready' | 'error' | 'ended'

export interface ViewRuntimeState {
  readonly status: ViewStatus
  readonly error?: unknown
}

/** Where a newly opened local View goes. All placements are client-local. */
export type ViewPlacement =
  | { kind: 'new-tab'; tabTitle?: string }
  | { kind: 'split'; targetViewId: string; direction: SplitDirection }

export interface CreateViewOptions {
  viewId?: string
  title?: string
  target?: string
  capability?: RendererCapability
  workspaceId?: string
}

export interface OpenTerminalOptions {
  /** Optional initial size; argv/env are intentionally never sent. */
  cols?: number
  rows?: number
}

export interface OpenFilesOptions {
  /** Initial client-local path; defaults to the workspace root `''`. */
  target?: string
}

export interface ShellOptions {
  connection: Connection
  host: HostAPI
  renderers: RendererRegistry
  layout?: LocalLayoutStore
  lifecycle?: ViewLifecycleBus
  viewHost?: ViewHost
  ui?: ShellUiPort
  /** Typed capability clients; defaults to createCapabilityClients(connection). */
  capabilities?: CapabilityClients
  /** Confirmation callback for explicit stop; defaults to window.confirm. */
  confirm?: (message: string) => boolean
  /** Optional sink for non-fatal local failures (layout persistence etc.). */
  onError?: (error: unknown) => void
  /** Test seam for deterministic view ids. */
  newViewId?: () => string
  /**
   * Pending "send to web" share URL source shared with the Files Renderer.
   * Optional so standalone Shell tests keep the previous shape.
   */
  webTransferShare?: WebTransferShare
}

export const DEFAULT_TERMINAL_COLS = 80
export const DEFAULT_TERMINAL_ROWS = 24
export const LAYOUT_RESET_MESSAGE =
  '本地布局缺失、损坏或版本不兼容，已重置本地布局；服务端会话与实例不受影响。'
export const STOP_TERMINAL_CONFIRM_TEXT =
  '结束终端会结束这个实例上的所有 View（包括本机其他标签页和其他设备上的），未保存的终端工作可能丢失。确定要结束吗？'

type StopState = 'in-flight' | 'stopped' | 'unknown'

/** Attach errors that mean a saved terminal instance no longer exists. */
function isTerminalEndedError(error: unknown): boolean {
  const code = clientErrorCode(error)
  return code === 'instance.not_found' || code === 'instance.stopped'
}

function defaultConfirm(message: string): boolean {
  if (typeof globalThis.confirm === 'function') {
    try {
      return globalThis.confirm(message) === true
    } catch {
      return false
    }
  }
  return false
}

/**
 * Shell / View Host: owns the local view world (tabs, splits, focus, layout)
 * and the lifecycle of Renderers. Layout/focus/close operations never send
 * server requests. The only capability traffic started here is the explicit
 * create/list/stop needed to open a terminal, resolve a files instance or
 * honour a user-confirmed "stop terminal"; Renderers own their own streams.
 */
export class Shell {
  readonly layout: LocalLayoutStore
  readonly lifecycle: ViewLifecycleBus
  readonly viewHost: ViewHost
  readonly focus: FocusModel
  readonly ui: ShellUiPort

  private readonly connection: Connection
  private readonly capabilities: CapabilityClients
  private readonly confirm: (message: string) => boolean
  private readonly onError?: (error: unknown) => void
  private readonly newViewId: () => string
  private readonly webTransferShare?: WebTransferShare
  private readonly viewStates = new Map<string, ViewRuntimeState>()
  private readonly stopStates = new Map<string, StopState>()

  private mounted = false
  private unmounting?: Promise<void>
  private unsubscribeLayout?: Unsubscribe
  private unsubscribeConnection?: Unsubscribe
  private unsubscribeFocus?: Unsubscribe
  private lastConnectionState?: ConnectionState
  private filesReconcile?: Promise<void>
  private filesReconcilePending = false
  private layoutResetFlag = false
  private layoutResetMessage: string | undefined
  private layoutLoadFailure: unknown
  private terminalInstancesSeq = 0

  private rootElement?: HTMLElement
  private managementCenter?: ManagementCenter
  private extensionsSeq = 0
  private extensions: readonly ExtensionInfo[] = []
  private webappsSeq = 0
  private webapps: readonly WebappInfo[] = []
  private fsInstances: readonly FsInstance[] | undefined
  private fsInstancesPromise: Promise<readonly FsInstance[]> | undefined
  private fsEpoch = 0
  private workspacesKnown = false
  private workspacesAttempted = false
  private workspaces: readonly WorkspaceInfo[] = []
  private selectedWorkspaceId: string | undefined
  private filePreparationErrors = new Map<string, unknown>()

  private saveChain: Promise<void> = Promise.resolve()

  constructor(options: ShellOptions) {
    this.connection = options.connection
    this.layout = options.layout ?? new LocalLayoutStore()
    this.lifecycle = options.lifecycle ?? new ViewLifecycleBus()
    this.focus = new FocusModel()
    this.newViewId = options.newViewId ?? (() => createLocalId('view'))
    this.capabilities = options.capabilities ?? createCapabilityClients(options.connection)
    this.confirm = options.confirm ?? defaultConfirm
    this.onError = options.onError
    this.webTransferShare = options.webTransferShare
    this.viewHost =
      options.viewHost ??
      new ViewHost({
        registry: options.renderers,
        host: options.host,
        connection: options.connection,
        lifecycle: this.lifecycle,
        onSetViewTarget: (viewId, target) => {
          this.handleSetViewTarget(viewId, target)
        },
        ...(this.webTransferShare !== undefined
          ? { webTransferShare: this.webTransferShare }
          : {}),
      })
    this.ui = options.ui ?? new ShellUi(this.viewHost.connectionStatus)
    this.ui.setHandlers?.(this.createUiHandlers())
  }

  /**
   * True only when stored local layout data was invalid (corrupt/unknown
   * schema) and reset, or when reading it failed. First-run absence is quiet.
   */
  get layoutReset(): boolean {
    return this.layoutResetFlag
  }

  /** Text shown to the user for a reset layout, if one occurred. */
  get layoutResetNotice(): string | undefined {
    return this.layoutResetMessage
  }

  /** The error that caused the layout reset, when the persistence load threw. */
  get layoutLoadError(): unknown {
    return this.layoutLoadFailure
  }

  get isMounted(): boolean {
    return this.mounted
  }

  /**
   * main → Shell entry. Mounts local chrome, loads the local layout (recording
   * and surfacing reset/corrupt state), subscribes to layout changes for local
   * persistence and restores one Renderer per saved View. File Views first
   * re-resolve the default files instance; terminal Views attach with the
   * saved instanceId. No instance is ever created automatically.
   */
  async mount(root: HTMLElement): Promise<void> {
    if (this.mounted) {
      throw new Error('shell is already mounted')
    }
    // Re-apply toolbar/tab handlers in case the UI was unmounted and remounted.
    this.ui.setHandlers?.(this.createUiHandlers())
    this.ui.mount(root, this.layout)
    this.rootElement = root
    this.mounted = true
    try {
      await this.loadLayout()
      this.unsubscribeLayout = this.layout.onChange(() => {
        this.scheduleSave()
      })
      this.unsubscribeConnection = this.connection.onStatusChange((state) => {
        this.handleConnectionStatus(state)
      })
      this.lastConnectionState = this.connection.status
      this.unsubscribeFocus = this.focus.onChange(() => {
        this.syncActiveView()
      })

      const initialViews = Object.values(this.layout.snapshot().views)
      this.refreshUi()
      if (this.connection.status === 'ready') {
        await this.refreshWorkspaces(this.fsEpoch)
        await this.refreshExtensions()
        await this.refreshWebapps()
      }
      this.syncAdminAvailability()
      this.syncWebappAvailability()
      this.syncDshRemoteAvailability()
      this.syncBrowserAvailability()
      await this.prepareFileViews(initialViews)

      for (const initial of initialViews) {
        const view = this.layout.getView(initial.viewId)
        if (!view) continue
        const preparationError = this.filePreparationErrors.get(view.viewId)
        if (preparationError !== undefined) {
          // Keep the local View (and its close button), but mount no Renderer
          // for a workspace that is unavailable or has no file instance.
          this.ui.viewContainer(view.viewId)
          this.setViewState(view.viewId, { status: 'error', error: preparationError })
          continue
        }
        try {
          const container = this.ui.viewContainer(view.viewId)
          await this.mountView(view.viewId, container, { restoring: true })
        } catch {
          // mountView already recorded the per-view error state; keep going.
        }
      }
      this.filePreparationErrors.clear()
      this.refreshUi()
    } catch (error) {
      try {
        await this.unmount()
      } catch {
        // Preserve the original mount error.
      }
      throw error
    }
  }

  /**
   * Local teardown: unsubscribe layout/connection listeners, unmount every
   * Renderer (detach streams only) and clear local DOM. It never stops an
   * instance and never sends layout/focus operations to the server.
   */
  async unmount(): Promise<void> {
    if (this.unmounting) return this.unmounting
    const task = this.performUnmount()
    this.unmounting = task
    try {
      await task
    } finally {
      if (this.unmounting === task) this.unmounting = undefined
    }
  }

  private async performUnmount(): Promise<void> {
    this.unsubscribeLayout?.()
    this.unsubscribeLayout = undefined
    this.unsubscribeConnection?.()
    this.unsubscribeConnection = undefined
    this.unsubscribeFocus?.()
    this.unsubscribeFocus = undefined
    this.lastConnectionState = undefined
    this.filesReconcilePending = false

    this.managementCenter?.dispose()
    this.managementCenter = undefined
    let failure: unknown
    try {
      await this.viewHost.unmountAll()
    } catch (error) {
      failure = error
      this.onError?.(error)
    }
    try {
      this.ui.unmount()
    } finally {
      this.viewStates.clear()
      this.mounted = false
      this.fsEpoch += 1
      this.fsInstances = undefined
      this.fsInstancesPromise = undefined
      this.workspacesKnown = false
      this.workspacesAttempted = false
      this.workspaces = []
      this.selectedWorkspaceId = undefined
      this.extensions = []
      this.extensionsSeq += 1
      this.webapps = []
      this.webappsSeq += 1
      this.rootElement = undefined
      this.filePreparationErrors.clear()
    }
    if (failure !== undefined) throw failure
  }

  /** Builds a ViewDefinition owned by this Shell; generates viewId when omitted. */
  createViewDefinition(
    renderer: RendererId,
    instanceId: string,
    options: CreateViewOptions = {},
  ): ViewDefinition {
    const capability =
      options.capability ??
      (renderer === 'terminal'
        ? 'pty.v1'
        : renderer === 'files'
          ? 'fs.v1'
          : renderer === 'webapp'
            ? 'webapp.v1'
            : renderer === 'dshremote'
              ? 'dshremote.v1'
              : renderer === 'browser'
                ? 'browser.v1'
                : 'extension.v1')
    const binding: LayoutViewBinding = {
      capability,
      instanceId,
      ...(options.target !== undefined ? { target: options.target } : {}),
      ...(options.workspaceId !== undefined ? { workspaceId: options.workspaceId } : {}),
    }
    return {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      viewId: options.viewId ?? this.newViewId(),
      renderer,
      binding,
      title:
        options.title ??
        (renderer === 'terminal'
          ? '终端'
          : renderer === 'files'
            ? '文件'
            : renderer === 'webapp'
              ? '应用'
              : renderer === 'dshremote'
                ? 'DSH 任务'
                : renderer === 'browser'
                  ? '浏览器'
                  : '扩展'),
    }
  }

  /** Adds a local View to the layout and mounts its Renderer. */
  async openView(
    view: ViewDefinition,
    container: HTMLElement,
    placement: ViewPlacement = { kind: 'new-tab' },
  ): Promise<void> {
    this.addViewToLayout(view, placement)
    await this.mountView(view.viewId, container)
  }

  /**
   * Creates a terminal instance through `pty.v1/create` and only then adds a
   * local View bound to the returned instanceId. A failed or unknown create
   * never leaves a fake View/instance and is never retried automatically; an
   * attach/mount failure leaves the real View in an error state to retry/close.
   */
  async openTerminal(options: OpenTerminalOptions = {}): Promise<ViewDefinition | undefined> {
    return this.createTerminalForPlacement(
      { kind: 'new-tab' },
      '新建终端失败',
      options,
    )
  }

  /**
   * Resolves the default files instance (`fs.v1/instances`, cached per
   * connection), then opens a local files View bound to it at `target`.
   */
  async openFiles(options: OpenFilesOptions = {}): Promise<ViewDefinition | undefined> {
    return this.createFilesForPlacement(
      { kind: 'new-tab' },
      options.target ?? '',
      '打开文件失败',
    )
  }

  /**
   * Opens a Files View for a pending share-target URL. The URL is not passed
   * as a request: the new Renderer consumes it from the shared in-memory
   * source after its initial listing and prefills the "从网页取回" panel.
   * Returns undefined (leaving the pending URL intact) when nothing is pending.
   */
  async openSharedWebDownload(): Promise<ViewDefinition | undefined> {
    if (this.webTransferShare?.peekWebDownload() === undefined) return undefined
    return this.openFiles()
  }

  /**
   * Opens a new local View bound to an ALREADY RUNNING terminal instance.
   * It never calls pty.create and never stops the instance. The Renderer's
   * attach decides whether the screen can be restored (snapshot/fallback to
   * reset); a stopped/missing instance leaves the View in its error/ended
   * state so the user can close it or refresh the instance panel.
   */
  async openExistingTerminal(
    instanceId: string,
    title = '终端',
    capability: 'pty.v1' | 'hostterm.v1' = 'pty.v1',
  ): Promise<ViewDefinition | undefined> {
    if (instanceId === '') return undefined
    this.ui.showError?.(undefined)
    const view = this.createViewDefinition('terminal', instanceId, { title, capability })
    const opened = await this.openCreatedView(view, { kind: 'new-tab' }, '打开终端视图失败')
    if (opened && this.ui.terminalInstancesOpen?.() === true) {
      void this.refreshTerminalInstances()
    }
    return opened
  }

  /**
   * Refreshes the local instance panel from pty.v1/list and, when the server
   * advertises the optional hostterm.v1 capability, hostterm.v1/list. It never
   * stops or attaches anything; opening a View is a separate user action.
   */
  async refreshTerminalInstances(): Promise<void> {
    const seq = ++this.terminalInstancesSeq
    const supportsHostterm = this.connection.capabilities?.includes('hostterm.v1') === true
    this.ui.showTerminalInstances?.({
      loading: true,
      instances: [],
      hosttermEnabled: supportsHostterm,
    })
    let ptyError: unknown
    let hosttermError: unknown
    const [ptyResult, hosttermResult] = await Promise.all([
      this.capabilities.pty.list().catch((error: unknown) => {
        ptyError = error
        return null
      }),
      supportsHostterm
        ? this.capabilities.hostterm.list().catch((error: unknown) => {
            hosttermError = error
            return null
          })
        : Promise.resolve(null),
    ])
    if (seq !== this.terminalInstancesSeq) return

    const views = Object.values(this.layout.snapshot().views)
    const countOpen = (instanceId: string, capability: 'pty.v1' | 'hostterm.v1'): number =>
      views.filter(
        (view) =>
          view.renderer === 'terminal' &&
          view.binding.instanceId === instanceId &&
          view.binding.capability === capability,
      ).length
    const entries: TerminalInstanceEntry[] = []
    if (ptyResult !== null) {
      for (const info of ptyResult.instances) {
        entries.push({
          instanceId: info.instanceId,
          capability: 'pty.v1',
          title: `终端 · ${info.cwd === '' ? '/' : info.cwd}`,
          detail: `${info.cols}×${info.rows} · 已打开 ${countOpen(info.instanceId, 'pty.v1')} 个视图 · ${info.instanceId}`,
          openViews: countOpen(info.instanceId, 'pty.v1'),
        })
      }
    }
    if (hosttermResult !== null) {
      for (const session of hosttermResult.sessions) {
        const extras = [
          session.source,
          `${session.cols}×${session.rows}`,
          ...(session.cwd !== undefined && session.cwd.length > 0 ? [session.cwd] : []),
          ...(session.attachedClients !== undefined
            ? [`${session.attachedClients} 个 mux 客户端`]
            : []),
        ]
        entries.push({
          instanceId: session.instanceId,
          capability: 'hostterm.v1',
          title: `主机会话 · ${session.name}`,
          detail: `${extras.join(' · ')} · 已打开 ${countOpen(session.instanceId, 'hostterm.v1')} 个视图 · ${session.instanceId}`,
          openViews: countOpen(session.instanceId, 'hostterm.v1'),
        })
      }
    }
    let error: string | undefined
    if (ptyResult === null) {
      error = clientErrorMessage(ptyError)
    } else if (supportsHostterm && hosttermResult === null) {
      error = `主机会话列表不可用：${clientErrorMessage(hosttermError)}`
    }
    this.ui.showTerminalInstances?.({
      instances: entries,
      hosttermEnabled: supportsHostterm,
      ...(error !== undefined ? { error } : {}),
    })
  }

  /**
   * Splits the currently active View (the focused View of the active tab, or
   * that tab's first View when focus is unset):
   * - terminal → creates a NEW terminal instance (`pty.v1/create`) and splits
   *   the new View beside the active one (never mirrors the old instance);
   * - files → resolves/reuses the default files instance (`fs.v1/instances`)
   *   and opens a files View beside the active one at the active target path
   *   (never creates a files instance).
   * The split mutation itself is purely local; failures leave no fake View and
   * are never retried automatically. The new View receives focus on success.
   */
  async splitActiveView(direction: SplitDirection): Promise<ViewDefinition | undefined> {
    const targetViewId = this.activeViewId()
    if (targetViewId === undefined) {
      this.ui.showError?.('当前没有活动视图，无法分屏')
      return undefined
    }
    const target = this.layout.getView(targetViewId)
    if (!target) {
      this.ui.showError?.('当前活动视图不存在，无法分屏')
      return undefined
    }
    const placement: ViewPlacement = {
      kind: 'split',
      targetViewId,
      direction,
    }
    if (target.renderer === 'terminal') {
      return this.createTerminalForPlacement(placement, '分屏终端创建失败')
    }
    if (target.renderer === 'files') {
      return this.createFilesForPlacement(
        placement,
        target.binding.target ?? '',
        '分屏文件视图失败',
      )
    }
    return undefined
  }

  /**
   * Closes a View: Renderer.unmount (which detaches its streams), drop local
   * state. It never calls a capability stop operation or deletes files.
   */
  async closeView(viewId: string): Promise<void> {
    if (!this.layout.getView(viewId)) return

    let failed = false
    let failure: unknown
    try {
      await this.viewHost.unmount(viewId)
    } catch (error) {
      failed = true
      failure = error
    }

    this.layout.removeView(viewId)
    this.ui.removeViewContainer(viewId)
    this.viewStates.delete(viewId)
    if (this.focus.current === viewId) {
      this.focus.clear()
    }
    this.refreshUi()
    if (failed) throw failure
  }

  /** Closes every View in a tab locally. It never stops terminal instances. */
  async closeTab(tabId: string): Promise<void> {
    const tab = this.layout.getTab(tabId)
    if (!tab) return
    let firstFailure: unknown
    for (const viewId of collectViewIds(tab.root)) {
      try {
        await this.closeView(viewId)
      } catch (error) {
        firstFailure ??= error
      }
    }
    if (firstFailure !== undefined) throw firstFailure
  }

  focusView(viewId: string): boolean {
    if (!this.layout.getView(viewId)) return false
    this.focus.focus(viewId)
    return true
  }

  activateTab(tabId: string): boolean {
    const changed = this.layout.activateTab(tabId)
    if (changed) this.refreshUi()
    return changed
  }

  /**
   * Explicit, confirmed "stop terminal" action (never bound to closing a tab).
   * The confirmation explains that every View on the same instance is ended.
   * The stop request is sent at most once per instance while in flight and
   * after an unknown outcome; success marks local terminal Views as ended.
   */
  async stopTerminal(viewId: string): Promise<boolean> {
    const view = this.layout.getView(viewId)
    if (!view || view.renderer !== 'terminal') {
      this.ui.showError?.('当前视图不是终端，无法结束终端')
      return false
    }
    return this.stopTerminalInstance(view.binding.instanceId)
  }

  /**
   * Stops one terminal instance after explicit confirmation. The instance id
   * may come from the instance panel (no View required). On success every
   * local terminal View bound to that instance is marked ended; on an unknown
   * outcome no automatic retry is allowed until the user refreshes the list.
   */
  async stopTerminalInstance(instanceId: string): Promise<boolean> {
    const prior = this.stopStates.get(instanceId)
    if (prior === 'in-flight') {
      this.ui.showError?.('结束终端的请求正在处理中，请稍候')
      return false
    }
    if (prior === 'stopped') {
      this.ui.showError?.('该终端已经结束')
      return false
    }
    if (prior === 'unknown') {
      this.ui.showError?.(
        '上一次结束终端的结果未知，不会自动重复停止；请先确认终端列表中的实例状态',
      )
      return false
    }

    let confirmed = false
    try {
      confirmed = this.confirm(STOP_TERMINAL_CONFIRM_TEXT) === true
    } catch {
      confirmed = false
    }
    if (!confirmed) return false

    this.ui.showError?.(undefined)
    this.stopStates.set(instanceId, 'in-flight')
    try {
      await this.capabilities.pty.stop(instanceId)
    } catch (error) {
      const code = clientErrorCode(error)
      const outcomeUnknown = code === 'client.timeout' || code === 'client.connection_lost'
      if (outcomeUnknown) {
        this.stopStates.set(instanceId, 'unknown')
        this.reportFailure('结束终端结果未知', error)
      } else {
        this.stopStates.delete(instanceId)
        this.reportFailure('结束终端失败', error)
      }
      return false
    }

    this.stopStates.set(instanceId, 'stopped')
    for (const [candidateId, candidate] of Object.entries(this.layout.views)) {
      if (
        candidate.renderer === 'terminal' &&
        candidate.binding.instanceId === instanceId &&
        this.layout.getView(candidateId)
      ) {
        this.setViewState(candidateId, { status: 'ended' })
      }
    }
    this.refreshUi()
    return true
  }

  /** Stops the focused terminal of the active tab (toolbar "结束终端"). */
  async stopActiveTerminal(): Promise<boolean> {
    const target = this.activeTerminalViewId()
    if (target === undefined) {
      this.ui.showError?.('当前标签页没有可结束的终端')
      return false
    }
    return this.stopTerminal(target)
  }

  /** Host API `view.setTitle` target; title is purely local. */
  setViewTitle(viewId: string, title: string): boolean {
    const changed = this.layout.setViewTitle(viewId, title)
    if (changed) this.refreshUi()
    return changed
  }

  viewState(viewId: string): ViewRuntimeState | undefined {
    return this.viewStates.get(viewId)
  }

  // --- internals -------------------------------------------------------------

  private createUiHandlers(): ShellUiHandlers {
    return {
      newTerminal: () => {
        void this.fire(() => this.openTerminal())
      },
      openFiles: () => {
        void this.fire(() => this.openFiles())
      },
      splitActiveView: (direction) => {
        void this.fire(() => this.splitActiveView(direction))
      },
      stopActiveTerminal: () => {
        void this.fire(() => this.stopActiveTerminal())
      },
      listTerminalInstances: () => {
        void this.fire(() => this.refreshTerminalInstances())
      },
      openTerminalInstance: (instanceId, capability) => {
        void this.fire(() =>
          this.openExistingTerminal(
            instanceId,
            capability === 'hostterm.v1' ? '主机会话' : '终端',
            capability === 'hostterm.v1' ? 'hostterm.v1' : 'pty.v1',
          ),
        )
      },
      stopTerminalInstance: (instanceId) => {
        void this.fire(async () => {
          await this.stopTerminalInstance(instanceId)
          await this.refreshTerminalInstances()
        })
      },
      selectWorkspace: (workspaceId) => {
        this.selectWorkspace(workspaceId)
      },
      listExtensions: () => {
        this.showExtensionsPanel()
      },
      openExtension: (extensionId) => {
        void this.fire(() => this.openExtension(extensionId))
      },
      listWebapps: () => {
        this.showWebappsPanel()
      },
      openWebapp: (appId) => {
        void this.fire(() => this.openWebapp(appId))
      },
      openDshRemote: () => {
        void this.fire(() => this.openDshRemote())
      },
      openBrowser: () => {
        void this.fire(() => this.openBrowser())
      },
      openAdmin: () => {
        void this.fire(async () => {
          this.openManagement()
        })
      },
      openPluginCenter: () => {
        // Legacy handler only; the UI has one 管理 entry and plugins is a tab.
        void this.fire(async () => {
          this.openManagement({ tab: 'plugins' })
        })
      },
      activateTab: (tabId) => {
        this.activateTab(tabId)
      },
      closeTab: (tabId) => {
        void this.fire(() => this.closeTab(tabId))
      },
      closeView: (viewId) => {
        void this.fire(() => this.closeView(viewId))
      },
      focusView: (viewId) => {
        this.focusView(viewId)
      },
    }
  }

  private async fire(task: () => Promise<unknown>): Promise<void> {
    try {
      await task()
    } catch (error) {
      this.reportFailure('操作失败', error)
    }
  }

  private reportFailure(label: string, error: unknown, outcomeUnknown = false): void {
    const message = `${label}${outcomeUnknown ? '（结果未知，请确认后再决定是否重试）' : ''}：${clientErrorMessage(error)}`
    this.ui.showError?.(message)
    this.onError?.(error)
  }

  private async loadLayout(): Promise<void> {
    this.layoutResetFlag = false
    this.layoutResetMessage = undefined
    this.layoutLoadFailure = undefined
    try {
      const result: LayoutLoadResult = await this.layout.load()
      this.layoutResetFlag = result.reset
      if (result.reset) {
        this.layoutResetMessage = LAYOUT_RESET_MESSAGE
        this.ui.showNotice?.(this.layoutResetMessage)
        // Discard the unusable stored layout so the next load starts clean;
        // this only ever writes an empty layout document, never business data.
        try {
          await this.layout.save()
        } catch (error) {
          this.layoutLoadFailure = error
          this.onError?.(error)
        }
      }
    } catch (error) {
      this.layoutResetFlag = true
      this.layoutLoadFailure = error
      this.layoutResetMessage = `本地布局读取失败，已从空布局启动：${clientErrorMessage(error)}`
      this.ui.showNotice?.(this.layoutResetMessage)
      this.onError?.(error)
    }
  }

  private scheduleSave(): void {
    const run = this.saveChain.then(() => this.layout.save())
    this.saveChain = run.catch((error) => {
      const message = `本地布局保存失败：${clientErrorMessage(error)}`
      this.ui.showNotice?.(message)
      this.onError?.(error)
    })
  }

  private extensionOptions(): readonly {
    extensionId: string
    pluginId: string
    name: string
    version: string
    mode: 'declarative' | 'web'
    clientApi?: string
  }[] {
    return this.extensions.map((extension) => ({
      extensionId: extension.extensionId,
      pluginId: extension.pluginId,
      name: extension.name,
      version: extension.version,
      mode: extension.mode,
      ...(extension.clientApi !== undefined ? { clientApi: extension.clientApi } : {}),
    }))
  }

  private async refreshExtensions(): Promise<void> {
    const seq = ++this.extensionsSeq
    try {
      const result = await this.capabilities.extensions.list()
      if (!this.mounted || seq !== this.extensionsSeq) return
      this.extensions = result.extensions
      this.ui.setExtensions?.({ extensions: this.extensionOptions() })
    } catch {
      if (!this.mounted || seq !== this.extensionsSeq) return
      // Optional platform operation: P0 servers / transient failures hide the
      // extension entry rather than pretending an extension is available.
      this.extensions = []
      this.ui.setExtensions?.({ extensions: [] })
    }
  }

  private showExtensionsPanel(): void {
    if (!this.mounted) return
    this.ui.showExtensions?.({ extensions: this.extensionOptions() })
    void this.refreshExtensions()
  }

  /** Opens a local View for an enabled extension; never creates a server instance. */
  async openExtension(extensionId: string): Promise<ViewDefinition | undefined> {
    const extension = this.extensions.find((item) => item.extensionId === extensionId)
    if (extension === undefined) {
      this.ui.showError?.('扩展不可用')
      return undefined
    }
    this.ui.showError?.(undefined)
    const view = this.createViewDefinition('extension', extension.extensionId, {
      title: extension.name !== '' ? extension.name : extension.extensionId,
      capability: 'extension.v1',
    })
    return this.openCreatedView(view, { kind: 'new-tab' }, '打开扩展视图失败')
  }

  private webappAvailable(): boolean {
    return (
      this.connection.status === 'ready' &&
      this.connection.capabilities?.includes('webapp.v1') === true
    )
  }

  private syncWebappAvailability(): void {
    const available = this.webappAvailable()
    this.ui.setWebappAvailable?.(available)
    if (!available) {
      this.webapps = []
      this.webappsSeq += 1
      this.ui.setWebapps?.({ apps: [] })
    }
  }

  private webappOptions(): readonly {
    appId: string
    name: string
    pluginId: string
    state: 'ready' | 'unavailable'
    workspaceId?: string
  }[] {
    return this.webapps.map((app) => ({
      appId: app.appId,
      name: app.name,
      pluginId: app.pluginId,
      state: app.state,
      ...(app.workspaceId !== undefined ? { workspaceId: app.workspaceId } : {}),
    }))
  }

  private async refreshWebapps(): Promise<void> {
    if (!this.webappAvailable()) {
      this.webapps = []
      this.ui.setWebapps?.({ apps: [] })
      return
    }
    const seq = ++this.webappsSeq
    try {
      const result = await this.capabilities.webapp.list()
      if (!this.mounted || seq !== this.webappsSeq) return
      this.webapps = result.apps
      this.ui.setWebapps?.({ apps: this.webappOptions() })
    } catch (error) {
      if (!this.mounted || seq !== this.webappsSeq) return
      this.webapps = []
      this.ui.setWebapps?.({ apps: [], error: clientErrorMessage(error) })
    }
  }

  private showWebappsPanel(): void {
    if (!this.mounted) return
    if (!this.webappAvailable()) {
      this.ui.showError?.('当前服务端未启用应用')
      return
    }
    this.ui.showWebapps?.({ apps: this.webappOptions() })
    void this.refreshWebapps()
  }

  /** Opens a local View bound to a stable appId; never creates a capability instance. */
  async openWebapp(appId: string): Promise<ViewDefinition | undefined> {
    const app = this.webapps.find((candidate) => candidate.appId === appId)
    if (app === undefined || app.state !== 'ready') {
      this.ui.showError?.('应用不可用')
      return undefined
    }
    this.ui.showError?.(undefined)
    const view = this.createViewDefinition('webapp', app.appId, {
      title: app.name !== '' ? app.name : app.appId,
      capability: 'webapp.v1',
    })
    return this.openCreatedView(view, { kind: 'new-tab' }, '打开应用失败')
  }

  private dshRemoteAvailable(): boolean {
    return (
      this.connection.status === 'ready' &&
      this.connection.capabilities?.includes('dshremote.v1') === true
    )
  }

  private syncDshRemoteAvailability(): void {
    this.ui.setDshRemoteAvailable?.(this.dshRemoteAvailable())
  }

  /** Opens a local read-only task View; reuses an existing dshremote View when present. */
  async openDshRemote(): Promise<ViewDefinition | undefined> {
    if (!this.dshRemoteAvailable()) {
      this.ui.showError?.('当前服务端未启用任务视图')
      return undefined
    }
    this.ui.showError?.(undefined)
    const existing = Object.values(this.layout.snapshot().views).find(
      (view) => view.renderer === 'dshremote',
    )
    if (existing !== undefined) {
      const tab = this.layout.tabs.find((candidate) =>
        collectViewIds(candidate.root).includes(existing.viewId),
      )
      if (tab !== undefined && this.layout.activeTabId !== tab.tabId) {
        this.activateTab(tab.tabId)
      }
      this.focusView(existing.viewId)
      this.refreshUi()
      return existing
    }
    const view = this.createViewDefinition('dshremote', 'dsh', {
      title: 'DSH 任务',
      capability: 'dshremote.v1',
    })
    return this.openCreatedView(view, { kind: 'new-tab' }, '打开任务视图失败')
  }

  private browserAvailable(): boolean {
    return (
      this.connection.status === 'ready' &&
      this.connection.capabilities?.includes('browser.v1') === true
    )
  }

  private syncBrowserAvailability(): void {
    this.ui.setBrowserAvailable?.(this.browserAvailable())
  }

  /** Opens the single local browser View; reuses it and focuses when present. */
  async openBrowser(): Promise<ViewDefinition | undefined> {
    if (!this.browserAvailable()) {
      this.ui.showError?.('当前服务端未启用浏览器视图')
      return undefined
    }
    this.ui.showError?.(undefined)
    const existing = Object.values(this.layout.snapshot().views).find(
      (view) => view.renderer === 'browser',
    )
    if (existing !== undefined) {
      const tab = this.layout.tabs.find((candidate) =>
        collectViewIds(candidate.root).includes(existing.viewId),
      )
      if (tab !== undefined && this.layout.activeTabId !== tab.tabId) {
        this.activateTab(tab.tabId)
      }
      this.focusView(existing.viewId)
      this.refreshUi()
      return existing
    }
    const view = this.createViewDefinition('browser', 'browser', {
      title: '浏览器',
      capability: 'browser.v1',
    })
    return this.openCreatedView(view, { kind: 'new-tab' }, '打开浏览器视图失败')
  }

  /** Single access descriptor consumed by the unified 管理 entry. */
  managementAccess(): ManagementAccess {
    return computeManagementAccess({
      status: this.connection.status,
      ...(this.connection.capabilities !== undefined
        ? { capabilities: this.connection.capabilities }
        : {}),
      ...(this.connection.role !== undefined ? { role: this.connection.role } : {}),
      ...(this.connection.accessMode !== undefined ? { accessMode: this.connection.accessMode } : {}),
    })
  }

  private syncAdminAvailability(): void {
    const access = this.managementAccess()
    if (this.ui.setManagementAccess !== undefined) {
      this.ui.setManagementAccess(access)
    } else {
      // Older test doubles: keep the old visibility-only hook usable.
      this.ui.setAdminAvailable?.(access.visible && access.enabled)
    }
    if (!access.visible || !access.enabled) {
      // Discard the overlay/session data and rebuild from current capabilities
      // on the next open (role/access mode or webtask.v1 may have changed).
      this.managementCenter?.dispose()
      this.managementCenter = undefined
    }
  }

  /**
   * Open the unified management overlay. Public so Shell integration/tests can
   * request a tab without any URL/route persistence; UI-only calls normally
   * happen through the 管理 entry.
   */
  openManagement(options: { tab?: ManagementTab } = {}): void {
    const access = this.managementAccess()
    if (!access.visible) {
      this.ui.showError?.('当前设备没有管理入口')
      return
    }
    if (!access.enabled) {
      this.ui.showError?.(managementReasonLabel(access.reason))
      return
    }
    const doc = this.rootElement?.ownerDocument
    if (doc === undefined) return
    if (this.managementCenter === undefined) {
      const network = connectionNetworkAdapter(this.connection)
      this.managementCenter = new ManagementCenter({
        client: this.capabilities.admin,
        document: doc,
        access,
        ...(network !== undefined ? { network } : {}),
        ...(this.connection.capabilities?.includes('webapp.v1') === true
          ? { webapps: this.capabilities.webapp }
          : {}),
        ...(this.connection.capabilities?.includes('webtask.v1') === true
          ? { webtask: this.capabilities.webtask }
          : {}),
        onReconnect: () => {
          this.connection.connect?.()
        },
        confirm: this.confirm,
      })
    }
    if (this.managementCenter.isOpen) this.managementCenter.close()
    try {
      this.managementCenter.open(options.tab)
    } catch (error) {
      this.reportFailure('打开管理页失败', error)
    }
  }

  private handleConnectionStatus(state: ConnectionState): void {
    const previous = this.lastConnectionState
    this.lastConnectionState = state
    this.syncAdminAvailability()
    this.syncWebappAvailability()
    this.syncDshRemoteAvailability()
    this.syncBrowserAvailability()
    if (state !== 'ready') {
      // A new link resolves files instances again; never reuse old results.
      // Workspace mode/list stays in memory so a P1 reconnect can refresh it
      // before reconciling; a P0 fallback still keeps the selector hidden.
      this.fsEpoch += 1
      this.fsInstances = undefined
      this.fsInstancesPromise = undefined
      return
    }
    if (previous !== undefined && previous !== 'ready') {
      this.scheduleFilesReconcile()
      void this.refreshExtensions()
      void this.refreshWebapps()
      if (this.ui.terminalInstancesOpen?.() === true) {
        void this.refreshTerminalInstances()
      }
    }
  }

  private workspaceById(workspaceId: string | undefined): WorkspaceInfo | undefined {
    if (workspaceId === undefined) return undefined
    return this.workspaces.find((workspace) => workspace.workspaceId === workspaceId)
  }

  /**
   * Default workspace for legacy/P0 layouts without a persisted workspaceId:
   * the server orders the configured default first, but an unavailable entry
   * is skipped in favor of the first available one. User selection changes
   * only new Views, never silently rebinds an old View to another workspace.
   */
  private defaultWorkspaceId(): string | undefined {
    return this.workspaces.find((workspace) => workspace.state === 'available')?.workspaceId
  }

  private workspaceUnavailableMessage(workspaceId: string | undefined, noInstance = false): string {
    if (workspaceId === undefined) return '没有可用的工作区'
    const workspace = this.workspaceById(workspaceId)
    if (workspace === undefined) return '工作区不可用'
    if (workspace.state === 'missing') return `工作区“${workspace.label}”缺失`
    if (workspace.state === 'inaccessible') return `工作区“${workspace.label}”不可访问`
    return noInstance
      ? `工作区“${workspace.label}”没有可用的文件实例`
      : `工作区“${workspace.label}”当前不可用`
  }

  private syncWorkspaceUi(): void {
    if (!this.workspacesKnown || this.workspaces.length === 0) {
      this.ui.setWorkspaces?.({ workspaces: [] })
      return
    }
    this.ui.setWorkspaces?.({
      workspaces: this.workspaces.map((workspace) => ({
        workspaceId: workspace.workspaceId,
        label: workspace.label,
        state: workspace.state,
        scopes: workspace.scopes,
      })),
      ...(this.selectedWorkspaceId !== undefined
        ? { selectedWorkspaceId: this.selectedWorkspaceId }
        : {}),
    })
  }

  /**
   * Fetches the P1 workspace list for this connection. A P0 server (or a
   * connection race) fails this optional platform operation; keep the legacy
   * unnamed workspace behavior silently. Success, even with an empty list, is
   * remembered as P1 mode so callers do not silently send a workspace-less
   * create to a server with an empty registry.
   */
  private async refreshWorkspaces(epoch: number): Promise<void> {
    try {
      const result = await this.capabilities.workspaces.list()
      if (!this.mounted || epoch !== this.fsEpoch) return
      this.workspacesKnown = true
      this.workspacesAttempted = true
      this.workspaces = result.workspaces
      const previous = this.selectedWorkspaceId
      const selected =
        result.workspaces.find(
          (workspace) => workspace.workspaceId === previous && workspace.state === 'available',
        ) ?? result.workspaces.find((workspace) => workspace.state === 'available')
      this.selectedWorkspaceId = selected?.workspaceId
      this.syncWorkspaceUi()
    } catch (error) {
      if (!this.mounted || epoch !== this.fsEpoch) return
      if (clientErrorCode(error) === 'capability.unsupported') {
        // P0 server compatibility: an explicit unsupported platform operation
        // means the legacy single unnamed workspace (no workspaceId envelope).
        this.workspacesKnown = false
        this.workspacesAttempted = true
        this.workspaces = []
        this.selectedWorkspaceId = undefined
        this.syncWorkspaceUi()
        return
      }
      // A P1 server failure or malformed result must not silently look like a
      // usable workspace: keep P1 mode with no selectable workspace so create
      // paths report the error instead of sending a workspace-less request.
      this.workspacesKnown = true
      this.workspacesAttempted = true
      this.workspaces = []
      this.selectedWorkspaceId = undefined
      this.syncWorkspaceUi()
      this.reportFailure('读取工作区失败', error)
    }
  }

  /** Local workspace selection; never sends anything to the server. */
  selectWorkspace(workspaceId: string): boolean {
    const workspace = this.workspaceById(workspaceId)
    if (workspace === undefined || workspace.state !== 'available') {
      this.ui.showError?.('所选工作区不可用')
      return false
    }
    if (this.selectedWorkspaceId === workspaceId) return true
    this.selectedWorkspaceId = workspaceId
    this.syncWorkspaceUi()
    return true
  }

  /**
   * After a real reconnect (non-ready → ready), refresh workspaces and files
   * Views. File Views may point at an instance that no longer exists; P1
   * Views are re-resolved by workspaceId, P0 Views by the first fs instance.
   * Only files Views whose instanceId changes are remounted; same-id Views
   * keep their streams/renderer and terminal Views are never touched.
   * Runs single-flight; a newer reconnect while resolving marks a rerun.
   */
  private scheduleFilesReconcile(): void {
    this.filesReconcilePending = true
    if (this.filesReconcile) return
    const task = (async () => {
      while (this.filesReconcilePending) {
        this.filesReconcilePending = false
        if (!this.mounted || this.connection.status !== 'ready') break
        const epoch = this.fsEpoch
        if (!this.workspacesAttempted || this.workspacesKnown) {
          // First ready after an offline mount, or a known P1 server: workspace
          // state must be fresh before files Views are reconciled.
          await this.refreshWorkspaces(epoch)
          if (!this.mounted || epoch !== this.fsEpoch || this.connection.status !== 'ready') {
            break
          }
          await this.reconcileFilesViews(epoch)
        } else {
          // P0 fallback: keep the historical reconcile timing and refresh the
          // optional platform op in parallel. If the server turns out to be P1
          // (e.g. a transient earlier failure), rerun in P1 mode.
          const refresh = this.refreshWorkspaces(epoch)
          await this.reconcileFilesViews(epoch)
          await refresh
          if (this.workspacesKnown && this.mounted && this.connection.status === 'ready') {
            this.filesReconcilePending = true
          }
        }
      }
    })().catch((error) => {
      this.onError?.(error)
    })
    this.filesReconcile = task
    void task.finally(() => {
      if (this.filesReconcile === task) this.filesReconcile = undefined
      // A reconnect that arrived in the same turn as completion must rerun.
      if (this.filesReconcilePending && this.mounted) this.scheduleFilesReconcile()
    })
  }

  private async reconcileFilesViews(epoch: number): Promise<void> {
    if (!this.mounted || epoch !== this.fsEpoch || this.connection.status !== 'ready') {
      return
    }
    const mountedFilesViews = Object.values(this.layout.views).filter(
      (view) => view.renderer === 'files' && this.viewHost.has(view.viewId),
    )
    const allFilesViews = Object.values(this.layout.views).filter(
      (view) => view.renderer === 'files',
    )
    if (allFilesViews.length === 0) return
    if (!this.workspacesKnown && mountedFilesViews.length === 0) return

    if (!this.workspacesKnown) {
      let instanceId: string
      try {
        instanceId = await this.resolveFsInstance()
      } catch (error) {
        if (this.mounted && epoch === this.fsEpoch) {
          this.reportFailure('重连后解析文件实例失败', error)
        }
        return
      }
      if (!this.mounted || epoch !== this.fsEpoch || this.connection.status !== 'ready') {
        return
      }
      const affected = Object.values(this.layout.views)
        .filter(
          (view) =>
            view.renderer === 'files' &&
            view.binding.instanceId !== instanceId &&
            this.viewHost.has(view.viewId),
        )
        .map((view) => view.viewId)
      for (const viewId of affected) {
        if (!this.mounted || epoch !== this.fsEpoch || this.connection.status !== 'ready') {
          break
        }
        const current = this.layout.getView(viewId)
        if (
          !current ||
          current.renderer !== 'files' ||
          current.binding.instanceId === instanceId ||
          !this.viewHost.has(viewId)
        ) {
          continue
        }
        await this.remountFilesView(viewId, instanceId)
      }
      return
    }

    let instances: readonly FsInstance[]
    try {
      instances = await this.resolveFsInstances()
    } catch (error) {
      if (this.mounted && epoch === this.fsEpoch) {
        this.reportFailure('重连后解析文件实例失败', error)
      }
      return
    }
    if (!this.mounted || epoch !== this.fsEpoch || this.connection.status !== 'ready') {
      return
    }
    const byWorkspace = new Map<string, string>()
    for (const instance of instances) {
      if (instance.workspaceId !== undefined) {
        byWorkspace.set(instance.workspaceId, instance.instanceId)
      }
    }
    // Include restored files Views that were left as placeholder errors (no
    // Renderer mounted) so a reconnect can attach them once their workspace
    // becomes available again.
    for (const fileView of allFilesViews) {
      if (!this.mounted || epoch !== this.fsEpoch || this.connection.status !== 'ready') break
      const current = this.layout.getView(fileView.viewId)
      if (!current || current.renderer !== 'files') continue
      const wasMounted = this.viewHost.has(fileView.viewId)
      const workspaceId = current.binding.workspaceId ?? this.defaultWorkspaceId()
      const workspace = this.workspaceById(workspaceId)
      const instanceId = workspaceId !== undefined ? byWorkspace.get(workspaceId) : undefined
      if (
        workspaceId === undefined ||
        workspace === undefined ||
        workspace.state !== 'available' ||
        instanceId === undefined
      ) {
        this.setViewState(fileView.viewId, {
          status: 'error',
          error: new Error(
            this.workspaceUnavailableMessage(
              workspaceId,
              workspace?.state === 'available' && workspaceId !== undefined,
            ),
          ),
        })
        continue
      }
      if (current.binding.workspaceId !== workspaceId) {
        this.layout.setViewWorkspaceId(fileView.viewId, workspaceId)
      }
      if (current.binding.instanceId === instanceId) {
        if (wasMounted) {
          if (this.viewStates.get(fileView.viewId)?.status === 'error') {
            this.setViewState(fileView.viewId, { status: 'ready' })
          }
          continue
        }
        // Same saved instance id but no Renderer (for example an unavailable
        // workspace during the previous mount): mount the existing View now.
      } else {
        if (wasMounted) {
          try {
            await this.viewHost.unmount(fileView.viewId)
          } catch (error) {
            this.onError?.(error)
          }
          if (!this.mounted || !this.layout.getView(fileView.viewId)) continue
        }
        if (this.layout.getView(fileView.viewId)?.binding.workspaceId !== workspaceId) {
          this.layout.setViewWorkspaceId(fileView.viewId, workspaceId)
        }
        this.layout.setViewInstanceId(fileView.viewId, instanceId)
      }
      try {
        const container = this.ui.viewContainer(fileView.viewId)
        await this.mountView(fileView.viewId, container)
      } catch (error) {
        this.reportFailure('重新挂载文件视图失败', error)
      }
    }
  }

  private async remountFilesView(viewId: string, instanceId: string): Promise<void> {
    try {
      await this.viewHost.unmount(viewId)
    } catch (error) {
      this.onError?.(error)
    }
    if (!this.mounted || !this.layout.getView(viewId)) return
    this.layout.setViewInstanceId(viewId, instanceId)
    try {
      const container = this.ui.viewContainer(viewId)
      await this.mountView(viewId, container)
    } catch (error) {
      this.reportFailure('重新挂载文件视图失败', error)
    }
  }

  private async prepareFileViews(views: readonly ViewDefinition[]): Promise<void> {
    this.filePreparationErrors.clear()
    const fileViews = views.filter((view) => view.renderer === 'files')
    if (fileViews.length === 0) return
    if (!this.workspacesKnown) {
      let instanceId: string
      try {
        instanceId = await this.resolveFsInstance()
      } catch {
        // P0 compatibility: keep the saved View and mount it anyway; the
        // Renderer reports the capability error. Never create an instance.
        return
      }
      for (const view of fileViews) {
        if (view.binding.instanceId !== instanceId) {
          this.layout.setViewInstanceId(view.viewId, instanceId)
        }
      }
      return
    }

    let instances: readonly FsInstance[]
    try {
      instances = await this.resolveFsInstances()
    } catch (error) {
      for (const view of fileViews) {
        this.filePreparationErrors.set(view.viewId, error)
      }
      return
    }
    const byWorkspace = new Map<string, string>()
    for (const instance of instances) {
      if (instance.workspaceId !== undefined) {
        byWorkspace.set(instance.workspaceId, instance.instanceId)
      }
    }
    for (const view of fileViews) {
      const workspaceId = view.binding.workspaceId ?? this.defaultWorkspaceId()
      const workspace = this.workspaceById(workspaceId)
      const instanceId = workspaceId !== undefined ? byWorkspace.get(workspaceId) : undefined
      if (
        workspaceId === undefined ||
        workspace === undefined ||
        workspace.state !== 'available' ||
        instanceId === undefined
      ) {
        this.filePreparationErrors.set(
          view.viewId,
          new Error(
            this.workspaceUnavailableMessage(
              workspaceId,
              workspace?.state === 'available',
            ),
          ),
        )
        continue
      }
      if (view.binding.workspaceId !== workspaceId) {
        this.layout.setViewWorkspaceId(view.viewId, workspaceId)
      }
      if (view.binding.instanceId !== instanceId) {
        this.layout.setViewInstanceId(view.viewId, instanceId)
      }
    }
  }

  private async resolveFsInstances(): Promise<readonly FsInstance[]> {
    if (this.fsInstances !== undefined) return this.fsInstances
    if (this.fsInstancesPromise !== undefined) return this.fsInstancesPromise
    const epoch = this.fsEpoch
    const promise = (async (): Promise<readonly FsInstance[]> => {
      const result = await this.capabilities.fs.instances()
      if (epoch === this.fsEpoch) {
        this.fsInstances = result.instances
      }
      return result.instances
    })()
    this.fsInstancesPromise = promise
    try {
      return await promise
    } finally {
      if (this.fsInstancesPromise === promise) {
        this.fsInstancesPromise = undefined
      }
    }
  }

  private async resolveFsInstance(): Promise<string> {
    const instances = await this.resolveFsInstances()
    const instance = instances[0]
    if (instance === undefined) {
      throw new Error('没有可用的文件实例')
    }
    return instance.instanceId
  }

  private async resolveFsInstanceForWorkspace(workspaceId: string): Promise<string> {
    const instances = await this.resolveFsInstances()
    const instance = instances.find((candidate) => candidate.workspaceId === workspaceId)
    if (instance === undefined) {
      const workspace = this.workspaceById(workspaceId)
      throw new Error(
        workspace !== undefined
          ? this.workspaceUnavailableMessage(workspaceId, workspace.state === 'available')
          : '工作区不可用',
      )
    }
    return instance.instanceId
  }

  private async createTerminalForPlacement(
    placement: ViewPlacement,
    failureLabel: string,
    options: OpenTerminalOptions = {},
  ): Promise<ViewDefinition | undefined> {
    this.ui.showError?.(undefined)
    const workspaceId = this.workspacesKnown ? this.selectedWorkspaceId : undefined
    if (this.workspacesKnown && workspaceId === undefined) {
      this.reportFailure(failureLabel, new Error('没有可用的工作区'))
      return undefined
    }
    let instanceId: string
    try {
      const result = await this.capabilities.pty.create({
        ...(workspaceId !== undefined ? { workspaceId } : {}),
        cols: options.cols ?? DEFAULT_TERMINAL_COLS,
        rows: options.rows ?? DEFAULT_TERMINAL_ROWS,
      })
      instanceId = result.instanceId
    } catch (error) {
      const code = clientErrorCode(error)
      const outcomeUnknown =
        code === 'client.timeout' || code === 'client.connection_lost'
      this.reportFailure(failureLabel, error, outcomeUnknown)
      return undefined
    }

    const view = this.createViewDefinition('terminal', instanceId)
    const opened = await this.openCreatedView(view, placement, failureLabel)
    if (opened && this.ui.terminalInstancesOpen?.() === true) {
      void this.refreshTerminalInstances()
    }
    return opened
  }

  private async createFilesForPlacement(
    placement: ViewPlacement,
    target: string,
    failureLabel: string,
  ): Promise<ViewDefinition | undefined> {
    this.ui.showError?.(undefined)
    const workspaceId = this.workspacesKnown ? this.selectedWorkspaceId : undefined
    if (this.workspacesKnown && workspaceId === undefined) {
      this.reportFailure(failureLabel, new Error('没有可用的工作区'))
      return undefined
    }
    let instanceId: string
    try {
      instanceId =
        workspaceId !== undefined
          ? await this.resolveFsInstanceForWorkspace(workspaceId)
          : await this.resolveFsInstance()
    } catch (error) {
      this.reportFailure(failureLabel, error)
      return undefined
    }

    const view = this.createViewDefinition('files', instanceId, {
      target,
      title: '文件',
      ...(workspaceId !== undefined ? { workspaceId } : {}),
    })
    return this.openCreatedView(view, placement, failureLabel)
  }

  private async openCreatedView(
    view: ViewDefinition,
    placement: ViewPlacement,
    failureLabel: string,
  ): Promise<ViewDefinition | undefined> {
    try {
      this.addViewToLayout(view, placement)
    } catch (error) {
      this.reportFailure(failureLabel, error)
      return undefined
    }
    try {
      const container = this.ui.viewContainer(view.viewId)
      await this.mountView(view.viewId, container)
    } catch (error) {
      this.reportFailure(failureLabel, error)
    }
    return this.layout.getView(view.viewId) ? view : undefined
  }

  private addViewToLayout(view: ViewDefinition, placement: ViewPlacement): void {
    if (this.layout.getView(view.viewId)) {
      throw new Error(`view already open: ${view.viewId}`)
    }
    if (placement.kind === 'split') {
      this.layout.splitView(placement.targetViewId, placement.direction, view)
    } else {
      this.layout.openTab(
        view,
        placement.tabTitle !== undefined ? { title: placement.tabTitle } : {},
      )
    }
    this.focus.focus(view.viewId)
    this.refreshUi()
  }

  private async mountView(
    viewId: string,
    container: HTMLElement,
    options: { restoring?: boolean } = {},
  ): Promise<void> {
    const stored = this.layout.getView(viewId)
    if (!stored) {
      throw new Error(`view was not added to layout: ${viewId}`)
    }
    this.setViewState(viewId, { status: 'loading' })
    try {
      await this.viewHost.mount(stored, container)
      this.setViewState(viewId, { status: 'ready' })
    } catch (error) {
      const endedOnRestore =
        options.restoring === true &&
        stored.renderer === 'terminal' &&
        isTerminalEndedError(error)
      this.setViewState(
        viewId,
        endedOnRestore ? { status: 'ended', error } : { status: 'error', error },
      )
      // A restored terminal whose instance is gone is an ended View, not a
      // generic failure: show that state and keep it closable. The Renderer is
      // never asked to create/stop anything implicitly.
      if (endedOnRestore) return
      throw error
    } finally {
      this.refreshUi()
    }
  }

  private setViewState(viewId: string, state: ViewRuntimeState): void {
    this.viewStates.set(viewId, state)
    this.ui.setViewState?.(
      viewId,
      state.status,
      state.error !== undefined ? clientErrorMessage(state.error) : undefined,
    )
  }

  private handleSetViewTarget(viewId: string, target: string): void {
    if (typeof target !== 'string') return
    const view = this.layout.getView(viewId)
    if (!view) return
    if (view.binding.target === target) return
    this.layout.setViewTarget(viewId, target)
    if (view.renderer === 'files') {
      this.layout.setViewTitle(viewId, target === '' ? '/' : target)
    }
    this.refreshUi()
  }

  private syncActiveView(): void {
    this.ui.setActiveView?.(this.activeViewId())
  }

  private refreshUi(): void {
    this.syncActiveView()
    this.ui.update(this.layout)
  }

  /** Focused View of the active tab, falling back to that tab's first View. */
  private activeViewId(): string | undefined {
    const activeTab =
      this.layout.activeTabId !== undefined
        ? this.layout.getTab(this.layout.activeTabId)
        : undefined
    if (!activeTab) return undefined
    const viewIds = collectViewIds(activeTab.root)
    if (viewIds.length === 0) return undefined
    const focused = this.focus.current
    if (
      focused !== undefined &&
      viewIds.includes(focused) &&
      this.layout.getView(focused) !== undefined
    ) {
      return focused
    }
    return viewIds.find((viewId) => this.layout.getView(viewId) !== undefined)
  }

  private activeTerminalViewId(): string | undefined {
    const active = this.activeViewId()
    if (active !== undefined && this.layout.getView(active)?.renderer === 'terminal') {
      return active
    }
    const activeTab =
      this.layout.activeTabId !== undefined
        ? this.layout.getTab(this.layout.activeTabId)
        : undefined
    if (!activeTab) return undefined
    return collectViewIds(activeTab.root).find(
      (viewId) => this.layout.getView(viewId)?.renderer === 'terminal',
    )
  }
}
