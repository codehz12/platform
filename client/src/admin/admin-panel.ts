import './admin.css'
import type {
  AdminClient,
  AdminDeviceInfo,
  AdminGrantEntry,
  AdminInstanceInfo,
  AdminPluginGrantsListResult,
  AdminStatusResult,
  AdminWorkspaceInfo,
  AdminWorkspacesListResult,
  AdminWorkspaceUpdateParams,
  AdminInstancesListResult,
  AdminDevicesListResult,
} from '../capabilities/admin'

export interface AdminPanelOptions {
  client: AdminClient
  document: Document
  onClose?: () => void
}

const ADMIN_SCOPES = ['fs.read', 'fs.write', 'fs.delete', 'pty.exec'] as const
interface PanelData {
  status?: AdminStatusResult
  instances?: AdminInstancesListResult
  workspaces?: AdminWorkspacesListResult
  grants?: AdminPluginGrantsListResult
  devices?: AdminDevicesListResult
}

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





/** Highest compatible version different from the installed active version. */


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

/**
 * Standalone remote admin page rendered inside a full-screen overlay. It only
 * calls the remote `platform.admin.v1` client (no local-only operations) and
 * renders every server-provided string with `textContent`/DOM APIs.
 */
export class AdminPanel {
  private readonly client: AdminClient
  private readonly doc: Document
  private readonly onClose?: () => void

  private overlay?: HTMLElement
  private content?: HTMLElement
  private keydownHandler?: (event: KeyboardEvent) => void
  private opened = false
  private disposed = false
  private generation = 0
  private refreshSeq = 0
  private loading = false
  private data: PanelData = {}
  private errors: string[] = []

  constructor(options: AdminPanelOptions) {
    this.client = options.client
    this.doc = options.document
    this.onClose = options.onClose
  }

  get isOpen(): boolean {
    return this.opened
  }

  open(): void {
    if (this.opened || this.disposed) return
    if (this.doc.body === null) {
      throw new Error('admin panel requires document.body')
    }
    this.opened = true
    this.generation++
    this.data = {}
    this.errors = []
    this.loading = true

    const overlay = create(this.doc, 'div', 'admin-overlay')
    overlay.dataset.role = 'admin-overlay'
    overlay.setAttribute('role', 'dialog')
    overlay.setAttribute('aria-modal', 'true')
    overlay.setAttribute('aria-label', '管理')

    const panel = create(this.doc, 'div', 'admin-panel')
    const header = create(this.doc, 'div', 'admin-header')
    header.append(create(this.doc, 'h1', undefined, '管理'))
    const actions = create(this.doc, 'div', 'admin-header-actions')
    const refresh = createButton(this.doc, 'admin-refresh', '刷新')
    refresh.addEventListener('click', () => {
      void this.refreshAll()
    })
    const close = createButton(this.doc, 'admin-close', '关闭')
    close.addEventListener('click', () => {
      this.close()
    })
    actions.append(refresh, close)
    header.append(actions)
    panel.append(header)
    const content = create(this.doc, 'div', 'admin-content')
    panel.append(content)
    overlay.append(panel)

    this.overlay = overlay
    this.content = content
    this.keydownHandler = (event: KeyboardEvent) => {
      if (event.key === 'Escape') this.close()
    }
    this.doc.addEventListener('keydown', this.keydownHandler)
    this.doc.body.append(overlay)
    close.focus()
    this.render()
    void this.refreshAll()
  }

  close(): void {
    if (!this.opened) return
    this.opened = false
    this.generation++
    this.loading = false
    if (this.keydownHandler !== undefined) {
      this.doc.removeEventListener('keydown', this.keydownHandler)
      this.keydownHandler = undefined
    }
    this.overlay?.remove()
    this.overlay = undefined
    this.content = undefined
    this.onClose?.()
  }

  dispose(): void {
    if (this.disposed) return
    this.close()
    this.disposed = true
  }

