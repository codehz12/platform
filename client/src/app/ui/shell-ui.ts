import type { LayoutNode } from '../../persistence'
import type { LocalLayoutStore } from '../layout-store'
import type { RendererConnection } from '../../renderers'
import { StatusBar } from './status-bar'
import { TabStrip, summarizeTabs } from './tabs'
import { collectViewIds, type SplitDirection } from './split'
import type { ManagementAccess } from '../../management/access'
import { managementReasonLabel } from '../../management/access'

/** Status values ShellUi may show as a small per-View banner. */
export type ShellViewStatus = 'loading' | 'ready' | 'error' | 'ended'

/** One running server-side terminal instance shown in the local instance panel. */
export interface TerminalInstanceEntry {
  readonly instanceId: string
  readonly title: string
  readonly detail: string
  readonly openViews: number
  /** Native pty instances are stoppable; host mux sessions are attach-only. */
  readonly capability?: 'pty.v1' | 'hostterm.v1'
}

/** State passed from Shell to the instance panel; never contains host paths or tokens. */
export interface TerminalInstancesState {
  readonly loading?: boolean
  readonly error?: string
  readonly instances: readonly TerminalInstanceEntry[]
  /** False when the server does not advertise hostterm.v1 (host mux discovery). */
  readonly hosttermEnabled?: boolean
}

/** One client-visible workspace option (never contains host paths). */
export interface WorkspaceOption {
  readonly workspaceId: string
  readonly label: string
  readonly state: 'available' | 'missing' | 'inaccessible'
  readonly scopes?: readonly string[]
}

/** Workspace selector state; empty workspaces hides the selector (P0 fallback). */
export interface WorkspacesState {
  readonly workspaces: readonly WorkspaceOption[]
  readonly selectedWorkspaceId?: string
}

/** One client-visible Extension option (plugin-provided UI; never a host path). */
export interface ExtensionOption {
  readonly extensionId: string
  readonly pluginId: string
  readonly name: string
  readonly version: string
  readonly mode: 'declarative' | 'web'
  readonly clientApi?: string
}

/** Extension list state; empty hides the "扩展" toolbar button/panel. */
export interface ExtensionsState {
  readonly extensions: readonly ExtensionOption[]
}

/** One platform remote Web application (Wave 3 DSH first slice). */
export interface WebappOption {
  readonly appId: string
  readonly name: string
  readonly pluginId: string
  readonly state: 'ready' | 'unavailable'
  readonly workspaceId?: string
}

/** Webapp chooser state; empty list still keeps the capability-gated entry. */
export interface WebappsState {
  readonly apps: readonly WebappOption[]
  readonly error?: string
}

/** Click handlers injected by the Shell; every operation is client-local. */
export interface ShellUiHandlers {
  newTerminal(): void
  openFiles(): void
  stopActiveTerminal(): void
  splitActiveView?(direction: SplitDirection): void
  activateTab(tabId: string): void
  closeTab(tabId: string): void
  closeView(viewId: string): void
  focusView(viewId: string): void
  /** Ask Shell to call pty.list and feed the instance panel. */
  listTerminalInstances?(): void
  /** Open a new local View bound to an existing terminal instance (no create). */
  openTerminalInstance?(instanceId: string, capability?: 'pty.v1' | 'hostterm.v1'): void
  /** Ask Shell to stop one terminal instance after confirmation. */
  stopTerminalInstance?(instanceId: string): void
  /** User selected a workspace in the local selector; nothing is sent to the server. */
  selectWorkspace?(workspaceId: string): void
  /** Open/refresh the local extension chooser (platform.v1/extensions.list). */
  listExtensions?(): void
  /** Open a local View bound to an installed/enabled Extension id (no server create). */
  openExtension?(extensionId: string): void
  /** Open the remote admin page when the server advertises platform.admin.v1. */
  openAdmin?(): void
  /** Open the dedicated plugin center (same admin capability gate as admin). */
  openPluginCenter?(): void
  /** Open/refresh the Webapp chooser (webapp.v1/list). */
  listWebapps?(): void
  /** Open a local Webapp View bound to a stable appId (no server instance create). */
  openWebapp?(appId: string): void
  /** Open/activate the read-only DSH task view (dshremote.v1). */
  openDshRemote?(): void
  /** Open/activate the semantic browser view (browser.v1). */
  openBrowser?(): void
}

/**
 * Shell UI port. The real ShellUi is a DOM implementation; tests may inject a
 * fake to prove Shell → ViewHost → Renderer mounting without a browser. Extra
 * methods are optional so older fakes keep working.
 */
export interface ShellUiPort {
  mount(root: HTMLElement, layout: LocalLayoutStore): void
  update(layout: LocalLayoutStore): void
  /** Creates/fetches the container handed to a Renderer for one View. */
  viewContainer(viewId: string): HTMLElement
  /** Removes the local DOM container when its View is closed. */
  removeViewContainer(viewId: string): void
  unmount(): void
  setHandlers?(handlers: ShellUiHandlers): void
  showNotice?(message: string | undefined): void
  showError?(message: string | undefined): void
  setViewState?(viewId: string, status: ShellViewStatus, message?: string): void
  /** Tells the chrome which View is active (split toolbar target/highlight). */
  setActiveView?(viewId: string | undefined): void
  /** Render/replace the terminal instance panel, opening it when shown. */
  showTerminalInstances?(state: TerminalInstancesState): void
  /** True while the terminal instance panel is visible (used for refreshes). */
  terminalInstancesOpen?(): boolean
  /** Render the optional P1 workspace selector; empty list hides it. */
  setWorkspaces?(state: WorkspacesState): void
  /** Update the cached extension list and the toolbar button visibility. */
  setExtensions?(state: ExtensionsState): void
  /** Update the extension list and open the chooser panel. */
  showExtensions?(state: ExtensionsState): void
  /** Apply the unified 管理 access descriptor (single toolbar/home entry). */
  setManagementAccess?(access: ManagementAccess): void
  /** Backward-compatible visibility-only hook; new Shell uses setManagementAccess. */
  setAdminAvailable?(available: boolean): void
  /** Legacy no-op; plugin management is now a ManagementCenter tab. */
  setPluginManagementAvailable?(available: boolean): void
  /** Show/hide the "应用" entry when webapp.v1 is advertised. */
  setWebappAvailable?(available: boolean): void
  /** Update the cached Webapp list and chooser visibility. */
  setWebapps?(state: WebappsState): void
  /** Update the Webapp list and open the chooser panel. */
  showWebapps?(state: WebappsState): void
  /** Show/hide the "任务" entry when dshremote.v1 is advertised. */
  setDshRemoteAvailable?(available: boolean): void
  /** Show/hide the "浏览器" entry when browser.v1 is advertised. */
  setBrowserAvailable?(available: boolean): void
}

