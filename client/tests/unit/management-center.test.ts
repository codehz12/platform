// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { AdminClient } from '../../src/capabilities/admin'
import type {
  AdminAuditEvent,
  AdminAuditListResult,
  AdminDeviceInfo,
  AdminInstanceInfo,
  AdminJobsListResult,
  AdminOperation,
  AdminPairResult,
  AdminPluginInfo,
  AdminPluginsAvailableResult,
  AdminPluginsListResult,
  AdminPluginGrantsListResult,
  AdminPluginSettings,
  AdminPluginSettingsResult,
  AdminStatusResult,
  AdminWorkspacesListResult,
  AdminWorkspaceCreateParams,
  AdminWorkspaceMutationResult,
  AdminWorkspaceRefParams,
} from '../../src/capabilities/admin'
import type { WebtaskJobInfo, WebtaskListResult } from '../../src/capabilities/webtask'
import type { Connection } from '../../src/transport/connection'
import type {
  NetworkProvider,
  NetworkSnapshot,
  PingSummary,
  ServerConnectionStatus,
} from '../../src/transport/network'
import { ManagementCenter } from '../../src/management/management-center'
import { computeManagementAccess, managementReasonLabel, type ManagementAccess } from '../../src/management/access'

function managedAccess(overrides: Partial<ManagementAccess> = {}): ManagementAccess {
  return {
    visible: true,
    enabled: true,
    canMutate: true,
    canEditLocalOnly: false,
    capability: 'platform.admin.v1',
    mode: 'managed',
    role: 'admin',
    ...overrides,
  }
}

function pluginSettingsFixture(): AdminPluginSettings {
  return {
    hostterm: { enabled: true, sources: ['tmux', 'screen'] },
    codeServer: {
      workspace: '/srv/workspace',
      syncProfile: true,
      syncExtensions: false,
      profileSource: '/srv/profile',
      extensionsSource: '',
    },
  }
}

function copyPluginSettings(settings: AdminPluginSettings): AdminPluginSettings {
  return {
    hostterm: { enabled: settings.hostterm.enabled, sources: [...settings.hostterm.sources] },
    codeServer: { ...settings.codeServer },
  }
}

function dshPlugin(enabled = true): AdminPluginInfo {
  return {
    pluginId: 'dsh',
    builtin: true,
    managed: true,
    enabled,
    activeVersion: '0.2.0',
    healthy: enabled,
    state: enabled ? 'ready' : 'disabled',
    capabilities: ['webapp.runtime.v1'],
  }
}

function externalPlugin(): AdminPluginInfo {
  return {
    pluginId: 'dev.example.echo',
    builtin: false,
    enabled: true,
    activeVersion: '1.0.0',
    previousVersion: '0.9.0',
    healthy: true,
    state: 'ready',
    capabilities: ['echo.v1'],
  }
}

function operation(overrides: Partial<AdminOperation> = {}): AdminOperation {
  return {
    operationId: 'op-1',
    op: 'disable',
    pluginId: 'dsh',
    state: 'succeeded',
    phase: 'reconcile',
    ...overrides,
  }
}

function downloadJob(overrides: Partial<WebtaskJobInfo> = {}): WebtaskJobInfo {
  return {
    jobId: 'download-1',
    state: 'running',
    bytes: 10,
    total: 100,
    path: 'docs/archive.zip',
    error: '',
    createdAtMs: 1_700_000_000_000,
    finishedAtMs: 0,
    retryable: false,
    ...overrides,
  }
}

function auditEvent(overrides: Partial<AdminAuditEvent> = {}): AdminAuditEvent {
  return {
    id: 1,
    tsMs: 1_700_000_000_000,
    op: 'devices.rename',
    source: 'remote',
    deviceId: 'dev-1',
    ok: true,
    code: '',
    ...overrides,
  }
}

interface Deferred<T> {
  promise: Promise<T>
  resolve: (value: T) => void
  reject: (error: unknown) => void
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function serverStatus(overrides: Partial<ServerConnectionStatus> = {}): ServerConnectionStatus {
  return {
    connectionId: 'conn-1',
    durationMs: 12_345,
    rxBytes: 1_234,
    txBytes: 5_678,
    rxFrames: 10,
    txFrames: 20,
    requests: 5,
    streamInBytes: 111,
    streamOutBytes: 222,
    serverTimeMs: 1_790_000_000_000,
    ...overrides,
  }
}

function networkSnapshot(overrides: Partial<NetworkSnapshot> = {}): NetworkSnapshot {
  return {
    status: 'ready',
    sessionId: 'net-session',
    connectedAt: 1_700_000_000_000,
    durationMs: 250,
    reconnectCount: 2,
    lastError: { code: 'client.connection_lost', message: 'connection closed (code 1006)' },
    stats: { bytesIn: 100, bytesOut: 200, framesIn: 3, framesOut: 4 },
    ping: {
      count: 3,
      lost: 1,
      samplesMs: [10, 20],
      min: 10,
      max: 20,
      avg: 15,
      jitterMs: 10,
    },
    ...overrides,
  }
}

class FakeNetworkProvider implements NetworkProvider {
  readonly calls: string[] = []
  snapshotData: NetworkSnapshot = networkSnapshot()
  serverData: ServerConnectionStatus = serverStatus()
  pingData: PingSummary = {
    count: 5,
    lost: 1,
    samplesMs: [10, 20, 30, 40],
    min: 10,
    max: 40,
    avg: 25,
    jitterMs: 10,
  }
  requestError?: unknown
  pingError?: unknown
  serverDeferred?: Deferred<ServerConnectionStatus>
  pingDeferred?: Deferred<PingSummary>

  snapshot(): NetworkSnapshot {
    return this.snapshotData
  }

  async requestServerStatus(): Promise<ServerConnectionStatus> {
    this.calls.push('requestServerStatus')
    const pending = this.serverDeferred
    if (pending !== undefined) return { ...(await pending.promise) }
    if (this.requestError !== undefined) throw this.requestError
    return { ...this.serverData }
  }

  async ping(): Promise<PingSummary> {
    this.calls.push('ping')
    const pending = this.pingDeferred
    if (pending !== undefined) {
      const summary = await pending.promise
      return { ...summary, samplesMs: [...summary.samplesMs] }
    }
    if (this.pingError !== undefined) throw this.pingError
    return { ...this.pingData, samplesMs: [...this.pingData.samplesMs] }
  }
}

function networkSectionText(): string {
  return (
    document.querySelector<HTMLElement>('[data-role="network-section"]')?.textContent ?? ''
  )
}

function networkSectionHtml(): string {
  return (
    document.querySelector<HTMLElement>('[data-role="network-section"]')?.innerHTML ?? ''
  )
}

function configSectionEl(): HTMLElement {
  return document.querySelector<HTMLElement>('.management-section[data-section="config"]')!
}

function configInputEl(role: string): HTMLInputElement | null {
  return document.querySelector<HTMLInputElement>(`[data-role="${role}"]`)
}

async function settle(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 0))
}

class FakeWebtask {
  calls: string[] = []
  jobs: WebtaskJobInfo[]
  listError: Error | undefined
  cancelError: Error | undefined
  retryError: Error | undefined
  cancelCalls: string[] = []
  retryCalls: string[] = []

  constructor(jobs: WebtaskJobInfo[] = []) {
    this.jobs = jobs
  }

  async list(): Promise<WebtaskListResult> {
    this.calls.push('list')
    if (this.listError !== undefined) throw this.listError
    return { jobs: this.jobs.map((job) => ({ ...job })) }
  }

  async retry(jobId: string): Promise<{ jobId: string }> {
    this.calls.push(`retry:${jobId}`)
    this.retryCalls.push(jobId)
    if (this.retryError !== undefined) throw this.retryError
    const source = this.jobs.find((candidate) => candidate.jobId === jobId)
    const newJobId = `${jobId}-retry`
    this.jobs.push({
      jobId: newJobId,
      state: 'queued',
      bytes: 0,
      total: source?.total ?? 0,
      path: source?.path ?? '',
      error: '',
      createdAtMs: 1_700_000_003_000,
      finishedAtMs: 0,
      retryable: false,
    })
    return { jobId: newJobId }
  }

  async cancel(jobId: string): Promise<{ jobId: string; state: WebtaskJobInfo['state'] }> {
    this.calls.push(`cancel:${jobId}`)
    this.cancelCalls.push(jobId)
    if (this.cancelError !== undefined) throw this.cancelError
    const job = this.jobs.find((candidate) => candidate.jobId === jobId)
    if (job !== undefined) {
      job.state = 'canceled'
      job.finishedAtMs = 1_700_000_001_000
      job.error = 'webtask.canceled'
    }
    return { jobId, state: 'canceled' }
  }
}

