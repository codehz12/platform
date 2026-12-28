// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { PluginCenter } from '../../src/plugin-center'
import { AdminClient } from '../../src/capabilities/admin'
import type {
  AdminAvailablePlugin,
  AdminOperation,
  AdminPluginOperationResult,
  AdminPluginsInstallParams,
  AdminPluginsListResult,
  AdminStatusResult,
} from '../../src/capabilities/admin'
import type { Connection } from '../../src/transport/connection'

function availablePlugin(overrides: Partial<AdminAvailablePlugin> = {}): AdminAvailablePlugin {
  return {
    repoId: 'curated',
    pluginId: 'dev.example.echo',
    name: 'Echo',
    summary: 'Echo plugin',
    versions: [
      {
        version: '1.0.0',
        serverApi: '>=1 <2',
        capabilities: ['echo.v1'],
        hostApi: ['instances'],
        permissions: { devices: ['serial'] },
        sha256: 'abcdef0123456789',
        size: 1234,
        compatible: true,
      },
    ],
    ...overrides,
  }
}

function builtinPlugin() {
  return {
    pluginId: 'pty',
    builtin: true,
    enabled: true,
    activeVersion: '1.1.0',
    source: 'builtin',
    healthy: true,
    state: 'ready',
    capabilities: ['pty.v1'],
  }
}

function makeOperation(id: string, state: AdminOperation['state'], overrides: Partial<AdminOperation> = {}): AdminOperation {
  return {
    operationId: id,
    op: 'install',
    pluginId: 'dev.example.echo',
    version: '1.0.0',
    state,
    phase: 'download',
    ...overrides,
  }
}

class FakePluginAdminClient extends AdminClient {
  status: AdminStatusResult = {
    ready: true,
    revision: 2,
    workspaces: [],
    instances: { total: 0, byCapability: {} },
    plugins: [builtinPlugin()],
    devices: { total: 0, admin: 0, revoked: 0 },
    jobs: { running: 0 },
  }
  plugins: AdminPluginsListResult = { plugins: [builtinPlugin()] }
  available: { plugins: AdminAvailablePlugin[] } = { plugins: [availablePlugin()] }
  jobs: AdminOperation[] = []
  failInstall = false
  pluginsError: Error | undefined
  availableError: Error | undefined
  jobsError: Error | undefined
  statusError: Error | undefined
  forbiddenCalls = 0
  installCalls: AdminPluginsInstallParams[] = []
  updateCalls: Array<{ pluginId: string; version?: string; repoId?: string }> = []
  enableCalls: Array<{ pluginId: string; version?: string }> = []
  disableCalls: string[] = []
  removeCalls: string[] = []
  rollbackCalls: Array<{ pluginId: string; version?: string }> = []
  operationPolls = 0
  private opSeq = 0
  private operations = new Map<string, { seq: AdminOperation[]; index: number }>()

  constructor() {
    super({} as Connection)
  }

  private operationSequence(overrides: Partial<AdminOperation> = {}, fail = false): AdminPluginOperationResult {
    const id = `op-${++this.opSeq}`
    const running = makeOperation(id, 'running', { ...overrides, phase: 'download' })
    const final = makeOperation(id, fail ? 'failed' : 'succeeded', {
      ...overrides,
      phase: fail ? 'download' : 'reconcile',
      ...(fail ? { errorCode: 'plugin.download_failed', errorMessage: 'package download failed' } : {}),
    })
    this.operations.set(id, { seq: [running, final], index: 0 })
    return { operationId: id, operation: running }
  }