interface ViewContainerRecord {
  readonly wrapper: HTMLElement
  readonly mount: HTMLElement
  readonly banner: HTMLElement
}

interface ViewBannerState {
  readonly status: ShellViewStatus
  readonly message?: string
}

function layoutNodeSignature(node: LayoutNode): string {
  if (node.type === 'view') return `view:${node.viewId}`
  return `${node.direction}:[${node.children.map(layoutNodeSignature).join(',')}]`
}

/**
 * Real Shell chrome: toolbar (new terminal / open files / stop terminal / split
 * right / split down), tab strip, connection status and the view area. All DOM
 * is built with createElement/textContent; server-returned titles/paths/errors
 * are never inserted as HTML.
 *
 * The view area renders the active tab's layout tree as nested flex containers
 * (`row` → horizontal, `column` → vertical) with one empty slot per View. View
 * wrappers live in one stable absolute-positioned layer and are *never*
 * reparented while mounted: tab/layout changes only toggle hidden and update
 * their slot geometry. This keeps iframes/WebSockets/xterm state alive across
 * tab switches and split changes.
 */
export class ShellUi implements ShellUiPort {
  readonly tabStrip: TabStrip
  readonly statusBar: StatusBar
  private root?: HTMLElement
  private viewArea?: HTMLElement
  private layoutTree?: HTMLElement
  private viewLayer?: HTMLElement
  private resizeObserver?: ResizeObserver
  private resizeHandler?: () => void
  private notice?: HTMLElement
  private error?: HTMLElement
  private terminalPanel?: HTMLElement
  private terminalPanelList?: HTMLElement
  private terminalPanelError?: HTMLElement
  private terminalPanelOpen = false
  private extensionPanel?: HTMLElement
  private extensionPanelList?: HTMLElement
  private extensionPanelError?: HTMLElement
  private extensionPanelOpen = false
  private extensions: readonly ExtensionOption[] = []
  private extensionsButton?: HTMLButtonElement
  private adminButton?: HTMLButtonElement
  private adminAvailable = false
  private managementReason?: HTMLElement
  private webappButton?: HTMLButtonElement
  private webappPanel?: HTMLElement
  private webappPanelList?: HTMLElement
  private webappPanelError?: HTMLElement
  private webappPanelOpen = false
  private webapps: readonly WebappOption[] = []
  private webappAvailable = false
  private homeWebappsButton?: HTMLButtonElement
  private dshRemoteButton?: HTMLButtonElement
  private dshRemoteAvailable = false
  private homeDshRemoteButton?: HTMLButtonElement
  private browserButton?: HTMLButtonElement
  private browserAvailable = false
  private homeBrowserButton?: HTMLButtonElement
  private home?: HTMLElement
  private homeExtensionsButton?: HTMLButtonElement
  private homeAdminButton?: HTMLButtonElement
  private workspaceBar?: HTMLElement
  private workspaceSelect?: HTMLSelectElement
  private stopButton?: HTMLButtonElement
  private splitRightButton?: HTMLButtonElement
  private splitDownButton?: HTMLButtonElement
  private layout?: LocalLayoutStore
  private handlers: Partial<ShellUiHandlers>
  private activeViewId?: string
  private treeSignature = ''
  private readonly viewContainers = new Map<string, ViewContainerRecord>()
  private readonly viewStates = new Map<string, ViewBannerState>()

  constructor(connection: RendererConnection, handlers: Partial<ShellUiHandlers> = {}) {
    this.tabStrip = new TabStrip()
    this.statusBar = new StatusBar(connection)
    this.handlers = {}
    this.setHandlers(handlers)
  }

  setHandlers(handlers: Partial<ShellUiHandlers>): void {
    this.handlers = { ...this.handlers, ...handlers }
    this.tabStrip.setHandlers({
      activateTab: (tabId) => {
        this.handlers.activateTab?.(tabId)
      },
      closeTab: (tabId) => {
        this.handlers.closeTab?.(tabId)
      },
    })
  }