class FakeManagementAdminClient extends AdminClient {
  calls: string[] = []
  statusError: Error | undefined
  status: AdminStatusResult = {
    ready: true,
    revision: 7,
    sessionId: 'session-1',
    workspaces: [
      {
        workspaceId: 'ws-default',
        label: 'Default',
        state: 'available',
        hostRoot: '/secret/host/root',
        scopes: ['fs.read', 'pty.exec'],
        default: true,
        enabled: true,
      },
    ],
    instances: { total: 1, byCapability: { 'pty.v1': 1 } },
    plugins: [dshPlugin()],
    devices: { total: 2, admin: 1, revoked: 0 },
    jobs: { running: 0 },
  }
  instances = {
    instances: [
      { instanceId: 'pty-1', capability: 'pty.v1', pluginId: 'pty', workspaceId: 'ws-default' },
    ],
  }
  pluginsData: AdminPluginsListResult = { plugins: [dshPlugin(), externalPlugin()] }
  availableData: AdminPluginsAvailableResult = { plugins: [] }
  jobsData: AdminJobsListResult = {
    jobs: [operation({ operationId: 'job-old', state: 'succeeded' })],
  }
  jobsError: Error | undefined
  auditData: AdminAuditListResult = { events: [] }
  auditError: Error | undefined
  auditLimits: number[] = []
  devices: AdminDeviceInfo[] = [
    { deviceId: 'dev-1', name: 'Tablet', role: 'admin', createdAtMs: 1 },
  ]
  grants: AdminPluginGrantsListResult = {
    revision: 7,
    grants: [{ pluginId: 'dev.example.echo', workspaceId: 'ws-default', scopes: ['fs.read'] }],
  }
  workspacesData: AdminWorkspacesListResult = {
    revision: 7,
    defaultWorkspaceId: 'ws-default',
    workspaces: this.status.workspaces,
  }
  confirmResult = true
  confirmMessages: string[] = []
  disableCalls: string[] = []
  removeCalls: string[] = []
  rollbackCalls: Array<{ pluginId: string; version?: string }> = []
  createdWorkspaces: AdminWorkspaceCreateParams[] = []
  devicesError: Error | undefined
  renameError: Error | undefined
  renameCalls: Array<{ deviceId: string; name: string }> = []
  pluginSettingsData: AdminPluginSettings = pluginSettingsFixture()
  pluginSettingsError: Error | undefined
  pluginSettingsUpdateError: Error | undefined
  pluginSettingsResetError: Error | undefined
  pluginSettingsGetDeferred?: Deferred<AdminPluginSettingsResult>
  pluginSettingsUpdateDeferred?: Deferred<AdminPluginSettingsResult>
  pluginSettingsUpdatePayloads: AdminPluginSettings[] = []
  pluginSettingsResetCalls = 0

  constructor() {
    super({} as Connection)
  }

  override async statusGet(): Promise<AdminStatusResult> {
    this.calls.push('status.get')
    if (this.statusError !== undefined) throw this.statusError
    return this.status
  }
  override async instancesList(): Promise<{ instances: AdminInstanceInfo[] }> {
    this.calls.push('instances.list')
    return this.instances
  }
  override async pluginsList(): Promise<AdminPluginsListResult> {
    this.calls.push('plugins.list')
    return this.pluginsData
  }
  override async pluginsAvailable(): Promise<AdminPluginsAvailableResult> {
    this.calls.push('plugins.available')
    return this.availableData
  }
  override async jobsList(): Promise<AdminJobsListResult> {
    this.calls.push('jobs.list')
    if (this.jobsError !== undefined) throw this.jobsError
    return this.jobsData
  }
  override async auditList(limit?: number): Promise<AdminAuditListResult> {
    this.calls.push('audit.list')
    this.auditLimits.push(limit ?? 50)
    if (this.auditError !== undefined) throw this.auditError
    return { events: this.auditData.events.map((event) => ({ ...event })) }
  }
  override async devicesList(): Promise<{ devices: AdminDeviceInfo[] }> {
    this.calls.push('devices.list')
    if (this.devicesError !== undefined) throw this.devicesError
    return { devices: this.devices }
  }
  override async pluginGrantsList(): Promise<AdminPluginGrantsListResult> {
    this.calls.push('pluginGrants.list')
    return this.grants
  }
  override async workspacesList(): Promise<AdminWorkspacesListResult> {
    this.calls.push('workspaces.list')
    return this.workspacesData
  }
  override async workspacesUpdate(params: { workspaceId: string }): Promise<never> {
    this.calls.push('workspaces.update')
    return { revision: 8, workspaceId: params.workspaceId } as never
  }
  override async pluginGrantsSet(): Promise<never> {
    this.calls.push('pluginGrants.set')
    return { revision: 8, pluginId: 'p', workspaceId: 'w', scopes: [] } as never
  }
  override async pluginsDisable(params: { pluginId: string }): Promise<{ operationId: string; operation: AdminOperation }> {
    this.calls.push(`plugins.disable:${params.pluginId}`)
    this.disableCalls.push(params.pluginId)
    this.pluginsData = {
      plugins: this.pluginsData.plugins.map((plugin) =>
        plugin.pluginId === params.pluginId ? { ...plugin, enabled: false, state: 'disabled' } : plugin,
      ),
    }
    return { operationId: 'op-disable', operation: operation({ operationId: 'op-disable', op: 'disable', pluginId: params.pluginId }) }
  }
  override async pluginsRemove(params: { pluginId: string }): Promise<{ operationId: string; operation: AdminOperation }> {
    this.calls.push(`plugins.remove:${params.pluginId}`)
    this.removeCalls.push(params.pluginId)
    return { operationId: 'op-remove', operation: operation({ operationId: 'op-remove', op: 'remove', pluginId: params.pluginId }) }
  }
  override async pluginsRollback(params: { pluginId: string; version?: string }): Promise<{ operationId: string; operation: AdminOperation }> {
    this.calls.push(`plugins.rollback:${params.pluginId}`)
    this.rollbackCalls.push(params)
    return { operationId: 'op-rollback', operation: operation({ operationId: 'op-rollback', op: 'rollback', pluginId: params.pluginId }) }
  }
  override async pair(): Promise<AdminPairResult> {
    this.calls.push('pair')
    return { code: 'PAIR-CODE', url: 'https://example.test/#pair=PAIR-CODE', expiresAtMs: 123, role: 'operator' }
  }
  override async devicesRevoke(deviceId: string): Promise<void> {
    this.calls.push(`devices.revoke:${deviceId}`)
    this.devices = this.devices.map((device) =>
      device.deviceId === deviceId ? { ...device, revokedAtMs: 99 } : device,
    )
  }
  override async devicesRename(deviceId: string, name: string): Promise<void> {
    this.calls.push(`devices.rename:${deviceId}`)
    this.renameCalls.push({ deviceId, name })
    if (this.renameError !== undefined) throw this.renameError
    this.devices = this.devices.map((device) =>
      device.deviceId === deviceId ? { ...device, name } : device,
    )
  }
  override async workspacesCreate(params: AdminWorkspaceCreateParams): Promise<AdminWorkspaceMutationResult> {
    this.calls.push('workspaces.create')
    this.createdWorkspaces.push(params)
    return { revision: 8, workspaceId: params.workspaceId }
  }
  override async workspacesRemove(params: AdminWorkspaceRefParams): Promise<AdminWorkspaceMutationResult> {
    this.calls.push(`workspaces.remove:${params.workspaceId}`)
    return { revision: 8, workspaceId: params.workspaceId }
  }
  override async workspacesSetDefault(params: AdminWorkspaceRefParams): Promise<AdminWorkspaceMutationResult> {
    this.calls.push(`workspaces.setDefault:${params.workspaceId}`)
    return { revision: 8, workspaceId: params.workspaceId }
  }
  override async pluginSettingsGet(): Promise<AdminPluginSettingsResult> {
    this.calls.push('pluginSettings.get')
    const pending = this.pluginSettingsGetDeferred
    if (pending !== undefined) {
      this.pluginSettingsGetDeferred = undefined
      return pending.promise
    }
    if (this.pluginSettingsError !== undefined) throw this.pluginSettingsError
    return { settings: copyPluginSettings(this.pluginSettingsData), restartRequired: true }
  }
  override async pluginSettingsUpdate(settings: AdminPluginSettings): Promise<AdminPluginSettingsResult> {
    this.calls.push('pluginSettings.update')
    this.pluginSettingsUpdatePayloads.push(copyPluginSettings(settings))
    const pending = this.pluginSettingsUpdateDeferred
    if (pending !== undefined) {
      this.pluginSettingsUpdateDeferred = undefined
      return pending.promise
    }
    if (this.pluginSettingsUpdateError !== undefined) throw this.pluginSettingsUpdateError
    this.pluginSettingsData = copyPluginSettings(settings)
    return { settings: copyPluginSettings(this.pluginSettingsData), restartRequired: true }
  }
  override async pluginSettingsReset(): Promise<AdminPluginSettingsResult> {
    this.calls.push('pluginSettings.reset')
    this.pluginSettingsResetCalls += 1
    if (this.pluginSettingsResetError !== undefined) throw this.pluginSettingsResetError
    this.pluginSettingsData = {
      hostterm: { enabled: false, sources: ['tmux', 'screen'] },
      codeServer: {
        workspace: '',
        syncProfile: false,
        syncExtensions: false,
        profileSource: '',
        extensionsSource: '',
      },
    }
    return { settings: copyPluginSettings(this.pluginSettingsData), restartRequired: true }
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for management center')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

afterEach(() => {
  document.body.replaceChildren()
  vi.restoreAllMocks()
})

describe('ManagementAccess matrix', () => {
  it('maps managed admin, admin remote-off, operator, owner readonly/editable and not-ready', () => {
    expect(
      computeManagementAccess({ status: 'ready', capabilities: ['platform.admin.v1'], role: 'admin' }),
    ).toMatchObject({ visible: true, enabled: true, canMutate: true, mode: 'managed' })
    expect(
      computeManagementAccess({ status: 'ready', role: 'admin', capabilities: [] }),
    ).toMatchObject({
      visible: true,
      enabled: false,
      reason: 'admin-remote-disabled',
      canMutate: false,
    })
    expect(
      computeManagementAccess({ status: 'ready', role: 'operator', capabilities: [] }),
    ).toMatchObject({ visible: false, enabled: false, reason: 'operator' })
    expect(
      computeManagementAccess({ status: 'ready', role: 'admin', accessMode: 'owner', capabilities: [] }),
    ).toMatchObject({
      visible: true,
      enabled: false,
      reason: 'owner-readonly',
      canEditLocalOnly: false,
      mode: 'owner',
    })
    expect(
      computeManagementAccess({
        status: 'ready',
        role: 'admin',
        accessMode: 'owner',
        capabilities: ['platform.admin.v1'],
      }),
    ).toMatchObject({
      visible: true,
      enabled: true,
      canMutate: true,
      canEditLocalOnly: true,
      mode: 'owner',
    })
    expect(computeManagementAccess({ status: 'disconnected', role: 'admin' })).toMatchObject({
      visible: false,
      enabled: false,
      reason: 'not-ready',
    })
    expect(managementReasonLabel('admin-remote-disabled')).toContain('[admin] remote=true')
    expect(managementReasonLabel('owner-readonly')).toContain('capability')
  })
})

describe('ManagementCenter', () => {
  it('opens as one dialog on overview, loads only overview data, and exposes all eight tabs', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({ client: fake, document, access: managedAccess(), confirm: () => true })
    const root = document.createElement('button')
    document.body.append(root)
    root.focus()
    center.open()
    const overlay = document.querySelector<HTMLElement>('[data-role="management-overlay"]')!
    expect(overlay.getAttribute('role')).toBe('dialog')
    expect(overlay.getAttribute('aria-modal')).toBe('true')
    expect(overlay.getAttribute('aria-label')).toBe('管理')
    expect(document.querySelector('[data-role="admin-overlay"]')).toBeNull()
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
    const tabs = Array.from(overlay.querySelectorAll<HTMLButtonElement>('[data-action="management-tab"]'))
    expect(tabs.map((tab) => tab.dataset.tab)).toEqual([
      'overview',
      'access',
      'workspaces',
      'plugins',
      'apps',
      'tasks',
      'diagnostics',
      'config',
    ])
    expect(tabs.map((tab) => tab.textContent)).toEqual([
      '概览',
      '设备与访问',
      '工作区',
      '插件',
      '应用',
      '任务',
      '诊断',
      '配置',
    ])
    expect(overlay.querySelector('[data-role="management-access-badge"]')?.textContent).toBe('受管管理')
    expect(overlay.textContent).toContain('角色 admin')
    await waitFor(() => document.querySelector('[data-role="management-section-overview"]')?.textContent?.includes('健康') === true)
    expect(fake.calls).toEqual(['status.get', 'instances.list', 'plugins.list', 'devices.list'])
    expect(document.querySelector('.admin-view .management-section[data-section="overview"]')).toBeNull()
    expect((document.querySelector('.management-section[data-section="overview"]') as HTMLElement).hidden).toBe(false)
    expect(tabs[0]?.getAttribute('aria-selected')).toBe('true')
    center.close()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
  })

  it('lazily caches status/plugins/jobs across admin, tasks and embedded plugin tabs', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({ client: fake, document, access: managedAccess(), confirm: () => true })
    center.open()
    await waitFor(() => fake.calls.length === 4)
    center.selectTab('tasks')
    expect(fake.calls.filter((call) => call === 'jobs.list')).toHaveLength(1)
    center.selectTab('plugins')
    await waitFor(() => document.querySelector('.management-plugin-host .plugin-center') !== null)
    expect(fake.calls.filter((call) => call === 'status.get')).toHaveLength(1)
    expect(fake.calls.filter((call) => call === 'plugins.list')).toHaveLength(1)
    expect(fake.calls.filter((call) => call === 'jobs.list')).toHaveLength(1)
    expect(fake.calls.filter((call) => call === 'plugins.available')).toHaveLength(1)
    center.selectTab('tasks')
    expect(fake.calls.filter((call) => call === 'jobs.list')).toHaveLength(1)
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
    expect(document.body.contains(document.querySelector('.management-plugin-host .plugin-center'))).toBe(true)
  })

  it('refreshes only the current tab plus status and never reloads all admin data', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({ client: fake, document, access: managedAccess(), confirm: () => true })
    center.open()
    await waitFor(() => fake.calls.length === 4)
    center.selectTab('workspaces')
    await waitFor(() => fake.calls.includes('workspaces.list'))
    const before = fake.calls.filter((call) => call === 'instances.list').length
    const refresh = document.querySelector<HTMLButtonElement>('[data-action="management-refresh"]')!
    const statusBefore = fake.calls.filter((call) => call === 'status.get').length
    const workspaceBefore = fake.calls.filter((call) => call === 'workspaces.list').length
    refresh.click()
    await waitFor(
      () =>
        fake.calls.filter((call) => call === 'status.get').length > statusBefore &&
        fake.calls.filter((call) => call === 'workspaces.list').length > workspaceBefore,
    )
    expect(fake.calls.filter((call) => call === 'workspaces.list').length).toBeGreaterThan(workspaceBefore)
    expect(fake.calls.filter((call) => call === 'instances.list').length).toBe(before)
    center.close()
  })

