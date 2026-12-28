import './plugin-center.css'
import type {
  AdminAvailablePlugin,
  AdminAvailableVersion,
  AdminClient,
  AdminJobsListResult,
  AdminOperation,
  AdminPluginInfo,
  AdminPluginOperationResult,
  AdminPluginsAvailableResult,
  AdminPluginsListResult,
  AdminStatusResult,
} from '../capabilities/admin'

export interface PluginCenterLoaders {
  status?: (force?: boolean) => Promise<AdminStatusResult>
  plugins?: (force?: boolean) => Promise<AdminPluginsListResult>
  available?: (force?: boolean) => Promise<AdminPluginsAvailableResult>
  jobs?: (force?: boolean) => Promise<AdminJobsListResult>
}

export interface PluginCenterOptions {
  client: AdminClient
  document: Document
  onClose?: () => void
  pollIntervalMs?: number
  loaders?: PluginCenterLoaders
  /** Embedded in ManagementCenter's plugins tab; no own overlay/Escape handler. */
  embedded?: boolean
  /** Optional confirmation hook for destructive plugin actions. */
  confirm?: (message: string) => boolean
  /** Notifies the containing ManagementCenter when a mutation needs reconnect. */
  onReconnectHint?: () => void
}

type PluginCenterTab = 'installed' | 'marketplace' | 'jobs'

interface PluginCenterData {
  status?: AdminStatusResult
  plugins?: AdminPluginsListResult
  available?: AdminPluginsAvailableResult
  jobs?: AdminJobsListResult
}

const DEFAULT_POLL_INTERVAL_MS = 250
const OPERATION_POLL_TIMEOUT_MS = 120_000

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


function formatPermissions(permissions: Record<string, unknown> | undefined): string {
  if (permissions === undefined) return '无'
  const keys = Object.keys(permissions)
  if (keys.length === 0) return '无'
  try {
    return JSON.stringify(permissions)
  } catch {
    return keys.join(', ')
  }
}

function formatScopes(scopes: readonly string[] | undefined): string {
  return scopes === undefined || scopes.length === 0 ? '无' : scopes.join(', ')
}

function formatObject(value: Record<string, unknown> | undefined): string {
  if (value === undefined) return '无'
  try {
    return JSON.stringify(value)
  } catch {
    return String(value)
  }
}

function compareSemver(a: string, b: string): number {
  const parse = (raw: string): { core: number[]; pre: string[] } => {
    const withoutBuild = raw.split('+', 1)[0] ?? ''
    const dash = withoutBuild.indexOf('-')
    const corePart = dash >= 0 ? withoutBuild.slice(0, dash) : withoutBuild
    const prePart = dash >= 0 ? withoutBuild.slice(dash + 1) : ''
    return {
      core: corePart.split('.').map((part) => {
        const n = Number.parseInt(part, 10)
        return Number.isFinite(n) ? n : 0
      }),
      pre: prePart === '' ? [] : prePart.split('.'),
    }
  }
  const left = parse(a)
  const right = parse(b)
  const length = Math.max(left.core.length, right.core.length)
  for (let i = 0; i < length; i += 1) {
    const l = left.core[i] ?? 0
    const r = right.core[i] ?? 0
    if (l !== r) return l < r ? -1 : 1
  }
  if (left.pre.length === 0 && right.pre.length === 0) return 0
  if (left.pre.length === 0) return 1
  if (right.pre.length === 0) return -1
  const preLength = Math.max(left.pre.length, right.pre.length)
  for (let i = 0; i < preLength; i += 1) {
    const l = left.pre[i]
    const r = right.pre[i]
    if (l === undefined) return -1
    if (r === undefined) return 1
    if (l === r) continue
    const ln = /^\d+$/.test(l) ? Number(l) : undefined
    const rn = /^\d+$/.test(r) ? Number(r) : undefined
    if (ln !== undefined && rn !== undefined) return ln < rn ? -1 : 1
    if (ln !== undefined) return -1
    if (rn !== undefined) return 1
    return l < r ? -1 : 1
  }
  return 0
}

function extensionModes(plugin: AdminAvailablePlugin): string[] {
  const modes = new Set<string>()
  for (const version of plugin.versions) {
    const ext = version.clientExtension
    if (ext !== undefined && typeof ext.mode === 'string' && ext.mode !== '') {
      modes.add(ext.mode)
    }
  }
  return [...modes]
}

function capabilityCount(plugin: AdminAvailablePlugin): number {
  const caps = new Set<string>()
  for (const version of plugin.versions) {
    for (const cap of version.capabilities ?? []) caps.add(cap)
  }
  return caps.size
}

/** Highest compatible version different from the installed active version. */
function updateTargetFor(
  availablePlugins: readonly AdminAvailablePlugin[],
  installed: AdminPluginInfo,
): { version: AdminAvailableVersion; repoId: string } | undefined {
  if (installed.builtin === true || installed.source === 'builtin') return undefined
  const active = installed.activeVersion ?? installed.version ?? ''
  const candidates: Array<{ version: AdminAvailableVersion; repoId: string }> = []
  for (const plugin of availablePlugins) {
    if (plugin.pluginId !== installed.pluginId) continue
    for (const version of plugin.versions) {
      if (version.compatible === false) continue
      if (version.version === active) continue
      candidates.push({ version, repoId: plugin.repoId })
    }
  }
  candidates.sort((a, b) => compareSemver(b.version.version, a.version.version))
  return candidates[0]
}