  mount(root: HTMLElement, layout: LocalLayoutStore): void {
    const document = root.ownerDocument
    const shell = document.createElement('div')
    shell.className = 'shell'

    const header = document.createElement('header')
    header.className = 'shell-header'

    const toolbar = document.createElement('div')
    toolbar.className = 'shell-toolbar'
    toolbar.setAttribute('role', 'toolbar')
    toolbar.setAttribute('aria-label', '工具栏')

    const newTerminal = this.createToolbarButton(
      document,
      '新建终端',
      'new-terminal',
      () => {
        this.handlers.newTerminal?.()
      },
      {
        group: 'primary',
        emphasis: true,
        hint: '新建终端（新建终端实例和本地视图）',
      },
    )
    const terminalInstances = this.createToolbarButton(
      document,
      '已有终端',
      'terminal-instances',
      () => {
        this.handlers.listTerminalInstances?.()
      },
      {
        group: 'primary',
        hint: '发现已有终端和主机会话，并为它们打开视图',
      },
    )
    const openFiles = this.createToolbarButton(
      document,
      '打开文件',
      'open-files',
      () => {
        this.handlers.openFiles?.()
      },
      {
        group: 'primary',
        hint: '打开文件管理器视图',
      },
    )
    const separator = document.createElement('span')
    separator.className = 'shell-toolbar-separator'
    separator.setAttribute('role', 'separator')
    separator.setAttribute('aria-hidden', 'true')
    const stopTerminal = this.createToolbarButton(
      document,
      '结束终端',
      'stop-terminal',
      () => {
        this.handlers.stopActiveTerminal?.()
      },
      {
        group: 'secondary',
        separatorBefore: true,
        hint: '结束当前终端实例（需确认，会影响所有视图）',
      },
    )
    const splitRight = this.createToolbarButton(
      document,
      '向右分屏',
      'split-right',
      () => {
        this.handlers.splitActiveView?.('row')
      },
      {
        group: 'secondary',
        hint: '在当前视图右侧新建终端视图',
      },
    )
    const splitDown = this.createToolbarButton(
      document,
      '向下分屏',
      'split-down',
      () => {
        this.handlers.splitActiveView?.('column')
      },
      {
        group: 'secondary',
        hint: '在当前视图下方新建终端视图',
      },
    )
    const extensionsButton = this.createToolbarButton(
      document,
      '扩展',
      'extensions',
      () => {
        this.handlers.listExtensions?.()
      },
      {
        group: 'secondary',
        hint: '打开扩展列表',
      },
    )
    extensionsButton.hidden = true
    const webappButton = this.createToolbarButton(
      document,
      '应用',
      'webapps',
      () => {
        this.handlers.listWebapps?.()
      },
      {
        group: 'secondary',
        hint: '打开平台远程 Web 应用',
      },
    )
    webappButton.hidden = true
    const dshRemoteButton = this.createToolbarButton(
      document,
      '任务',
      'dshremote',
      () => {
        this.handlers.openDshRemote?.()
      },
      {
        group: 'secondary',
        hint: '打开只读 DSH 任务视图（轻量语义，不加载 DSH Web）',
      },
    )
    dshRemoteButton.hidden = true
    const browserButton = this.createToolbarButton(
      document,
      '浏览器',
      'browser',
      () => {
        this.handlers.openBrowser?.()
      },
      {
        group: 'secondary',
        hint: '打开语义浏览器视图（服务端 Chromium，截图与元素操作）',
      },
    )
    browserButton.hidden = true
    const adminButton = this.createToolbarButton(
      document,
      '管理',
      'admin',
      () => {
        this.handlers.openAdmin?.()
      },
      {
        group: 'secondary',
        hint: '打开远程管理页',
      },
    )
    adminButton.hidden = true
    toolbar.append(
      newTerminal,
      terminalInstances,
      openFiles,
      separator,
      stopTerminal,
      splitRight,
      splitDown,
      extensionsButton,
      webappButton,
      dshRemoteButton,
      browserButton,
      adminButton,
    )

    const workspaceBar = document.createElement('div')
    workspaceBar.className = 'shell-workspace-selector'
    workspaceBar.hidden = true
    const workspaceLabel = document.createElement('label')
    workspaceLabel.className = 'shell-workspace-label'
    const workspaceLabelText = document.createElement('span')
    workspaceLabelText.textContent = '工作区'
    const workspaceSelect = document.createElement('select')
    workspaceSelect.setAttribute('data-role', 'workspace-select')
    workspaceSelect.setAttribute('aria-label', '选择工作区')
    workspaceSelect.title = '选择工作区'
    workspaceSelect.addEventListener('change', () => {
      const workspaceId = workspaceSelect.value
      if (workspaceId !== '') {
        this.handlers.selectWorkspace?.(workspaceId)
      }
    })
    workspaceLabel.append(workspaceLabelText, workspaceSelect)
    workspaceBar.append(workspaceLabel)

    const tabs = document.createElement('div')
    tabs.className = 'shell-tabs'

    const status = document.createElement('div')
    status.className = 'shell-status'

    header.append(toolbar, workspaceBar, tabs, status)

    const managementReason = document.createElement('p')
    managementReason.className = 'shell-management-reason'
    managementReason.dataset.role = 'management-reason'
    managementReason.hidden = true

    const notice = document.createElement('div')
    notice.className = 'shell-notice'
    notice.setAttribute('role', 'status')
    notice.hidden = true

    const error = document.createElement('div')
    error.className = 'shell-error'
    error.setAttribute('role', 'alert')
    error.hidden = true

    const terminalPanel = document.createElement('aside')
    terminalPanel.className = 'shell-terminal-panel'
    terminalPanel.setAttribute('role', 'dialog')
    terminalPanel.setAttribute('aria-label', '已有终端')
    terminalPanel.hidden = true

    const panelHeader = document.createElement('div')
    panelHeader.className = 'shell-terminal-panel-header'
    const panelTitle = document.createElement('strong')
    panelTitle.textContent = '服务器上的终端'
    const panelRefresh = this.createPanelButton(
      document,
      '刷新',
      'refresh-terminal-instances',
      () => {
        this.handlers.listTerminalInstances?.()
      },
    )
    const panelClose = this.createPanelButton(
      document,
      '关闭',
      'close-terminal-instances',
      () => {
        this.closeTerminalInstances()
      },
    )
    panelHeader.append(panelTitle, panelRefresh, panelClose)

    const panelError = document.createElement('div')
    panelError.className = 'shell-terminal-panel-error'
    panelError.setAttribute('role', 'alert')
    panelError.hidden = true

    const panelList = document.createElement('div')
    panelList.className = 'shell-terminal-list'

    terminalPanel.append(panelHeader, panelError, panelList)

    const extensionPanel = document.createElement('aside')
    extensionPanel.className = 'shell-terminal-panel shell-extension-panel'
    extensionPanel.setAttribute('role', 'dialog')
    extensionPanel.setAttribute('aria-label', '扩展')
    extensionPanel.hidden = true

    const extensionHeader = document.createElement('div')
    extensionHeader.className = 'shell-terminal-panel-header'
    const extensionTitle = document.createElement('strong')
    extensionTitle.textContent = '扩展'
    const extensionRefresh = this.createPanelButton(
      document,
      '刷新',
      'refresh-extensions',
      () => {
        this.handlers.listExtensions?.()
      },
    )
    const extensionClose = this.createPanelButton(
      document,
      '关闭',
      'close-extensions',
      () => {
        this.closeExtensionPanel()
      },
    )
    extensionHeader.append(extensionTitle, extensionRefresh, extensionClose)

    const extensionPanelError = document.createElement('div')
    extensionPanelError.className = 'shell-terminal-panel-error'
    extensionPanelError.setAttribute('role', 'alert')
    extensionPanelError.hidden = true

    const extensionPanelList = document.createElement('div')
    extensionPanelList.className = 'shell-terminal-list'

    extensionPanel.append(extensionHeader, extensionPanelError, extensionPanelList)

    const webappPanel = document.createElement('aside')
    webappPanel.className = 'shell-terminal-panel shell-webapp-panel'
    webappPanel.setAttribute('role', 'dialog')
    webappPanel.setAttribute('aria-label', '应用')
    webappPanel.hidden = true

    const webappHeader = document.createElement('div')
    webappHeader.className = 'shell-terminal-panel-header'
    const webappTitle = document.createElement('strong')
    webappTitle.textContent = '应用'
    const webappRefresh = this.createPanelButton(
      document,
      '刷新',
      'refresh-webapps',
      () => {
        this.handlers.listWebapps?.()
      },
    )
    const webappClose = this.createPanelButton(
      document,
      '关闭',
      'close-webapps',
      () => {
        this.closeWebappPanel()
      },
    )
    webappHeader.append(webappTitle, webappRefresh, webappClose)

    const webappPanelError = document.createElement('div')
    webappPanelError.className = 'shell-terminal-panel-error'
    webappPanelError.setAttribute('role', 'alert')
    webappPanelError.hidden = true

    const webappPanelList = document.createElement('div')
    webappPanelList.className = 'shell-terminal-list'

    webappPanel.append(webappHeader, webappPanelError, webappPanelList)

    const viewArea = document.createElement('main')
    viewArea.className = 'shell-views'

    const layoutTree = document.createElement('div')
    layoutTree.className = 'shell-layout'
    layoutTree.setAttribute('data-role', 'layout')

    const viewLayer = document.createElement('div')
    viewLayer.className = 'shell-view-layer' 

    const home = document.createElement('section')
    home.className = 'shell-home'
    home.setAttribute('data-role', 'shell-home')
    home.setAttribute('aria-label', '开始工作')
    home.hidden = true

    const homeCard = document.createElement('div')
    homeCard.className = 'shell-home-card'
    const homeTitle = document.createElement('h2')
    homeTitle.className = 'shell-home-title'
    homeTitle.textContent = '开始工作'
    const homeHint = document.createElement('p')
    homeHint.className = 'shell-home-hint'
    homeHint.textContent = '还没有打开的视图。新建终端、续接已有终端，或打开文件开始工作。'
    const homeActions = document.createElement('div')
    homeActions.className = 'shell-home-actions'
    const emptyNewTerminal = this.createHomeButton(
      document,
      '新建终端',
      'empty-new-terminal',
      () => {
        this.handlers.newTerminal?.()
      },
      'shell-home-button primary',
      '新建终端（新建终端实例和本地视图）',
    )
    const emptyFindTerminal = this.createHomeButton(
      document,
      '已有终端',
      'empty-find-terminal',
      () => {
        this.handlers.listTerminalInstances?.()
      },
      'shell-home-button shell-home-button-featured',
      '发现已有终端和主机会话，并为它们打开视图',
    )
    const emptyOpenFiles = this.createHomeButton(
      document,
      '打开文件',
      'empty-open-files',
      () => {
        this.handlers.openFiles?.()
      },
      'shell-home-button shell-home-button-secondary',
      '打开文件管理器视图',
    )
    const emptyExtensions = this.createHomeButton(
      document,
      '扩展',
      'empty-extensions',
      () => {
        this.handlers.listExtensions?.()
      },
      'shell-home-button shell-home-button-secondary',
      '打开扩展列表',
    )
    emptyExtensions.hidden = true
    const emptyAdmin = this.createHomeButton(
      document,
      '管理',
      'empty-admin',
      () => {
        this.handlers.openAdmin?.()
      },
      'shell-home-button shell-home-button-secondary',
      '打开远程管理页',
    )
    emptyAdmin.hidden = true
    const emptyWebapps = this.createHomeButton(
      document,
      '应用',
      'empty-webapps',
      () => {
        this.handlers.listWebapps?.()
      },
      'shell-home-button shell-home-button-secondary',
      '打开平台远程 Web 应用',
    )
    emptyWebapps.hidden = true
    const emptyDshRemote = this.createHomeButton(
      document,
      '任务',
      'empty-dshremote',
      () => {
        this.handlers.openDshRemote?.()
      },
      'shell-home-button shell-home-button-secondary',
      '打开只读 DSH 任务视图（轻量语义，不加载 DSH Web）',
    )
    emptyDshRemote.hidden = true
    const emptyBrowser = this.createHomeButton(
      document,
      '浏览器',
      'empty-browser',
      () => {
        this.handlers.openBrowser?.()
      },
      'shell-home-button shell-home-button-secondary',
      '打开语义浏览器视图（服务端 Chromium，截图与元素操作）',
    )
    emptyBrowser.hidden = true
    homeActions.append(
      emptyNewTerminal,
      emptyFindTerminal,
      emptyOpenFiles,
      emptyExtensions,
      emptyWebapps,
      emptyDshRemote,
      emptyBrowser,
      emptyAdmin,
    )
    homeCard.append(homeTitle, homeHint, homeActions)
    home.append(homeCard)
    viewArea.append(layoutTree, viewLayer, home)
    shell.append(header, managementReason, notice, error, terminalPanel, extensionPanel, webappPanel, viewArea)
    root.replaceChildren(shell)

    this.root = root
    this.layout = layout
    this.viewArea = viewArea
    this.layoutTree = layoutTree
    this.viewLayer = viewLayer
    this.notice = notice
    this.error = error
    this.terminalPanel = terminalPanel
    this.terminalPanelList = panelList
    this.terminalPanelError = panelError
    this.terminalPanelOpen = false
    this.extensionPanel = extensionPanel
    this.extensionPanelList = extensionPanelList
    this.extensionPanelError = extensionPanelError
    this.extensionPanelOpen = false
    this.extensionsButton = extensionsButton
    this.extensionsButton.hidden = this.extensions.length === 0
    this.adminButton = adminButton
    this.adminButton.hidden = !this.adminAvailable
    this.managementReason = managementReason
    this.webappButton = webappButton
    this.dshRemoteButton = dshRemoteButton
    this.dshRemoteButton.hidden = !this.dshRemoteAvailable
    this.browserButton = browserButton
    this.browserButton.hidden = !this.browserAvailable
    this.webappButton.hidden = !this.webappAvailable
    this.webappPanel = webappPanel
    this.webappPanelList = webappPanelList
    this.webappPanelError = webappPanelError
    this.webappPanelOpen = false
    this.home = home
    this.homeExtensionsButton = emptyExtensions
    this.homeWebappsButton = emptyWebapps
    this.homeDshRemoteButton = emptyDshRemote
    this.homeBrowserButton = emptyBrowser
    this.homeAdminButton = emptyAdmin
    this.workspaceBar = workspaceBar
    this.workspaceSelect = workspaceSelect
    this.stopButton = stopTerminal
    this.splitRightButton = splitRight
    this.splitDownButton = splitDown
    this.activeViewId = undefined
    this.treeSignature = ''
    this.viewContainers.clear()
    this.viewStates.clear()
    this.tabStrip.mount(tabs)
    this.statusBar.mount(status)
    this.resizeHandler = () => this.syncViewPositions()
    const win = viewArea.ownerDocument.defaultView
    win?.addEventListener('resize', this.resizeHandler)
    if (typeof ResizeObserver !== 'undefined') {
      this.resizeObserver = new ResizeObserver(this.resizeHandler)
      this.resizeObserver.observe(viewArea)
    }
    this.update(layout)
  }