  private async refreshAll(): Promise<void> {
    if (!this.opened) return
    const seq = ++this.refreshSeq
    this.loading = true
    this.errors = []
    this.render()
    const results = await Promise.allSettled([
      this.client.statusGet(),
      this.client.instancesList(),
      this.client.workspacesList(),
      this.client.pluginGrantsList(),
      this.client.devicesList(),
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
    take<AdminInstancesListResult>(1, '实例', (value) => {
      this.data.instances = value
    })
    take<AdminWorkspacesListResult>(2, '工作区', (value) => {
      this.data.workspaces = value
    })
    take<AdminPluginGrantsListResult>(3, '插件权限', (value) => {
      this.data.grants = value
    })
    take<AdminDevicesListResult>(4, '设备', (value) => {
      this.data.devices = value
    })
    this.loading = false
    this.errors = errors
    this.render()
  }

  private pushError(message: string): void {
    this.errors = [...this.errors, message]
    this.render()
  }

  private render(): void {
    const content = this.content
    if (content === undefined) return
    content.replaceChildren()
    const warning = create(
      this.doc,
      'p',
      'admin-warning',
      'P1 远程管理：工作区、插件授权与设备只读；插件安装/更新/回滚请在“插件中心”管理。插件与服务端用户同 UID 运行，没有 OS 沙箱；配对、角色/撤销、工作区根路径/默认与创建删除、仓库公钥仅本机管理。',
    )
    content.append(warning)
    if (this.loading) {
      content.append(create(this.doc, 'p', 'admin-meta', '正在加载…'))
    }
    if (this.errors.length > 0) {
      const error = create(this.doc, 'div', 'admin-error')
      error.setAttribute('role', 'alert')
      error.dataset.role = 'admin-error'
      error.textContent = this.errors.join('\n')
      content.append(error)
    }
    // --- Status summary -----------------------------------------------------
    const statusSection = create(this.doc, 'section', 'admin-section admin-status')
    statusSection.append(create(this.doc, 'h2', undefined, '状态'))
    const status = this.data.status
    if (status === undefined) {
      statusSection.append(create(this.doc, 'p', 'admin-empty', '尚未加载状态'))
    } else {
      const rows: Array<[string, string]> = [
        ['ready', String(status.ready)],
        ['sessionId', formatValue(status.sessionId)],
        ['revision', String(status.revision)],
        ['defaultWorkspaceId', formatValue(status.defaultWorkspaceId)],
        ['workspaces', String(status.workspaces.length)],
        [
          'instances',
          `${status.instances.total}（${Object.entries(status.instances.byCapability)
            .map(([cap, count]) => `${cap}=${count}`)
            .join('，') || '无'}）`,
        ],
        [
          'plugins',
          `${status.plugins.length}（健康 ${status.plugins.filter((p) => p.healthy === true).length}）`,
        ],
        [
          'devices',
          `active=${status.devices.total} admin=${status.devices.admin} revoked=${status.devices.revoked}${
            status.devices.activeConnections !== undefined
              ? ` connections=${status.devices.activeConnections}`
              : ''
          }`,
        ],
        ['jobs.running', String(status.jobs.running)],
      ]
      for (const [label, value] of rows) {
        const row = create(this.doc, 'div', 'admin-meta admin-status-row')
        row.append(create(this.doc, 'strong', undefined, `${label}: `), this.doc.createTextNode(value))
        statusSection.append(row)
      }
    }
    content.append(statusSection)

    // --- Instances ----------------------------------------------------------
    const instancesSection = create(this.doc, 'section', 'admin-section admin-instances')
    instancesSection.append(create(this.doc, 'h2', undefined, '实例'))
    const instances = this.data.instances?.instances ?? []
    if (instances.length === 0) {
      instancesSection.append(create(this.doc, 'p', 'admin-empty', '无实例'))
    } else {
      for (const instance of instances) instancesSection.append(this.renderInstance(instance))
    }
    content.append(instancesSection)

    this.renderWorkspaces(content)
    this.renderGrants(content)
    this.renderDevices(content)
  }

  private renderInstance(instance: AdminInstanceInfo): HTMLElement {
    const row = create(this.doc, 'div', 'admin-row admin-instance-row')
    row.dataset.instanceId = instance.instanceId
    row.textContent = `${instance.instanceId} · ${instance.capability} · ${instance.pluginId}${
      instance.workspaceId !== undefined ? ` · ${instance.workspaceId}` : ''
    }${instance.registeredAtMs !== undefined ? ` · ${instance.registeredAtMs}` : ''}`
    return row
  }

  private renderWorkspaces(content: HTMLElement): void {
    const section = create(this.doc, 'section', 'admin-section admin-workspaces')
    section.append(create(this.doc, 'h2', undefined, '工作区'))
    section.append(
      create(
        this.doc,
        'p',
        'admin-local-only',
        '远程仅可修改已有工作区的 label、scopes 与 enabled；创建/删除、设置默认和根路径（hostRoot）仅本机管理。',
      ),
    )
    const forceRow = create(this.doc, 'label', 'admin-check admin-force')
    const force = create(this.doc, 'input')
    force.type = 'checkbox'
    force.dataset.role = 'admin-workspace-force'
    forceRow.append(force, create(this.doc, 'span', undefined, 'force（有活跃 fs/pty 实例时强制重载插件）'))
    section.append(forceRow)
    const workspaces = this.data.workspaces?.workspaces ?? this.data.status?.workspaces ?? []
    if (workspaces.length === 0) {
      section.append(create(this.doc, 'p', 'admin-empty', '无工作区'))
    }
    for (const workspace of workspaces) section.append(this.renderWorkspace(workspace))
    content.append(section)
  }

  private scopeList(current: readonly string[]): string[] {
    const all: string[] = [...ADMIN_SCOPES]
    for (const scope of current) {
      if (!all.includes(scope)) all.push(scope)
    }
    return all
  }

  private renderWorkspace(workspace: AdminWorkspaceInfo): HTMLElement {
    const row = create(this.doc, 'div', 'admin-card admin-workspace-row')
    row.dataset.workspaceId = workspace.workspaceId
    row.append(
      create(this.doc, 'div', 'admin-workspace-title', `${workspace.label}（${workspace.workspaceId}）`),
    )
    const meta = create(
      this.doc,
      'div',
      'admin-meta admin-workspace-meta',
      `state=${workspace.state} · enabled=${workspace.enabled !== false} · default=${workspace.default === true}${
        workspace.legacy === true ? ' · legacy' : ''
      }`,
    )
    row.append(meta)
    if (workspace.hostRoot !== undefined) {
      row.append(create(this.doc, 'div', 'admin-meta admin-workspace-root', `hostRoot: ${workspace.hostRoot}`))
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
    const selected = workspace.scopes
    for (const scope of this.scopeList(workspace.scopes)) {
      const { wrapper } = createLabeledCheckbox(
        this.doc,
        'admin-workspace-scope',
        scope,
        selected.includes(scope),
        { scope },
      )
      scopeField.append(wrapper)
    }
    row.append(scopeField)

    const enabledCheck = createLabeledCheckbox(
      this.doc,
      'admin-workspace-enabled',
      'enabled',
      workspace.enabled !== false,
    )
    row.append(enabledCheck.wrapper)

    const actions = create(this.doc, 'div', 'admin-actions')
    const save = createButton(this.doc, 'admin-workspace-save', '保存工作区', {
      workspaceId: workspace.workspaceId,
    })
    save.addEventListener('click', () => {
      void this.handleWorkspaceSave(row, workspace)
    })
    actions.append(save)
    row.append(actions)
    return row
  }

  private async handleWorkspaceSave(row: HTMLElement, workspace: AdminWorkspaceInfo): Promise<void> {
    if (!this.opened) return
    const labelInput = row.querySelector<HTMLInputElement>('.admin-workspace-label')
    const enabledInput = row.querySelector<HTMLInputElement>('.admin-workspace-enabled')
    const forceInput = this.content?.querySelector<HTMLInputElement>('[data-role="admin-workspace-force"]')
    const scopes = Array.from(row.querySelectorAll<HTMLInputElement>('.admin-workspace-scope'))
      .filter((input) => input.checked)
      .map((input) => input.dataset.scope)
      .filter((scope): scope is string => scope !== undefined)
    const params: AdminWorkspaceUpdateParams = {
      workspaceId: workspace.workspaceId,
      ...(labelInput !== null ? { label: labelInput.value } : {}),
      scopes,
      ...(enabledInput !== null ? { enabled: enabledInput.checked } : {}),
      ...(forceInput?.checked === true ? { force: true } : {}),
    }
    this.errors = []
    try {
      await this.client.workspacesUpdate(params)
      await this.refreshAll()
    } catch (error) {
      if (!this.opened) return
      this.pushError(`更新工作区失败：${describeError(error)}`)
    }
  }

  private renderGrants(content: HTMLElement): void {
    const section = create(this.doc, 'section', 'admin-section admin-grants')
    section.append(create(this.doc, 'h2', undefined, '插件权限（pluginGrants）'))
    const grants = this.data.grants?.grants ?? []
    if (grants.length === 0) {
      section.append(create(this.doc, 'p', 'admin-empty', '暂无插件权限记录'))
    }
    for (const grant of grants) {
      section.append(this.renderGrant(grant))
    }
    const form = create(this.doc, 'div', 'admin-card admin-grant-form')
    form.append(create(this.doc, 'div', 'admin-card-title', '设置插件权限'))
    const pluginField = create(this.doc, 'label', 'admin-field')
    pluginField.append(create(this.doc, 'span', undefined, 'pluginId'))
    const pluginInput = create(this.doc, 'input')
    pluginInput.type = 'text'
    pluginInput.dataset.role = 'admin-grant-plugin'
    pluginInput.setAttribute('aria-label', 'pluginId')
    pluginField.append(pluginInput)
    form.append(pluginField)
    const workspaceField = create(this.doc, 'label', 'admin-field')
    workspaceField.append(create(this.doc, 'span', undefined, 'workspaceId'))
    const workspaceInput = create(this.doc, 'input')
    workspaceInput.type = 'text'
    workspaceInput.dataset.role = 'admin-grant-workspace'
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
    forceCheck.input.dataset.role = 'admin-grant-force'
    form.append(forceCheck.wrapper)
    const setButton = createButton(this.doc, 'admin-grant-set', '保存权限')
    setButton.addEventListener('click', () => {
      void this.handleGrantSet(form)
    })
    const actions = create(this.doc, 'div', 'admin-actions')
    actions.append(setButton)
    form.append(actions)
    section.append(form)
    content.append(section)
  }

  private renderGrant(grant: AdminGrantEntry): HTMLElement {
    const row = create(this.doc, 'div', 'admin-row admin-grant-row')
    row.dataset.pluginId = grant.pluginId
    row.dataset.workspaceId = grant.workspaceId
    row.textContent = `${grant.pluginId} @ ${grant.workspaceId} · scopes=${formatScopes(grant.scopes)}${
      grant.effectiveScopes !== undefined ? ` · effective=${formatScopes(grant.effectiveScopes)}` : ''
    }`
    return row
  }

  private async handleGrantSet(form: HTMLElement): Promise<void> {
    if (!this.opened) return
    const pluginInput = form.querySelector<HTMLInputElement>('[data-role="admin-grant-plugin"]')
    const workspaceInput = form.querySelector<HTMLInputElement>('[data-role="admin-grant-workspace"]')
    const forceInput = form.querySelector<HTMLInputElement>('[data-role="admin-grant-force"]')
    const pluginId = pluginInput?.value.trim() ?? ''
    const workspaceId = workspaceInput?.value.trim() ?? ''
    if (pluginId === '' || workspaceId === '') {
      this.pushError('设置插件权限失败：pluginId 与 workspaceId 必填')
      return
    }
    const scopes = Array.from(form.querySelectorAll<HTMLInputElement>('.admin-grant-scope'))
      .filter((input) => input.checked)
      .map((input) => input.dataset.scope)
      .filter((scope): scope is string => scope !== undefined)
    this.errors = []
    try {
      await this.client.pluginGrantsSet({
        pluginId,
        workspaceId,
        scopes,
        ...(forceInput?.checked === true ? { force: true } : {}),
      })
      await this.refreshAll()
    } catch (error) {
      if (!this.opened) return
      this.pushError(`设置插件权限失败：${describeError(error)}`)
    }
  }

  private renderDevices(content: HTMLElement): void {
    const section = create(this.doc, 'section', 'admin-section admin-devices')
    section.append(create(this.doc, 'h2', undefined, '设备（只读）'))
    section.append(
      create(this.doc, 'p', 'admin-local-only', '配对、角色调整与撤销仅本机管理（admin.sock / 本机 console）。'),
    )
    const devices = this.data.devices?.devices ?? []
    if (devices.length === 0) {
      section.append(create(this.doc, 'p', 'admin-empty', '无设备'))
    } else {
      const table = create(this.doc, 'table', 'admin-table')
      const thead = create(this.doc, 'thead')
      const headRow = create(this.doc, 'tr')
      for (const title of ['deviceId', 'name', 'role', 'revokedAtMs']) {
        headRow.append(create(this.doc, 'th', undefined, title))
      }
      thead.append(headRow)
      table.append(thead)
      const body = create(this.doc, 'tbody')
      for (const device of devices) body.append(this.renderDevice(device))
      table.append(body)
      section.append(table)
    }
    content.append(section)
  }

  private renderDevice(device: AdminDeviceInfo): HTMLElement {
    const row = create(this.doc, 'tr', 'admin-device-row')
    row.dataset.deviceId = device.deviceId
    for (const value of [
      device.deviceId,
      formatValue(device.name),
      formatValue(device.role),
      device.revokedAtMs !== undefined && device.revokedAtMs > 0 ? String(device.revokedAtMs) : '-',
    ]) {
      row.append(create(this.doc, 'td', undefined, value))
    }
    return row
  }


}

export { AdminPanel as AdminPage }