function formatOperation(operation: AdminOperation): string {
  const parts = [`操作 ${operation.operationId}：${operation.state}`]
  if (operation.op !== '') parts.push(`op=${operation.op}`)
  if (operation.phase !== undefined) parts.push(`phase=${operation.phase}`)
  if (operation.pluginId !== undefined) parts.push(`plugin=${operation.pluginId}`)
  if (operation.version !== undefined) parts.push(`version=${operation.version}`)
  if (operation.createdAtMs !== undefined) parts.push(`created=${operation.createdAtMs}`)
  if (operation.startedAtMs !== undefined) parts.push(`started=${operation.startedAtMs}`)
  if (operation.finishedAtMs !== undefined) parts.push(`finished=${operation.finishedAtMs}`)
  if (operation.errorCode !== undefined) {
    parts.push(
      operation.errorMessage !== undefined && operation.errorMessage !== ''
        ? `error=${operation.errorCode}: ${operation.errorMessage}`
        : `error=${operation.errorCode}`,
    )
  }
  return parts.join(' · ')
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
    disabled?: boolean
  } = {},
): HTMLButtonElement {
  const button = create(doc, 'button', undefined, text)
  button.type = 'button'
  button.dataset.action = action
  if (options.pluginId !== undefined) button.dataset.pluginId = options.pluginId
  if (options.version !== undefined) button.dataset.version = options.version
  if (options.repoId !== undefined) button.dataset.repoId = options.repoId
  if (options.disabled !== undefined) button.disabled = options.disabled
  return button
}

function createLabeledCheckbox(
  doc: Document,
  className: string,
  labelText: string,
  checked: boolean,
): { wrapper: HTMLLabelElement; input: HTMLInputElement } {
  const wrapper = create(doc, 'label', `plugin-center-check ${className}-wrapper`)
  const input = create(doc, 'input', className)
  input.type = 'checkbox'
  input.checked = checked
  wrapper.append(input, create(doc, 'span', undefined, labelText))
  return { wrapper, input }
}


/**
 * Wave 2 PWA Plugin Center: a dedicated full-screen overlay for installed
 * plugins, the trusted repository catalog and plugin jobs. It is not a layout
 * View and never stores state in LocalLayoutStore. All data comes from the
 * existing remote `platform.admin.v1` operations; every server string is
 * rendered with textContent.
 */
export class PluginCenter {
  private readonly client: AdminClient
  private readonly doc: Document
  private readonly onClose?: () => void
  private readonly pollIntervalMs: number
  private readonly loaders?: PluginCenterLoaders
  private readonly confirmFn?: (message: string) => boolean
  private readonly onReconnectHint?: () => void
  private embedded = false
  private embeddedContainer?: HTMLElement
  private active = true

  private overlay?: HTMLElement
  private body?: HTMLElement
  private errorEl?: HTMLElement
  private operationEl?: HTMLElement
  private reconnectEl?: HTMLElement
  private tabButtons: HTMLButtonElement[] = []
  private marketList?: HTMLElement
  private marketCount?: HTMLElement
  private marketRepoSelect?: HTMLSelectElement
  private keydownHandler?: (event: KeyboardEvent) => void

  private opened = false
  private disposed = false
  private generation = 0
  private refreshSeq = 0
  private loading = false
  private busy = false
  private data: PluginCenterData = {}
  private errors: string[] = []
  private tab: PluginCenterTab = 'installed'
  private marketSearch = ''
  private marketRepo = '*'
  private reconnectHint = false
  private operation?: AdminOperation
  private operationNote?: string
  private readonly timers = new Map<ReturnType<typeof setTimeout>, () => void>()

  constructor(options: PluginCenterOptions) {
    this.client = options.client
    this.doc = options.document
    this.onClose = options.onClose
    this.pollIntervalMs =
      options.pollIntervalMs !== undefined && options.pollIntervalMs >= 0
        ? options.pollIntervalMs
        : DEFAULT_POLL_INTERVAL_MS
    this.loaders = options.loaders
    this.confirmFn = options.confirm
    this.onReconnectHint = options.onReconnectHint
    this.embedded = options.embedded === true
  }

  get isOpen(): boolean {
    return this.opened
  }

  open(): void {
    this.beginOpen()
  }

  openEmbedded(container: HTMLElement): void {
    this.beginOpen(container)
  }