  update(layout: LocalLayoutStore): void {
    this.layout = layout
    this.tabStrip.update(summarizeTabs(layout.snapshot()))
    this.statusBar.refresh()
    this.syncLayoutTree(false)
    this.applyActiveView()
    this.updateToolbar(layout)
    this.updateHome(layout)
  }

  setActiveView(viewId: string | undefined): void {
    this.activeViewId = viewId
    if (!this.layout) return
    this.applyActiveView()
    this.updateToolbar(this.layout)
  }

  viewContainer(viewId: string): HTMLElement {
    const existing = this.viewContainers.get(viewId)
    if (existing) return existing.mount
    const viewArea = this.viewArea
    const viewLayer = this.viewLayer
    if (!viewArea || !viewLayer) {
      throw new Error('shell UI is not mounted')
    }
    const document = viewArea.ownerDocument
    const wrapper = document.createElement('section')
    wrapper.className = 'shell-view-wrapper'
    wrapper.setAttribute('data-view-id', viewId)
    // Clicking anywhere in a pane makes it the active View (local only).
    // Renderer controls keep working; focus changes only what split targets.
    wrapper.addEventListener('click', () => {
      this.handlers.focusView?.(viewId)
    })

    const banner = document.createElement('div')
    banner.className = 'shell-view-banner'
    banner.setAttribute('role', 'status')
    banner.hidden = true

    const mount = document.createElement('div')
    mount.className = 'shell-view'

    wrapper.append(banner, mount)
    wrapper.hidden = true
    viewLayer.append(wrapper)
    this.viewContainers.set(viewId, { wrapper, mount, banner })
    this.applyViewState(viewId)
    this.syncLayoutTree(true)
    this.applyActiveView()
    if (this.layout) this.updateToolbar(this.layout)
    return mount
  }