  override async statusGet(): Promise<AdminStatusResult> {
    if (this.statusError !== undefined) throw this.statusError
    return this.status
  }
  override async pluginsList(): Promise<AdminPluginsListResult> {
    if (this.pluginsError !== undefined) throw this.pluginsError
    return this.plugins
  }
  override async pluginsAvailable(): Promise<{ plugins: AdminAvailablePlugin[] }> {
    if (this.availableError !== undefined) throw this.availableError
    return this.available
  }
  override async jobsList(): Promise<{ jobs: AdminOperation[] }> {
    if (this.jobsError !== undefined) throw this.jobsError
    return { jobs: this.jobs }
  }
  override async pluginsInstall(params: AdminPluginsInstallParams): Promise<AdminPluginOperationResult> {
    this.installCalls.push(params)
    const result = this.operationSequence({ op: 'install', pluginId: params.pluginId, version: params.version }, this.failInstall)
    if (!this.failInstall) {
      this.plugins = {
        plugins: [
          ...this.plugins.plugins,
          {
            pluginId: params.pluginId,
            builtin: false,
            enabled: params.enable !== false,
            activeVersion: params.version,
            source: 'plugin-store',
            healthy: true,
            state: 'ready',
            capabilities: ['echo.v1'],
          },
        ],
      }
    }
    return result
  }
  override async pluginsUpdate(params: { pluginId: string; version?: string; repoId?: string }): Promise<AdminPluginOperationResult> {
    this.updateCalls.push(params)
    return this.operationSequence({ op: 'update', pluginId: params.pluginId, version: params.version, repoId: params.repoId })
  }
  override async pluginsEnable(params: { pluginId: string; version?: string }): Promise<AdminPluginOperationResult> {
    this.enableCalls.push(params)
    this.plugins = {
      plugins: this.plugins.plugins.map((plugin) =>
        plugin.pluginId === params.pluginId ? { ...plugin, enabled: true } : plugin,
      ),
    }
    return this.operationSequence({ op: 'enable', pluginId: params.pluginId, version: params.version })
  }
  override async pluginsDisable(params: { pluginId: string }): Promise<AdminPluginOperationResult> {
    this.disableCalls.push(params.pluginId)
    this.plugins = {
      plugins: this.plugins.plugins.map((plugin) =>
        plugin.pluginId === params.pluginId ? { ...plugin, enabled: false } : plugin,
      ),
    }
    return this.operationSequence({ op: 'disable', pluginId: params.pluginId })
  }
  override async pluginsRemove(params: { pluginId: string }): Promise<AdminPluginOperationResult> {
    this.removeCalls.push(params.pluginId)
    return this.operationSequence({ op: 'remove', pluginId: params.pluginId })
  }
  override async pluginsRollback(params: { pluginId: string; version?: string }): Promise<AdminPluginOperationResult> {
    this.rollbackCalls.push(params)
    return this.operationSequence({ op: 'rollback', pluginId: params.pluginId, version: params.version })
  }
  override async pluginsOperation(id: string): Promise<{ operation: AdminOperation }> {
    this.operationPolls++
    const record = this.operations.get(id)
    if (record === undefined) throw new Error(`unknown operation ${id}`)
    const operation = record.seq[Math.min(record.index, record.seq.length - 1)] ?? record.seq[record.seq.length - 1]!
    record.index++
    return { operation }
  }

  private forbidden(): never {
    this.forbiddenCalls++
    throw new Error('forbidden admin call from PluginCenter')
  }
  override async instancesList(): Promise<never> { return this.forbidden() }
  override async workspacesList(): Promise<never> { return this.forbidden() }
  override async workspacesUpdate(): Promise<never> { return this.forbidden() }
  override async pluginGrantsList(): Promise<never> { return this.forbidden() }
  override async pluginGrantsSet(): Promise<never> { return this.forbidden() }
  override async devicesList(): Promise<never> { return this.forbidden() }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for plugin center')
    await new Promise((resolve) => setTimeout(resolve, 1))
  }
}