  it('shows owner badge/role, exposes owner workspace root, and keeps HTML as text', async () => {
    const fake = new FakeManagementAdminClient()
    fake.workspacesData = {
      revision: 7,
      defaultWorkspaceId: 'ws-default',
      workspaces: [
        {
          workspaceId: 'ws-default',
          label: '<b>HTML</b>',
          state: 'available',
          hostRoot: '/secret/root',
          scopes: ['fs.read'],
          default: true,
          enabled: true,
        },
      ],
    }
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('workspaces')
    await waitFor(() => document.querySelector('.management-section[data-section="workspaces"]')?.textContent?.includes('HTML') === true)
    expect(document.querySelector('[data-role="management-access-badge"]')?.textContent).toBe('owner 模式')
    expect(document.querySelector('.management-section[data-section="workspaces"]')?.textContent).toContain('owner 模式')
    expect(document.body.querySelector('b')).toBeNull()
    expect(document.querySelector('.management-section[data-section="workspaces"]')?.textContent).toContain('<b>HTML</b>')
    const root = document.querySelector<HTMLInputElement>('[data-role="management-workspace-root"]')
    expect(root?.value).toBe('/secret/root')
    expect(document.querySelector('[data-action="management-workspace-create-submit"]')).not.toBeNull()
    expect(document.querySelector('[data-action="management-workspace-remove"]')).not.toBeNull()
  })