  removeViewContainer(viewId: string): void {
    const record = this.viewContainers.get(viewId)
    if (!record) return
    record.wrapper.remove()
    this.viewContainers.delete(viewId)
    this.viewStates.delete(viewId)
    if (this.layoutTree) {
      this.syncLayoutTree(true)
      this.applyActiveView()
      if (this.layout) this.updateToolbar(this.layout)
    }
  }

  showNotice(message: string | undefined): void {
    const notice = this.notice
    if (!notice) return
    if (message === undefined || message.length === 0) {
      notice.textContent = ''
      notice.hidden = true
      return
    }
    notice.textContent = message
    notice.hidden = false
  }

  showError(message: string | undefined): void {
    const error = this.error
    if (!error) return
    if (message === undefined || message.length === 0) {
      error.textContent = ''
      error.hidden = true
      return
    }
    error.textContent = message
    error.hidden = false
  }

  setViewState(viewId: string, status: ShellViewStatus, message?: string): void {
    this.viewStates.set(viewId, { status, message })
    this.applyViewState(viewId)
  }

  /** Shows/replaces the running terminal instance panel from Shell state. */
  showTerminalInstances(state: TerminalInstancesState): void {
    const panel = this.terminalPanel
    const list = this.terminalPanelList
    const error = this.terminalPanelError
    if (!panel || !list || !error) return
    this.terminalPanelOpen = true
    panel.hidden = false
    if (error) {
      error.textContent = state.error ?? ''
      error.hidden = state.error === undefined || state.error.length === 0
    }
    const document = list.ownerDocument
    list.replaceChildren()
    if (state.loading === true) {
      list.append(this.createPanelMessage(document, '正在读取终端实例与主机会话…'))
      return
    }
    if (state.instances.length === 0) {
      if (state.error === undefined) {
        list.append(this.createPanelMessage(document, '当前没有可续接的终端'))
      }
    }
    for (const entry of state.instances) {
      const row = document.createElement('div')
      row.className = 'shell-terminal-instance'
      row.setAttribute('data-instance-id', entry.instanceId)

      const title = document.createElement('div')
      title.className = 'shell-terminal-instance-title'
      title.textContent = entry.title
      const detail = document.createElement('div')
      detail.className = 'shell-terminal-instance-detail'
      detail.textContent = entry.detail

      const actions = document.createElement('div')
      actions.className = 'shell-terminal-instance-actions'
      const open = this.createPanelButton(
        document,
        entry.openViews > 0 ? '再开视图' : '打开视图',
        'open-terminal-instance',
        () => {
          this.handlers.openTerminalInstance?.(entry.instanceId, entry.capability)
        },
      )
      open.setAttribute('data-instance-id', entry.instanceId)
      if (entry.capability !== 'hostterm.v1') {
        const stop = this.createPanelButton(
          document,
          '结束终端',
          'stop-terminal-instance',
          () => {
            this.handlers.stopTerminalInstance?.(entry.instanceId)
          },
        )
        stop.setAttribute('data-instance-id', entry.instanceId)
        actions.append(open, stop)
      } else {
        actions.append(open)
      }
      row.append(title, detail, actions)
      list.append(row)
    }
    if (state.hosttermEnabled === false) {
      list.append(
        this.createPanelMessage(
          document,
          '未启用主机会话发现（hostterm.v1）：这里只列出本平台保存的终端实例。要续接 PC 上已有的 tmux/screen 会话，请在服务端启用 [hostterm]（platform setup --force --hostterm 或编辑配置）并重启 platformd。普通终端窗口/SSH 会话无法被发现。',
        ),
      )
    }
  }