function openCenter(client: FakePluginAdminClient, onClose?: () => void): PluginCenter {
  const center = new PluginCenter({ client, document, pollIntervalMs: 1, ...(onClose ? { onClose } : {}) })
  center.open()
  return center
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('PluginCenter', () => {
  it('opens as an overlay with trust banner/tabs and loads only status/plugins/available/jobs', async () => {
    const fake = new FakePluginAdminClient()
    const center = openCenter(fake)
    const overlay = document.querySelector<HTMLElement>('[data-role="plugin-center-overlay"]')
    expect(overlay?.getAttribute('role')).toBe('dialog')
    expect(overlay?.getAttribute('aria-modal')).toBe('true')
    expect(document.querySelector('.plugin-center')?.textContent).toContain('插件中心')
    expect(document.querySelector('.plugin-center-trust-banner')?.textContent).toContain('受信任 curated 签名仓库')
    expect(document.querySelector('.plugin-center-trust-banner')?.textContent).toContain('同 UID')
    expect(document.querySelector('.plugin-center-trust-banner')?.textContent).toContain('无 OS 沙箱')
    expect(document.querySelector('.plugin-center-trust-banner')?.textContent).toContain('公共插件市场未开放')
    const tabs = document.querySelectorAll<HTMLButtonElement>('[data-action="plugin-center-tab"]')
    expect([...tabs].map((tab) => tab.dataset.tab)).toEqual(['installed', 'marketplace', 'jobs'])
    expect(document.querySelector('[data-action="plugin-center-tab"][data-tab="installed"]')?.getAttribute('aria-selected')).toBe('true')
    await waitFor(() => document.querySelector('.plugin-center-plugin-row[data-plugin-id="pty"]') !== null)
    expect(fake.forbiddenCalls).toBe(0)
    expect(fake.installCalls).toEqual([])
    const builtin = document.querySelector<HTMLElement>('.plugin-center-plugin-row[data-plugin-id="pty"]')!
    expect(builtin.textContent).toContain('内置（只读）')
    expect(builtin.querySelectorAll('button')).toHaveLength(0)
    // PluginCenter is an overlay, not a layout View.
    expect(document.querySelector('[data-role="layout"]')).toBeNull()
    center.dispose()
  })

  it('renders managed builtins with enable/disable only and an impact warning', async () => {
    const fake = new FakePluginAdminClient()
    fake.plugins = {
      plugins: [
        {
          ...builtinPlugin(),
          pluginId: 'dsh',
          managed: true,
          activeVersion: '0.2.0',
          capabilities: ['webapp.runtime.v1'],
        },
      ],
    }
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('.plugin-center-plugin-row[data-plugin-id="dsh"]') !== null)
    const row = document.querySelector<HTMLElement>('.plugin-center-plugin-row[data-plugin-id="dsh"]')!
    expect(row.textContent).toContain('内置 · 受管')
    expect(row.textContent).toContain('managed=true')
    expect(row.querySelector('[data-action="plugin-center-update"]')).toBeNull()
    expect(row.querySelector('[data-action="plugin-center-remove"]')).toBeNull()
    expect(row.querySelector('[data-action="plugin-center-rollback"]')).toBeNull()
    expect(row.querySelector('[data-role="plugin-center-managed-warning"]')?.textContent).toContain('attach')
    const disable = row.querySelector<HTMLButtonElement>('[data-action="plugin-center-disable"]')
    expect(disable).not.toBeNull()
    disable!.click()
    await waitFor(() => fake.disableCalls.includes('dsh'))
    await waitFor(() => document.querySelector('[data-action="plugin-center-enable"]:not(:disabled)') !== null)
    const enable = document.querySelector<HTMLButtonElement>('.plugin-center-plugin-row[data-plugin-id="dsh"] [data-action="plugin-center-enable"]')
    expect(enable).not.toBeNull()
    enable!.click()
    await waitFor(() => fake.enableCalls.some((call) => call.pluginId === 'dsh'))
    center.dispose()
  })

  it('switches tabs and keeps data without triggering extra admin operations', async () => {
    const fake = new FakePluginAdminClient()
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('.plugin-center-plugin-row') !== null)
    const before = fake.operationPolls
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-tab"][data-tab="marketplace"]')!.click()
    expect(document.querySelector<HTMLElement>('[data-role="plugin-center-marketplace"]')?.hidden).toBe(false)
    expect(document.querySelector<HTMLElement>('[data-role="plugin-center-installed"]')?.hidden).toBe(true)
    expect(document.querySelector('[data-action="plugin-center-tab"][data-tab="marketplace"]')?.getAttribute('aria-selected')).toBe('true')
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-tab"][data-tab="jobs"]')!.click()
    expect(document.querySelector<HTMLElement>('[data-role="plugin-center-jobs"]')?.hidden).toBe(false)
    expect(fake.operationPolls).toBe(before)
    center.dispose()
  })

  it('searches/filters marketplace, renders text-only details, and has an inert public-market placeholder', async () => {
    const fake = new FakePluginAdminClient()
    fake.available.plugins = [
      availablePlugin({
        name: '<script>window.__xss=1</script>',
        summary: '<b>unsafe summary</b>',
        versions: [
          {
            version: '1.4.0',
            serverApi: '>=1 <2',
            capabilities: ['echo.v1', 'echo.extra'],
            hostApi: ['session.get', 'streams'],
            permissions: { devices: ['serial'], network: ['none'] },
            sha256: 'abcdef0123456789',
            size: 123456,
            compatible: true,
            clientExtension: { mode: 'web', entry: '<img src=x onerror=alert(1)>' },
          },
        ],
      }),
      availablePlugin({
        repoId: 'community',
        pluginId: 'dev.example.notes',
        name: 'Notes',
        summary: 'Take quick notes',
        versions: [
          {
            version: '2.0.0',
            serverApi: '>=1 <2',
            capabilities: ['notes.v1'],
            hostApi: [],
            permissions: {},
            compatible: true,
          },
        ],
      }),
    ]
    const center = openCenter(fake)
    await waitFor(() => (document.querySelector('[data-role="plugin-center-market-count"]')?.textContent ?? '').includes('显示 2 / 2'))
    const search = document.querySelector<HTMLInputElement>('[data-role="plugin-center-market-search"]')!
    const count = (): string => document.querySelector('[data-role="plugin-center-market-count"]')?.textContent ?? ''
    expect(document.querySelectorAll('.plugin-center-market-card')).toHaveLength(2)
    expect(document.querySelectorAll('.plugin-center-market-card')).not.toHaveLength(1)
    expect(count()).toContain('显示 2 / 2')
    search.value = 'NOTES'
    search.dispatchEvent(new Event('input', { bubbles: true }))
    expect(document.querySelectorAll('.plugin-center-market-card')).toHaveLength(1)
    expect(document.querySelector('.plugin-center-market-card')?.getAttribute('data-plugin-id')).toBe('dev.example.notes')
    expect(count()).toContain('显示 1 / 2')
    const repoSelect = document.querySelector<HTMLSelectElement>('[data-role="plugin-center-market-repo"]')!
    repoSelect.value = 'curated'
    repoSelect.dispatchEvent(new Event('change', { bubbles: true }))
    expect(document.querySelector('[data-role="plugin-center-market-empty"]')?.textContent).toContain('没有匹配')
    expect(count()).toContain('显示 0 / 2')
    repoSelect.value = '*'
    repoSelect.dispatchEvent(new Event('change', { bubbles: true }))
    const currentSearch = document.querySelector<HTMLInputElement>('[data-role="plugin-center-market-search"]')!
    currentSearch.value = 'no-such-plugin'
    currentSearch.dispatchEvent(new Event('input', { bubbles: true }))
    expect(document.querySelector('[data-role="plugin-center-market-empty"]')?.textContent).toContain('没有匹配')

    currentSearch.value = 'Echo'
    currentSearch.dispatchEvent(new Event('input', { bubbles: true }))
    const details = document.querySelector<HTMLDetailsElement>('.plugin-center-market-card details[data-role="plugin-center-plugin-details"]')!
    details.open = true
    const text = details.textContent ?? ''
    expect(text).toContain('version 1.4.0'.replace('version ', '版本 '))
    expect(text).toContain('hostApi：session.get, streams')
    expect(text).toContain('package sha256：abcdef0123456789')
    expect(text).toContain('permissions 只是声明展示')
    expect(text).toContain('没有 OS 沙箱')
    expect(details.querySelector('img')).toBeNull()
    expect(document.querySelector('.plugin-center img')).toBeNull()
    expect(document.querySelector('.plugin-center script')).toBeNull()
    expect(document.querySelector('.plugin-center-market-card')?.textContent).toContain('<script>window.__xss=1</script>')
    expect((window as unknown as { __xss?: number }).__xss).toBeUndefined()

    const publicMarket = document.querySelector<HTMLElement>('[data-role="plugin-center-public-market"]')!
    expect(publicMarket.textContent).toContain('公共插件市场未开放')
    expect(publicMarket.querySelectorAll('button, input, a')).toHaveLength(0)
    center.dispose()
  })

  it('installs with enable checkbox, polls to success, refreshes, and shows reconnect hint', async () => {
    const fake = new FakePluginAdminClient()
    const center = openCenter(fake)
    await waitFor(() => (document.querySelector('[data-role="plugin-center-market-count"]')?.textContent ?? '').includes('显示 1 / 1'))
    const checkbox = document.querySelector<HTMLInputElement>('.plugin-center-install-enable')!
    expect(checkbox.checked).toBe(true)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-install"]')!.click()
    await waitFor(() => document.querySelector('.plugin-center-plugin-row[data-plugin-id="dev.example.echo"]') !== null)
    await waitFor(() => (document.querySelector('[data-role="plugin-center-operation"]')?.textContent ?? '').includes('succeeded'))
    expect(fake.installCalls).toEqual([
      { repoId: 'curated', pluginId: 'dev.example.echo', version: '1.0.0', enable: true },
    ])
    expect(fake.operationPolls).toBeGreaterThan(0)
    expect(document.querySelector('[data-role="plugin-center-operation"]')?.getAttribute('data-state')).toBe('succeeded')
    await waitFor(() => document.querySelector('[data-role="plugin-center-reconnect-hint"]')?.hasAttribute('hidden') === false)
    expect(document.querySelector('[data-role="plugin-center-reconnect-hint"]')?.textContent).toContain('重新连接/刷新')
    center.dispose()
  })

  it('passes enable=false when the install checkbox is unchecked', async () => {
    const fake = new FakePluginAdminClient()
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('.plugin-center-install-enable') !== null)
    const checkbox = document.querySelector<HTMLInputElement>('.plugin-center-install-enable')!
    checkbox.checked = false
    checkbox.dispatchEvent(new Event('change', { bubbles: true }))
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-install"]')!.click()
    await waitFor(() => fake.installCalls.length === 1)
    expect(fake.installCalls[0]?.enable).toBe(false)
    center.dispose()
  })

  it('shows failed operation code/message and does not show the successful reconnect hint', async () => {
    const fake = new FakePluginAdminClient()
    fake.failInstall = true
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('[data-action="plugin-center-install"]') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-install"]')!.click()
    await waitFor(() => (document.querySelector('[data-role="plugin-center-error"]')?.textContent ?? '').includes('plugin.download_failed'))
    expect(document.querySelector('[data-role="plugin-center-error"]')?.textContent).toContain('package download failed')
    expect(document.querySelector('[data-role="plugin-center-operation"]')?.getAttribute('data-state')).toBe('failed')
    expect(document.querySelector('.plugin-center-plugin-row[data-plugin-id="dev.example.echo"]')).toBeNull()
    expect(document.querySelector('[data-role="plugin-center-reconnect-hint"]')?.hasAttribute('hidden')).toBe(true)
    center.dispose()
  })

  it('renders installed external actions, highest compatible update target, and calls the right AdminClient methods', async () => {
    const fake = new FakePluginAdminClient()
    fake.plugins = {
      plugins: [
        builtinPlugin(),
        {
          pluginId: 'dev.example.echo',
          builtin: false,
          enabled: true,
          activeVersion: '1.0.0',
          previousVersion: '0.9.0',
          source: 'plugin-store',
          healthy: true,
          state: 'ready',
          capabilities: ['echo.v1'],
        },
      ],
    }
    fake.available = {
      plugins: [
        availablePlugin({
          versions: [
            { version: '1.0.0', serverApi: '>=1 <2', capabilities: ['echo.v1'], hostApi: [], permissions: {}, compatible: true },
            { version: '1.1.0', serverApi: '>=1 <2', capabilities: ['echo.v1'], hostApi: ['instances'], permissions: {}, compatible: true },
            { version: '2.0.0', serverApi: '>=1 <2', capabilities: ['echo.v1'], hostApi: ['instances'], permissions: {}, compatible: false },
            { version: '1.2.0', serverApi: '>=1 <2', capabilities: ['echo.v1'], hostApi: ['instances'], permissions: {}, compatible: true, clientExtension: { mode: 'web', entry: 'client/index.html' } },
          ],
        }),
      ],
    }
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('.plugin-center-plugin-row[data-plugin-id="dev.example.echo"]') !== null)
    const row = document.querySelector<HTMLElement>('.plugin-center-plugin-row[data-plugin-id="dev.example.echo"]')!
    expect(row.querySelector('.plugin-center-update-badge')?.textContent).toContain('1.2.0')
    const incompatible = document.querySelector<HTMLButtonElement>(
      '.plugin-center-market-card[data-plugin-id="dev.example.echo"] .plugin-center-market-version[data-version="2.0.0"] [data-action="plugin-center-update"]',
    )
    expect(incompatible).not.toBeNull()
    expect(incompatible?.disabled).toBe(true)
    const update = row.querySelector<HTMLButtonElement>('[data-action="plugin-center-update"]')!
    expect(update.dataset).toMatchObject({ pluginId: 'dev.example.echo', version: '1.2.0', repoId: 'curated' })
    update.click()
    await waitFor(() => fake.updateCalls.length === 1)
    expect(fake.updateCalls).toEqual([{ pluginId: 'dev.example.echo', version: '1.2.0', repoId: 'curated' }])
    await waitFor(() => document.querySelector('[data-action="plugin-center-rollback"]:not(:disabled)') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-rollback"]')!.click()
    await waitFor(() => fake.rollbackCalls.length === 1)
    expect(fake.rollbackCalls).toEqual([{ pluginId: 'dev.example.echo', version: '0.9.0' }])
    await waitFor(() => document.querySelector('[data-action="plugin-center-disable"]:not(:disabled)') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-disable"]')!.click()
    await waitFor(() => fake.disableCalls.length === 1)
    expect(fake.disableCalls).toEqual(['dev.example.echo'])
    await waitFor(() => document.querySelector('[data-action="plugin-center-enable"]:not(:disabled)') !== null)
    // Fake enable call leaves enabled state unchanged on purpose; verify button is wired.
    const enable = document.querySelector<HTMLButtonElement>('[data-action="plugin-center-enable"]')
    if (enable !== null) {
      enable.click()
      await waitFor(() => fake.enableCalls.length === 1)
    }
    await waitFor(() => document.querySelector('[data-action="plugin-center-remove"]:not(:disabled)') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-remove"]')!.click()
    await waitFor(() => fake.removeCalls.length === 1)
    expect(fake.removeCalls).toEqual(['dev.example.echo'])
    expect(document.querySelector('[data-action="plugin-center-install"]')).toBeNull()
    center.dispose()
  })

  it('renders jobs/health and reports partial load errors without blocking other sections', async () => {
    const fake = new FakePluginAdminClient()
    const failedBuiltin = { ...builtinPlugin(), healthy: false, failed: true, state: 'failed', code: 'capability.unavailable' }
    fake.status.plugins = [failedBuiltin as never]
    fake.plugins.plugins = [failedBuiltin]
    fake.status.jobs = { running: 2 }
    fake.jobs = [
      makeOperation('op-1', 'failed', { op: 'update', pluginId: 'dev.example.echo', version: '1.1.0', phase: 'reconcile', errorCode: 'plugin.hash_mismatch', errorMessage: 'bad hash', createdAtMs: 1, startedAtMs: 2, finishedAtMs: 3 }),
    ]
    fake.availableError = new Error('repository unavailable')
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('.plugin-center-job-row') !== null)
    expect(document.querySelector('[data-role="plugin-center-error"]')?.textContent).toContain('repository unavailable')
    expect(document.querySelector('.plugin-center-plugin-row')?.textContent).toContain('capability.unavailable')
    expect(document.querySelector('.plugin-center-health')?.textContent).toContain('运行中任务 2')
    const job = document.querySelector<HTMLElement>('.plugin-center-job-row')!
    expect(job.dataset.operationId).toBe('op-1')
    expect(job.dataset.state).toBe('failed')
    expect(job.textContent).toContain('plugin.hash_mismatch')
    expect(job.textContent).toContain('created=1')
    expect(job.textContent).toContain('finished=3')
    expect(document.querySelector('[data-role="plugin-center-market-card"]')).toBeNull()
    center.dispose()
  })

  it('closes via close button/Escape, cleans timers and DOM, and stays closed after dispose', async () => {
    const fake = new FakePluginAdminClient()
    let closed = 0
    const center = openCenter(fake, () => {
      closed++
    })
    await waitFor(() => document.querySelector('.plugin-center-plugin-row') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-close"]')!.click()
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
    expect(center.isOpen).toBe(false)
    expect(closed).toBe(1)

    center.open()
    expect(center.isOpen).toBe(true)
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(center.isOpen).toBe(false)
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
    expect(closed).toBe(2)
    center.dispose()
    center.open()
    expect(center.isOpen).toBe(false)
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
  })

  it('disables action buttons while an operation starts/polls and ignores actions when closed', async () => {
    const fake = new FakePluginAdminClient()
    const center = openCenter(fake)
    await waitFor(() => document.querySelector('[data-action="plugin-center-install"]') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="plugin-center-install"]')!.click()
    // The first render immediately after starting marks the operation busy.
    expect(document.querySelector<HTMLButtonElement>('[data-action="plugin-center-install"]')?.disabled).toBe(true)
    center.close()
    await new Promise((resolve) => setTimeout(resolve, 5))
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
    expect(fake.installCalls).toHaveLength(1)
  })
})
