import '../admin/admin.css'
import './management.css'
import { PluginCenter } from '../plugin-center'
import type {
  AdminAuditEvent,
  AdminAuditListResult,
  AdminClient,
  AdminDeviceInfo,
  AdminInstanceInfo,
  AdminJobsListResult,
  AdminOperation,
  AdminPairResult,
  AdminPluginInfo,
  AdminPluginGrantsListResult,
  AdminPluginsAvailableResult,
  AdminPluginsListResult,
  AdminStatusResult,
  AdminWorkspaceInfo,
  AdminWorkspaceUpdateParams,
  AdminWorkspacesListResult,
  AdminPluginGrantsSetResult,
  AdminPluginSettings,
} from '../capabilities/admin'
import { ADMIN_HOSTTERM_SOURCES } from '../capabilities/admin'
import type { WebappListResult } from '../capabilities/webapp'
import type { WebappClient } from '../capabilities/webapp'
import type {
  WebtaskCancelResult,
  WebtaskClient,
  WebtaskJobInfo,
  WebtaskListResult,
  WebtaskRetryResult,
} from '../capabilities/webtask'
import {
  describeWebtaskFailure,
  isWebtaskActiveState,
  isWebtaskRetryableJob,
} from '../capabilities/webtask'
import type { ManagementAccess } from './access'
import { managementReasonLabel } from './access'
import type {
  NetworkProvider,
  NetworkSnapshot,
  PingSummary,
  ServerConnectionStatus,
} from '../transport/network'

export const MANAGEMENT_TABS = [
  ['overview', '概览'],
  ['access', '设备与访问'],
  ['workspaces', '工作区'],
  ['plugins', '插件'],
  ['apps', '应用'],
  ['tasks', '任务'],
  ['diagnostics', '诊断'],
  ['config', '配置'],
] as const

export type ManagementTab = (typeof MANAGEMENT_TABS)[number][0]

/** Narrow webtask surface used by the management tasks tab. */
export interface ManagementWebtask {
  list(): Promise<WebtaskListResult>
  retry(jobId: string): Promise<WebtaskRetryResult>
  cancel(jobId: string): Promise<WebtaskCancelResult>
}

export interface ManagementCenterOptions {
  client: AdminClient
  document: Document
  access: ManagementAccess
  webapps?: Pick<WebappClient, 'list'>
  /** Injected only when the connection advertises webtask.v1. */
  webtask?: ManagementWebtask
  /** Explicit reconnect request from the reconnect hint button. */
  onReconnect?: () => void
  /**
   * Optional network snapshot/ping provider (Shell injects
   * `createConnectionNetworkAdapter(connection)`). Missing providers render
   * the diagnostics network section as unavailable; no other block changes.
   */
  network?: NetworkProvider
  /** Alias for `network` kept for integrations using the longer name. */
  networkProvider?: NetworkProvider
  /** Prompt used for device rename; defaults to the owner window's prompt. */
  prompt?: (message: string, defaultValue?: string) => string | null
  onClose?: () => void
  pluginPollIntervalMs?: number
  confirm?: (message: string) => boolean
}

const ADMIN_SCOPES = ['fs.read', 'fs.write', 'fs.delete', 'pty.exec'] as const

/** Devices offline longer than this are surfaced in the overview attention list. */
const DEVICE_STALE_MS = 7 * 24 * 60 * 60 * 1000

/** Number of recent management audit events requested by diagnostics. */
const MANAGEMENT_AUDIT_LIMIT = 50

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null
}

function describeError(error: unknown): string {
  if (isRecord(error) && typeof error.code === 'string' && typeof error.message === 'string') {
    return `${error.code}: ${error.message}`
  }
  if (error instanceof Error) return error.message
  return String(error)
}

function formatValue(value: unknown, empty = '-'): string {
  if (value === undefined) return empty
  if (typeof value === 'string') return value === '' ? empty : value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return JSON.stringify(value)
}

function formatScopes(scopes: readonly string[] | undefined): string {
  return scopes === undefined || scopes.length === 0 ? '无' : scopes.join(', ')
}

function formatOperation(operation: AdminOperation): string {
  const parts: string[] = [operation.op, operation.state]
  if (operation.operationId !== '') parts.push(operation.operationId)
  if (operation.pluginId !== undefined) parts.push(`plugin=${operation.pluginId}`)
  if (operation.version !== undefined) parts.push(`version=${operation.version}`)
  if (operation.errorCode !== undefined) {
    parts.push(`code=${operation.errorCode}`)
    if (operation.errorMessage !== undefined) parts.push(operation.errorMessage)
  }
  return parts.join(' · ')
}

function formatDownloadJob(job: WebtaskJobInfo): string {
  const parts = [
    '下载任务',
    `state=${job.state}`,
    `path=${job.path === '' ? '-' : job.path}`,
    `bytes=${job.bytes}/${job.total}`,
  ]
  if (job.error !== '') parts.push(`error=${describeWebtaskFailure(job.error)}`)
  return parts.join(' · ')
}

function formatLocalTime(ms: number): string {
  try {
    return new Date(ms).toLocaleString()
  } catch {
    return String(ms)
  }
}

function formatDurationMs(ms: number | undefined): string {
  if (ms === undefined) return '-'
  return `${Math.max(0, Math.round(ms))} ms`
}

function formatPingMs(ms: number | undefined): string {
  if (ms === undefined || !Number.isFinite(ms)) return '-'
  return `${Math.round(ms * 100) / 100} ms`
}

function emptyPluginSettings(): AdminPluginSettings {
  return {
    hostterm: { enabled: false, sources: [] },
    codeServer: {
      workspace: '',
      syncProfile: false,
      syncExtensions: false,
      profileSource: '',
      extensionsSource: '',
    },
  }
}

function copyPluginSettings(settings: AdminPluginSettings): AdminPluginSettings {
  return {
    hostterm: {
      enabled: settings.hostterm.enabled,
      sources: [...settings.hostterm.sources],
    },
    codeServer: { ...settings.codeServer },
  }
}

/** Append a label/value row using text nodes only (server values are never markup). */
function appendMetaRow(
  doc: Document,
  parent: HTMLElement,
  label: string,
  value: string,
): void {
  const row = create(doc, 'div', 'admin-meta admin-status-row')
  row.append(create(doc, 'strong', undefined, `${label}: `), doc.createTextNode(value))
  parent.append(row)
}

/** Compact one-line rendering of a persisted management audit event. */
function formatAuditEvent(event: AdminAuditEvent): string {
  const device = event.deviceId === '' ? '本机' : event.deviceId
  const origin = event.source === '' ? device : `${event.source}/${device}`
  const code = event.code === '' ? '' : `（${event.code}）`
  const parts = [
    formatLocalTime(event.tsMs),
    event.op,
    origin,
    `${event.ok ? '成功' : '失败'}${code}`,
  ]
  const targets: string[] = []
  if (event.targetDeviceId !== undefined) targets.push(`device=${event.targetDeviceId}`)
  if (event.targetWorkspaceId !== undefined) targets.push(`workspace=${event.targetWorkspaceId}`)
  if (event.targetPluginId !== undefined) targets.push(`plugin=${event.targetPluginId}`)
  if (event.targetJobId !== undefined) targets.push(`job=${event.targetJobId}`)
  if (targets.length > 0) parts.push(`目标 ${targets.join(' ')}`)
  return parts.join(' · ')
}

/** A plugin needs attention when failed/restarting or enabled-but-unhealthy. */
function pluginNeedsAttention(plugin: AdminPluginInfo): boolean {
  if (plugin.failed === true || plugin.restarting === true) return true
  const disabled = plugin.disabled === true || plugin.enabled === false
  return !disabled && plugin.healthy !== true
}

/**
 * Active devices that are offline and stale (never connected or last seen more
 * than seven days ago). Revoked devices are surfaced by the access table only.
 */
function deviceNeedsAttention(device: AdminDeviceInfo, nowMs: number): boolean {
  if (device.revokedAtMs !== undefined && device.revokedAtMs > 0) return false
  if (device.online === true) return false
  const lastSeen = device.lastSeenMs
  if (lastSeen === undefined || lastSeen <= 0) return true
  return nowMs - lastSeen > DEVICE_STALE_MS
}

function deviceStatusLabel(device: AdminDeviceInfo): string {
  if (device.online === true) return '在线'
  const lastSeen = device.lastSeenMs
  if (lastSeen === undefined || lastSeen <= 0) return '从未连接'
  return `离线 · 最后出现 ${formatLocalTime(lastSeen)}`
}

function managementTabLabel(tab: ManagementTab): string {
  return MANAGEMENT_TABS.find(([id]) => id === tab)?.[1] ?? tab
}

function create<E extends keyof HTMLElementTagNameMap>(
  doc: Document,
  tag: E,
  className?: string,
  text?: string,
): HTMLElementTagNameMap[E] {
  const node = doc.createElement(tag)
  if (className !== undefined) node.className = className
  if (text !== undefined) node.textContent = text
  return node
}

function createButton(
  doc: Document,
  action: string,
  text: string,
  options: {
    pluginId?: string
    version?: string
    repoId?: string
    workspaceId?: string
    disabled?: boolean
    title?: string
  } = {},
): HTMLButtonElement {
  const button = create(doc, 'button', undefined, text)
  button.type = 'button'
  button.dataset.action = action
  if (options.pluginId !== undefined) button.dataset.pluginId = options.pluginId
  if (options.version !== undefined) button.dataset.version = options.version
  if (options.repoId !== undefined) button.dataset.repoId = options.repoId
  if (options.workspaceId !== undefined) button.dataset.workspaceId = options.workspaceId
  if (options.disabled !== undefined) button.disabled = options.disabled
  if (options.title !== undefined) button.title = options.title
  return button
}

function createLabeledCheckbox(
  doc: Document,
  className: string,
  labelText: string,
  checked: boolean,
  dataset: Record<string, string> = {},
): { wrapper: HTMLLabelElement; input: HTMLInputElement } {
  const wrapper = create(doc, 'label', `admin-check ${className}-wrapper`)
  const input = create(doc, 'input', className)
  input.type = 'checkbox'
  input.checked = checked
  for (const [key, value] of Object.entries(dataset)) input.dataset[key] = value
  wrapper.append(input, create(doc, 'span', undefined, labelText))
  return { wrapper, input }
}

class AdminCache {
  private readonly values = new Map<string, unknown>()
  private readonly inflight = new Map<string, Promise<unknown>>()

  constructor(
    private readonly client: AdminClient,
    private readonly webappClient?: Pick<WebappClient, 'list'>,
    private readonly webtaskClient?: Pick<WebtaskClient, 'list'>,
  ) {}

  private load<T>(key: string, force: boolean, load: () => Promise<T>): Promise<T> {
    if (!force && this.values.has(key)) return Promise.resolve(this.values.get(key) as T)
    const inFlight = this.inflight.get(key)
    if (!force && inFlight !== undefined) return inFlight as Promise<T>
    let promise: Promise<T>
    promise = load()
      .then((value) => {
        this.values.set(key, value)
        return value
      })
      .finally(() => {
        if (this.inflight.get(key) === promise) this.inflight.delete(key)
      })
    this.inflight.set(key, promise)
    return promise
  }

  status(force = false): Promise<AdminStatusResult> {
    return this.load('status', force, () => this.client.statusGet())
  }

  instances(force = false): Promise<{ instances: AdminInstanceInfo[] }> {
    return this.load('instances', force, () => this.client.instancesList())
  }

  workspaces(force = false): Promise<AdminWorkspacesListResult> {
    return this.load('workspaces', force, () => this.client.workspacesList())
  }