  /**
   * Renders the workspace selector. Empty workspaces (P0 fallback or P1 with no
   * available workspaces) hides the control entirely; non-available workspaces
   * are visibly marked and disabled, never selectable.
   */
  setWorkspaces(state: WorkspacesState): void {
    const bar = this.workspaceBar
    const select = this.workspaceSelect
    if (!bar || !select) return
    const document = select.ownerDocument
    select.replaceChildren()
    if (state.workspaces.length === 0) {
      select.hidden = true
      bar.hidden = true
      return
    }
    const selectedAvailable =
      state.selectedWorkspaceId !== undefined &&
      state.workspaces.some(
        (workspace) =>
          workspace.workspaceId === state.selectedWorkspaceId &&
          workspace.state === 'available',
      )
    if (!selectedAvailable) {
      const placeholder = document.createElement('option')
      placeholder.value = ''
      placeholder.disabled = true
      placeholder.selected = true
      placeholder.textContent = state.workspaces.some(
        (workspace) => workspace.state === 'available',
      )
        ? '选择工作区'
        : '无可用工作区'
      select.append(placeholder)
    }
    for (const workspace of state.workspaces) {
      const option = document.createElement('option')
      option.value = workspace.workspaceId
      option.textContent =
        workspace.state === 'available'
          ? workspace.label
          : `${workspace.label}（${workspace.state === 'missing' ? '缺失' : '不可访问'}）`
      option.disabled = workspace.state !== 'available'
      option.selected =
        selectedAvailable && workspace.workspaceId === state.selectedWorkspaceId
      select.append(option)
    }
    select.disabled = false
    select.hidden = false
    bar.hidden = false
    if (selectedAvailable && state.selectedWorkspaceId !== undefined) {
      select.value = state.selectedWorkspaceId
    } else {
      select.value = ''
    }
  }

  /** True while the instance panel is open; lets Shell refresh after reconnect. */
  terminalInstancesOpen(): boolean {
    return this.terminalPanelOpen
  }

  private closeTerminalInstances(): void {
    this.terminalPanelOpen = false
    if (this.terminalPanel) {
      this.terminalPanel.hidden = true
    }
  }

  /** Update the cached extension list and toolbar visibility without opening. */
  setExtensions(state: ExtensionsState): void {
    this.extensions = [...state.extensions]
    if (this.extensionsButton) {
      this.extensionsButton.hidden = this.extensions.length === 0
    }
    this.updateHomeActionVisibility()
    if (this.extensions.length === 0) {
      this.closeExtensionPanel()
      return
    }
    if (this.extensionPanelOpen) this.renderExtensionList()
  }

  /** Update the list and open the extension chooser panel. */
  showExtensions(state: ExtensionsState): void {
    this.extensions = [...state.extensions]
    if (this.extensionsButton) {
      this.extensionsButton.hidden = this.extensions.length === 0
    }
    this.updateHomeActionVisibility()
    if (this.extensions.length === 0) {
      this.closeExtensionPanel()
      return
    }
    this.extensionPanelOpen = true
    if (this.extensionPanel) this.extensionPanel.hidden = false
    this.renderExtensionList()
  }

  /** Apply the unified ManagementCenter access descriptor (single 管理 entry). */
  setManagementAccess(access: ManagementAccess): void {
    this.adminAvailable = access.visible
    if (this.managementReason !== undefined) {
      const reason = access.visible && !access.enabled ? managementReasonLabel(access.reason) : ''
      this.managementReason.textContent = reason
      this.managementReason.hidden = reason === ''
    }
    for (const [button, isHome] of [
      [this.adminButton, false],
      [this.homeAdminButton, true],
    ] as const) {
      if (button === undefined) continue
      button.hidden = !access.visible
      button.disabled = !access.enabled
      const label = access.visible && !access.enabled
        ? managementReasonLabel(access.reason)
        : isHome
          ? '打开服务器管理'
          : '打开服务器管理（概览/设备/工作区/插件/应用/任务/诊断/配置）'
      button.title = label
      button.setAttribute('aria-label', label)
    }
    this.updateHomeActionVisibility()
  }

  /** Backward-compatible managed-mode helper used by older tests/callers. */
  setAdminAvailable(available: boolean): void {
    this.setManagementAccess({
      visible: available,
      enabled: available,
      canMutate: available,
      canEditLocalOnly: false,
      capability: 'platform.admin.v1',
      mode: 'managed',
    })
  }

  /** Legacy no-op: plugin management is now the ManagementCenter 插件 tab. */
  setPluginManagementAvailable(_available: boolean): void {
    this.updateHomeActionVisibility()
  }

  private updateHome(layout: LocalLayoutStore): void {
    const home = this.home
    const viewArea = this.viewArea
    if (!home || !viewArea) return
    const snapshot = layout.snapshot()
    const hasTabs = snapshot.tabs.length > 0
    const hasViews = Object.keys(snapshot.views).length > 0
    const showHome = !hasTabs || !hasViews
    home.hidden = !showHome
    viewArea.classList.toggle('shell-home-active', showHome)
    this.updateHomeActionVisibility()
  }

  private updateHomeActionVisibility(): void {
    if (this.homeExtensionsButton) {
      this.homeExtensionsButton.hidden = this.extensions.length === 0
    }
    if (this.homeAdminButton) {
      this.homeAdminButton.hidden = !this.adminAvailable
    }
    if (this.homeWebappsButton) {
      this.homeWebappsButton.hidden = !this.webappAvailable
    }
    if (this.homeDshRemoteButton) {
      this.homeDshRemoteButton.hidden = !this.dshRemoteAvailable
    }
    if (this.homeBrowserButton) {
      this.homeBrowserButton.hidden = !this.browserAvailable
    }
  }

  /** Show/hide the "应用" entry when the server advertises webapp.v1. */
  setWebappAvailable(available: boolean): void {
    this.webappAvailable = available
    if (this.webappButton) this.webappButton.hidden = !available
    if (!available) {
      this.webapps = []
      this.closeWebappPanel()
    }
    this.updateHomeActionVisibility()
  }

  /** Show/hide the "任务" entry when the server advertises dshremote.v1. */
  setDshRemoteAvailable(available: boolean): void {
    this.dshRemoteAvailable = available
    if (this.dshRemoteButton) this.dshRemoteButton.hidden = !available
    this.updateHomeActionVisibility()
  }

  /** Show/hide the "浏览器" entry when the server advertises browser.v1. */
  setBrowserAvailable(available: boolean): void {
    this.browserAvailable = available
    if (this.browserButton) this.browserButton.hidden = !available
    this.updateHomeActionVisibility()
  }

  /** Update the cached Webapp list without opening the chooser. */
  setWebapps(state: WebappsState): void {
    this.webapps = [...state.apps]
    if (this.webappPanelOpen) this.renderWebappList(state.error)
  }

  /** Update the Webapp list and open the chooser panel. */
  showWebapps(state: WebappsState): void {
    this.webapps = [...state.apps]
    this.webappPanelOpen = true
    if (this.webappPanel) this.webappPanel.hidden = false
    this.renderWebappList(state.error)
  }

  private closeWebappPanel(): void {
    this.webappPanelOpen = false
    if (this.webappPanel) this.webappPanel.hidden = true
  }