  it('owner can pair, revoke a device, and create a workspace after confirmation', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('access')
    await waitFor(() => document.querySelector('[data-action="management-pair"]') !== null)
    ;(document.querySelector<HTMLButtonElement>('[data-action="management-pair"]')!).click()
    await waitFor(() => document.querySelector('[data-role="management-pair-result"]')?.textContent?.includes('PAIR-CODE') === true)
    expect(fake.calls).toContain('pair')
    const revoke = document.querySelector<HTMLButtonElement>('[data-action="management-device-revoke"]')!
    revoke.click()
    await waitFor(() => fake.calls.includes('devices.revoke:dev-1'))
    center.selectTab('workspaces')
    await waitFor(() => document.querySelector('[data-action="management-workspace-create-submit"]') !== null)
    const setValue = (role: string, value: string) => {
      const input = document.querySelector<HTMLInputElement>(`[data-role="${role}"]`)!
      input.value = value
    }
    setValue('management-workspace-create-id', 'ws-new')
    setValue('management-workspace-create-label', 'New')
    setValue('management-workspace-create-root', '/srv/new')
    document.querySelector<HTMLButtonElement>('[data-action="management-workspace-create-submit"]')!.click()
    await waitFor(() => fake.createdWorkspaces.length === 1)
    expect(fake.createdWorkspaces[0]).toMatchObject({
      workspaceId: 'ws-new',
      label: 'New',
      root: '/srv/new',
    })
    expect(fake.createdWorkspaces[0]?.scopes).toContain('fs.read')
  })

  it('confirms managed plugin disable and has no call when cancelled', async () => {
    const fake = new FakeManagementAdminClient()
    fake.confirmResult = false
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: (message) => {
        fake.confirmMessages.push(message)
        return fake.confirmResult
      },
    })
    center.open('plugins')
    await waitFor(() => document.querySelector('.plugin-center-plugin-row[data-plugin-id="dsh"]') !== null)
    const disable = document.querySelector<HTMLButtonElement>(
      '.plugin-center-plugin-row[data-plugin-id="dsh"] [data-action="plugin-center-disable"]',
    )!
    disable.click()
    await new Promise((resolve) => setTimeout(resolve, 10))
    expect(fake.confirmMessages).toHaveLength(1)
    expect(fake.confirmMessages[0]).toContain('受管插件 dsh')
    expect(fake.disableCalls).toEqual([])

    fake.confirmResult = true
    disable.click()
    await waitFor(() => fake.disableCalls.includes('dsh'))
    expect(fake.disableCalls).toEqual(['dsh'])
    await waitFor(
      () =>
        (document.querySelector('[data-role="management-reconnect-hint"]') as HTMLElement | null)?.hidden === false,
    )
  })

  it('shows per-tab errors, supports Escape/focus return, and preserves aria-selected', async () => {
    const fake = new FakeManagementAdminClient()
    fake.statusError = new Error('permission.denied: nope')
    const opener = document.createElement('button')
    document.body.append(opener)
    opener.focus()
    const center = new ManagementCenter({ client: fake, document, access: managedAccess(), confirm: () => true })
    center.open()
    await waitFor(() =>
      (document.querySelector('.management-section[data-section="overview"]')?.textContent ?? '').includes('permission.denied'),
    )
    const tabs = Array.from(document.querySelectorAll<HTMLButtonElement>('[data-action="management-tab"]'))
    tabs[3]?.click()
    expect(tabs[3]?.getAttribute('aria-selected')).toBe('true')
    expect(tabs[0]?.getAttribute('aria-selected')).toBe('false')
    expect(document.activeElement).toBe(document.querySelector('[data-action="management-close"]'))
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    expect(document.activeElement).toBe(opener)
  })

  it('builds actionable overview attention from plugins, downloads and stale devices', async () => {
    const fake = new FakeManagementAdminClient()
    fake.pluginsData = {
      plugins: [
        { pluginId: 'dsh', enabled: true, healthy: false, failed: true, state: 'failed' },
        {
          pluginId: 'restarting-one',
          enabled: true,
          healthy: false,
          restarting: true,
          state: 'restarting',
        },
        { pluginId: 'stopped', enabled: false, healthy: false, state: 'disabled' },
        { pluginId: 'healthy', enabled: true, healthy: true, state: 'ready' },
      ],
    }
    fake.devices = [
      { deviceId: 'online', online: true, lastSeenMs: 1 },
      { deviceId: 'recent', online: false, lastSeenMs: Date.now() },
      { deviceId: 'stale', online: false, lastSeenMs: 1 },
      { deviceId: 'never', online: false, lastSeenMs: 0, createdAtMs: 1 },
      { deviceId: 'revoked', online: false, lastSeenMs: 1, revokedAtMs: 99 },
    ]
    const webtask = new FakeWebtask([
      downloadJob({ jobId: 'dl-run', state: 'running' }),
      downloadJob({ jobId: 'dl-queued', state: 'queued' }),
      downloadJob({
        jobId: 'dl-failed',
        state: 'failed',
        error: 'webtask.network: secret-detail',
        finishedAtMs: 1_700_000_002_000,
      }),
      downloadJob({ jobId: 'dl-done', state: 'succeeded' }),
    ])
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open()
    await waitFor(() => {
      const attention = document.querySelector('[data-role="management-attention"]')
      return attention?.textContent?.includes('下载任务失败') === true
    })
    const attention = document.querySelector<HTMLElement>('[data-role="management-attention"]')!
    const text = attention.textContent ?? ''
    expect(text).toContain('插件异常：2 个（dsh、restarting-one）')
    expect(text).not.toContain('stopped')
    expect(text).toContain('下载任务进行中：2 个')
    expect(text).toContain('下载任务失败：1 个')
    expect(text).toContain('离线设备待处理：2 个')
    expect(text).not.toContain('secret-detail')
    expect(text).not.toContain('webtask.network')
    const links = Array.from(
      attention.querySelectorAll<HTMLButtonElement>('[data-action="management-attention"]'),
    )
    expect(
      links.map((button) => button.dataset.tab).sort(),
    ).toEqual(['access', 'plugins', 'tasks', 'tasks'])
    expect(fake.calls).toEqual([
      'status.get',
      'instances.list',
      'plugins.list',
      'devices.list',
    ])
    expect(webtask.calls).toEqual(['list'])
    links.find((button) => button.dataset.tab === 'tasks')!.click()
    expect(center.currentTab).toBe('tasks')
    await waitFor(
      () => document.querySelector('.management-download-row[data-job-id="dl-run"]') !== null,
    )
    // The tasks tab reuses the overview's cached download list.
    expect(webtask.calls.filter((call) => call === 'list')).toHaveLength(1)
    expect(
      (document.querySelector('.management-section[data-section="overview"]') as HTMLElement).hidden,
    ).toBe(true)
    center.close()
  })

  it('shows 暂无需要处理 when only disabled, revoked or healthy devices/plugins exist', async () => {
    const fake = new FakeManagementAdminClient()
    fake.pluginsData = {
      plugins: [
        dshPlugin(),
        externalPlugin(),
        { pluginId: 'off', enabled: false, healthy: false, state: 'disabled' },
      ],
    }
    fake.devices = [
      { deviceId: 'online', online: true, lastSeenMs: 0 },
      { deviceId: 'recent', online: false, lastSeenMs: Date.now() },
      { deviceId: 'revoked-old', online: false, lastSeenMs: 1, revokedAtMs: 5 },
    ]
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask: new FakeWebtask([]),
      confirm: () => true,
    })
    center.open()
    await waitFor(
      () =>
        document
          .querySelector('[data-role="management-attention"]')
          ?.textContent?.includes('暂无需要处理') === true,
    )
    const attention = document.querySelector<HTMLElement>('[data-role="management-attention"]')!
    expect(attention.querySelector('[data-action="management-attention"]')).toBeNull()
    center.close()
  })

  it('keeps overview attention blocks when one source fails', async () => {
    const fake = new FakeManagementAdminClient()
    fake.devicesError = new Error('devices down')
    fake.pluginsData = {
      plugins: [
        { pluginId: 'broken', enabled: true, healthy: false, failed: true, state: 'failed' },
      ],
    }
    const webtask = new FakeWebtask([downloadJob({ jobId: 'dl-run' })])
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open()
    await waitFor(() => {
      const section = document.querySelector('.management-section[data-section="overview"]')
      return (
        section?.textContent?.includes('插件异常') === true &&
        section.textContent.includes('devices down')
      )
    })
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="overview"]',
    )!
    const attention = section.querySelector<HTMLElement>('[data-role="management-attention"]')!
    expect(attention.textContent).toContain('插件异常')
    expect(attention.textContent).toContain('下载任务进行中')
    expect(section.textContent).toContain('设备：devices down')
    center.close()
  })

  it('merges plugin jobs and downloads, cancels active downloads and refreshes both', async () => {
    const fake = new FakeManagementAdminClient()
    const webtask = new FakeWebtask([
      downloadJob({ jobId: 'dl-run', state: 'running', path: 'docs/a.bin', bytes: 10, total: 100 }),
      downloadJob({ jobId: 'dl-done', state: 'succeeded', path: 'docs/b.bin' }),
    ])
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open('tasks')
    await waitFor(
      () =>
        document.querySelector('.management-download-row[data-job-id="dl-run"]') !== null &&
        fake.calls.includes('jobs.list') &&
        webtask.calls.includes('list'),
    )
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="tasks"]',
    )!
    expect(section.querySelector('[data-operation-id="job-old"]')?.textContent).toContain('job-old')
    const runRow = document.querySelector<HTMLElement>(
      '.management-download-row[data-job-id="dl-run"]',
    )!
    expect(runRow.textContent).toContain('state=running')
    expect(runRow.textContent).toContain('path=docs/a.bin')
    expect(runRow.textContent).toContain('bytes=10/100')
    expect(
      document.querySelector(
        '[data-action="management-webtask-cancel"][data-job-id="dl-run"]',
      ),
    ).not.toBeNull()
    expect(
      document.querySelector(
        '[data-action="management-webtask-cancel"][data-job-id="dl-done"]',
      ),
    ).toBeNull()

    document
      .querySelector<HTMLButtonElement>(
        '[data-action="management-webtask-cancel"][data-job-id="dl-run"]',
      )!
      .click()
    await waitFor(
      () =>
        webtask.cancelCalls[0] === 'dl-run' &&
        document.querySelector<HTMLElement>(
          '.management-download-row[data-job-id="dl-run"]',
        )?.dataset.state === 'canceled',
    )
    expect(webtask.calls.filter((call) => call === 'list')).toHaveLength(2)
    expect(
      document.querySelector(
        '[data-action="management-webtask-cancel"][data-job-id="dl-run"]',
      ),
    ).toBeNull()
    expect(
      document.querySelector<HTMLElement>(
        '.management-download-row[data-job-id="dl-run"]',
      )?.textContent,
    ).toContain('state=canceled')

    const jobsBefore = fake.calls.filter((call) => call === 'jobs.list').length
    const downloadsBefore = webtask.calls.filter((call) => call === 'list').length
    document.querySelector<HTMLButtonElement>('[data-action="management-refresh"]')!.click()
    await waitFor(
      () =>
        fake.calls.filter((call) => call === 'jobs.list').length > jobsBefore &&
        webtask.calls.filter((call) => call === 'list').length > downloadsBefore,
    )
    center.close()
  })

  it('offers retry only for failed/canceled retryable downloads, retries and refreshes', async () => {
    const fake = new FakeManagementAdminClient()
    const webtask = new FakeWebtask([
      downloadJob({
        jobId: 'dl-failed',
        state: 'failed',
        error: 'webtask.network',
        finishedAtMs: 1_700_000_002_000,
        retryable: true,
      }),
      downloadJob({
        jobId: 'dl-canceled',
        state: 'canceled',
        error: 'webtask.canceled',
        finishedAtMs: 1_700_000_002_000,
        retryable: true,
      }),
      downloadJob({
        jobId: 'dl-interrupted',
        state: 'failed',
        error: 'webtask.interrupted',
        finishedAtMs: 1_700_000_002_000,
        retryable: false,
      }),
      downloadJob({ jobId: 'dl-run', state: 'running', retryable: false }),
      downloadJob({
        jobId: 'dl-done',
        state: 'succeeded',
        finishedAtMs: 1_700_000_002_000,
        retryable: false,
      }),
    ])
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open('tasks')
    await waitFor(
      () =>
        document.querySelector(
          '[data-action="management-webtask-retry"][data-job-id="dl-failed"]',
        ) !== null && webtask.calls.includes('list'),
    )
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="tasks"]',
    )!
    const retryButton = (jobId: string) =>
      section.querySelector(
        `[data-action="management-webtask-retry"][data-job-id="${jobId}"]`,
      )
    const cancelButton = (jobId: string) =>
      section.querySelector(
        `[data-action="management-webtask-cancel"][data-job-id="${jobId}"]`,
      )

    expect(retryButton('dl-failed')).not.toBeNull()
    expect(retryButton('dl-canceled')).not.toBeNull()
    expect(retryButton('dl-interrupted')).toBeNull()
    expect(retryButton('dl-run')).toBeNull()
    expect(retryButton('dl-done')).toBeNull()
    // Active jobs keep the cancel action; retry never replaces it.
    expect(cancelButton('dl-run')).not.toBeNull()
    expect(cancelButton('dl-failed')).toBeNull()
    expect(cancelButton('dl-canceled')).toBeNull()

    let listsBefore = webtask.calls.filter((call) => call === 'list').length
    const failedRetry = retryButton('dl-failed') as HTMLButtonElement
    failedRetry.click()
    await waitFor(
      () =>
        webtask.retryCalls[0] === 'dl-failed' &&
        webtask.calls.filter((call) => call === 'list').length > listsBefore &&
        section.querySelector(
          '.management-download-row[data-job-id="dl-failed-retry"]',
        ) !== null,
    )
    expect(webtask.calls).toContain('retry:dl-failed')
    expect(section.querySelector('.management-download-row[data-job-id="dl-failed"]')).not.toBeNull()
    expect(
      section.querySelector<HTMLElement>(
        '.management-download-row[data-job-id="dl-failed-retry"]',
      )?.dataset.state,
    ).toBe('queued')
    expect(section.textContent).not.toContain('重试下载任务失败')

    listsBefore = webtask.calls.filter((call) => call === 'list').length
    const canceledRetry = retryButton('dl-canceled') as HTMLButtonElement
    canceledRetry.click()
    await waitFor(
      () =>
        webtask.retryCalls[1] === 'dl-canceled' &&
        webtask.calls.filter((call) => call === 'list').length > listsBefore &&
        section.querySelector(
          '.management-download-row[data-job-id="dl-canceled-retry"]',
        ) !== null,
    )
    expect(webtask.calls).toContain('retry:dl-canceled')
    center.close()
  })

  it('shows an error and keeps the retry button when download retry fails', async () => {
    const fake = new FakeManagementAdminClient()
    const webtask = new FakeWebtask([
      downloadJob({
        jobId: 'dl-failed',
        state: 'failed',
        error: 'webtask.network',
        finishedAtMs: 1_700_000_002_000,
        retryable: true,
      }),
    ])
    webtask.retryError = new Error('retry refused')
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open('tasks')
    await waitFor(
      () =>
        document.querySelector(
          '[data-action="management-webtask-retry"][data-job-id="dl-failed"]',
        ) !== null,
    )
    document
      .querySelector<HTMLButtonElement>(
        '[data-action="management-webtask-retry"][data-job-id="dl-failed"]',
      )!
      .click()
    await waitFor(
      () =>
        document.querySelector('.management-section[data-section="tasks"]')
          ?.textContent?.includes('重试下载任务失败') === true &&
        (document
          .querySelector('.management-section[data-section="tasks"]')
          ?.textContent?.includes('retry refused') ?? false),
    )
    expect(webtask.calls.filter((call) => call === 'list')).toHaveLength(1)
    expect(
      document.querySelector(
        '[data-action="management-webtask-retry"][data-job-id="dl-failed"]',
      ),
    ).not.toBeNull()
    center.close()
  })

  it('shows plugin jobs and a graceful note when webtask is unavailable', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open('tasks')
    await waitFor(
      () =>
        fake.calls.includes('jobs.list') &&
        document.querySelector('.management-job-row[data-operation-id="job-old"]') !== null,
    )
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="tasks"]',
    )!
    expect(section.textContent).toContain('未提供 webtask.v1')
    expect(section.querySelector('.management-download-row')).toBeNull()
    center.close()
  })

  it('keeps plugin jobs when the download list fails and downloads when the job list fails', async () => {
    const failingDownloads = new FakeManagementAdminClient()
    const listError = new FakeWebtask([downloadJob({ jobId: 'dl-run' })])
    listError.listError = new Error('downloads down')
    const centerA = new ManagementCenter({
      client: failingDownloads,
      document,
      access: managedAccess(),
      webtask: listError,
      confirm: () => true,
    })
    centerA.open('tasks')
    await waitFor(
      () =>
        document.querySelector('.management-job-row[data-operation-id="job-old"]') !== null &&
        (document
          .querySelector('.management-section[data-section="tasks"]')
          ?.textContent?.includes('downloads down') ?? false),
    )
    expect(document.querySelector('.management-download-row')).toBeNull()
    centerA.close()

    const failingJobs = new FakeManagementAdminClient()
    failingJobs.jobsError = new Error('jobs down')
    const downloads = new FakeWebtask([downloadJob({ jobId: 'dl-run' })])
    const centerB = new ManagementCenter({
      client: failingJobs,
      document,
      access: managedAccess(),
      webtask: downloads,
      confirm: () => true,
    })
    centerB.open('tasks')
    await waitFor(
      () =>
        document.querySelector('.management-download-row[data-job-id="dl-run"]') !== null &&
        (document
          .querySelector('.management-section[data-section="tasks"]')
          ?.textContent?.includes('jobs down') ?? false),
    )
    expect(document.querySelector('[data-operation-id="job-old"]')).toBeNull()
    centerB.close()
  })

  it('shows the interrupted label for downloads failed by a server restart', async () => {
    const fake = new FakeManagementAdminClient()
    const webtask = new FakeWebtask([
      downloadJob({
        jobId: 'dl-interrupted',
        state: 'failed',
        error: 'webtask.interrupted',
        finishedAtMs: 1_700_000_002_000,
      }),
    ])
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open('tasks')
    await waitFor(
      () =>
        document.querySelector('.management-download-row[data-job-id="dl-interrupted"]') !== null,
    )
    const row = document.querySelector<HTMLElement>(
      '.management-download-row[data-job-id="dl-interrupted"]',
    )!
    expect(row.textContent).toContain('取回被服务重启中断，需重新发起')
    expect(row.textContent).toContain('webtask.interrupted')
    expect(row.querySelector('[data-action="management-webtask-cancel"]')).toBeNull()
    expect(row.querySelector('[data-action="management-webtask-retry"]')).toBeNull()
    center.close()
  })

  it('shows an error and keeps the cancel button when download cancellation fails', async () => {
    const fake = new FakeManagementAdminClient()
    const webtask = new FakeWebtask([downloadJob({ jobId: 'dl-run', state: 'queued' })])
    webtask.cancelError = new Error('cancel refused')
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      webtask,
      confirm: () => true,
    })
    center.open('tasks')
    await waitFor(
      () =>
        document.querySelector(
          '[data-action="management-webtask-cancel"][data-job-id="dl-run"]',
        ) !== null,
    )
    document
      .querySelector<HTMLButtonElement>(
        '[data-action="management-webtask-cancel"][data-job-id="dl-run"]',
      )!
      .click()
    await waitFor(
      () =>
        document
          .querySelector('.management-section[data-section="tasks"]')
          ?.textContent?.includes('取消下载任务失败') === true &&
        (document
          .querySelector('.management-section[data-section="tasks"]')
          ?.textContent?.includes('cancel refused') ?? false),
    )
    expect(webtask.calls.filter((call) => call === 'list')).toHaveLength(1)
    expect(
      document.querySelector(
        '[data-action="management-webtask-cancel"][data-job-id="dl-run"]',
      ),
    ).not.toBeNull()
    center.close()
  })

  it('sorts devices online first then lastSeen and shows online/offline/never labels', async () => {
    const fake = new FakeManagementAdminClient()
    fake.devices = [
      { deviceId: 'never', name: 'Never', online: false, lastSeenMs: 0, createdAtMs: 1 },
      {
        deviceId: 'old',
        name: 'Old',
        role: 'admin',
        effectiveRole: 'owner',
        online: false,
        lastSeenMs: 1000,
        revokedAtMs: 123,
      },
      { deviceId: 'online-old', name: 'OnlineOld', online: true, lastSeenMs: 1000 },
      { deviceId: 'online-new', name: 'OnlineNew', online: true, lastSeenMs: 5000 },
      { deviceId: 'offline-new', name: 'OfflineNew', online: false, lastSeenMs: 3000 },
    ]
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('access')
    await waitFor(() => document.querySelectorAll('.admin-device-row').length === 5)
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="access"]',
    )!
    const rows = Array.from(
      section.querySelectorAll<HTMLElement>('.admin-device-row'),
    )
    expect(rows.map((row) => row.dataset.deviceId)).toEqual([
      'online-new',
      'online-old',
      'offline-new',
      'old',
      'never',
    ])
    const headers = Array.from(section.querySelectorAll('th')).map((th) => th.textContent)
    expect(headers).toContain('状态/最后出现')
    expect(headers).toContain('effectiveRole')
    expect(rows[0]?.textContent).toContain('在线')
    expect(rows[2]?.textContent).toContain('离线 · 最后出现')
    expect(rows[4]?.textContent).toContain('从未连接')
    expect(rows[3]?.textContent).toContain('owner')
    expect(rows[3]?.textContent).toContain('123')
    expect(rows[3]?.querySelector('[data-action="management-device-revoke"]')).toBeNull()
    expect(rows[3]?.querySelector('[data-action="management-device-rename"]')).not.toBeNull()
    center.close()
  })

  it('renames devices through an injected prompt, allows clearing and reports failures', async () => {
    const fake = new FakeManagementAdminClient()
    fake.devices = [{ deviceId: 'dev-1', name: 'Tablet', role: 'admin', createdAtMs: 1 }]
    const prompts: Array<{ message: string; initial?: string }> = []
    let answer: string | null = 'New Name'
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      prompt: (message, initial) => {
        prompts.push({ message, ...(initial !== undefined ? { initial } : {}) })
        return answer
      },
    })
    center.open('access')
    await waitFor(
      () => document.querySelector('[data-action="management-device-rename"]') !== null,
    )
    const clickRename = (): void => {
      document
        .querySelector<HTMLButtonElement>('[data-action="management-device-rename"]')!
        .click()
    }
    clickRename()
    await waitFor(() => fake.renameCalls.length === 1)
    expect(prompts[0]?.initial).toBe('Tablet')
    expect(fake.renameCalls[0]).toEqual({ deviceId: 'dev-1', name: 'New Name' })
    await waitFor(
      () =>
        document.querySelector('.admin-device-row')?.textContent?.includes('New Name') ===
        true,
    )

    answer = ''
    const listCallsBeforeClear = fake.calls.filter((call) => call === 'devices.list').length
    clickRename()
    await waitFor(() => fake.renameCalls.length === 2)
    expect(prompts[1]?.initial).toBe('New Name')
    expect(fake.renameCalls[1]).toEqual({ deviceId: 'dev-1', name: '' })
    await waitFor(
      () =>
        fake.calls.filter((call) => call === 'devices.list').length >
          listCallsBeforeClear &&
        (document.querySelector('.admin-device-row')?.textContent?.includes('New Name') ===
          false),
    )

    fake.renameError = new Error('auth.invalid_request: bad device name')
    answer = 'bad name'
    const listCallsBeforeFailure = fake.calls.filter((call) => call === 'devices.list').length
    clickRename()
    await waitFor(
      () =>
        document
          .querySelector('.management-section[data-section="access"]')
          ?.textContent?.includes('重命名设备失败') === true &&
        (document
          .querySelector('.management-section[data-section="access"]')
          ?.textContent?.includes('bad device name') ?? false),
    )
    expect(fake.calls.filter((call) => call === 'devices.list')).toHaveLength(
      listCallsBeforeFailure,
    )

    answer = null
    clickRename()
    await new Promise((resolve) => setTimeout(resolve, 20))
    expect(fake.renameCalls).toHaveLength(3)
    center.close()
  })

  it('loads the audit timeline only on diagnostics and renders returned event order as text', async () => {
    const fake = new FakeManagementAdminClient()
    const events = [
      auditEvent({
        id: 3,
        tsMs: 1_700_000_003_000,
        op: '<b>devices.rename</b>',
        source: 'local',
        deviceId: '',
        ok: false,
        code: 'auth.failed',
        targetDeviceId: 'dev-<i>2</i>',
      }),
      auditEvent({
        id: 2,
        tsMs: 1_700_000_001_000,
        op: 'plugins.enable',
        source: 'console',
        deviceId: '',
        ok: true,
        code: '',
      }),
      auditEvent({
        id: 1,
        tsMs: 1_700_000_002_000,
        op: 'workspaces.update',
        source: 'remote',
        deviceId: 'dev-remote',
        ok: true,
        code: '',
        targetWorkspaceId: 'ws-a',
        targetPluginId: 'dev.example.echo',
        targetJobId: 'job-9',
      }),
    ]
    // Deliberately not ordered by tsMs: the timeline must preserve the
    // server's newest-first order instead of re-sorting client-side.
    fake.auditData = { events }
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open()
    await waitFor(() => fake.calls.length === 4)
    expect(fake.calls).not.toContain('audit.list')

    center.selectTab('tasks')
    await waitFor(() => fake.calls.includes('jobs.list'))
    expect(fake.calls).not.toContain('audit.list')

    center.selectTab('diagnostics')
    await waitFor(
      () => document.querySelectorAll('.management-audit-event').length === events.length,
    )
    expect(fake.calls.filter((call) => call === 'audit.list')).toHaveLength(1)
    expect(fake.auditLimits).toEqual([50])
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="diagnostics"]',
    )!
    const timeline = section.querySelector<HTMLElement>(
      '[data-role="management-audit-timeline"]',
    )!
    expect(section.textContent).toContain('最近管理操作')
    const rows = Array.from(
      timeline.querySelectorAll<HTMLElement>('.management-audit-event'),
    )
    expect(rows.map((row) => row.dataset.op)).toEqual(events.map((event) => event.op))
    expect(rows[0]?.textContent).toContain(new Date(events[0]!.tsMs).toLocaleString())
    expect(rows[0]?.textContent).toContain('local/本机')
    expect(rows[0]?.textContent).toContain('失败（auth.failed）')
    expect(rows[0]?.textContent).toContain('目标 device=dev-<i>2</i>')
    expect(rows[0]?.textContent).toContain('<b>devices.rename</b>')
    expect(rows[1]?.textContent).toContain('console/本机')
    expect(rows[1]?.textContent).toContain('成功')
    expect(rows[2]?.textContent).toContain('remote/dev-remote')
    expect(rows[2]?.textContent).toContain(
      '目标 workspace=ws-a plugin=dev.example.echo job=job-9',
    )
    expect(timeline.querySelector('b')).toBeNull()
    expect(timeline.querySelector('i')).toBeNull()

    // Switching away and back reuses the diagnostics cache.
    center.selectTab('tasks')
    center.selectTab('diagnostics')
    await new Promise((resolve) => setTimeout(resolve, 10))
    expect(fake.calls.filter((call) => call === 'audit.list')).toHaveLength(1)
    center.close()
  })

  it('shows the audit timeline empty state', async () => {
    const fake = new FakeManagementAdminClient()
    fake.auditData = { events: [] }
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open('diagnostics')
    await waitFor(
      () =>
        document
          .querySelector('[data-role="management-audit-timeline"]')
          ?.textContent?.includes('暂无管理操作') === true,
    )
    const timeline = document.querySelector<HTMLElement>(
      '[data-role="management-audit-timeline"]',
    )!
    expect(timeline.querySelector('.management-audit-event')).toBeNull()
    expect(fake.calls).toContain('audit.list')
    center.close()
  })

  it('isolates audit timeline errors from the rest of diagnostics', async () => {
    const fake = new FakeManagementAdminClient()
    fake.auditError = new Error('audit down')
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open('diagnostics')
    await waitFor(() => {
      const text =
        document.querySelector('.management-section[data-section="diagnostics"]')
          ?.textContent ?? ''
      return text.includes('最近管理操作加载失败：audit down') && text.includes('ready: true')
    })
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="diagnostics"]',
    )!
    const timeline = section.querySelector<HTMLElement>(
      '[data-role="management-audit-timeline"]',
    )!
    expect(timeline.querySelector('.management-audit-event')).toBeNull()
    const auditError = timeline.querySelector<HTMLElement>('.management-audit-error')!
    expect(auditError.getAttribute('role')).toBe('alert')
    expect(auditError.textContent).toContain('audit down')
    expect(section.textContent).toContain('插件')
    const topError = document.querySelector<HTMLElement>(
      '.management-panel > .management-tab-error',
    )
    expect(topError?.hidden).toBe(true)
    expect(topError?.textContent).toBe('')
    center.close()
  })

  it('re-fetches the audit timeline on diagnostics refresh', async () => {
    const fake = new FakeManagementAdminClient()
    fake.auditData = { events: [auditEvent({ id: 1, op: 'before-refresh' })] }
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open('diagnostics')
    await waitFor(
      () =>
        document.querySelector('.management-audit-event')?.getAttribute('data-op') ===
        'before-refresh',
    )
    fake.auditData = {
      events: [
        auditEvent({ id: 2, op: 'after-refresh', source: 'local', deviceId: '' }),
      ],
    }
    const statusBefore = fake.calls.filter((call) => call === 'status.get').length
    document
      .querySelector<HTMLButtonElement>('[data-action="management-refresh"]')!
      .click()
    await waitFor(
      () =>
        fake.calls.filter((call) => call === 'audit.list').length === 2 &&
        document.querySelectorAll('.management-audit-event').length === 1 &&
        document.querySelector('.management-audit-event')?.getAttribute('data-op') ===
          'after-refresh',
    )
    expect(fake.auditLimits).toEqual([50, 50])
    expect(fake.calls.filter((call) => call === 'status.get').length).toBeGreaterThan(
      statusBefore,
    )
    expect(document.querySelector('.management-audit-event')?.textContent).toContain(
      'local/本机',
    )
    center.close()
  })

  it('calls onReconnect explicitly from the plugin-change hint without hiding it', async () => {
    const fake = new FakeManagementAdminClient()
    const onReconnect = vi.fn()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      pluginPollIntervalMs: 60_000,
      onReconnect,
    })
    center.open('plugins')
    await waitFor(
      () => document.querySelector('.plugin-center-plugin-row[data-plugin-id="dsh"]') !== null,
    )
    document
      .querySelector<HTMLButtonElement>(
        '.plugin-center-plugin-row[data-plugin-id="dsh"] [data-action="plugin-center-disable"]',
      )!
      .click()
    await waitFor(
      () =>
        (document.querySelector('[data-role="management-reconnect-hint"]') as HTMLElement | null)
          ?.hidden === false,
    )
    expect(onReconnect).not.toHaveBeenCalled()
    const hint = document.querySelector<HTMLElement>(
      '[data-role="management-reconnect-hint"]',
    )!
    const reconnectButton = hint.querySelector<HTMLButtonElement>(
      '[data-action="management-reconnect"]',
    )!
    reconnectButton.click()
    expect(onReconnect).toHaveBeenCalledTimes(1)
    expect(hint.hidden).toBe(false)
    await new Promise((resolve) => setTimeout(resolve, 20))
    expect(onReconnect).toHaveBeenCalledTimes(1)
    expect(hint.hidden).toBe(false)
    center.close()
  })

  it('lazily loads network diagnostics only on the diagnostics tab and renders local/server/ping data', async () => {
    const fake = new FakeManagementAdminClient()
    const network = new FakeNetworkProvider()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      network,
    })
    center.open()
    await waitFor(() => fake.calls.length === 4)
    expect(network.calls).toEqual([])
    expect(document.querySelector('[data-role="network-section"]')).toBeNull()

    center.selectTab('tasks')
    await waitFor(() => fake.calls.includes('jobs.list'))
    expect(network.calls).toEqual([])

    center.selectTab('diagnostics')
    await waitFor(() => networkSectionText().includes('conn-1'))
    expect(network.calls).toEqual(['requestServerStatus'])
    const text = networkSectionText()
    expect(text).toContain('连接状态: ready')
    expect(text).toContain('会话: net-session')
    expect(text).toContain('连接时长: 250 ms')
    expect(text).toContain('重连次数: 2')
    expect(text).toContain('最近错误: client.connection_lost: connection closed (code 1006)')
    expect(text).toContain('本端流量: 入 100 字节 / 3 帧；出 200 字节 / 4 帧')
    expect(text).toContain('connectionId: conn-1')
    expect(text).toContain('duration: 12345 ms')
    expect(text).toContain('rx/tx: rx 1234 字节 · tx 5678 字节')
    expect(text).toContain('frames: rx 10 · tx 20')
    expect(text).toContain('requests: 5')
    expect(text).toContain('streams: 入 111 字节 · 出 222 字节')
    expect(text).toContain('serverTime: 1790000000000')
    expect(text).toContain('最近: 20 ms')
    expect(text).toContain('平均: 15 ms')
    expect(text).toContain('最小: 10 ms')
    expect(text).toContain('最大: 20 ms')
    expect(text).toContain('jitter: 10 ms')
    expect(text).toContain('lost: 1/3')
    expect(text).toContain('应用层 WSS ping，不含 Tailscale 路径信息')
    expect(
      document.querySelector<HTMLButtonElement>('[data-action="network-ping"]'),
    ).not.toBeNull()
    expect(
      document.querySelector<HTMLButtonElement>('[data-action="network-refresh"]'),
    ).not.toBeNull()

    // Switching away and back reuses the diagnostics network cache.
    center.selectTab('tasks')
    center.selectTab('diagnostics')
    await settle()
    expect(network.calls).toEqual(['requestServerStatus'])
    expect(networkSectionText()).toContain('connectionId: conn-1')
    center.close()
  })

  it('runs a manual network ping and refreshes only the network status block', async () => {
    const fake = new FakeManagementAdminClient()
    const network = new FakeNetworkProvider()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      network,
    })
    center.open('diagnostics')
    await waitFor(() => networkSectionText().includes('connectionId: conn-1'))
    const auditCallsBefore = fake.calls.filter((call) => call === 'audit.list').length
    const adminCallsBefore = [...fake.calls]

    document.querySelector<HTMLButtonElement>('[data-action="network-ping"]')!.click()
    await waitFor(() => networkSectionText().includes('平均: 25 ms'))
    expect(network.calls).toEqual(['requestServerStatus', 'ping'])
    const pingText = networkSectionText()
    expect(pingText).toContain('最近: 40 ms')
    expect(pingText).toContain('平均: 25 ms')
    expect(pingText).toContain('最小: 10 ms')
    expect(pingText).toContain('最大: 40 ms')
    expect(pingText).toContain('jitter: 10 ms')
    expect(pingText).toContain('lost: 1/5')
    expect(network.calls.filter((call) => call === 'requestServerStatus')).toHaveLength(1)
    expect(networkSectionHtml()).not.toContain('<script')

    network.serverData = serverStatus({ connectionId: 'conn-2', durationMs: 99 })
    document.querySelector<HTMLButtonElement>('[data-action="network-refresh"]')!.click()
    await waitFor(() => networkSectionText().includes('connectionId: conn-2'))
    expect(network.calls).toEqual(['requestServerStatus', 'ping', 'requestServerStatus'])
    expect(networkSectionText()).toContain('duration: 99 ms')
    // Network refresh does not re-fetch or rebuild the other diagnostics blocks.
    expect(fake.calls).toEqual(adminCallsBefore)
    expect(fake.calls.filter((call) => call === 'audit.list')).toHaveLength(auditCallsBefore)
    center.close()
  })

  it('isolates network status and ping failures from the rest of diagnostics', async () => {
    const fake = new FakeManagementAdminClient()
    const network = new FakeNetworkProvider()
    network.requestError = new Error('network down')
    network.pingError = new Error('ping blocked')
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      network,
    })
    center.open('diagnostics')
    await waitFor(() => networkSectionText().includes('服务器连接状态加载失败：network down'))
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="diagnostics"]',
    )!
    await waitFor(() => section.textContent?.includes('ready: true') === true)
    expect(networkSectionText()).toContain('连接状态: ready')
    expect(networkSectionText()).toContain('本端流量: 入 100 字节 / 3 帧')
    expect(networkSectionText()).toContain('应用层 WSS ping，不含 Tailscale 路径信息')
    expect(
      document.querySelector<HTMLElement>('.management-panel > .management-tab-error')?.hidden,
    ).toBe(true)

    document.querySelector<HTMLButtonElement>('[data-action="network-ping"]')!.click()
    await waitFor(() => networkSectionText().includes('Ping 失败：ping blocked'))
    expect(networkSectionText()).toContain('服务器连接状态加载失败：network down')
    expect(
      document.querySelector<HTMLElement>('.management-panel > .management-tab-error')?.hidden,
    ).toBe(true)
    expect(section.textContent).toContain('ready: true')
    center.close()
  })

  it('shows the network section as unavailable when no provider is present', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open('diagnostics')
    await waitFor(() => networkSectionText().includes('网络状态不可用'))
    expect(networkSectionText()).toContain('当前连接未提供网络指标')
    expect(document.querySelector('[data-action="network-ping"]')).toBeNull()
    expect(document.querySelector('[data-action="network-refresh"]')).toBeNull()
    const section = document.querySelector<HTMLElement>(
      '.management-section[data-section="diagnostics"]',
    )!
    await waitFor(() => section.textContent?.includes('ready: true') === true)
    expect(section.textContent).toContain('诊断')
    center.close()
  })

  it('ignores a late server-status response after the overlay is unmounted', async () => {
    const fake = new FakeManagementAdminClient()
    const network = new FakeNetworkProvider()
    const pending = deferred<ServerConnectionStatus>()
    network.serverDeferred = pending
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      network,
    })
    center.open('diagnostics')
    await waitFor(() => networkSectionText().includes('正在加载服务器连接状态'))
    expect(network.calls).toEqual(['requestServerStatus'])

    center.close()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    pending.resolve(serverStatus({ connectionId: 'late-conn' }))
    await settle()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    expect(document.querySelector('[data-role="network-section"]')).toBeNull()
  })

  it('ignores a late ping response after the overlay is unmounted', async () => {
    const fake = new FakeManagementAdminClient()
    const network = new FakeNetworkProvider()
    const pending = deferred<PingSummary>()
    network.pingDeferred = pending
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      network,
    })
    center.open('diagnostics')
    await waitFor(() => networkSectionText().includes('connectionId: conn-1'))
    document.querySelector<HTMLButtonElement>('[data-action="network-ping"]')!.click()
    await waitFor(() => network.calls.includes('ping'))
    expect(networkSectionText()).toContain('正在 ping 服务器')

    center.close()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    pending.resolve({
      count: 5,
      lost: 0,
      samplesMs: [1, 1, 1, 1, 1],
      min: 1,
      max: 1,
      avg: 1,
      jitterMs: 0,
    })
    await settle()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    expect(document.querySelector('[data-role="network-section"]')).toBeNull()
  })

  it('ignores an older server-status response superseded by a network refresh', async () => {
    const fake = new FakeManagementAdminClient()
    const network = new FakeNetworkProvider()
    const first = deferred<ServerConnectionStatus>()
    network.serverDeferred = first
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
      network,
    })
    center.open('diagnostics')
    await waitFor(() => networkSectionText().includes('正在加载服务器连接状态'))

    const second = deferred<ServerConnectionStatus>()
    network.serverDeferred = second
    document.querySelector<HTMLButtonElement>('[data-action="network-refresh"]')!.click()
    await waitFor(() => network.calls.filter((call) => call === 'requestServerStatus').length === 2)

    first.resolve(serverStatus({ connectionId: 'stale-conn', durationMs: 111 }))
    await settle()
    expect(networkSectionText()).not.toContain('stale-conn')

    second.resolve(serverStatus({ connectionId: 'fresh-conn', durationMs: 222 }))
    await waitFor(() => networkSectionText().includes('connectionId: fresh-conn'))
    expect(networkSectionText()).toContain('duration: 222 ms')
    expect(networkSectionText()).not.toContain('stale-conn')
    center.close()
  })

  it('owner config tab loads settings into the editable structured form', async () => {
    const fake = new FakeManagementAdminClient()
    fake.pluginSettingsData = pluginSettingsFixture()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('config')
    await waitFor(
      () => configInputEl('config-codeserver-workspace')?.value === '/srv/workspace',
    )
    expect(document.querySelector('[data-role="config-plugin-settings"]')).not.toBeNull()
    for (const role of [
      'config-hostterm-enabled',
      'config-hostterm-tmux',
      'config-hostterm-screen',
      'config-codeserver-workspace',
      'config-codeserver-sync-profile',
      'config-codeserver-sync-extensions',
      'config-codeserver-profile-source',
      'config-codeserver-extensions-source',
    ]) {
      const input = configInputEl(role)
      expect(input).not.toBeNull()
      expect(input?.name).toBe(role)
    }
    for (const action of ['config-save', 'config-reset', 'config-refresh']) {
      expect(document.querySelector(`[data-action="${action}"]`)).not.toBeNull()
    }
    expect(configInputEl('config-hostterm-enabled')?.checked).toBe(true)
    expect(configInputEl('config-hostterm-tmux')?.checked).toBe(true)
    expect(configInputEl('config-hostterm-screen')?.checked).toBe(true)
    expect(configInputEl('config-codeserver-sync-profile')?.checked).toBe(true)
    expect(configInputEl('config-codeserver-sync-extensions')?.checked).toBe(false)
    expect(configInputEl('config-codeserver-profile-source')?.value).toBe('/srv/profile')
    expect(configInputEl('config-codeserver-extensions-source')?.value).toBe('')
    expect(configSectionEl().textContent).toContain('stateDir 覆盖文件')
    expect(configSectionEl().textContent).toContain('platform.service')
    expect(fake.calls.filter((call) => call === 'pluginSettings.get')).toHaveLength(1)
    center.close()
  })

  it('shows the locked config explanation without plugin settings calls for managed access', async () => {
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess(),
      confirm: () => true,
    })
    center.open('config')
    await waitFor(() => fake.calls.includes('status.get'))
    await settle()
    expect(fake.calls).not.toContain('pluginSettings.get')
    expect(document.querySelector('[data-role="config-plugin-settings"]')).toBeNull()
    expect(document.querySelector('[data-action="config-save"]')).toBeNull()
    const text = configSectionEl().textContent ?? ''
    expect(text).toContain('受管远程 admin')
    expect(text).toContain('只读')
    center.close()
  })

  it('keeps owner-readonly access locked without plugin settings calls', async () => {
    const fake = new FakeManagementAdminClient()
    const access = computeManagementAccess({
      status: 'ready',
      role: 'admin',
      accessMode: 'owner',
      capabilities: [],
    })
    const center = new ManagementCenter({
      client: fake,
      document,
      access,
      confirm: () => true,
    })
    center.open('config')
    await waitFor(() => fake.calls.includes('status.get'))
    await settle()
    expect(fake.calls).not.toContain('pluginSettings.get')
    expect(document.querySelector('[data-role="config-plugin-settings"]')).toBeNull()
    expect(configSectionEl().textContent).toContain('只读')
    center.close()
  })

  it('saves the complete settings object once and displays the restart command', async () => {
    localStorage.clear()
    const fake = new FakeManagementAdminClient()
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('config')
    await waitFor(
      () => configInputEl('config-codeserver-workspace')?.value === '/srv/workspace',
    )
    const setCheck = (role: string, checked: boolean): void => {
      const input = configInputEl(role)!
      input.checked = checked
      input.dispatchEvent(new Event('change', { bubbles: true }))
    }
    const setText = (role: string, value: string): void => {
      const input = configInputEl(role)!
      input.value = value
      input.dispatchEvent(new Event('input', { bubbles: true }))
    }
    setCheck('config-hostterm-enabled', false)
    setCheck('config-hostterm-tmux', false)
    setText('config-codeserver-workspace', '/srv/new')
    setCheck('config-codeserver-sync-profile', false)
    setCheck('config-codeserver-sync-extensions', true)
    setText('config-codeserver-profile-source', '/srv/profile2')
    setText('config-codeserver-extensions-source', '/srv/ext2')
    const expected: AdminPluginSettings = {
      hostterm: { enabled: false, sources: ['screen'] },
      codeServer: {
        workspace: '/srv/new',
        syncProfile: false,
        syncExtensions: true,
        profileSource: '/srv/profile2',
        extensionsSource: '/srv/ext2',
      },
    }
    const pending = deferred<AdminPluginSettingsResult>()
    fake.pluginSettingsUpdateDeferred = pending
    const save = document.querySelector<HTMLButtonElement>('[data-action="config-save"]')!
    save.click()
    await waitFor(() => fake.pluginSettingsUpdatePayloads.length === 1)
    expect(fake.pluginSettingsUpdatePayloads[0]).toEqual(expected)
    const busySave = document.querySelector<HTMLButtonElement>('[data-action="config-save"]')!
    expect(busySave.disabled).toBe(true)
    busySave.click()
    save.click()
    expect(fake.pluginSettingsUpdatePayloads).toHaveLength(1)

    pending.resolve({ settings: expected, restartRequired: true })
    await waitFor(() => document.querySelector('[data-role="config-result"]') !== null)
    const resultText = document.querySelector('[data-role="config-result"]')?.textContent ?? ''
    expect(resultText).toContain('restartRequired=true')
    expect(resultText).toContain('已保存')
    expect(
      document.querySelector('[data-role="config-restart-command"]')?.textContent,
    ).toBe('systemctl --user restart platform.service')
    expect(configInputEl('config-hostterm-enabled')?.checked).toBe(false)
    expect(configInputEl('config-hostterm-tmux')?.checked).toBe(false)
    expect(configInputEl('config-hostterm-screen')?.checked).toBe(true)
    expect(configInputEl('config-codeserver-workspace')?.value).toBe('/srv/new')
    expect(configInputEl('config-codeserver-sync-extensions')?.checked).toBe(true)
    expect(configInputEl('config-codeserver-extensions-source')?.value).toBe('/srv/ext2')
    expect(
      document.querySelector<HTMLButtonElement>('[data-action="config-save"]')?.disabled,
    ).toBe(false)
    expect(localStorage.length).toBe(0)
    expect(window.location.href).not.toContain('/srv/new')
    center.close()
  })

  it('confirms before resetting and renders the restored settings and command', async () => {
    const fake = new FakeManagementAdminClient()
    let allow = false
    const confirm = vi.fn((_message: string) => allow)
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm,
    })
    center.open('config')
    await waitFor(
      () => configInputEl('config-codeserver-workspace')?.value === '/srv/workspace',
    )
    document.querySelector<HTMLButtonElement>('[data-action="config-reset"]')!.click()
    expect(confirm).toHaveBeenCalledTimes(1)
    expect(String(confirm.mock.calls[0]?.[0])).toContain('config.toml')
    expect(fake.pluginSettingsResetCalls).toBe(0)
    expect(document.querySelector('[data-role="config-result"]')).toBeNull()

    allow = true
    document.querySelector<HTMLButtonElement>('[data-action="config-reset"]')!.click()
    await waitFor(() => fake.pluginSettingsResetCalls === 1)
    await waitFor(() => document.querySelector('[data-role="config-result"]') !== null)
    expect(confirm).toHaveBeenCalledTimes(2)
    const resultText = document.querySelector('[data-role="config-result"]')?.textContent ?? ''
    expect(resultText).toContain('已恢复 config.toml 配置')
    expect(
      document.querySelector('[data-role="config-restart-command"]')?.textContent,
    ).toBe('systemctl --user restart platform.service')
    expect(configInputEl('config-hostterm-enabled')?.checked).toBe(false)
    expect(configInputEl('config-codeserver-workspace')?.value).toBe('')
    center.close()
  })

  it('isolates config load and save errors from the rest of management', async () => {
    const fake = new FakeManagementAdminClient()
    fake.pluginSettingsError = new Error('load boom')
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('config')
    await waitFor(() => document.querySelector('[data-role="config-error"]') !== null)
    expect(document.querySelector('[data-role="config-error"]')?.textContent).toContain(
      '加载配置失败：load boom',
    )
    expect(
      document.querySelector<HTMLButtonElement>('[data-action="config-save"]')?.disabled,
    ).toBe(true)

    center.selectTab('overview')
    await waitFor(
      () => document.querySelector('.management-section[data-section="overview"]')?.textContent?.includes('健康') === true,
    )
    expect(document.querySelector('.management-section[data-section="overview"]')?.textContent).toContain('概览')
    center.close()

    const saveFake = new FakeManagementAdminClient()
    const saveCenter = new ManagementCenter({
      client: saveFake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    saveCenter.open('config')
    await waitFor(
      () => configInputEl('config-codeserver-workspace')?.value === '/srv/workspace',
    )
    const workspace = configInputEl('config-codeserver-workspace')!
    workspace.value = '/srv/keep'
    workspace.dispatchEvent(new Event('input', { bubbles: true }))
    saveFake.pluginSettingsUpdateError = new Error('save boom')
    document.querySelector<HTMLButtonElement>('[data-action="config-save"]')!.click()
    await waitFor(() => document.querySelector('[data-role="config-error"]') !== null)
    expect(document.querySelector('[data-role="config-error"]')?.textContent).toContain(
      '保存配置失败：save boom',
    )
    expect(configInputEl('config-codeserver-workspace')?.value).toBe('/srv/keep')
    expect(saveFake.pluginSettingsUpdatePayloads[0]?.codeServer.workspace).toBe('/srv/keep')
    expect(document.querySelector('[data-role="config-result"]')).toBeNull()

    saveFake.pluginSettingsResetError = new Error('reset boom')
    document.querySelector<HTMLButtonElement>('[data-action="config-reset"]')!.click()
    await waitFor(() => document.querySelector('[data-role="config-error"]')?.textContent?.includes('恢复配置失败') === true)
    expect(configInputEl('config-codeserver-workspace')?.value).toBe('/srv/keep')
    saveCenter.close()
  })

  it('disables save while loading and ignores stale plugin settings responses', async () => {
    const fake = new FakeManagementAdminClient()
    const first = deferred<AdminPluginSettingsResult>()
    fake.pluginSettingsGetDeferred = first
    const center = new ManagementCenter({
      client: fake,
      document,
      access: managedAccess({ mode: 'owner', canEditLocalOnly: true }),
      confirm: () => true,
    })
    center.open('config')
    await waitFor(() => fake.calls.includes('pluginSettings.get'))
    expect(
      document.querySelector<HTMLButtonElement>('[data-action="config-save"]')?.disabled,
    ).toBe(true)
    await waitFor(() => fake.calls.includes('status.get'))
    await settle()
    const section = configSectionEl()
    const snapshot = section.innerHTML
    center.selectTab('overview')
    await settle()
    first.resolve({
      settings: {
        ...pluginSettingsFixture(),
        codeServer: { ...pluginSettingsFixture().codeServer, workspace: '/stale/a' },
      },
      restartRequired: true,
    })
    await settle()
    expect(section.innerHTML).toBe(snapshot)

    const second = deferred<AdminPluginSettingsResult>()
    fake.pluginSettingsGetDeferred = second
    center.selectTab('config')
    await waitFor(
      () => fake.calls.filter((call) => call === 'pluginSettings.get').length === 2,
    )
    expect(configInputEl('config-codeserver-workspace')?.value ?? '').not.toBe('/stale/a')
    second.resolve({
      settings: {
        ...pluginSettingsFixture(),
        codeServer: { ...pluginSettingsFixture().codeServer, workspace: '/fresh/b' },
      },
      restartRequired: true,
    })
    await waitFor(
      () => configInputEl('config-codeserver-workspace')?.value === '/fresh/b',
    )
    expect(
      document.querySelector<HTMLButtonElement>('[data-action="config-save"]')?.disabled,
    ).toBe(false)

    const third = deferred<AdminPluginSettingsResult>()
    fake.pluginSettingsGetDeferred = third
    document.querySelector<HTMLButtonElement>('[data-action="config-refresh"]')!.click()
    await waitFor(
      () => fake.calls.filter((call) => call === 'pluginSettings.get').length === 3,
    )
    center.close()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    third.resolve({
      settings: {
        ...pluginSettingsFixture(),
        codeServer: { ...pluginSettingsFixture().codeServer, workspace: '/late/c' },
      },
      restartRequired: true,
    })
    await settle()
    expect(document.querySelector('[data-role="config-plugin-settings"]')).toBeNull()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
  })
})