  grants(force = false): Promise<AdminPluginGrantsListResult> {
    return this.load('grants', force, () => this.client.pluginGrantsList())
  }

  devices(force = false): Promise<{ devices: AdminDeviceInfo[] }> {
    return this.load('devices', force, () => this.client.devicesList())
  }

  plugins(force = false): Promise<AdminPluginsListResult> {
    return this.load('plugins', force, () => this.client.pluginsList())
  }

  available(force = false): Promise<AdminPluginsAvailableResult> {
    return this.load('available', force, () => this.client.pluginsAvailable())
  }

  jobs(force = false): Promise<AdminJobsListResult> {
    return this.load('jobs', force, () => this.client.jobsList())
  }

  audit(force = false): Promise<AdminAuditListResult> {
    return this.load('audit', force, () => this.client.auditList(MANAGEMENT_AUDIT_LIMIT))
  }

  webapps(force = false): Promise<WebappListResult> {
    return this.load('webapps', force, async () => {
      if (this.webappClient === undefined) return { apps: [] }
      return this.webappClient.list()
    })
  }

  webtaskJobs(force = false): Promise<WebtaskListResult> {
    return this.load('webtaskJobs', force, async () => {
      if (this.webtaskClient === undefined) return { jobs: [] }
      return this.webtaskClient.list()
    })
  }

  peek<T>(key: string): T | undefined {
    return this.values.get(key) as T | undefined
  }

  invalidate(key: string): void {
    this.values.delete(key)
  }
}

/**
 * Unified PWA server management overlay. Replaces the separate AdminPanel and
 * PluginCenter overlays with one tabbed dialog. Data is lazy/cached; the
 * embedded PluginCenter shares status/plugins/jobs caches. No local-only
 * operations are invented here — server AdminCall remains authoritative.
 */
export class ManagementCenter {
  private readonly client: AdminClient
  private readonly doc: Document
  private readonly access: ManagementAccess
  private readonly webapps?: Pick<WebappClient, 'list'>
  private readonly webtask?: ManagementWebtask
  private readonly onReconnect?: () => void
  private readonly network?: NetworkProvider
  private readonly prompt?: (message: string, defaultValue?: string) => string | null
  private readonly onClose?: () => void
  private readonly pluginPollIntervalMs?: number
  private readonly confirm?: (message: string) => boolean

  private overlay?: HTMLElement
  private sectionEls = new Map<ManagementTab, HTMLElement>()
  private tabButtons = new Map<ManagementTab, HTMLButtonElement>()
  private pluginHost?: HTMLElement
  private pluginCenter?: PluginCenter
  private errorEl?: HTMLElement
  private reconnectEl?: HTMLElement
  private reasonEl?: HTMLElement
  private cache?: AdminCache
  private tab: ManagementTab = 'overview'
  private opened = false
  private disposed = false
  private generation = 0
  private readonly loadingTabs = new Set<ManagementTab>()
  private readonly tabErrors = new Map<ManagementTab, string>()
  private auditError?: string
  private auditLoading = false
  private keydownHandler?: (event: KeyboardEvent) => void
  private previousFocus?: HTMLElement
  private pairResult?: AdminPairResult
  private networkServerStatus?: ServerConnectionStatus
  private networkServerError?: string
  private networkLoading = false
  private networkLoadAttempted = false
  private networkLoadToken = 0
  private networkPingResult?: PingSummary
  private networkPingError?: string
  private networkPingInFlight = false
  private networkPingToken = 0
  private pluginSettings?: AdminPluginSettings
  private pluginSettingsDraft?: AdminPluginSettings
  private pluginSettingsLoading = false
  private pluginSettingsBusy?: 'save' | 'reset'
  private pluginSettingsError?: string
  private pluginSettingsNotice?: string
  private pluginSettingsToken = 0

  constructor(options: ManagementCenterOptions) {
    this.client = options.client
    this.doc = options.document
    this.access = options.access
    this.webapps = options.webapps
    this.webtask = options.webtask
    this.onReconnect = options.onReconnect
    this.network = options.network ?? options.networkProvider
    this.prompt = options.prompt
    this.onClose = options.onClose
    this.pluginPollIntervalMs = options.pluginPollIntervalMs
    this.confirm = options.confirm
  }

  get isOpen(): boolean {
    return this.opened
  }

  get currentTab(): ManagementTab {
    return this.tab
  }

  /** Select an already-mounted tab without persisting it. */
  selectTab(tab: ManagementTab): void {
    this.activateTab(tab)
  }