  private renderWebappList(errorMessage?: string): void {
    const list = this.webappPanelList
    const error = this.webappPanelError
    if (!list || !error) return
    error.textContent = errorMessage ?? ''
    error.hidden = errorMessage === undefined || errorMessage.length === 0
    const document = list.ownerDocument
    list.replaceChildren()
    if (this.webapps.length === 0) {
      list.append(this.createPanelMessage(document, '当前没有可用应用'))
      return
    }
    for (const app of this.webapps) {
      const row = document.createElement('div')
      row.className = 'shell-terminal-instance shell-webapp-row'
      row.setAttribute('data-app-id', app.appId)
      const title = document.createElement('div')
      title.className = 'shell-terminal-instance-title'
      title.textContent = app.name !== '' ? app.name : app.appId
      const detail = document.createElement('div')
      detail.className = 'shell-terminal-instance-detail'
      detail.textContent = `${app.appId} · ${app.state === 'ready' ? '可用' : '不可用'}`
      const actions = document.createElement('div')
      actions.className = 'shell-terminal-instance-actions'
      const open = this.createPanelButton(
        document,
        app.state === 'ready' ? '打开视图' : '不可用',
        'open-webapp',
        () => {
          if (app.state !== 'ready') return
          this.closeWebappPanel()
          this.handlers.openWebapp?.(app.appId)
        },
      )
      open.setAttribute('data-app-id', app.appId)
      open.disabled = app.state !== 'ready'
      actions.append(open)
      row.append(title, detail, actions)
      list.append(row)
    }
  }

  private closeExtensionPanel(): void {
    this.extensionPanelOpen = false
    if (this.extensionPanel) {
      this.extensionPanel.hidden = true
    }
  }

  private renderExtensionList(): void {
    const list = this.extensionPanelList
    const error = this.extensionPanelError
    if (!list || !error) return
    error.textContent = ''
    error.hidden = true
    const document = list.ownerDocument
    list.replaceChildren()
    if (this.extensions.length === 0) {
      list.append(this.createPanelMessage(document, '当前没有可用扩展'))
      return
    }
    for (const extension of this.extensions) {
      const row = document.createElement('div')
      row.className = 'shell-terminal-instance shell-extension-row'
      row.setAttribute('data-extension-id', extension.extensionId)
      const title = document.createElement('div')
      title.className = 'shell-terminal-instance-title'
      title.textContent = extension.name
      const detail = document.createElement('div')
      detail.className = 'shell-terminal-instance-detail'
      detail.textContent = `${extension.extensionId} · ${extension.version} · ${extension.mode}`
      const actions = document.createElement('div')
      actions.className = 'shell-terminal-instance-actions'
      const open = this.createPanelButton(document, '打开视图', 'open-extension', () => {
        this.closeExtensionPanel()
        this.handlers.openExtension?.(extension.extensionId)
      })
      open.setAttribute('data-extension-id', extension.extensionId)
      actions.append(open)
      row.append(title, detail, actions)
      list.append(row)
    }
  }

  private createPanelMessage(document: Document, text: string): HTMLElement {
    const message = document.createElement('div')
    message.className = 'shell-terminal-message'
    message.textContent = text
    return message
  }

  private createHomeButton(
    document: Document,
    label: string,
    action: string,
    onSelect: () => void,
    className: string,
    hint: string,
  ): HTMLButtonElement {
    const button = document.createElement('button')
    button.type = 'button'
    button.className = className
    button.setAttribute('data-action', action)
    button.textContent = label
    button.title = hint
    button.setAttribute('aria-label', hint)
    button.addEventListener('click', () => {
      onSelect()
    })
    return button
  }

  private createPanelButton(
    document: Document,
    label: string,
    action: string,
    onSelect: () => void,
  ): HTMLButtonElement {
    const button = document.createElement('button')
    button.type = 'button'
    button.className = 'panel-button'
    button.setAttribute('data-action', action)
    button.textContent = label
    button.addEventListener('click', () => {
      onSelect()
    })
    return button
  }

  unmount(): void {
    this.tabStrip.unmount()
    this.statusBar.unmount()
    this.viewContainers.clear()
    this.viewStates.clear()
    this.handlers = {}
    this.layout = undefined
    this.activeViewId = undefined
    this.treeSignature = ''
    this.stopButton = undefined
    this.splitRightButton = undefined
    this.splitDownButton = undefined
    this.notice = undefined
    this.error = undefined
    this.terminalPanel = undefined
    this.terminalPanelList = undefined
    this.terminalPanelError = undefined
    this.terminalPanelOpen = false
    this.extensionPanel = undefined
    this.extensionPanelList = undefined
    this.extensionPanelError = undefined
    this.extensionPanelOpen = false
    this.extensions = []
    this.extensionsButton = undefined
    this.adminButton = undefined
    this.adminAvailable = false
    this.webappButton = undefined
    this.webappPanel = undefined
    this.webappPanelList = undefined
    this.webappPanelError = undefined
    this.webappPanelOpen = false
    this.webapps = []
    this.webappAvailable = false
    this.dshRemoteButton = undefined
    this.homeDshRemoteButton = undefined
    this.dshRemoteAvailable = false
    this.browserButton = undefined
    this.homeBrowserButton = undefined
    this.browserAvailable = false
    this.home = undefined
    this.homeExtensionsButton = undefined
    this.homeWebappsButton = undefined
    this.homeAdminButton = undefined
    this.workspaceBar = undefined
    this.workspaceSelect = undefined
    this.viewArea = undefined
    this.layoutTree = undefined
    this.viewLayer = undefined
    this.resizeObserver?.disconnect()
    this.resizeObserver = undefined
    if (this.resizeHandler !== undefined && this.root !== undefined) {
      this.root.ownerDocument.defaultView?.removeEventListener('resize', this.resizeHandler)
    }
    this.resizeHandler = undefined
    this.root?.replaceChildren()
    this.root = undefined
  }

  private createToolbarButton(
    document: Document,
    label: string,
    action: string,
    onSelect: () => void,
    options: {
      group?: 'primary' | 'secondary'
      emphasis?: boolean
      separatorBefore?: boolean
      hint?: string
    } = {},
  ): HTMLButtonElement {
    const button = document.createElement('button')
    button.type = 'button'
    button.className = 'toolbar-button'
    button.setAttribute('data-action', action)
    button.textContent = label
    if (options.group !== undefined) {
      button.dataset.group = options.group
      button.classList.add(
        options.group === 'primary' ? 'toolbar-primary-group' : 'toolbar-secondary-group',
      )
    }
    if (options.emphasis === true) {
      button.classList.add('toolbar-primary-emphasis')
    }
    if (options.separatorBefore === true) {
      button.classList.add('toolbar-secondary-start')
    }
    if (options.hint !== undefined) {
      button.title = options.hint
      button.setAttribute('aria-label', options.hint)
    }
    button.addEventListener('click', () => {
      onSelect()
    })
    return button
  }