  private beginOpen(embeddedContainer?: HTMLElement): void {
    if (this.opened || this.disposed) return
    if (embeddedContainer !== undefined) this.embedded = true
    if (this.doc.body === null) {
      throw new Error('plugin center requires document.body')
    }
    this.opened = true
    this.generation++
    this.refreshSeq++
    this.data = {}
    this.errors = []
    this.tab = 'installed'
    this.marketSearch = ''
    this.marketRepo = '*'
    this.reconnectHint = false
    this.operation = undefined
    this.operationNote = undefined
    this.loading = true
    this.busy = false
    this.active = true

    const overlay = create(this.doc, 'div', 'plugin-center-overlay')
    overlay.dataset.role = 'plugin-center-overlay'
    overlay.setAttribute('role', 'dialog')
    overlay.setAttribute('aria-modal', 'true')
    overlay.setAttribute('aria-label', '插件中心')

    const panel = create(this.doc, 'div', 'plugin-center')
    const header = create(this.doc, 'div', 'plugin-center-header')
    header.append(create(this.doc, 'h1', undefined, '插件中心'))
    const actions = create(this.doc, 'div', 'plugin-center-header-actions')
    const refresh = createButton(this.doc, 'plugin-center-refresh', '刷新')
    refresh.addEventListener('click', () => {
      void this.refreshAll(true)
    })
    const close = createButton(this.doc, 'plugin-center-close', '关闭')
    close.addEventListener('click', () => {
      this.close()
    })
    actions.append(refresh, close)
    header.append(actions)
    panel.append(header)

    const banner = create(this.doc, 'div', 'plugin-center-trust-banner')
    banner.append(
      create(
        this.doc,
        'p',
        undefined,
        '仅使用本机配置的受信任 curated 签名仓库。P1 插件与 platformd 同 UID 运行，无 OS 沙箱；manifest 权限仅为声明，不等于系统限制。公共插件市场未开放（需要 OS 沙箱/独立 UID）。',
      ),
    )
    panel.append(banner)

    const tabs = create(this.doc, 'div', 'plugin-center-tabs')
    tabs.dataset.role = 'plugin-center-tabs'
    tabs.setAttribute('role', 'tablist')
    tabs.setAttribute('aria-label', '插件中心分区')
    this.tabButtons = []
    for (const [tab, label] of [
      ['installed', '已安装'],
      ['marketplace', '插件市场'],
      ['jobs', '任务'],
    ] as const) {
      const button = createButton(this.doc, 'plugin-center-tab', label)
      button.dataset.tab = tab
      button.setAttribute('role', 'tab')
      button.addEventListener('click', () => {
        this.tab = tab
        this.render()
      })
      this.tabButtons.push(button)
      tabs.append(button)
    }
    panel.append(tabs)

    const error = create(this.doc, 'div', 'plugin-center-error')
    error.dataset.role = 'plugin-center-error'
    error.setAttribute('role', 'alert')
    error.hidden = true
    panel.append(error)

    const operation = create(this.doc, 'div', 'plugin-center-operation')
    operation.dataset.role = 'plugin-center-operation'
    operation.dataset.state = 'idle'
    panel.append(operation)

    const reconnect = create(this.doc, 'p', 'plugin-center-reconnect-hint')
    reconnect.dataset.role = 'plugin-center-reconnect-hint'
    reconnect.textContent =
      '插件变更需重新连接/刷新后对当前 PWA 连接生效（welcome capabilities 是连接时的快照）。'
    reconnect.hidden = true
    panel.append(reconnect)

    const body = create(this.doc, 'div', 'plugin-center-body')
    panel.append(body)
    overlay.append(panel)

    this.overlay = overlay
    this.body = body
    this.errorEl = error
    this.operationEl = operation
    this.reconnectEl = reconnect
    if (this.embedded && embeddedContainer !== undefined) {
      header.hidden = true
      embeddedContainer.append(panel)
      this.embeddedContainer = embeddedContainer
    } else {
      this.keydownHandler = (event: KeyboardEvent) => {
        if (event.key === 'Escape') this.close()
      }
      this.doc.addEventListener('keydown', this.keydownHandler)
      this.doc.body.append(overlay)
      close.focus()
    }
    this.render()
    void this.refreshAll()
  }

  /** Suspend/resume operation polling when the containing tab is not active. */
  setActive(active: boolean): void {
    this.active = active
    if (!active) this.clearTimers()
  }

  /** Force a refresh from the ManagementCenter toolbar. */
  refresh(force = true): Promise<void> {
    return this.refreshAll(force)
  }

  close(): void {
    if (!this.opened) return
    this.opened = false
    this.generation++
    this.refreshSeq++
    this.busy = false
    this.loading = false
    this.active = false
    this.clearTimers()
    if (this.keydownHandler !== undefined) {
      this.doc.removeEventListener('keydown', this.keydownHandler)
      this.keydownHandler = undefined
    }
    this.overlay?.remove()
    this.overlay = undefined
    this.embeddedContainer?.replaceChildren()
    this.embeddedContainer = undefined
    this.embedded = false
    this.body = undefined
    this.errorEl = undefined
    this.operationEl = undefined
    this.reconnectEl = undefined
    this.tabButtons = []
    this.marketList = undefined
    this.marketCount = undefined
    this.marketRepoSelect = undefined
    this.data = {}
    this.errors = []
    this.operation = undefined
    this.operationNote = undefined
    this.onClose?.()
  }

  dispose(): void {
    if (this.disposed) return
    this.close()
    this.disposed = true
  }

  private clearTimers(): void {
    for (const [timer, resolve] of this.timers) {
      clearTimeout(timer)
      resolve()
    }
    this.timers.clear()
  }