  open(initialTab: ManagementTab = 'overview'): void {
    if (this.opened || this.disposed) return
    if (this.doc.body === null) throw new Error('management center requires document.body')
    this.opened = true
    this.generation += 1
    this.resetPluginSettingsState()
    this.cache = new AdminCache(this.client, this.webapps, this.webtask)
    this.pairResult = undefined
    this.tabErrors.clear()
    this.loadingTabs.clear()
    this.auditError = undefined
    this.auditLoading = false
    this.resetNetworkState()

    const overlay = create(this.doc, 'div', 'admin-overlay management-overlay')
    overlay.dataset.role = 'management-overlay'
    overlay.setAttribute('role', 'dialog')
    overlay.setAttribute('aria-modal', 'true')
    overlay.setAttribute('aria-label', '管理')

    const panel = create(this.doc, 'div', 'admin-panel management-panel')
    const header = create(this.doc, 'div', 'admin-header')
    const titleWrap = create(this.doc, 'div')
    titleWrap.append(create(this.doc, 'h1', undefined, '管理'))
    const meta = create(this.doc, 'div', 'management-header-meta')
    const badge = create(
      this.doc,
      'span',
      'management-badge',
      this.access.mode === 'owner' ? 'owner 模式' : '受管管理',
    )
    badge.dataset.role = 'management-access-badge'
    meta.append(badge)
    if (this.access.role !== undefined) {
      meta.append(create(this.doc, 'span', 'management-role', `角色 ${this.access.role}`))
    }
    if (this.access.mode === 'owner' && this.access.canEditLocalOnly) {
      meta.append(create(this.doc, 'span', 'management-role', 'owner 权限'))
    }
    titleWrap.append(meta)
    const actions = create(this.doc, 'div', 'admin-header-actions')
    const refresh = createButton(this.doc, 'management-refresh', '刷新')
    refresh.addEventListener('click', () => {
      void this.refreshCurrent()
    })
    const close = createButton(this.doc, 'management-close', '关闭')
    close.addEventListener('click', () => this.close())
    actions.append(refresh, close)
    header.append(titleWrap, actions)
    panel.append(header)

    this.reasonEl = create(
      this.doc,
      'p',
      'management-hint',
      this.access.reason !== undefined ? managementReasonLabel(this.access.reason) : '',
    )
    this.reasonEl.dataset.role = 'management-access-reason'
    this.reasonEl.hidden = this.access.reason === undefined
    panel.append(this.reasonEl)

    const tabs = create(this.doc, 'div', 'management-tabs')
    tabs.dataset.role = 'management-tabs'
    tabs.setAttribute('role', 'tablist')
    tabs.setAttribute('aria-label', '管理分区')
    for (const [id, label] of MANAGEMENT_TABS) {
      const button = createButton(this.doc, 'management-tab', label)
      button.dataset.tab = id
      button.setAttribute('role', 'tab')
      button.addEventListener('click', () => {
        this.activateTab(id)
      })
      this.tabButtons.set(id, button)
      tabs.append(button)
    }
    panel.append(tabs)

    const error = create(this.doc, 'div', 'management-tab-error')
    error.hidden = true
    panel.append(error)
    this.errorEl = error

    const reconnect = create(this.doc, 'div', 'management-reconnect-hint')
    reconnect.dataset.role = 'management-reconnect-hint'
    const reconnectText = create(
      this.doc,
      'span',
      'management-reconnect-text',
      '插件变更需重新连接/刷新后对当前 PWA 连接生效（welcome capabilities 是连接时的快照）。',
    )
    const reconnectButton = createButton(this.doc, 'management-reconnect', '重新连接')
    reconnectButton.addEventListener('click', () => {
      this.requestReconnect()
    })
    reconnect.append(reconnectText, reconnectButton)
    reconnect.hidden = true
    panel.append(reconnect)
    this.reconnectEl = reconnect

    const body = create(this.doc, 'div', 'admin-content management-body')
    for (const [id] of MANAGEMENT_TABS) {
      const section = create(this.doc, 'section', 'management-section')
      if (id === 'overview') section.classList.add('admin-status')
      if (id === 'access') section.classList.add('admin-devices', 'admin-grants')
      if (id === 'workspaces') section.classList.add('admin-workspaces')
      if (id === 'apps') section.classList.add('admin-apps')
      if (id === 'tasks') section.classList.add('admin-jobs')
      if (id === 'diagnostics') section.classList.add('admin-diagnostics')
      if (id === 'config') section.classList.add('admin-config')
      if (id === 'plugins') section.classList.add('management-plugin-host')
      section.dataset.section = id
      section.dataset.role = `management-section-${id}`
      section.hidden = id !== initialTab
      this.sectionEls.set(id, section)
      body.append(section)
    }
    this.pluginHost = this.sectionEls.get('plugins')
    panel.append(body)
    overlay.append(panel)
    this.overlay = overlay
    this.keydownHandler = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault()
        this.close()
        return
      }
      if (event.key === 'Tab') this.trapFocus(event, panel)
    }
    this.doc.addEventListener('keydown', this.keydownHandler)
    this.previousFocus =
      this.doc.activeElement instanceof HTMLElement ? this.doc.activeElement : undefined
    this.doc.body.append(overlay)
    close.focus()
    this.activateTab(initialTab)
  }

  close(): void {
    if (!this.opened) return
    this.opened = false
    this.generation += 1
    this.resetPluginSettingsState()
    this.pluginCenter?.dispose()
    this.pluginCenter = undefined
    this.pluginHost = undefined
    this.cache = undefined
    this.pairResult = undefined
    this.tabErrors.clear()
    this.loadingTabs.clear()
    this.auditError = undefined
    this.auditLoading = false
    this.resetNetworkState()
    if (this.keydownHandler !== undefined) {
      this.doc.removeEventListener('keydown', this.keydownHandler)
      this.keydownHandler = undefined
    }
    this.overlay?.remove()
    this.overlay = undefined
    const previous = this.previousFocus
    this.previousFocus = undefined
    if (previous !== undefined && previous.isConnected) previous.focus()
    this.sectionEls.clear()
    this.tabButtons.clear()
    this.errorEl = undefined
    this.reconnectEl = undefined
    this.reasonEl = undefined
    this.onClose?.()
  }

  dispose(): void {
    if (this.disposed) return
    this.close()
    this.disposed = true
  }

  private trapFocus(event: KeyboardEvent, panel: HTMLElement): void {
    const focusables = Array.from(
      panel.querySelectorAll<HTMLElement>(
        'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])',
      ),
    ).filter((el) => el.closest('[hidden]') === null)
    if (focusables.length === 0) {
      event.preventDefault()
      return
    }
    const first = focusables[0]
    const last = focusables[focusables.length - 1]
    const active = this.doc.activeElement
    if (event.shiftKey && (active === first || active === panel)) {
      event.preventDefault()
      last?.focus()
    } else if (!event.shiftKey && active === last) {
      event.preventDefault()
      first?.focus()
    }
  }

  private setTabButtons(): void {
    for (const [id, button] of this.tabButtons) {
      const selected = id === this.tab
      button.setAttribute('aria-selected', selected ? 'true' : 'false')
      button.classList.toggle('management-tab-active', selected)
    }
    for (const [id, section] of this.sectionEls) section.hidden = id !== this.tab
  }

  private activateTab(tab: ManagementTab): void {
    if (!this.opened) return
    if (this.pluginCenter !== undefined && this.tab === 'plugins' && tab !== 'plugins') {
      this.pluginCenter.setActive(false)
    }
    this.tab = tab
    this.setTabButtons()
    if (tab === 'plugins') {
      this.ensurePluginCenter()
      this.pluginCenter?.setActive(true)
      return
    }
    const section = this.sectionEls.get(tab)
    if (section !== undefined) {
      section.hidden = false
      this.renderTab(tab)
    }
    void this.loadTab(tab, false)
    // Config settings load independently from the generic status request and
    // only for owner/local management; managed viewers never call these ops.
    if (tab === 'config') this.startPluginSettingsLoad()
  }

  private ensurePluginCenter(): void {
    if (this.pluginCenter !== undefined || this.pluginHost === undefined || this.cache === undefined) return
    const pc = new PluginCenter({
      client: this.client,
      document: this.doc,
      embedded: true,
      ...(this.pluginPollIntervalMs !== undefined ? { pollIntervalMs: this.pluginPollIntervalMs } : {}),
      ...(this.confirm !== undefined ? { confirm: this.confirm } : {}),
      onReconnectHint: () => {
        this.showReconnectHint()
      },
      loaders: {
        status: (force) => this.cache!.status(force),
        plugins: (force) => this.cache!.plugins(force),
        available: (force) => this.cache!.available(force),
        jobs: (force) => this.cache!.jobs(force),
      },
    })
    this.pluginCenter = pc
    pc.openEmbedded(this.pluginHost)
  }

  private showReconnectHint(): void {
    if (this.reconnectEl !== undefined) this.reconnectEl.hidden = false
  }

  /**
   * Explicit user reconnect from the plugin-change hint. The hint stays visible
   * until the connection state changes or the overlay closes; no retry loop is
   * started here.
   */
  private requestReconnect(): void {
    if (!this.opened) return
    try {
      this.onReconnect?.()
    } catch (error) {
      this.setError(this.tab, `重新连接失败：${describeError(error)}`)
    }
  }

  private setError(tab: ManagementTab, message: string | undefined): void {
    if (message === undefined) this.tabErrors.delete(tab)
    else this.tabErrors.set(tab, message)
    if (tab === this.tab && this.errorEl !== undefined) {
      const value = this.tabErrors.get(tab) ?? ''
      this.errorEl.textContent = value
      this.errorEl.hidden = value === ''
    }
  }

  private async loadTab(tab: ManagementTab, force: boolean): Promise<void> {
    const cache = this.cache
    if (!this.opened || cache === undefined || tab === 'plugins') return
    if (!force && this.loadingTabs.has(tab)) return
    const generation = this.generation
    this.loadingTabs.add(tab)
    if (tab === 'diagnostics') {
      this.auditError = undefined
      this.auditLoading = true
      // Network server counters load lazily alongside the audit timeline, but
      // keep their own state/errors and do not delay or fail the other blocks.
      this.loadNetwork(force, generation)
    }
    this.renderTab(tab)
    let requests: Array<{ label: string; promise: Promise<unknown> }> = []
    switch (tab) {
      case 'overview':
        requests = [
          { label: '状态', promise: cache.status(force) },
          { label: '实例', promise: cache.instances(force) },
          { label: '插件', promise: cache.plugins(force) },
          { label: '设备', promise: cache.devices(force) },
          ...(this.webtask !== undefined
            ? [{ label: '下载任务', promise: cache.webtaskJobs(force) }]
            : []),
        ]
        break
      case 'access':
        requests = [
          { label: '状态', promise: cache.status(force) },
          { label: '设备', promise: cache.devices(force) },
          { label: '插件授权', promise: cache.grants(force) },
        ]
        break
      case 'workspaces':
        requests = [
          { label: '状态', promise: cache.status(force) },
          { label: '工作区', promise: cache.workspaces(force) },
        ]
        break
      case 'apps':
        requests = [
          { label: '状态', promise: cache.status(force) },
          { label: '插件', promise: cache.plugins(force) },
          { label: '应用', promise: cache.webapps(force) },
        ]
        break
      case 'tasks':
        requests = [
          { label: '状态', promise: cache.status(force) },
          { label: '任务', promise: cache.jobs(force) },
          ...(this.webtask !== undefined
            ? [{ label: '下载任务', promise: cache.webtaskJobs(force) }]
            : []),
        ]
        break
      case 'diagnostics':
        requests = [
          { label: '状态', promise: cache.status(force) },
          { label: '插件', promise: cache.plugins(force) },
          { label: '应用', promise: cache.webapps(force) },
        ]
        // The audit timeline is an independent block: failures are shown
        // inside it and never enter the tab-level error list or hide the
        // other diagnostics data.
        void this.loadAudit(force, generation)
        break
      case 'config':
        requests = [{ label: '状态', promise: cache.status(force) }]
        break
    }
    const results = await Promise.allSettled(requests.map((request) => request.promise))
    if (!this.opened || generation !== this.generation) return
    const errors: string[] = []
    results.forEach((result, index) => {
      if (result.status === 'rejected') {
        errors.push(`${requests[index]?.label ?? '数据'}：${describeError(result.reason)}`)
      }
    })
    this.loadingTabs.delete(tab)
    this.setError(tab, errors.length > 0 ? errors.join('\n') : undefined)
    if (this.opened && this.tab === tab) {
      if (this.errorEl !== undefined) {
        this.errorEl.textContent = errors.join('\n')
        this.errorEl.hidden = errors.length === 0
      }
      this.renderTab(tab)
    }
  }

  /**
   * Load the audit timeline independently of the other diagnostics blocks.
   * The request still goes through the shared cache so switching tabs reuses
   * the last result; only a forced diagnostics refresh fetches it again.
   */
  private async loadAudit(force: boolean, generation: number): Promise<void> {
    const cache = this.cache
    if (!this.opened || cache === undefined) {
      this.auditLoading = false
      return
    }
    try {
      await cache.audit(force)
      if (!this.opened || generation !== this.generation) return
      this.auditError = undefined
    } catch (error) {
      if (!this.opened || generation !== this.generation) return
      this.auditError = describeError(error)
    } finally {
      if (this.opened && generation === this.generation) {
        this.auditLoading = false
        if (this.tab === 'diagnostics') this.renderTab('diagnostics')
      }
    }
  }

  private resetPluginSettingsState(): void {
    this.pluginSettingsToken += 1
    this.pluginSettings = undefined
    this.pluginSettingsDraft = undefined
    this.pluginSettingsLoading = false
    this.pluginSettingsBusy = undefined
    this.pluginSettingsError = undefined
    this.pluginSettingsNotice = undefined
  }

  private resetNetworkState(): void {
    this.networkLoadToken += 1
    this.networkPingToken += 1
    this.networkServerStatus = undefined
    this.networkServerError = undefined
    this.networkLoading = false
    this.networkLoadAttempted = false
    this.networkPingResult = undefined
    this.networkPingError = undefined
    this.networkPingInFlight = false
  }

  /**
   * Load the read-only server connection status. Only called when the
   * diagnostics tab becomes active or is explicitly refreshed; results are
   * cached for the lifetime of the overlay. A failed request is isolated in
   * the network section and never enters the tab-level error list.
   */
  private loadNetwork(force: boolean, generation: number): void {
    const network = this.network
    if (!this.opened || network === undefined || generation !== this.generation) return
    if (!force && this.networkLoadAttempted) return
    this.networkLoadAttempted = true
    const token = ++this.networkLoadToken
    this.networkLoading = true
    this.networkServerError = undefined
    const current = (): boolean =>
      this.opened &&
      generation === this.generation &&
      token === this.networkLoadToken
    void (async () => {
      try {
        await Promise.resolve()
        if (!current()) return
        const status = await network.requestServerStatus()
        if (!current()) return
        this.networkServerStatus = { ...status }
        this.networkServerError = undefined
        this.networkLoading = false
        if (this.tab === 'diagnostics') this.renderTab('diagnostics')
      } catch (error) {
        if (!current()) return
        this.networkServerError = describeError(error)
        this.networkLoading = false
        if (this.tab === 'diagnostics') this.renderTab('diagnostics')
      }
    })()
  }

  private refreshNetwork(): void {
    if (!this.opened || this.tab !== 'diagnostics') return
    this.loadNetwork(true, this.generation)
    if (this.tab === 'diagnostics') this.renderTab('diagnostics')
  }

  private startNetworkPing(): void {
    const network = this.network
    if (!this.opened || network === undefined || this.networkPingInFlight) return
    const generation = this.generation
    const token = ++this.networkPingToken
    this.networkPingInFlight = true
    this.networkPingError = undefined
    if (this.tab === 'diagnostics') this.renderTab('diagnostics')
    const current = (): boolean =>
      this.opened &&
      generation === this.generation &&
      token === this.networkPingToken
    void (async () => {
      try {
        await Promise.resolve()
        if (!current()) return
        const summary = await network.ping()
        if (!current()) return
        this.networkPingResult = { ...summary, samplesMs: [...summary.samplesMs] }
        this.networkPingError = undefined
        this.networkPingInFlight = false
        if (this.tab === 'diagnostics') this.renderTab('diagnostics')
      } catch (error) {
        if (!current()) return
        this.networkPingError = describeError(error)
        this.networkPingInFlight = false
        if (this.tab === 'diagnostics') this.renderTab('diagnostics')
      }
    })()
  }

  private async refreshCurrent(): Promise<void> {
    if (!this.opened) return
    if (this.tab === 'plugins') {
      await this.pluginCenter?.refresh(true)
      return
    }
    if (this.tab === 'workspaces' || this.tab === 'access') {
      this.cache?.invalidate('status')
    }
    if (this.tab === 'config') this.startPluginSettingsLoad()
    await this.loadTab(this.tab, true)
  }

  private renderTab(tab: ManagementTab): void {
    const section = this.sectionEls.get(tab)
    const cache = this.cache
    if (section === undefined || cache === undefined || tab === 'plugins') return
    section.replaceChildren()
    const errors = this.tabErrors.get(tab)
    if (errors !== undefined) {
      const error = create(this.doc, 'div', 'management-tab-error', errors)
      error.setAttribute('role', 'alert')
      section.append(error)
    }
    if (this.loadingTabs.has(tab) && !this.hasAnyData(tab, cache)) {
      section.append(create(this.doc, 'p', 'management-hint', '正在加载…'))
    }
    switch (tab) {
      case 'overview':
        this.renderOverview(section, cache)
        break
      case 'access':
        this.renderAccess(section, cache)
        break
      case 'workspaces':
        this.renderWorkspaces(section, cache)
        break
      case 'apps':
        this.renderApps(section, cache)
        break
      case 'tasks':
        this.renderTasks(section, cache)
        break
      case 'diagnostics':
        this.renderDiagnostics(section, cache)
        break
      case 'config':
        this.renderConfig(section)
        break
    }
  }

  private hasAnyData(tab: ManagementTab, cache: AdminCache): boolean {
    switch (tab) {
      case 'overview':
        return (
          cache.peek('status') !== undefined ||
          cache.peek('instances') !== undefined ||
          cache.peek('plugins') !== undefined ||
          cache.peek('devices') !== undefined ||
          cache.peek('webtaskJobs') !== undefined
        )
      case 'access':
        return cache.peek('devices') !== undefined || cache.peek('grants') !== undefined
      case 'workspaces':
        return cache.peek('workspaces') !== undefined
      case 'apps':
        return cache.peek('webapps') !== undefined || cache.peek('plugins') !== undefined
      case 'tasks':
        return (
          cache.peek('jobs') !== undefined || cache.peek('webtaskJobs') !== undefined
        )
      case 'diagnostics':
        return cache.peek('status') !== undefined || cache.peek('audit') !== undefined
      case 'config':
        return true
      default:
        return true
    }
  }

  private renderOverview(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '概览'))
    this.renderAttention(section, cache)
    const status = cache.peek<AdminStatusResult>('status')
    const plugins = cache.peek<AdminPluginsListResult>('plugins')?.plugins ?? status?.plugins ?? []
    const instances = cache.peek<{ instances: AdminInstanceInfo[] }>('instances')?.instances
    if (status === undefined) {
      section.append(create(this.doc, 'p', 'management-empty', '尚未加载状态'))
    } else {
      const grid = create(this.doc, 'div', 'management-grid')
      const cards: Array<[string, string]> = [
        ['就绪状态', String(status.ready)],
        ['实例', String(status.instances.total)],
        ['插件', `${plugins.length}（健康 ${plugins.filter((plugin) => plugin.healthy === true).length}）`],
        ['运行中任务', String(status.jobs.running)],
        ['设备', String(status.devices.total)],
        ['插件权限', String(status.workspaces.length)],
      ]
      for (const [label, value] of cards) {
        const card = create(this.doc, 'div', 'management-card')
        card.append(create(this.doc, 'span', 'management-card-label', label))
        card.append(create(this.doc, 'strong', 'management-card-value', value))
        grid.append(card)
      }
      section.append(grid)
      section.append(
        create(
          this.doc,
          'p',
          'management-hint',
          `${this.access.mode === 'owner' ? 'owner 模式：工作区、设备与插件可由已配对设备管理；仓库信任根与访问模式仍仅本机配置。' : '受管远程管理：本机专属配置在“配置”页只读。'} 插件、应用与任务均为服务器端状态，所有配对客户端共享。`,
        ),
      )
    }
    if (instances !== undefined) {
      const title = create(this.doc, 'h2', undefined, '实例摘要')
      section.append(title)
      if (instances.length === 0) {
        section.append(create(this.doc, 'p', 'management-empty', '无实例'))
      } else {
        for (const instance of instances.slice(0, 20)) {
          const row = create(this.doc, 'div', 'admin-row')
          row.dataset.instanceId = instance.instanceId
          row.textContent = `${instance.instanceId} · ${instance.capability} · ${instance.pluginId}${
            instance.workspaceId !== undefined ? ` · ${instance.workspaceId}` : ''
          }`
          section.append(row)
        }
      }
    }
  }

  /**
   * Actionable overview block. Each source is optional: a failed request for
   * one category leaves the other cached categories visible (the per-tab error
   * region reports the failure). Buttons only switch tabs; they never trigger
   * mutations or expose URLs/HTML.
   */
  private renderAttention(section: HTMLElement, cache: AdminCache): void {
    const items: Array<{ text: string; tab: ManagementTab }> = []
    const status = cache.peek<AdminStatusResult>('status')

    const plugins =
      cache.peek<AdminPluginsListResult>('plugins')?.plugins ?? status?.plugins
    if (plugins !== undefined) {
      const failing = plugins.filter(pluginNeedsAttention)
      if (failing.length > 0) {
        items.push({
          text: `插件异常：${failing.length} 个（${failing.map((plugin) => plugin.pluginId).join('、')}）`,
          tab: 'plugins',
        })
      }
    }

    const webtaskJobs = cache.peek<WebtaskListResult>('webtaskJobs')?.jobs
    if (webtaskJobs !== undefined) {
      const active = webtaskJobs.filter((job) => isWebtaskActiveState(job.state)).length
      const failed = webtaskJobs.filter((job) => job.state === 'failed').length
      if (active > 0) {
        items.push({ text: `下载任务进行中：${active} 个`, tab: 'tasks' })
      }
      if (failed > 0) {
        items.push({ text: `下载任务失败：${failed} 个`, tab: 'tasks' })
      }
    }

    const devices = cache.peek<{ devices: AdminDeviceInfo[] }>('devices')?.devices
    if (devices !== undefined) {
      const now = Date.now()
      const stale = devices.filter((device) => deviceNeedsAttention(device, now))
      if (stale.length > 0) {
        items.push({ text: `离线设备待处理：${stale.length} 个`, tab: 'access' })
      }
    }

    const block = create(this.doc, 'div', 'management-attention')
    block.dataset.role = 'management-attention'
    block.append(create(this.doc, 'h2', undefined, '待处理'))
    if (items.length === 0) {
      const loading = this.loadingTabs.has('overview') && !this.hasAnyData('overview', cache)
      block.append(
        create(
          this.doc,
          'p',
          'management-empty',
          loading ? '正在检查…' : '暂无需要处理',
        ),
      )
    } else {
      for (const item of items) {
        const row = create(this.doc, 'div', 'management-attention-item')
        row.append(create(this.doc, 'span', 'management-attention-text', item.text))
        const button = createButton(
          this.doc,
          'management-attention',
          `前往${managementTabLabel(item.tab)}`,
        )
        button.dataset.tab = item.tab
        button.addEventListener('click', () => {
          this.activateTab(item.tab)
        })
        row.append(button)
        block.append(row)
      }
    }
    section.append(block)
  }

  private confirmAction(message: string): boolean {
    if (this.confirm !== undefined) return this.confirm(message)
    try {
      return this.doc.defaultView?.confirm(message) === true
    } catch {
      return false
    }
  }

  private renderPairResult(section: HTMLElement): void {
    if (this.pairResult === undefined) return
    const box = create(this.doc, 'div', 'management-pair-result')
    box.dataset.role = 'management-pair-result'
    box.append(create(this.doc, 'strong', undefined, '新设备配对码'))
    const expires = new Date(this.pairResult.expiresAtMs).toLocaleString()
    box.append(
      create(this.doc, 'div', 'admin-meta', `角色 ${this.pairResult.role} · 过期时间 ${expires}`),
    )
    box.append(create(this.doc, 'code', 'management-pair-code', this.pairResult.code))
    box.append(create(this.doc, 'div', 'admin-meta', this.pairResult.url))
    section.append(box)
  }

  private renderAccess(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '设备与访问'))
    section.append(
      create(
        this.doc,
        'p',
        'management-local-lock',
        this.access.canEditLocalOnly
          ? 'owner 模式：可生成配对码、撤销设备、重命名设备与查看 owner 有效角色；存储角色切换仍仅本机配置。'
          : '受管远程 admin：可查看并重命名设备与插件授权；配对、角色调整与撤销仅本机/owner 执行。',
      ),
    )
    const local = create(this.doc, 'div', 'management-local-actions')
    if (this.access.canEditLocalOnly) {
      const pair = createButton(this.doc, 'management-pair', '生成配对码')
      pair.dataset.localOperation = 'pair'
      pair.addEventListener('click', () => {
        void this.handlePair()
      })
      local.append(pair)
    } else {
      const pair = createButton(this.doc, 'management-local-only', '配对设备（仅本机）', {
        disabled: true,
        title: '仅本机 console/CLI 可用',
      })
      pair.dataset.localOperation = 'pair'
      const role = createButton(this.doc, 'management-local-only', '设置角色（仅本机）', {
        disabled: true,
        title: '仅本机 console/CLI 可用',
      })
      role.dataset.localOperation = 'devices.role'
      const revoke = createButton(this.doc, 'management-local-only', '撤销设备（仅本机）', {
        disabled: true,
        title: '仅本机 console/CLI 可用',
      })
      revoke.dataset.localOperation = 'devices.revoke'
      local.append(pair, role, revoke)
    }
    section.append(local)
    this.renderPairResult(section)

    const deviceData = cache.peek<{ devices: AdminDeviceInfo[] }>('devices')?.devices ?? []
    const devices = [...deviceData].sort((left, right) => {
      const leftOnline = left.online === true ? 1 : 0
      const rightOnline = right.online === true ? 1 : 0
      if (leftOnline !== rightOnline) return rightOnline - leftOnline
      return (right.lastSeenMs ?? 0) - (left.lastSeenMs ?? 0)
    })
    const devicesTitle = create(this.doc, 'h2', undefined, this.access.canEditLocalOnly ? '设备' : '设备（仅可重命名）')
    section.append(devicesTitle)
    if (devices.length === 0) {
      section.append(create(this.doc, 'p', 'management-empty', '无设备'))
    } else {
      const table = create(this.doc, 'table', 'admin-table')
      const head = create(this.doc, 'thead')
      const headRow = create(this.doc, 'tr')
      const columns = ['deviceId', 'name', 'role', 'effectiveRole', '状态/最后出现', 'revokedAtMs', '操作']
      for (const title of columns) {
        headRow.append(create(this.doc, 'th', undefined, title))
      }
      head.append(headRow)
      table.append(head)
      const tbody = create(this.doc, 'tbody')
      for (const device of devices) {
        const row = create(this.doc, 'tr', 'admin-device-row')
        row.dataset.deviceId = device.deviceId
        const cells = [
          device.deviceId,
          formatValue(device.name),
          formatValue(device.role),
          formatValue(device.effectiveRole ?? device.role),
          deviceStatusLabel(device),
          device.revokedAtMs !== undefined && device.revokedAtMs > 0 ? String(device.revokedAtMs) : '-',
        ]
        for (const value of cells) {
          row.append(create(this.doc, 'td', undefined, value))
        }
        const actions = create(this.doc, 'td')
        const rename = createButton(this.doc, 'management-device-rename', '重命名')
        rename.dataset.deviceId = device.deviceId
        rename.addEventListener('click', () => {
          void this.handleRename(device)
        })
        actions.append(rename)
        if (this.access.canEditLocalOnly && (device.revokedAtMs === undefined || device.revokedAtMs === 0)) {
          const revoke = createButton(this.doc, 'management-device-revoke', '撤销', {
            workspaceId: undefined,
          })
          revoke.dataset.deviceId = device.deviceId
          revoke.addEventListener('click', () => {
            void this.handleRevoke(device)
          })
          actions.append(revoke)
        }
        row.append(actions)
        tbody.append(row)
      }
      table.append(tbody)
      section.append(table)
    }

    const grants = cache.peek<AdminPluginGrantsListResult>('grants')
    this.renderGrants(section, grants)
  }

  private renderGrants(section: HTMLElement, data: AdminPluginGrantsListResult | undefined): void {
    const title = create(this.doc, 'h2', undefined, '插件权限（pluginGrants）')
    section.append(title)
    const grants = data?.grants ?? []
    if (grants.length === 0) {
      section.append(create(this.doc, 'p', 'management-empty', '暂无插件权限记录'))
    }
    for (const grant of grants) {
      const row = create(this.doc, 'div', 'admin-row admin-grant-row')
      row.dataset.pluginId = grant.pluginId
      row.dataset.workspaceId = grant.workspaceId
      row.textContent = `${grant.pluginId} @ ${grant.workspaceId} · scopes=${formatScopes(grant.scopes)}${
        grant.effectiveScopes !== undefined ? ` · effective=${formatScopes(grant.effectiveScopes)}` : ''
      }`
      section.append(row)
    }
    const form = create(this.doc, 'div', 'admin-card admin-grant-form')
    form.append(create(this.doc, 'div', 'admin-card-title', '设置插件权限'))
    const pluginField = create(this.doc, 'label', 'admin-field')
    pluginField.append(create(this.doc, 'span', undefined, 'pluginId'))
    const pluginInput = create(this.doc, 'input')
    pluginInput.type = 'text'
    pluginInput.dataset.role = 'management-grant-plugin'
    pluginInput.setAttribute('aria-label', 'pluginId')
    pluginField.append(pluginInput)
    form.append(pluginField)
    const workspaceField = create(this.doc, 'label', 'admin-field')
    workspaceField.append(create(this.doc, 'span', undefined, 'workspaceId'))
    const workspaceInput = create(this.doc, 'input')
    workspaceInput.type = 'text'
    workspaceInput.dataset.role = 'management-grant-workspace'
    workspaceInput.setAttribute('aria-label', 'workspaceId')
    workspaceField.append(workspaceInput)
    form.append(workspaceField)
    const scopeField = create(this.doc, 'div', 'admin-field admin-scope-list')
    scopeField.append(create(this.doc, 'span', undefined, 'scopes'))
    for (const scope of ADMIN_SCOPES) {
      const { wrapper } = createLabeledCheckbox(this.doc, 'admin-grant-scope', scope, false, { scope })
      scopeField.append(wrapper)
    }
    form.append(scopeField)
    const forceCheck = createLabeledCheckbox(this.doc, 'admin-grant-force', 'force', false)
    forceCheck.input.dataset.role = 'management-grant-force'
    form.append(forceCheck.wrapper)
    const setButton = createButton(this.doc, 'management-grant-set', '保存权限')
    setButton.addEventListener('click', () => {
      void this.handleGrantSet(form)
    })
    const actions = create(this.doc, 'div', 'admin-actions')
    actions.append(setButton)
    form.append(actions)
    section.append(form)
  }

  private async handlePair(): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    if (!this.confirmAction('生成一次性设备配对码？新设备将获得 owner 权限。')) return
    this.setError('access', undefined)
    try {
      this.pairResult = await this.client.pair()
      await Promise.all([this.cache.status(true), this.cache.devices(true)])
      this.renderTab('access')
    } catch (error) {
      if (!this.opened) return
      this.setError('access', `生成配对码失败：${describeError(error)}`)
      this.renderTab('access')
    }
  }

  private async handleRevoke(device: AdminDeviceInfo): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    if (!this.confirmAction(`撤销设备 ${device.deviceId}？这会立即关闭它的活跃连接。`)) return
    this.setError('access', undefined)
    try {
      await this.client.devicesRevoke(device.deviceId)
      await Promise.all([this.cache.status(true), this.cache.devices(true)])
      this.renderTab('access')
    } catch (error) {
      if (!this.opened) return
      this.setError('access', `撤销设备失败：${describeError(error)}`)
      this.renderTab('access')
    }
  }

  /** Prompt via the injected test seam, else the owner window's prompt. */
  private askPrompt(message: string, initial: string): string | null {
    if (this.prompt !== undefined) {
      try {
        return this.prompt(message, initial)
      } catch {
        return null
      }
    }
    const view = this.doc.defaultView
    if (view === null || typeof view.prompt !== 'function') return null
    try {
      return view.prompt(message, initial)
    } catch {
      return null
    }
  }

  private async handleRename(device: AdminDeviceInfo): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    const answer = this.askPrompt(
      `重命名设备 ${device.deviceId}（留空将清除显示名）`,
      device.name ?? '',
    )
    if (typeof answer !== 'string') return
    this.setError('access', undefined)
    try {
      await this.client.devicesRename(device.deviceId, answer)
    } catch (error) {
      if (!this.opened) return
      this.setError('access', `重命名设备失败：${describeError(error)}`)
      this.renderTab('access')
      return
    }
    try {
      await this.cache.devices(true)
    } catch (error) {
      if (!this.opened) return
      this.setError('access', `设备已重命名，但刷新设备列表失败：${describeError(error)}`)
      this.renderTab('access')
      return
    }
    if (!this.opened) return
    this.renderTab('access')
  }

  private async handleGrantSet(form: HTMLElement): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    const pluginInput = form.querySelector<HTMLInputElement>('[data-role="management-grant-plugin"]')
    const workspaceInput = form.querySelector<HTMLInputElement>('[data-role="management-grant-workspace"]')
    const forceInput = form.querySelector<HTMLInputElement>('[data-role="management-grant-force"]')
    const pluginId = pluginInput?.value.trim() ?? ''
    const workspaceId = workspaceInput?.value.trim() ?? ''
    if (pluginId === '' || workspaceId === '') {
      this.setError('access', '设置插件权限失败：pluginId 与 workspaceId 必填')
      this.renderTab('access')
      return
    }
    const scopes = Array.from(form.querySelectorAll<HTMLInputElement>('.admin-grant-scope'))
      .filter((input) => input.checked)
      .map((input) => input.dataset.scope)
      .filter((scope): scope is string => scope !== undefined)
    this.setError('access', undefined)
    try {
      const result: AdminPluginGrantsSetResult = await this.client.pluginGrantsSet({
        pluginId,
        workspaceId,
        scopes,
        ...(forceInput?.checked === true ? { force: true } : {}),
      })
      const warnings = result.warnings ?? []
      if (warnings.length > 0) this.setError('access', `插件权限已保存，但有警告：${warnings.join('；')}`)
      await Promise.all([this.cache.status(true), this.cache.grants(true)])
      this.renderTab('access')
    } catch (error) {
      if (!this.opened) return
      this.setError('access', `设置插件权限失败：${describeError(error)}`)
      this.renderTab('access')
    }
  }

  private renderWorkspaces(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '工作区'))
    section.append(
      create(
        this.doc,
        'p',
        'management-local-lock',
        this.access.canEditLocalOnly
          ? 'owner 模式：可创建/删除工作区、设置默认与修改根路径；force 会重载 fs/pty 并停止活跃实例。'
          : '受管远程 admin：可改已有工作区 label、scopes 与 enabled；创建/删除、设置默认与根路径仅本机/owner。',
      ),
    )
    const local = create(this.doc, 'div', 'management-local-actions')
    if (!this.access.canEditLocalOnly) {
      for (const [label, op] of [
        ['创建/删除工作区', 'workspaces.create'],
        ['设置默认工作区', 'workspaces.default'],
        ['修改 hostRoot', 'workspaces.root'],
      ] as const) {
        const button = createButton(this.doc, 'management-local-only', `${label}（仅本机）`, {
          disabled: true,
          title: '仅本机 console/CLI 可用',
        })
        button.dataset.localOperation = op
        local.append(button)
      }
      section.append(local)
    }
    const forceRow = create(this.doc, 'label', 'admin-check admin-force')
    const force = create(this.doc, 'input')
    force.type = 'checkbox'
    force.dataset.role = 'management-workspace-force'
    forceRow.append(force, create(this.doc, 'span', undefined, 'force（有活跃 fs/pty 实例时强制重载插件）'))
    section.append(forceRow)
    if (this.access.canEditLocalOnly) this.renderWorkspaceCreate(section)
    const workspaces = cache.peek<AdminWorkspacesListResult>('workspaces')?.workspaces ?? []
    if (workspaces.length === 0) {
      section.append(create(this.doc, 'p', 'management-empty', '无工作区'))
      return
    }
    for (const workspace of workspaces) section.append(this.renderWorkspace(section, workspace))
  }

  private scopeList(current: readonly string[]): string[] {
    const all: string[] = [...ADMIN_SCOPES]
    for (const scope of current) if (!all.includes(scope)) all.push(scope)
    return all
  }

  private renderWorkspace(section: HTMLElement, workspace: AdminWorkspaceInfo): HTMLElement {
    const row = create(this.doc, 'div', 'admin-card admin-workspace-row')
    row.dataset.workspaceId = workspace.workspaceId
    row.append(create(this.doc, 'div', 'admin-workspace-title', `${workspace.label}（${workspace.workspaceId}）`))
    row.append(
      create(
        this.doc,
        'div',
        'admin-meta admin-workspace-meta',
        `state=${workspace.state} · enabled=${workspace.enabled !== false} · default=${workspace.default === true}${
          workspace.legacy === true ? ' · legacy' : ''
        }`,
      ),
    )
    let rootInput: HTMLInputElement | undefined
    if (workspace.hostRoot !== undefined && this.access.canEditLocalOnly) {
      const rootField = create(this.doc, 'label', 'admin-field')
      rootField.append(create(this.doc, 'span', undefined, 'hostRoot'))
      rootInput = create(this.doc, 'input', 'admin-workspace-root')
      rootInput.type = 'text'
      rootInput.value = workspace.hostRoot
      rootInput.dataset.role = 'management-workspace-root'
      rootInput.setAttribute('aria-label', `${workspace.workspaceId} hostRoot`)
      rootField.append(rootInput)
      row.append(rootField)
    } else if (workspace.hostRoot !== undefined) {
      const root = create(this.doc, 'div', 'management-local-lock', '根路径：仅本机/owner 可见（不显示 hostRoot）')
      root.dataset.role = 'management-workspace-root-lock'
      row.append(root)
    }
    const labelField = create(this.doc, 'label', 'admin-field')
    labelField.append(create(this.doc, 'span', undefined, 'label'))
    const labelInput = create(this.doc, 'input', 'admin-workspace-label')
    labelInput.type = 'text'
    labelInput.value = workspace.label
    labelInput.setAttribute('aria-label', `${workspace.workspaceId} label`)
    labelField.append(labelInput)
    row.append(labelField)
    const scopeField = create(this.doc, 'div', 'admin-field admin-scope-list')
    scopeField.append(create(this.doc, 'span', undefined, 'scopes'))
    for (const scope of this.scopeList(workspace.scopes)) {
      const { wrapper } = createLabeledCheckbox(this.doc, 'admin-workspace-scope', scope, workspace.scopes.includes(scope), { scope })
      scopeField.append(wrapper)
    }
    row.append(scopeField)
    const enabledCheck = createLabeledCheckbox(this.doc, 'admin-workspace-enabled', 'enabled', workspace.enabled !== false)
    row.append(enabledCheck.wrapper)
    const actions = create(this.doc, 'div', 'admin-actions')
    const save = createButton(this.doc, 'management-workspace-save', '保存工作区', {
      workspaceId: workspace.workspaceId,
    })
    save.addEventListener('click', () => {
      void this.handleWorkspaceSave(section, row, workspace)
    })
    actions.append(save)
    if (this.access.canEditLocalOnly) {
      if (workspace.default !== true) {
        const setDefault = createButton(this.doc, 'management-workspace-set-default', '设为默认', {
          workspaceId: workspace.workspaceId,
        })
        setDefault.addEventListener('click', () => {
          void this.handleWorkspaceDefault(workspace)
        })
        actions.append(setDefault)
      }
      const remove = createButton(this.doc, 'management-workspace-remove', '删除工作区', {
        workspaceId: workspace.workspaceId,
      })
      remove.addEventListener('click', () => {
        void this.handleWorkspaceRemove(workspace)
      })
      actions.append(remove)
    }
    row.append(actions)
    return row
  }

  private renderWorkspaceCreate(section: HTMLElement): void {
    const form = create(this.doc, 'div', 'admin-card management-workspace-create')
    form.append(create(this.doc, 'div', 'admin-card-title', '创建工作区'))
    const fields: Array<[string, string, string]> = [
      ['workspaceId', 'management-workspace-create-id', ''],
      ['label', 'management-workspace-create-label', ''],
      ['root', 'management-workspace-create-root', ''],
    ]
    for (const [label, role, initial] of fields) {
      const field = create(this.doc, 'label', 'admin-field')
      field.append(create(this.doc, 'span', undefined, label))
      const input = create(this.doc, 'input')
      input.type = 'text'
      input.value = initial
      input.dataset.role = role
      input.setAttribute('aria-label', label)
      field.append(input)
      form.append(field)
    }
    const scopes = create(this.doc, 'div', 'admin-field admin-scope-list')
    scopes.append(create(this.doc, 'span', undefined, 'scopes'))
    for (const scope of ADMIN_SCOPES) {
      const { wrapper } = createLabeledCheckbox(this.doc, 'management-workspace-create-scope', scope, scope === 'fs.read' || scope === 'pty.exec', { scope })
      scopes.append(wrapper)
    }
    form.append(scopes)
    const createButtonEl = createButton(this.doc, 'management-workspace-create-submit', '创建工作区')
    createButtonEl.addEventListener('click', () => {
      void this.handleWorkspaceCreate(form)
    })
    form.append(createButtonEl)
    section.append(form)
  }

  private async handleWorkspaceCreate(form: HTMLElement): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    const workspaceId = form.querySelector<HTMLInputElement>('[data-role="management-workspace-create-id"]')?.value.trim() ?? ''
    const label = form.querySelector<HTMLInputElement>('[data-role="management-workspace-create-label"]')?.value.trim() ?? ''
    const root = form.querySelector<HTMLInputElement>('[data-role="management-workspace-create-root"]')?.value.trim() ?? ''
    if (workspaceId === '' || label === '' || root === '') {
      this.setError('workspaces', '创建工作区失败：workspaceId、label 与 root 必填')
      this.renderTab('workspaces')
      return
    }
    const scopes = Array.from(form.querySelectorAll<HTMLInputElement>('.management-workspace-create-scope'))
      .filter((input) => input.checked)
      .map((input) => input.dataset.scope)
      .filter((scope): scope is string => scope !== undefined)
    const forceInput = this.sectionEls.get('workspaces')?.querySelector<HTMLInputElement>('[data-role="management-workspace-force"]')
    this.setError('workspaces', undefined)
    try {
      await this.client.workspacesCreate({
        workspaceId,
        label,
        root,
        scopes,
        ...(forceInput?.checked === true ? { force: true } : {}),
      })
      await Promise.all([this.cache.status(true), this.cache.workspaces(true)])
      this.renderTab('workspaces')
    } catch (error) {
      if (!this.opened) return
      this.setError('workspaces', `创建工作区失败：${describeError(error)}`)
      this.renderTab('workspaces')
    }
  }

  private async handleWorkspaceDefault(workspace: AdminWorkspaceInfo): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    if (!this.confirmAction(`把工作区 ${workspace.workspaceId} 设为默认？`)) return
    const forceInput = this.sectionEls.get('workspaces')?.querySelector<HTMLInputElement>('[data-role="management-workspace-force"]')
    this.setError('workspaces', undefined)
    try {
      await this.client.workspacesSetDefault({
        workspaceId: workspace.workspaceId,
        ...(forceInput?.checked === true ? { force: true } : {}),
      })
      await Promise.all([this.cache.status(true), this.cache.workspaces(true)])
      this.renderTab('workspaces')
    } catch (error) {
      if (!this.opened) return
      this.setError('workspaces', `设置默认工作区失败：${describeError(error)}`)
      this.renderTab('workspaces')
    }
  }

  private async handleWorkspaceRemove(workspace: AdminWorkspaceInfo): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    if (
      !this.confirmAction(
        `删除工作区 ${workspace.workspaceId}？只删除注册表项，不删除文件；活跃实例可能按 force 语义处理。`,
      )
    ) {
      return
    }
    const forceInput = this.sectionEls.get('workspaces')?.querySelector<HTMLInputElement>('[data-role="management-workspace-force"]')
    this.setError('workspaces', undefined)
    try {
      await this.client.workspacesRemove({
        workspaceId: workspace.workspaceId,
        ...(forceInput?.checked === true ? { force: true } : {}),
      })
      await Promise.all([this.cache.status(true), this.cache.workspaces(true)])
      this.renderTab('workspaces')
    } catch (error) {
      if (!this.opened) return
      this.setError('workspaces', `删除工作区失败：${describeError(error)}`)
      this.renderTab('workspaces')
    }
  }

  private async handleWorkspaceSave(section: HTMLElement, row: HTMLElement, workspace: AdminWorkspaceInfo): Promise<void> {
    if (!this.opened || this.cache === undefined) return
    const labelInput = row.querySelector<HTMLInputElement>('.admin-workspace-label')
    const enabledInput = row.querySelector<HTMLInputElement>('.admin-workspace-enabled')
    const rootInput = row.querySelector<HTMLInputElement>('.admin-workspace-root')
    const forceInput = section.querySelector<HTMLInputElement>('[data-role="management-workspace-force"]')
    const scopes = Array.from(row.querySelectorAll<HTMLInputElement>('.admin-workspace-scope'))
      .filter((input) => input.checked)
      .map((input) => input.dataset.scope)
      .filter((scope): scope is string => scope !== undefined)
    const root = rootInput?.value
    if (
      root !== undefined &&
      root !== workspace.hostRoot &&
      !this.confirmAction(`修改工作区 ${workspace.workspaceId} 的根路径为 ${root || '(空)'}？活跃实例将按 force 语义处理。`)
    ) {
      return
    }
    const params: AdminWorkspaceUpdateParams = {
      workspaceId: workspace.workspaceId,
      ...(labelInput !== null ? { label: labelInput.value } : {}),
      scopes,
      ...(enabledInput !== null ? { enabled: enabledInput.checked } : {}),
      ...(root !== undefined && root !== workspace.hostRoot ? { root } : {}),
      ...(forceInput?.checked === true ? { force: true } : {}),
    }
    this.setError('workspaces', undefined)
    try {
      await this.client.workspacesUpdate(params)
      await Promise.all([this.cache.status(true), this.cache.workspaces(true)])
      this.renderTab('workspaces')
    } catch (error) {
      if (!this.opened) return
      this.setError('workspaces', `更新工作区失败：${describeError(error)}`)
      this.renderTab('workspaces')
    }
  }

  private renderApps(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '应用'))
    if (this.webapps === undefined) {
      section.append(create(this.doc, 'p', 'management-hint', '当前连接未提供 webapp.v1，无法读取应用列表。'))
      return
    }
    const apps = cache.peek<WebappListResult>('webapps')?.apps ?? []
    const plugins = cache.peek<AdminPluginsListResult>('plugins')?.plugins ?? []
    if (apps.length === 0) {
      section.append(create(this.doc, 'p', 'management-empty', '当前没有已注册 Web 应用'))
    }
    for (const app of apps) {
      const row = create(this.doc, 'div', 'management-app-row')
      row.dataset.appId = app.appId
      const plugin = plugins.find((item) => item.pluginId === app.pluginId)
      row.append(create(this.doc, 'strong', undefined, app.name !== '' ? app.name : app.appId))
      row.append(create(this.doc, 'span', 'management-app-state', `appId=${app.appId} · pluginId=${app.pluginId} · state=${app.state}`))
      row.append(
        create(
          this.doc,
          'span',
          'management-app-state',
          plugin === undefined ? '插件状态：未在列表中' : `插件健康：${plugin.healthy === true ? '是' : '否'} · 启用：${plugin.enabled === true ? '是' : '否'}`,
        ),
      )
      section.append(row)
    }
    section.append(
      create(
        this.doc,
        'p',
        'management-hint',
        '应用详情/认证信息不在此显示；cookie、DSH secret、仓库私钥与宿主路径不会进入管理 DOM。',
      ),
    )
  }

  private renderTasks(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '任务'))
    const jobs = cache.peek<AdminJobsListResult>('jobs')?.jobs ?? []
    if (jobs.length === 0) {
      section.append(create(this.doc, 'p', 'management-empty', '暂无操作任务'))
    } else {
      for (const job of jobs) {
        const row = create(this.doc, 'div', 'management-job-row')
        row.dataset.operationId = job.operationId
        row.dataset.state = job.state
        row.textContent = formatOperation(job)
        section.append(row)
      }
    }

    section.append(create(this.doc, 'h2', undefined, '下载任务'))
    const downloads = cache.peek<WebtaskListResult>('webtaskJobs')?.jobs
    if (this.webtask === undefined) {
      section.append(
        create(
          this.doc,
          'p',
          'management-hint',
          '当前服务端未提供 webtask.v1 能力，仅显示插件任务。',
        ),
      )
    } else if (downloads === undefined) {
      if (this.loadingTabs.has('tasks')) {
        section.append(create(this.doc, 'p', 'management-hint', '正在加载下载任务…'))
      }
    } else if (downloads.length === 0) {
      section.append(create(this.doc, 'p', 'management-empty', '暂无下载任务'))
    } else {
      for (const job of downloads) {
        const row = create(this.doc, 'div', 'management-job-row management-download-row')
        row.dataset.jobId = job.jobId
        row.dataset.state = job.state
        row.textContent = formatDownloadJob(job)
        if (isWebtaskActiveState(job.state)) {
          const cancel = createButton(this.doc, 'management-webtask-cancel', '取消下载')
          cancel.dataset.jobId = job.jobId
          cancel.addEventListener('click', () => {
            void this.handleWebtaskCancel(job.jobId)
          })
          row.append(cancel)
        }
        if (isWebtaskRetryableJob(job.state, job.retryable)) {
          const retry = createButton(this.doc, 'management-webtask-retry', '重试')
          retry.dataset.jobId = job.jobId
          retry.addEventListener('click', () => {
            void this.handleWebtaskRetry(job.jobId)
          })
          row.append(retry)
        }
        section.append(row)
      }
    }
    section.append(create(this.doc, 'p', 'management-hint', '任务与插件 tab 的“任务”共用同一 jobs.list 缓存。'))
  }

  private async handleWebtaskRetry(jobId: string): Promise<void> {
    if (!this.opened || this.cache === undefined || this.webtask === undefined) return
    this.setError('tasks', undefined)
    try {
      await this.webtask.retry(jobId)
    } catch (error) {
      if (!this.opened) return
      this.setError('tasks', `重试下载任务失败：${describeError(error)}`)
      this.renderTab('tasks')
      return
    }
    try {
      await this.cache.webtaskJobs(true)
    } catch (error) {
      if (!this.opened) return
      this.setError('tasks', `下载任务已重试，但刷新下载任务列表失败：${describeError(error)}`)
      this.renderTab('tasks')
      return
    }
    if (!this.opened) return
    this.renderTab('tasks')
  }

  private async handleWebtaskCancel(jobId: string): Promise<void> {
    if (!this.opened || this.cache === undefined || this.webtask === undefined) return
    this.setError('tasks', undefined)
    try {
      await this.webtask.cancel(jobId)
    } catch (error) {
      if (!this.opened) return
      this.setError('tasks', `取消下载任务失败：${describeError(error)}`)
      this.renderTab('tasks')
      return
    }
    try {
      await this.cache.webtaskJobs(true)
    } catch (error) {
      if (!this.opened) return
      this.setError('tasks', `下载任务已取消，但刷新下载任务列表失败：${describeError(error)}`)
      this.renderTab('tasks')
      return
    }
    if (!this.opened) return
    this.renderTab('tasks')
  }

  private renderDiagnostics(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '诊断'))
    const status = cache.peek<AdminStatusResult>('status')
    const plugins = cache.peek<AdminPluginsListResult>('plugins')?.plugins ?? []
    if (status === undefined) {
      section.append(create(this.doc, 'p', 'management-empty', '尚未加载状态'))
    } else {
      const rows: Array<[string, string]> = [
        ['ready', String(status.ready)],
        ['revision', String(status.revision)],
        ['sessionId', formatValue(status.sessionId)],
        ['插件', `${plugins.length}（健康 ${plugins.filter((plugin) => plugin.healthy === true).length}）`],
        ['实例', String(status.instances.total)],
        ['设备', `total=${status.devices.total} admin=${status.devices.admin} revoked=${status.devices.revoked}`],
        ['jobs.running', String(status.jobs.running)],
      ]
      for (const [label, value] of rows) {
        const row = create(this.doc, 'div', 'admin-meta admin-status-row')
        row.append(create(this.doc, 'strong', undefined, `${label}: `), this.doc.createTextNode(value))
        section.append(row)
      }
    }
    this.renderNetwork(section)
    this.renderAudit(section, cache)
    section.append(
      create(this.doc, 'p', 'management-hint', '浏览器不执行 shell。诊断命令请在本机终端执行。'),
    )
    const command = create(this.doc, 'div', 'management-diag-command')
    command.append(create(this.doc, 'code', undefined, 'platform doctor'))
    const copy = createButton(this.doc, 'management-copy-doctor', '复制命令')
    copy.addEventListener('click', () => {
      void this.copyDiagnostics()
    })
    command.append(copy)
    section.append(command)
  }

  /**
   * Local connection metrics plus read-only server counters and active-ping
   * RTT. All values are text nodes; a provider failure is isolated inside this
   * block so the rest of diagnostics stays usable.
   */
  private renderNetwork(section: HTMLElement): void {
    const network = create(this.doc, 'section', 'management-network')
    network.dataset.role = 'network-section'
    section.append(network)
    network.append(create(this.doc, 'h2', undefined, '网络连接'))
    if (this.network === undefined) {
      network.append(
        create(this.doc, 'p', 'management-empty', '网络状态不可用：当前连接未提供网络指标。'),
      )
      return
    }

    let snapshot: NetworkSnapshot | undefined
    try {
      snapshot = this.network.snapshot()
    } catch (error) {
      network.append(
        create(
          this.doc,
          'p',
          'management-empty',
          `读取本端网络状态失败：${describeError(error)}`,
        ),
      )
    }
    if (snapshot !== undefined) {
      appendMetaRow(this.doc, network, '连接状态', snapshot.status)
      appendMetaRow(this.doc, network, '会话', formatValue(snapshot.sessionId))
      appendMetaRow(this.doc, network, '连接时长', formatDurationMs(snapshot.durationMs))
      if (snapshot.connectedAt !== undefined) {
        appendMetaRow(this.doc, network, '连接时间', formatLocalTime(snapshot.connectedAt))
      }
      appendMetaRow(this.doc, network, '重连次数', String(snapshot.reconnectCount))
      appendMetaRow(
        this.doc,
        network,
        '最近错误',
        snapshot.lastError === undefined
          ? '无'
          : `${snapshot.lastError.code}: ${snapshot.lastError.message}`,
      )
      appendMetaRow(
        this.doc,
        network,
        '本端流量',
        `入 ${snapshot.stats.bytesIn} 字节 / ${snapshot.stats.framesIn} 帧；出 ${snapshot.stats.bytesOut} 字节 / ${snapshot.stats.framesOut} 帧`,
      )
    }

    this.renderNetworkServer(network, snapshot)
    this.renderNetworkPing(network, snapshot)
    network.append(
      create(this.doc, 'p', 'management-hint', '应用层 WSS ping，不含 Tailscale 路径信息。'),
    )
    const actions = create(this.doc, 'div', 'management-local-actions')
    const pingButton = createButton(
      this.doc,
      'network-ping',
      this.networkPingInFlight ? '测试中…' : '延迟测试（5 次）',
    )
    pingButton.addEventListener('click', () => {
      this.startNetworkPing()
    })
    const refreshButton = createButton(this.doc, 'network-refresh', '刷新网络状态')
    refreshButton.addEventListener('click', () => {
      this.refreshNetwork()
    })
    actions.append(pingButton, refreshButton)
    network.append(actions)
  }

  private renderNetworkServer(
    parent: HTMLElement,
    snapshot: NetworkSnapshot | undefined,
  ): void {
    parent.append(create(this.doc, 'h3', undefined, '服务器当前连接'))
    if (this.networkServerError !== undefined) {
      const error = create(
        this.doc,
        'div',
        'management-tab-error management-network-error',
        `服务器连接状态加载失败：${this.networkServerError}`,
      )
      error.setAttribute('role', 'alert')
      parent.append(error)
    }
    if (this.networkLoading) {
      parent.append(
        create(this.doc, 'p', 'management-hint', '正在加载服务器连接状态…'),
      )
    }
    const server = this.networkServerStatus ?? snapshot?.serverStatus
    if (server === undefined) {
      if (!this.networkLoading && this.networkServerError === undefined) {
        parent.append(
          create(this.doc, 'p', 'management-empty', '尚未加载服务器连接状态'),
        )
      }
      return
    }
    const rows: Array<[string, string]> = [
      ['connectionId', server.connectionId],
      ['duration', formatDurationMs(server.durationMs)],
      ['rx/tx', `rx ${server.rxBytes} 字节 · tx ${server.txBytes} 字节`],
      ['frames', `rx ${server.rxFrames} · tx ${server.txFrames}`],
      ['requests', String(server.requests)],
      [
        'streams',
        `入 ${server.streamInBytes} 字节 · 出 ${server.streamOutBytes} 字节`,
      ],
      ['serverTime', `${server.serverTimeMs}（${formatLocalTime(server.serverTimeMs)}）`],
    ]
    for (const [label, value] of rows) appendMetaRow(this.doc, parent, label, value)
  }

  private renderNetworkPing(
    parent: HTMLElement,
    snapshot: NetworkSnapshot | undefined,
  ): void {
    parent.append(create(this.doc, 'h3', undefined, '延迟测试'))
    if (this.networkPingError !== undefined) {
      const error = create(
        this.doc,
        'div',
        'management-tab-error management-network-error',
        `Ping 失败：${this.networkPingError}`,
      )
      error.setAttribute('role', 'alert')
      parent.append(error)
    }
    if (this.networkPingInFlight) {
      parent.append(create(this.doc, 'p', 'management-hint', '正在 ping 服务器…'))
    }
    const summary = this.networkPingResult ?? snapshot?.ping
    if (summary === undefined) {
      parent.append(create(this.doc, 'p', 'management-empty', '尚未 ping'))
      return
    }
    const last = summary.samplesMs[summary.samplesMs.length - 1]
    appendMetaRow(this.doc, parent, '最近', formatPingMs(last))
    appendMetaRow(this.doc, parent, '平均', formatPingMs(summary.avg))
    appendMetaRow(this.doc, parent, '最小', formatPingMs(summary.min))
    appendMetaRow(this.doc, parent, '最大', formatPingMs(summary.max))
    appendMetaRow(this.doc, parent, 'jitter', formatPingMs(summary.jitterMs))
    appendMetaRow(this.doc, parent, 'lost', `${summary.lost}/${summary.count}`)
    appendMetaRow(this.doc, parent, '样本', String(summary.samplesMs.length))
  }

  /**
   * Recent management operations timeline. Events are rendered in server
   * order (newest first) and only ever as text nodes, so no server-provided
   * value can become markup. The audit failure is local to this block.
   */
  private renderAudit(section: HTMLElement, cache: AdminCache): void {
    section.append(create(this.doc, 'h2', undefined, '最近管理操作'))
    const timeline = create(this.doc, 'div', 'management-audit-timeline')
    timeline.dataset.role = 'management-audit-timeline'
    section.append(timeline)

    if (this.auditError !== undefined) {
      const error = create(
        this.doc,
        'div',
        'management-tab-error management-audit-error',
        `最近管理操作加载失败：${this.auditError}`,
      )
      error.setAttribute('role', 'alert')
      timeline.append(error)
      return
    }

    const audit = cache.peek<AdminAuditListResult>('audit')
    if (audit === undefined) {
      timeline.append(
        create(
          this.doc,
          'p',
          this.auditLoading ? 'management-hint' : 'management-empty',
          this.auditLoading ? '正在加载管理操作…' : '暂无管理操作',
        ),
      )
      return
    }
    if (audit.events.length === 0) {
      timeline.append(create(this.doc, 'p', 'management-empty', '暂无管理操作'))
      return
    }
    for (const event of audit.events) {
      const row = create(this.doc, 'div', 'management-audit-event')
      row.dataset.op = event.op
      row.textContent = formatAuditEvent(event)
      timeline.append(row)
    }
  }

  private async copyDiagnostics(): Promise<void> {
    try {
      if (typeof navigator !== 'undefined' && navigator.clipboard !== undefined) {
        await navigator.clipboard.writeText('platform doctor')
      }
    } catch {
      // Copy is best effort; the command remains visible/selectable.
    }
  }

  private canEditPluginSettings(): boolean {
    return (
      this.access.canEditLocalOnly ||
      (this.access.mode === 'owner' && this.access.enabled)
    )
  }

  private renderConfigIfCurrent(): void {
    if (this.opened && this.tab === 'config') this.renderTab('config')
  }

  /**
   * Load the effective plugin settings. Only owner/local management may call
   * this operation; managed viewers keep the locked explanation and never send
   * pluginSettings.* requests. Every response is guarded by overlay generation
   * and a per-load token so late responses cannot touch a closed/switched DOM.
   */
  private startPluginSettingsLoad(): void {
    if (!this.opened || !this.canEditPluginSettings()) return
    if (this.pluginSettingsBusy !== undefined) return
    const generation = this.generation
    const token = ++this.pluginSettingsToken
    this.pluginSettingsLoading = true
    this.pluginSettingsError = undefined
    this.pluginSettingsNotice = undefined
    this.renderConfigIfCurrent()
    void (async () => {
      try {
        const result = await this.client.pluginSettingsGet()
        if (
          !this.opened ||
          generation !== this.generation ||
          token !== this.pluginSettingsToken ||
          this.tab !== 'config'
        ) {
          return
        }
        this.pluginSettings = copyPluginSettings(result.settings)
        this.pluginSettingsDraft = copyPluginSettings(result.settings)
      } catch (error) {
        if (
          !this.opened ||
          generation !== this.generation ||
          token !== this.pluginSettingsToken ||
          this.tab !== 'config'
        ) {
          return
        }
        this.pluginSettingsError = `加载配置失败：${describeError(error)}`
      } finally {
        if (
          !this.opened ||
          generation !== this.generation ||
          token !== this.pluginSettingsToken
        ) {
          return
        }
        this.pluginSettingsLoading = false
        this.renderConfigIfCurrent()
      }
    })()
  }

  private updatePluginSettingsDraft(mutate: (draft: AdminPluginSettings) => void): void {
    const source = this.pluginSettingsDraft ?? this.pluginSettings
    if (source === undefined) return
    const draft = copyPluginSettings(source)
    mutate(draft)
    this.pluginSettingsDraft = draft
  }

  private readPluginSettingsForm(section: HTMLElement): AdminPluginSettings {
    const input = (role: string): HTMLInputElement | null =>
      section.querySelector<HTMLInputElement>(`[data-role="${role}"]`)
    const sources: string[] = []
    for (const source of ADMIN_HOSTTERM_SOURCES) {
      if (input(`config-hostterm-${source}`)?.checked === true) sources.push(source)
    }
    return {
      hostterm: {
        enabled: input('config-hostterm-enabled')?.checked === true,
        sources,
      },
      codeServer: {
        workspace: input('config-codeserver-workspace')?.value ?? '',
        syncProfile: input('config-codeserver-sync-profile')?.checked === true,
        syncExtensions: input('config-codeserver-sync-extensions')?.checked === true,
        profileSource: input('config-codeserver-profile-source')?.value ?? '',
        extensionsSource: input('config-codeserver-extensions-source')?.value ?? '',
      },
    }
  }

  private async handleConfigSave(section: HTMLElement): Promise<void> {
    if (!this.opened || !this.canEditPluginSettings()) return
    if (this.pluginSettingsLoading || this.pluginSettingsBusy !== undefined) return
    if (this.pluginSettings === undefined) return
    const generation = this.generation
    const settings = this.readPluginSettingsForm(section)
    this.pluginSettingsDraft = copyPluginSettings(settings)
    this.pluginSettingsBusy = 'save'
    this.pluginSettingsError = undefined
    this.pluginSettingsNotice = undefined
    this.renderConfigIfCurrent()
    try {
      const result = await this.client.pluginSettingsUpdate(settings)
      if (!this.opened || generation !== this.generation) return
      this.pluginSettings = copyPluginSettings(result.settings)
      this.pluginSettingsDraft = copyPluginSettings(result.settings)
      this.pluginSettingsNotice = `已保存；restartRequired=${String(result.restartRequired)}。重启 platform.service 后生效。`
    } catch (error) {
      if (!this.opened || generation !== this.generation) return
      this.pluginSettingsError = `保存配置失败：${describeError(error)}`
    } finally {
      if (!this.opened || generation !== this.generation) return
      this.pluginSettingsBusy = undefined
      this.renderConfigIfCurrent()
    }
  }

  private async handleConfigReset(): Promise<void> {
    if (!this.opened || !this.canEditPluginSettings()) return
    if (this.pluginSettingsLoading || this.pluginSettingsBusy !== undefined) return
    if (this.pluginSettings === undefined) return
    if (
      !this.confirmAction(
        '恢复 config.toml 中的插件配置并删除 stateDir 覆盖文件？此操作在重启 platform.service 后生效。',
      )
    ) {
      return
    }
    const generation = this.generation
    this.pluginSettingsBusy = 'reset'
    this.pluginSettingsError = undefined
    this.pluginSettingsNotice = undefined
    this.renderConfigIfCurrent()
    try {
      const result = await this.client.pluginSettingsReset()
      if (!this.opened || generation !== this.generation) return
      this.pluginSettings = copyPluginSettings(result.settings)
      this.pluginSettingsDraft = copyPluginSettings(result.settings)
      this.pluginSettingsNotice = `已恢复 config.toml 配置；restartRequired=${String(result.restartRequired)}。重启 platform.service 后生效。`
    } catch (error) {
      if (!this.opened || generation !== this.generation) return
      this.pluginSettingsError = `恢复配置失败：${describeError(error)}`
    } finally {
      if (!this.opened || generation !== this.generation) return
      this.pluginSettingsBusy = undefined
      this.renderConfigIfCurrent()
    }
  }

  private pluginSettingsCheckbox(
    role: string,
    label: string,
    checked: boolean,
    disabled: boolean,
    onChange: (checked: boolean) => void,
  ): { wrapper: HTMLLabelElement; input: HTMLInputElement } {
    const { wrapper, input } = createLabeledCheckbox(this.doc, role, label, checked, { role })
    input.name = role
    input.dataset.role = role
    input.disabled = disabled
    input.addEventListener('change', () => onChange(input.checked))
    return { wrapper, input }
  }

  private pluginSettingsTextField(
    role: string,
    label: string,
    value: string,
    disabled: boolean,
    onInput: (value: string) => void,
  ): HTMLElement {
    const field = create(this.doc, 'label', 'admin-field')
    field.append(create(this.doc, 'span', undefined, label))
    const input = create(this.doc, 'input', role)
    input.type = 'text'
    input.name = role
    input.dataset.role = role
    input.value = value
    input.disabled = disabled
    input.addEventListener('input', () => onInput(input.value))
    field.append(input)
    return field
  }

  private renderConfigLockRows(section: HTMLElement): void {
    for (const [label, reason] of [
      ['仓库 URL / 公钥（[[pluginRepos]]）', '仅本机配置；不显示私钥或密钥内容'],
      ['远程管理（[admin] remote）', '仅本机配置；当前连接是否开启以 welcome/admin capability 为准'],
      ['DSH（[dsh] attach/launch/secret_file）', '仅本机配置；不显示 DSH secret 或 cookie'],
      ['code-server（[code-server]）', '仅本机配置；需外部二进制和独立 Serve 端口'],
    ] as const) {
      const row = create(this.doc, 'div', 'management-lock-row')
      row.append(create(this.doc, 'span', undefined, label), create(this.doc, 'span', 'management-local-lock', reason))
      section.append(row)
    }
  }

  private renderConfig(section: HTMLElement): void {
    section.append(create(this.doc, 'h2', undefined, '配置'))
    if (!this.canEditPluginSettings()) {
      section.append(
        create(
          this.doc,
          'p',
          'management-local-lock',
          this.access.mode === 'owner'
            ? 'owner 模式当前连接缺少配置编辑权限；配置页只读，不读取仓库密钥或 token。'
            : '受管远程 admin：仓库/公钥、[admin] remote、[dsh] 与 [code-server] 配置仅本机 console/配置文件可编辑；当前配置页只读。',
        ),
      )
      this.renderConfigLockRows(section)
      return
    }

    section.append(
      create(
        this.doc,
        'p',
        'management-hint',
        'owner 模式：可编辑以下有限的非秘密插件配置；仓库/公钥、[admin] remote、DSH 与 code-server 的认证/秘密/监听仍仅本机配置。',
      ),
    )
    const container = create(this.doc, 'div', 'admin-card management-plugin-settings')
    container.dataset.role = 'config-plugin-settings'
    container.append(create(this.doc, 'div', 'admin-card-title', '可编辑插件配置（owner/local）'))
    container.append(
      create(
        this.doc,
        'p',
        'management-hint',
        '保存到 stateDir 覆盖文件；重启 platform.service 后生效；不显示/修改秘密和仓库信任根。',
      ),
    )
    if (this.pluginSettingsLoading) {
      const loading = create(this.doc, 'p', 'management-hint', '正在加载配置…')
      loading.dataset.role = 'config-loading'
      container.append(loading)
    }
    if (this.pluginSettingsError !== undefined) {
      const error = create(this.doc, 'div', 'management-tab-error', this.pluginSettingsError)
      error.setAttribute('role', 'alert')
      error.dataset.role = 'config-error'
      container.append(error)
    }
    if (this.pluginSettingsNotice !== undefined) {
      const result = create(this.doc, 'div', 'management-notice', this.pluginSettingsNotice)
      result.dataset.role = 'config-result'
      result.append(
        create(
          this.doc,
          'div',
          'admin-meta',
          '重启命令（复制后在本机执行，不会自动执行）：',
        ),
      )
      const command = create(
        this.doc,
        'code',
        'management-command',
        'systemctl --user restart platform.service',
      )
      command.dataset.role = 'config-restart-command'
      result.append(command)
      container.append(result)
    }

    const loaded = this.pluginSettings !== undefined
    const disabled =
      this.pluginSettingsLoading || this.pluginSettingsBusy !== undefined || !loaded
    const settings = this.pluginSettingsDraft ?? this.pluginSettings ?? emptyPluginSettings()

    const hostterm = create(this.doc, 'fieldset', 'admin-field management-plugin-settings-group')
    hostterm.append(create(this.doc, 'legend', undefined, 'Hostterm'))
    hostterm.append(
      this.pluginSettingsCheckbox(
        'config-hostterm-enabled',
        '启用 Hostterm',
        settings.hostterm.enabled,
        disabled,
        (checked) =>
          this.updatePluginSettingsDraft((draft) => {
            draft.hostterm.enabled = checked
          }),
      ).wrapper,
    )
    const sourceList = create(this.doc, 'div', 'admin-field admin-scope-list')
    sourceList.append(create(this.doc, 'span', undefined, '采集来源'))
    for (const source of ADMIN_HOSTTERM_SOURCES) {
      sourceList.append(
        this.pluginSettingsCheckbox(
          `config-hostterm-${source}`,
          source,
          settings.hostterm.sources.includes(source),
          disabled,
          (checked) =>
            this.updatePluginSettingsDraft((draft) => {
              const selected = new Set(draft.hostterm.sources)
              if (checked) selected.add(source)
              else selected.delete(source)
              draft.hostterm.sources = ADMIN_HOSTTERM_SOURCES.filter((item) =>
                selected.has(item),
              )
            }),
        ).wrapper,
      )
    }
    hostterm.append(sourceList)
    container.append(hostterm)

    const codeServer = create(this.doc, 'fieldset', 'admin-field management-plugin-settings-group')
    codeServer.append(create(this.doc, 'legend', undefined, 'code-server'))
    codeServer.append(
      this.pluginSettingsTextField(
        'config-codeserver-workspace',
        '工作区（空=使用默认工作区；绝对目录）',
        settings.codeServer.workspace,
        disabled,
        (value) =>
          this.updatePluginSettingsDraft((draft) => {
            draft.codeServer.workspace = value
          }),
      ),
      this.pluginSettingsCheckbox(
        'config-codeserver-sync-profile',
        '同步 profile',
        settings.codeServer.syncProfile,
        disabled,
        (checked) =>
          this.updatePluginSettingsDraft((draft) => {
            draft.codeServer.syncProfile = checked
          }),
      ).wrapper,
      this.pluginSettingsTextField(
        'config-codeserver-profile-source',
        'profileSource（同步 profile 时的绝对目录）',
        settings.codeServer.profileSource,
        disabled,
        (value) =>
          this.updatePluginSettingsDraft((draft) => {
            draft.codeServer.profileSource = value
          }),
      ),
      this.pluginSettingsCheckbox(
        'config-codeserver-sync-extensions',
        '同步扩展',
        settings.codeServer.syncExtensions,
        disabled,
        (checked) =>
          this.updatePluginSettingsDraft((draft) => {
            draft.codeServer.syncExtensions = checked
          }),
      ).wrapper,
      this.pluginSettingsTextField(
        'config-codeserver-extensions-source',
        'extensionsSource（同步扩展时的绝对目录）',
        settings.codeServer.extensionsSource,
        disabled,
        (value) =>
          this.updatePluginSettingsDraft((draft) => {
            draft.codeServer.extensionsSource = value
          }),
      ),
    )
    container.append(codeServer)

    const actions = create(this.doc, 'div', 'admin-actions')
    const save = createButton(this.doc, 'config-save', '保存配置', { disabled })
    save.dataset.role = 'config-save'
    save.name = 'config-save'
    save.addEventListener('click', () => {
      void this.handleConfigSave(section)
    })
    const reset = createButton(this.doc, 'config-reset', '恢复 config.toml', { disabled })
    reset.dataset.role = 'config-reset'
    reset.name = 'config-reset'
    reset.addEventListener('click', () => {
      void this.handleConfigReset()
    })
    const refresh = createButton(this.doc, 'config-refresh', '刷新配置', {
      disabled: this.pluginSettingsBusy !== undefined,
    })
    refresh.dataset.role = 'config-refresh'
    refresh.name = 'config-refresh'
    refresh.addEventListener('click', () => {
      this.startPluginSettingsLoad()
    })
    actions.append(save, reset, refresh)
    container.append(actions)
    section.append(container)

    section.append(
      create(
        this.doc,
        'p',
        'management-hint',
        '以下本机专属配置仍为只读，不在此显示秘密、仓库信任根、TLS 或监听。',
      ),
    )
    this.renderConfigLockRows(section)
  }
}