  private updateToolbar(layout: LocalLayoutStore): void {
    const activeView = this.resolveActiveView(layout)
    const hasActiveView =
      activeView !== undefined && layout.getView(activeView) !== undefined
    if (this.splitRightButton) this.splitRightButton.disabled = !hasActiveView
    if (this.splitDownButton) this.splitDownButton.disabled = !hasActiveView

    if (!this.stopButton) return
    const active =
      layout.activeTabId !== undefined ? layout.getTab(layout.activeTabId) : undefined
    const hasTerminal =
      active !== undefined &&
      collectViewIds(active.root).some((viewId) => layout.getView(viewId)?.renderer === 'terminal')
    this.stopButton.disabled = !hasTerminal
  }

  private resolveActiveView(layout: LocalLayoutStore): string | undefined {
    const activeTab =
      layout.activeTabId !== undefined ? layout.getTab(layout.activeTabId) : undefined
    if (!activeTab) return undefined
    const viewIds = collectViewIds(activeTab.root)
    if (viewIds.length === 0) return undefined
    if (
      this.activeViewId !== undefined &&
      viewIds.includes(this.activeViewId) &&
      layout.getView(this.activeViewId) !== undefined
    ) {
      return this.activeViewId
    }
    return viewIds.find((viewId) => layout.getView(viewId) !== undefined)
  }

  private applyActiveView(): void {
    if (!this.layout) return
    const active = this.resolveActiveView(this.layout)
    for (const [viewId, record] of this.viewContainers) {
      record.wrapper.classList.toggle('view-active', viewId === active)
    }
  }

  private syncLayoutTree(force: boolean): void {
    const layoutTree = this.layoutTree
    const viewLayer = this.viewLayer
    if (!layoutTree || !viewLayer) return
    const layout = this.layout
    if (!layout) {
      layoutTree.replaceChildren()
      this.treeSignature = ''
      this.syncViewPositions()
      return
    }

    const snapshot = layout.snapshot()
    const activeTab =
      snapshot.activeTabId !== undefined
        ? snapshot.tabs.find((tab) => tab.tabId === snapshot.activeTabId)
        : undefined
    const signature = activeTab
      ? `${activeTab.tabId}:${layoutNodeSignature(activeTab.root)}`
      : ''
    if (force || signature !== this.treeSignature) {
      const document = layoutTree.ownerDocument
      const rootNode = activeTab
        ? this.buildLayoutNode(document, activeTab.root, snapshot.views)
        : undefined
      layoutTree.replaceChildren(...(rootNode ? [rootNode] : []))
      if (activeTab) {
        layoutTree.setAttribute('data-tab-id', activeTab.tabId)
      } else {
        layoutTree.removeAttribute('data-tab-id')
      }
      this.treeSignature = signature
    }

    for (const [viewId, record] of [...this.viewContainers]) {
      if (!layout.getView(viewId)) {
        record.wrapper.remove()
        this.viewContainers.delete(viewId)
        this.viewStates.delete(viewId)
      }
    }
    this.syncViewPositions()
  }

  /**
   * Keeps every mounted View wrapper in the stable view layer and positions
   * it over its slot in the active tab's layout tree. This function never
   * reparents a wrapper, so iframes and renderers keep their live state.
   */
  private syncViewPositions(): void {
    const layoutTree = this.layoutTree
    const viewArea = this.viewArea
    const viewLayer = this.viewLayer
    if (!layoutTree || !viewArea || !viewLayer || !this.layout) return
    const slots = new Map<string, HTMLElement>()
    for (const slot of layoutTree.querySelectorAll<HTMLElement>('[data-view-slot]')) {
      const viewId = slot.getAttribute('data-view-slot')
      if (viewId !== null) slots.set(viewId, slot)
    }
    const activeTab =
      this.layout.activeTabId !== undefined
        ? this.layout.getTab(this.layout.activeTabId)
        : undefined
    const activeIds = new Set(activeTab ? collectViewIds(activeTab.root) : [])
    const layerRect = viewLayer.getBoundingClientRect()
    for (const [viewId, record] of this.viewContainers) {
      const slot = activeIds.has(viewId) ? slots.get(viewId) : undefined
      if (slot === undefined) {
        record.wrapper.hidden = true
        continue
      }
      const rect = slot.getBoundingClientRect()
      record.wrapper.hidden = false
      record.wrapper.style.left = `${rect.left - layerRect.left}px`
      record.wrapper.style.top = `${rect.top - layerRect.top}px`
      record.wrapper.style.width = `${rect.width}px`
      record.wrapper.style.height = `${rect.height}px`
    }
  }

  private buildLayoutNode(
    document: Document,
    node: LayoutNode,
    views: Readonly<Record<string, unknown>>,
  ): HTMLElement {
    if (node.type === 'view') {
      // The leaf is always a slot; mounted View wrappers stay in the stable
      // layer and are positioned over these slots in syncViewPositions().
      void views
      const slot = document.createElement('div')
      slot.className = 'shell-view-slot'
      slot.setAttribute('data-view-slot', node.viewId)
      return slot
    }
    const split = document.createElement('div')
    split.className = `shell-split shell-split-${node.direction}`
    split.setAttribute('data-split-direction', node.direction)
    for (const child of node.children) {
      split.append(this.buildLayoutNode(document, child, views))
    }
    return split
  }

  private applyViewState(viewId: string): void {
    const record = this.viewContainers.get(viewId)
    if (!record) return
    const state = this.viewStates.get(viewId)
    if (!state) {
      record.banner.textContent = ''
      record.banner.hidden = true
      return
    }
    let message = ''
    switch (state.status) {
      case 'loading':
        message = '加载中…'
        break
      case 'error':
        message = `视图错误：${state.message ?? '未知错误'}`
        break
      case 'ended':
        message =
          state.message !== undefined && state.message.length > 0
            ? `终端已结束：${state.message}`
            : '终端已结束'
        break
      case 'ready':
        message = ''
        break
    }
    record.banner.textContent = message
    record.banner.hidden = message.length === 0
  }
}