  private wait(ms: number): Promise<void> {
    if (!this.active) {
      return Promise.resolve()
    }
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        this.timers.delete(timer)
        resolve()
      }, ms)
      this.timers.set(timer, resolve)
    })
  }

  private pushError(message: string): void {
    this.errors = [...this.errors, message]
    this.render()
  }

  private async refreshAll(force = false): Promise<void> {
    if (!this.opened) return
    const seq = ++this.refreshSeq
    this.loading = true
    this.errors = []
    this.data = {}
    this.render()
    const results = await Promise.allSettled([
      this.loaders?.status !== undefined ? this.loaders.status(force) : this.client.statusGet(),
      this.loaders?.plugins !== undefined ? this.loaders.plugins(force) : this.client.pluginsList(),
      this.loaders?.available !== undefined ? this.loaders.available(force) : this.client.pluginsAvailable(),
      this.loaders?.jobs !== undefined ? this.loaders.jobs(force) : this.client.jobsList(),
    ])
    if (!this.opened || seq !== this.refreshSeq) return
    const errors: string[] = []
    const take = <T>(index: number, label: string, apply: (value: T) => void): void => {
      const result = results[index]
      if (result === undefined) {
        errors.push(`${label}：无结果`)
        return
      }
      if (result.status === 'fulfilled') {
        apply(result.value as T)
      } else {
        errors.push(`${label}：${describeError(result.reason)}`)
      }
    }
    take<AdminStatusResult>(0, '状态', (value) => {
      this.data.status = value
    })
    take<AdminPluginsListResult>(1, '插件列表', (value) => {
      this.data.plugins = value
    })
    take<AdminPluginsAvailableResult>(2, '插件市场', (value) => {
      this.data.available = value
    })
    take<AdminJobsListResult>(3, '任务', (value) => {
      this.data.jobs = value
    })
    this.loading = false
    this.errors = errors
    this.render()
  }

  private render(): void {
    if (this.overlay === undefined || this.body === undefined) return
    if (this.errorEl !== undefined) {
      this.errorEl.textContent = this.errors.join('\n')
      this.errorEl.hidden = this.errors.length === 0
    }
    if (this.operationEl !== undefined) {
      if (this.operation !== undefined) {
        this.operationEl.dataset.state = this.operation.state
        this.operationEl.textContent = formatOperation(this.operation)
      } else {
        this.operationEl.dataset.state = 'idle'
        this.operationEl.textContent = this.operationNote ?? '无操作'
      }
    }
    if (this.reconnectEl !== undefined) {
      this.reconnectEl.hidden = !this.reconnectHint
    }
    for (const button of this.tabButtons) {
      const selected = button.dataset.tab === this.tab
      button.setAttribute('aria-selected', selected ? 'true' : 'false')
      button.classList.toggle('plugin-center-tab-active', selected)
    }
    const installed = this.buildInstalled()
    const market = this.buildMarketplace()
    const jobs = this.buildJobs()
    installed.hidden = this.tab !== 'installed'
    market.hidden = this.tab !== 'marketplace'
    jobs.hidden = this.tab !== 'jobs'
    this.body.replaceChildren(installed, market, jobs)
  }

  private buildInstalled(): HTMLElement {
    const section = create(this.doc, 'section', 'plugin-center-section plugin-center-installed')
    section.dataset.role = 'plugin-center-installed'
    section.append(create(this.doc, 'h2', undefined, '已安装'))
    const installed = this.data.plugins?.plugins ?? []
    const list = create(this.doc, 'div', 'plugin-center-installed-list')
    list.dataset.role = 'plugin-center-installed-list'
    const empty = create(this.doc, 'p', 'plugin-center-empty')
    empty.dataset.role = 'plugin-center-installed-empty'
    empty.hidden = installed.length > 0
    if (installed.length === 0) {
      empty.textContent = this.loading && this.data.plugins === undefined ? '正在加载已安装插件…' : '无已安装插件'
    }
    section.append(list, empty)
    if (this.loading && this.data.plugins === undefined) {
      // keep the empty loading line visible while the request is in flight
    } else {
      for (const plugin of installed) list.append(this.renderInstalledRow(plugin))
    }
    return section
  }

  private renderInstalledRow(plugin: AdminPluginInfo): HTMLElement {
    const row = create(this.doc, 'div', 'plugin-center-plugin-row')
    row.dataset.pluginId = plugin.pluginId
    const builtin = plugin.builtin === true || plugin.source === 'builtin'
    const managed = builtin && plugin.managed === true
    const active = plugin.activeVersion ?? plugin.version
    row.append(
      create(
        this.doc,
        'div',
        'plugin-center-plugin-title',
        `${plugin.pluginId}${active !== undefined ? ` @ ${active}` : ''}`,
      ),
    )
    const badges = create(this.doc, 'div', 'plugin-center-badges')
    badges.append(this.createBadge(builtin ? (managed ? '内置 · 受管' : '内置') : '外部插件', builtin ? 'muted' : 'repo'))
    badges.append(this.createBadge(plugin.enabled === true ? '已启用' : '已禁用', plugin.enabled === true ? 'ok' : 'muted'))
    const healthLabel = plugin.healthy === true ? '健康' : plugin.failed === true ? '异常' : '健康未知'
    const healthTone = plugin.healthy === true ? 'ok' : plugin.failed === true ? 'error' : 'warn'
    badges.append(this.createBadge(`状态：${plugin.state ?? '未知'}`, healthTone))
    badges.append(this.createBadge(healthLabel, healthTone))
    if (builtin) {
      badges.append(this.createBadge(managed ? '受管' : '内置只读', 'muted'))
    } else {
      const target = updateTargetFor(this.data.available?.plugins ?? [], plugin)
      if (target !== undefined) {
        const newer = active === undefined || compareSemver(target.version.version, active) > 0
        const badge = this.createBadge(newer ? `更新可用 ${target.version.version}` : `可切换版本 ${target.version.version}`, newer ? 'update' : 'warn')
        badge.classList.add('plugin-center-update-badge')
        badge.dataset.role = 'plugin-center-update-available'
        badges.append(badge)
      }
      if (plugin.restarting === true) badges.append(this.createBadge('重启中', 'warn'))
      if (plugin.disabled === true) badges.append(this.createBadge('已停用', 'muted'))
    }
    row.append(badges)
    const metaParts = [
      `builtin=${builtin}`,
      `managed=${managed}`,
      `enabled=${plugin.enabled === true}`,
      `source=${plugin.source ?? '-'}`,
      `state=${plugin.state ?? '-'}`,
      `healthy=${plugin.healthy === true}`,
    ]
    if (plugin.activeVersion !== undefined) metaParts.push(`active=${plugin.activeVersion}`)
    if (plugin.previousVersion !== undefined) metaParts.push(`previous=${plugin.previousVersion}`)
    if (plugin.version !== undefined && plugin.version !== plugin.activeVersion) metaParts.push(`version=${plugin.version}`)
    if (plugin.capabilities !== undefined) metaParts.push(`capabilities=${formatScopes(plugin.capabilities)}`)
    if (plugin.code !== undefined && plugin.code !== '') metaParts.push(`code=${plugin.code}`)
    row.append(create(this.doc, 'div', 'plugin-center-meta', metaParts.join(' · ')))
    if (plugin.code !== undefined && plugin.code !== '') {
      const errorLine = create(this.doc, 'div', 'plugin-center-plugin-error', `运行时错误：${plugin.code}`)
      errorLine.dataset.role = 'plugin-center-plugin-error'
      row.append(errorLine)
    }
    row.append(this.renderInstalledDetails(plugin))

    const actions = create(this.doc, 'div', 'plugin-center-actions')
    if (builtin && !managed) {
      actions.append(create(this.doc, 'span', 'plugin-center-meta plugin-center-builtin', '内置（只读）'))
    } else if (builtin && managed) {
      // Managed builtins support only enable/disable; package/version actions
      // stay unavailable because the binary ships with the platform release.
      if (plugin.enabled === true) {
        const disable = createButton(this.doc, 'plugin-center-disable', '禁用', {
          pluginId: plugin.pluginId,
          disabled: this.busy,
        })
        disable.addEventListener('click', () => {
          if (
            !this.confirmFn?.(
              `确认禁用受管插件 ${plugin.pluginId}？禁用后会撤销该应用的平台视图；launch 模式会停止自有 DSH 子进程，attach 模式不会停止既有 DSH。`,
            ) &&
            this.confirmFn !== undefined
          ) {
            return
          }
          void this.runOperation(() => this.client.pluginsDisable({ pluginId: plugin.pluginId }))
        })
        actions.append(disable)
      } else {
        const enable = createButton(this.doc, 'plugin-center-enable', '启用', {
          pluginId: plugin.pluginId,
          disabled: this.busy,
        })
        enable.addEventListener('click', () => {
          void this.runOperation(() =>
            this.client.pluginsEnable({ pluginId: plugin.pluginId }),
          )
        })
        actions.append(enable)
      }
      const warning = create(
        this.doc,
        'div',
        'plugin-center-meta plugin-center-managed-warning',
        '禁用会撤销平台内该应用的视图；launch 模式会停止平台托管的 DSH 进程并可能中断运行中任务，attach 模式不会停止桌面已有 DSH。恢复需重新启用或重启 platformd。',
      )
      warning.dataset.role = 'plugin-center-managed-warning'
      actions.append(warning)
    } else {
      const target = updateTargetFor(this.data.available?.plugins ?? [], plugin)
      if (target !== undefined) {
        const update = createButton(this.doc, 'plugin-center-update', '更新', {
          pluginId: plugin.pluginId,
          version: target.version.version,
          repoId: target.repoId,
          disabled: this.busy,
        })
        update.title = `更新到 ${target.version.version}（${target.repoId}）`
        update.addEventListener('click', () => {
          void this.runOperation(() =>
            this.client.pluginsUpdate({
              pluginId: plugin.pluginId,
              version: target.version.version,
              repoId: target.repoId,
            }),
          )
        })
        actions.append(update)
      }
      if (plugin.enabled === true) {
        const disable = createButton(this.doc, 'plugin-center-disable', '禁用', {
          pluginId: plugin.pluginId,
          disabled: this.busy,
        })
        disable.addEventListener('click', () => {
          void this.runOperation(() => this.client.pluginsDisable({ pluginId: plugin.pluginId }))
        })
        actions.append(disable)
      } else {
        const enable = createButton(this.doc, 'plugin-center-enable', '启用', {
          pluginId: plugin.pluginId,
          ...(plugin.activeVersion !== undefined ? { version: plugin.activeVersion } : {}),
          disabled: this.busy,
        })
        enable.addEventListener('click', () => {
          void this.runOperation(() =>
            this.client.pluginsEnable({
              pluginId: plugin.pluginId,
              ...(plugin.activeVersion !== undefined ? { version: plugin.activeVersion } : {}),
            }),
          )
        })
        actions.append(enable)
      }
      if (plugin.previousVersion !== undefined && plugin.previousVersion !== '') {
        const rollback = createButton(this.doc, 'plugin-center-rollback', `回滚到 ${plugin.previousVersion}`, {
          pluginId: plugin.pluginId,
          version: plugin.previousVersion,
          disabled: this.busy,
        })
        rollback.addEventListener('click', () => {
          const targetVersion = plugin.previousVersion ?? ''
          if (
            this.confirmFn?.(`确认把插件 ${plugin.pluginId} 回滚到 ${targetVersion}？`) === false
          ) {
            return
          }
          void this.runOperation(() =>
            this.client.pluginsRollback({
              pluginId: plugin.pluginId,
              version: targetVersion,
            }),
          )
        })
        actions.append(rollback)
      }
      const remove = createButton(this.doc, 'plugin-center-remove', '移除', {
        pluginId: plugin.pluginId,
        disabled: this.busy,
      })
      remove.addEventListener('click', () => {
        if (this.confirmFn?.(`确认移除插件 ${plugin.pluginId}？`) === false) return
        void this.runOperation(() => this.client.pluginsRemove({ pluginId: plugin.pluginId }))
      })
      actions.append(remove)
    }
    row.append(actions)
    return row
  }

  private createBadge(text: string, tone: string): HTMLElement {
    const badge = create(this.doc, 'span', `plugin-center-badge plugin-center-badge-${tone}`, text)
    badge.dataset.role = 'plugin-center-badge'
    return badge
  }

  private renderInstalledDetails(plugin: AdminPluginInfo): HTMLElement {
    const details = create(this.doc, 'details', 'plugin-center-details')
    details.dataset.role = 'plugin-center-plugin-details'
    details.append(create(this.doc, 'summary', undefined, '详情'))
    const body = create(this.doc, 'div', 'plugin-center-details-body')
    const lines = [
      `pluginId：${plugin.pluginId}`,
      `版本：${plugin.activeVersion ?? plugin.version ?? '-'}`,
      `capabilities：${formatScopes(plugin.capabilities)}`,
      `hostApi：${formatScopes(plugin.hostApi)}`,
      `permissions：${formatPermissions(plugin.permissions)}`,
      `clientExtension：${formatObject(plugin.clientExtension)}`,
    ]
    if (plugin.code !== undefined && plugin.code !== '') lines.push(`运行时错误：${plugin.code}`)
    for (const line of lines) body.append(create(this.doc, 'div', 'plugin-center-details-line', line))
    details.append(body)
    return details
  }

  private buildMarketplace(): HTMLElement {
    const section = create(this.doc, 'section', 'plugin-center-section plugin-center-marketplace')
    section.dataset.role = 'plugin-center-marketplace'
    section.append(create(this.doc, 'h2', undefined, '受信任插件仓库（本机配置）'))
    section.append(
      create(
        this.doc,
        'p',
        'plugin-center-meta',
        '仅显示本机 [[pluginRepos]] 配置的受信任 curated 仓库摘要；本页不提供仓库 URL/公钥编辑。',
      ),
    )
    const available = this.data.available?.plugins ?? []
    const repos = new Set<string>()
    for (const plugin of available) repos.add(plugin.repoId)
    if (this.marketRepo !== '*' && !repos.has(this.marketRepo)) {
      this.marketRepo = '*'
    }

    const controls = create(this.doc, 'div', 'plugin-center-market-controls')
    const searchLabel = create(this.doc, 'label', 'plugin-center-market-search-label')
    searchLabel.append(create(this.doc, 'span', undefined, '搜索'))
    const searchInput = create(this.doc, 'input', 'plugin-center-market-search')
    searchInput.type = 'search'
    searchInput.dataset.role = 'plugin-center-market-search'
    searchInput.placeholder = '搜索插件 ID / 名称 / 描述'
    searchInput.setAttribute('aria-label', '搜索插件')
    searchInput.value = this.marketSearch
    searchInput.addEventListener('input', () => {
      this.marketSearch = searchInput.value
      this.renderMarketplaceList()
    })
    searchLabel.append(searchInput)
    controls.append(searchLabel)

    const repoLabel = create(this.doc, 'label', 'plugin-center-market-repo-label')
    repoLabel.append(create(this.doc, 'span', undefined, '仓库'))
    const repoSelect = create(this.doc, 'select', 'plugin-center-market-repo')
    repoSelect.dataset.role = 'plugin-center-market-repo'
    repoSelect.setAttribute('aria-label', '按仓库筛选')
    const allOption = create(this.doc, 'option', undefined, `全部仓库（${available.length}）`)
    allOption.value = '*'
    repoSelect.append(allOption)
    for (const repoId of repos) {
      const count = available.filter((plugin) => plugin.repoId === repoId).length
      const option = create(this.doc, 'option', undefined, `${repoId}（${count}）`)
      option.value = repoId
      repoSelect.append(option)
    }
    repoSelect.value = this.marketRepo
    repoSelect.addEventListener('change', () => {
      this.marketRepo = repoSelect.value
      this.renderMarketplaceList()
    })
    repoLabel.append(repoSelect)
    controls.append(repoLabel)

    const count = create(this.doc, 'span', 'plugin-center-market-count')
    count.dataset.role = 'plugin-center-market-count'
    count.setAttribute('aria-live', 'polite')
    controls.append(count)
    section.append(controls)

    const list = create(this.doc, 'div', 'plugin-center-marketplace-list')
    list.dataset.role = 'plugin-center-marketplace-list'
    section.append(list)
    const publicMarket = create(this.doc, 'div', 'plugin-center-public-market')
    publicMarket.dataset.role = 'plugin-center-public-market'
    publicMarket.append(
      create(this.doc, 'strong', undefined, '公共插件市场未开放（需要 OS 沙箱/独立 UID）'),
    )
    publicMarket.append(
      create(
        this.doc,
        'p',
        'plugin-center-meta',
        '当前只能浏览本机配置的受信任仓库；不支持提交、评分、支付或远程仓库 URL/公钥。',
      ),
    )
    section.append(publicMarket)

    this.marketList = list
    this.marketCount = count
    this.marketRepoSelect = repoSelect
    this.renderMarketplaceList()
    return section
  }

  private renderMarketplaceList(): void {
    const list = this.marketList
    if (list === undefined) return
    const doc = list.ownerDocument
    const all = this.data.available?.plugins ?? []
    const repos = new Set<string>()
    for (const plugin of all) repos.add(plugin.repoId)
    if (this.marketRepo !== '*' && !repos.has(this.marketRepo)) {
      this.marketRepo = '*'
      if (this.marketRepoSelect !== undefined) this.marketRepoSelect.value = '*'
    }
    const query = this.marketSearch.trim().toLowerCase()
    const filtered = all.filter((plugin) => {
      if (this.marketRepo !== '*' && plugin.repoId !== this.marketRepo) return false
      if (query === '') return true
      return [plugin.pluginId, plugin.name ?? '', plugin.summary ?? ''].some((field) =>
        field.toLowerCase().includes(query),
      )
    })
    if (this.marketCount !== undefined) {
      this.marketCount.textContent = `显示 ${filtered.length} / ${all.length} 个插件`
    }
    list.replaceChildren()
    if (all.length === 0) {
      const empty = create(doc, 'p', 'plugin-center-empty', this.loading && this.data.available === undefined ? '正在加载插件市场…' : '无可用插件（检查本机 [[pluginRepos]] 配置）')
      empty.dataset.role = 'plugin-center-market-empty'
      list.append(empty)
      return
    }
    if (filtered.length === 0) {
      const empty = create(doc, 'p', 'plugin-center-empty', '没有匹配的插件')
      empty.dataset.role = 'plugin-center-market-empty'
      list.append(empty)
      return
    }
    const installedById = new Map<string, AdminPluginInfo>()
    for (const plugin of this.data.plugins?.plugins ?? []) installedById.set(plugin.pluginId, plugin)
    const byRepo = new Map<string, AdminAvailablePlugin[]>()
    for (const plugin of filtered) {
      const group = byRepo.get(plugin.repoId) ?? []
      group.push(plugin)
      byRepo.set(plugin.repoId, group)
    }
    for (const [repoId, plugins] of byRepo) {
      const repoBox = create(doc, 'div', 'plugin-center-market-repo-group')
      repoBox.dataset.repoId = repoId
      const header = create(doc, 'div', 'plugin-center-market-repo-header')
      header.append(
        create(doc, 'div', 'plugin-center-market-repo-title', `repo: ${repoId}`),
        create(doc, 'span', 'plugin-center-meta', `本组 ${plugins.length} 个`),
      )
      repoBox.append(header)
      for (const plugin of plugins) {
        repoBox.append(this.renderMarketCard(plugin, installedById.get(plugin.pluginId)))
      }
      list.append(repoBox)
    }
  }

  private renderMarketCard(
    plugin: AdminAvailablePlugin,
    installed: AdminPluginInfo | undefined,
  ): HTMLElement {
    const card = create(this.doc, 'div', 'plugin-center-market-card')
    card.dataset.pluginId = plugin.pluginId
    card.dataset.repoId = plugin.repoId
    const heading = `${plugin.name !== undefined && plugin.name !== '' ? `${plugin.name} · ` : ''}${plugin.pluginId}`
    card.append(create(this.doc, 'div', 'plugin-center-market-title', heading))
    const badges = create(this.doc, 'div', 'plugin-center-badges')
    badges.append(this.createBadge(`仓库 ${plugin.repoId}`, 'repo'))
    badges.append(this.createBadge(`能力 ${capabilityCount(plugin)}`, 'caps'))
    const compatibleCount = plugin.versions.filter((version) => version.compatible !== false).length
    if (plugin.versions.length === 0) {
      badges.append(this.createBadge('无版本', 'error'))
    } else if (compatibleCount === plugin.versions.length) {
      badges.append(this.createBadge('兼容', 'ok'))
    } else if (compatibleCount === 0) {
      badges.append(this.createBadge('不兼容', 'error'))
    } else {
      badges.append(this.createBadge('部分不兼容', 'warn'))
    }
    if (installed !== undefined) {
      if (installed.builtin === true || installed.source === 'builtin') {
        badges.append(this.createBadge('内置只读', 'muted'))
      } else {
        const active = installed.activeVersion ?? installed.version ?? '-'
        badges.append(this.createBadge(`已安装 @ ${active}`, 'installed'))
        const target = updateTargetFor(this.data.available?.plugins ?? [], installed)
        if (target !== undefined) {
          const newer = compareSemver(target.version.version, active) > 0
          const badge = this.createBadge(newer ? `更新可用 ${target.version.version}` : `可切换版本 ${target.version.version}`, newer ? 'update' : 'warn')
          badge.classList.add('plugin-center-update-badge')
          badges.append(badge)
        }
      }
    } else {
      badges.append(this.createBadge('未安装', 'muted'))
    }
    const modes = extensionModes(plugin)
    if (modes.length > 0) badges.append(this.createBadge(`扩展 ${modes.join('/')}`, 'extension'))
    card.append(badges)
    if (plugin.summary !== undefined && plugin.summary !== '') {
      card.append(create(this.doc, 'div', 'plugin-center-meta', plugin.summary))
    }
    for (const version of plugin.versions) {
      card.append(this.renderMarketVersion(plugin, version, installed))
    }
    card.append(this.renderMarketDetails(plugin, installed))
    return card
  }

  private renderMarketVersion(
    plugin: AdminAvailablePlugin,
    version: AdminAvailableVersion,
    installed: AdminPluginInfo | undefined,
  ): HTMLElement {
    const row = create(this.doc, 'div', 'plugin-center-market-version')
    row.dataset.version = version.version
    const parts = [
      `version=${version.version}`,
      `serverApi=${version.serverApi ?? '-'}`,
      `capabilities=${formatScopes(version.capabilities)}`,
      `hostApi=${formatScopes(version.hostApi)}`,
      `permissions=${formatPermissions(version.permissions)}`,
    ]
    if (version.compatible !== undefined) parts.push(`compatible=${version.compatible}`)
    row.append(create(this.doc, 'div', 'plugin-center-meta', parts.join(' · ')))
    const actions = create(this.doc, 'div', 'plugin-center-actions')
    const builtin = installed?.builtin === true || installed?.source === 'builtin'
    if (builtin) {
      actions.append(create(this.doc, 'span', 'plugin-center-meta', '内置插件只读，不可安装/覆盖'))
    } else if (installed === undefined) {
      const enable = createLabeledCheckbox(this.doc, 'plugin-center-install-enable', '安装后启用', true)
      actions.append(enable.wrapper)
      const disabled = version.compatible === false
      const install = createButton(this.doc, 'plugin-center-install', '安装', {
        pluginId: plugin.pluginId,
        version: version.version,
        repoId: plugin.repoId,
        disabled: this.busy || disabled,
      })
      install.addEventListener('click', () => {
        void this.runOperation(() =>
          this.client.pluginsInstall({
            repoId: plugin.repoId,
            pluginId: plugin.pluginId,
            version: version.version,
            enable: enable.input.checked,
          }),
        )
      })
      actions.append(install)
      if (disabled) actions.append(create(this.doc, 'span', 'plugin-center-meta', 'serverApi 不兼容'))
    } else if (installed.activeVersion === version.version) {
      actions.append(create(this.doc, 'span', 'plugin-center-meta', '当前启用版本'))
    } else {
      const disabled = version.compatible === false
      const update = createButton(this.doc, 'plugin-center-update', '更新', {
        pluginId: plugin.pluginId,
        version: version.version,
        repoId: plugin.repoId,
        disabled: this.busy || disabled,
      })
      update.addEventListener('click', () => {
        void this.runOperation(() =>
          this.client.pluginsUpdate({
            pluginId: plugin.pluginId,
            version: version.version,
            repoId: plugin.repoId,
          }),
        )
      })
      actions.append(update)
      if (disabled) actions.append(create(this.doc, 'span', 'plugin-center-meta', 'serverApi 不兼容'))
    }
    row.append(actions)
    return row
  }

  private renderMarketDetails(
    plugin: AdminAvailablePlugin,
    installed: AdminPluginInfo | undefined,
  ): HTMLElement {
    const details = create(this.doc, 'details', 'plugin-center-details')
    details.dataset.role = 'plugin-center-plugin-details'
    details.append(create(this.doc, 'summary', undefined, '详情'))
    const body = create(this.doc, 'div', 'plugin-center-details-body')
    body.append(
      create(
        this.doc,
        'div',
        'plugin-center-details-line',
        `summary：${plugin.summary !== undefined && plugin.summary !== '' ? plugin.summary : '无'}`,
      ),
    )
    body.append(
      create(
        this.doc,
        'div',
        'plugin-center-details-line',
        `repository：${plugin.repoId}${installed !== undefined ? ` · installed：${installed.activeVersion ?? installed.version ?? '-'}` : ''}`,
      ),
    )
    for (const version of plugin.versions) {
      const block = create(this.doc, 'div', 'plugin-center-details-version')
      block.dataset.version = version.version
      const compat = version.compatible === false ? '不兼容' : version.compatible === true ? '兼容' : '兼容性未知'
      block.append(create(this.doc, 'div', 'plugin-center-details-version-title', `版本 ${version.version} · ${compat}`))
      for (const line of [
        `serverApi：${version.serverApi ?? '-'}`,
        `capabilities：${formatScopes(version.capabilities)}`,
        `hostApi：${formatScopes(version.hostApi)}`,
        `permissions：${formatPermissions(version.permissions)}`,
        `clientExtension：${formatObject(version.clientExtension)}`,
        `package sha256：${version.sha256 ?? '-'}`,
        `package size：${version.size !== undefined ? `${version.size} bytes` : '-'}`,
      ]) {
        block.append(create(this.doc, 'div', 'plugin-center-details-line', line))
      }
      body.append(block)
    }
    body.append(
      create(
        this.doc,
        'div',
        'plugin-center-details-note',
        'P1 说明：permissions 只是声明展示，不是 OS 权限；插件与服务端用户同 UID 运行，没有 OS 沙箱。仓库信任来自本机 [[pluginRepos]] 的 HTTPS 索引与 Ed25519 公钥配置，本页不是公共插件市场。',
      ),
    )
    details.append(body)
    return details
  }

  private buildJobs(): HTMLElement {
    const section = create(this.doc, 'section', 'plugin-center-section plugin-center-jobs')
    section.dataset.role = 'plugin-center-jobs'
    section.append(create(this.doc, 'h2', undefined, '任务与健康'))
    const status = this.data.status
    if (status === undefined) {
      section.append(create(this.doc, 'p', 'plugin-center-meta', '尚无健康摘要'))
    } else {
      section.append(
        create(
          this.doc,
          'p',
          'plugin-center-health',
          `插件数 ${status.plugins.length} · 健康 ${status.plugins.filter((plugin) => plugin.healthy === true).length} · 运行中任务 ${status.jobs.running}`,
        ),
      )
    }
    const jobs = this.data.jobs?.jobs ?? []
    if (jobs.length === 0) {
      section.append(create(this.doc, 'p', 'plugin-center-empty', '暂无插件操作'))
    } else {
      for (const job of jobs) {
        const row = create(this.doc, 'div', 'plugin-center-job-row')
        row.dataset.operationId = job.operationId
        row.dataset.state = job.state
        row.textContent = formatOperation(job)
        section.append(row)
      }
    }
    return section
  }

  private async runOperation(start: () => Promise<AdminPluginOperationResult>): Promise<void> {
    if (!this.opened || this.busy) return
    const gen = this.generation
    this.busy = true
    this.errors = []
    this.reconnectHint = false
    this.operationNote = '正在启动操作…'
    this.operation = undefined
    this.render()
    let started: AdminPluginOperationResult
    try {
      started = await start()
    } catch (error) {
      if (!this.opened || gen !== this.generation) return
      this.busy = false
      this.operationNote = undefined
      this.pushError(`操作失败：${describeError(error)}`)
      return
    }
    if (!this.opened || gen !== this.generation) return
    let operation = started.operation
    const deadline = Date.now() + OPERATION_POLL_TIMEOUT_MS
    this.operation = operation
    this.operationNote = undefined
    this.render()
    while (operation.state === 'queued' || operation.state === 'running') {
      if (Date.now() >= deadline) {
        this.busy = false
        this.pushError(`操作 ${operation.operationId} 超时未完成，请稍后刷新任务状态`)
        return
      }
      await this.wait(this.pollIntervalMs)
      if (!this.opened || gen !== this.generation) return
      if (!this.active) {
        this.busy = false
        this.operationNote = '操作在后台继续，稍后刷新任务'
        this.render()
        return
      }
      if (Date.now() >= deadline) {
        this.busy = false
        this.pushError(`操作 ${operation.operationId} 超时未完成，请稍后刷新任务状态`)
        return
      }
      try {
        operation = (await this.client.pluginsOperation(operation.operationId)).operation
      } catch (error) {
        if (!this.opened || gen !== this.generation) return
        this.busy = false
        this.pushError(`轮询操作失败：${describeError(error)}`)
        return
      }
      if (!this.opened || gen !== this.generation) return
      this.operation = operation
      this.render()
    }
    this.busy = false
    await this.refreshAll(true)
    if (!this.opened || gen !== this.generation) return
    if (operation.state === 'failed') {
      const code = operation.errorCode !== undefined ? operation.errorCode : 'plugin.operation_failed'
      const message =
        operation.errorMessage !== undefined && operation.errorMessage !== ''
          ? operation.errorMessage
          : 'plugin operation failed'
      this.pushError(`操作失败：${code}: ${message}`)
    } else {
      this.reconnectHint = true
      this.onReconnectHint?.()
      this.render()
    }
  }
}
