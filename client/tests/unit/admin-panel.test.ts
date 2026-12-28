// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { AdminPanel } from '../../src/admin'
import { AdminClient } from '../../src/capabilities/admin'
import type {
  AdminDeviceInfo,
  AdminPluginGrantsListResult,
  AdminPluginGrantsSetParams,
  AdminPluginGrantsSetResult,
  AdminStatusResult,
  AdminWorkspaceInfo,
  AdminWorkspacesListResult,
  AdminWorkspaceUpdateParams,
} from '../../src/capabilities/admin'
import type { Connection } from '../../src/transport/connection'

function workspace(overrides: Partial<AdminWorkspaceInfo> = {}): AdminWorkspaceInfo {
  return {
    workspaceId: 'ws-home',
    label: 'Home',
    state: 'available',
    scopes: ['fs.read', 'fs.write'],
    enabled: true,
    default: true,
    ...overrides,
  }
}

class FakeAdminClient extends AdminClient {
  status: AdminStatusResult = {
    ready: true,
    sessionId: 's-1',
    revision: 2,
    defaultWorkspaceId: 'ws-home',
    workspaces: [workspace()],
    instances: { total: 0, byCapability: {} },
    plugins: [
      {
        pluginId: 'pty',
        builtin: true,
        enabled: true,
        activeVersion: '1.1.0',
        source: 'builtin',
        healthy: true,
        state: 'ready',
        capabilities: ['pty.v1'],
      },
    ],
    devices: { total: 2, admin: 1, revoked: 0, activeConnections: 1 },
    jobs: { running: 0 },
  }
  instances = { instances: [] as Array<{ instanceId: string; capability: string; pluginId: string; workspaceId?: string }> }
  workspaces: AdminWorkspacesListResult = {
    revision: 2,
    defaultWorkspaceId: 'ws-home',
    workspaces: [workspace()],
  }
  grants: AdminPluginGrantsListResult = {
    revision: 2,
    grants: [{ pluginId: 'fs', workspaceId: 'ws-home', scopes: ['fs.read'], effectiveScopes: ['fs.read'] }],
  }
  devices: { devices: AdminDeviceInfo[] } = {
    devices: [
      { deviceId: 'dev-1', name: 'Tablet', role: 'admin', createdAtMs: 1 },
      { deviceId: 'dev-2', name: 'Old', role: 'operator', revokedAtMs: 2 },
    ],
  }
  workspaceUpdateCalls: AdminWorkspaceUpdateParams[] = []
  grantSetCalls: AdminPluginGrantsSetParams[] = []
  statusError: Error | undefined
  forbiddenCalls: string[] = []

  constructor() {
    super({} as Connection)
  }

  override async statusGet(): Promise<AdminStatusResult> {
    if (this.statusError !== undefined) throw this.statusError
    return this.status
  }
  override async instancesList(): Promise<{ instances: Array<{ instanceId: string; capability: string; pluginId: string; workspaceId?: string }> }> {
    return this.instances
  }
  override async workspacesList(): Promise<AdminWorkspacesListResult> {
    return this.workspaces
  }
  override async workspacesUpdate(params: AdminWorkspaceUpdateParams): Promise<{ revision: number; workspaceId: string }> {
    this.workspaceUpdateCalls.push(params)
    return { revision: this.workspaces.revision + 1, workspaceId: params.workspaceId }
  }
  override async pluginGrantsList(): Promise<AdminPluginGrantsListResult> {
    return this.grants
  }
  override async pluginGrantsSet(params: AdminPluginGrantsSetParams): Promise<AdminPluginGrantsSetResult> {
    this.grantSetCalls.push(params)
    return {
      revision: this.grants.revision + 1,
      pluginId: params.pluginId,
      workspaceId: params.workspaceId,
      scopes: params.scopes,
      effectiveScopes: params.scopes,
    }
  }
  override async devicesList(): Promise<{ devices: AdminDeviceInfo[] }> {
    return this.devices
  }
  private forbidden(name: string): never {
    this.forbiddenCalls.push(name)
    throw new Error(`AdminPanel must not call ${name}`)
  }
  override async pluginsList(): Promise<never> { return this.forbidden('plugins.list') }
  override async pluginsAvailable(): Promise<never> { return this.forbidden('plugins.available') }
  override async pluginsInstall(): Promise<never> { return this.forbidden('plugins.install') }
  override async pluginsUpdate(): Promise<never> { return this.forbidden('plugins.update') }
  override async pluginsEnable(): Promise<never> { return this.forbidden('plugins.enable') }
  override async pluginsDisable(): Promise<never> { return this.forbidden('plugins.disable') }
  override async pluginsRemove(): Promise<never> { return this.forbidden('plugins.remove') }
  override async pluginsRollback(): Promise<never> { return this.forbidden('plugins.rollback') }
  override async pluginsOperation(): Promise<never> { return this.forbidden('plugins.operation') }
  override async jobsList(): Promise<never> { return this.forbidden('jobs.list') }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for admin panel')
    await new Promise((resolve) => setTimeout(resolve, 1))
  }
}

function openPanel(client: FakeAdminClient, onClose?: () => void): AdminPanel {
  const panel = new AdminPanel({ client, document, ...(onClose ? { onClose } : {}) })
  panel.open()
  return panel
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('AdminPanel', () => {
  it('renders status, workspaces, grants and read-only devices without plugin management', async () => {
    const fake = new FakeAdminClient()
    const panel = openPanel(fake)
    await waitFor(() => document.querySelector('.admin-status-row') !== null)

    expect(document.querySelector('.admin-warning')?.textContent).toContain('插件中心')
    expect(document.querySelector('.admin-warning')?.textContent).toContain('没有 OS 沙箱')
    expect(document.querySelector('.admin-status')?.textContent).toContain('ready: true')
    expect(document.querySelector('.admin-status')?.textContent).toContain('revision: 2')
    expect(document.querySelector('.admin-status')?.textContent).toContain('plugins: 1（健康 1）')
    expect(document.querySelector('.admin-workspaces')?.textContent).toContain('Home')
    expect(document.querySelector('.admin-workspaces')?.textContent).toContain('创建/删除')
    expect(document.querySelector('.admin-grants')?.textContent).toContain('fs @ ws-home')
    expect(document.querySelector('.admin-devices')?.textContent).toContain('Tablet')
    expect(document.querySelector('.admin-devices')?.textContent).toContain('仅本机')
    expect(document.querySelectorAll('.admin-devices button')).toHaveLength(0)

    // Plugin management and jobs live in the dedicated PluginCenter, not AdminPanel.
    expect(document.querySelector('.admin-plugins')).toBeNull()
    expect(document.querySelector('.admin-jobs')).toBeNull()
    expect(document.querySelector('.admin-plugin-row')).toBeNull()
    expect(document.querySelector('.admin-operation')).toBeNull()
    expect(document.querySelectorAll('[data-action^="admin-plugin-"]')).toHaveLength(0)

    for (const action of ['admin-workspace-create', 'admin-workspace-remove', 'admin-workspace-set-default']) {
      expect(document.querySelector(`[data-action="${action}"]`)).toBeNull()
    }
    expect(document.querySelector('[data-action="admin-workspace-save"]')).not.toBeNull()
    expect(fake.forbiddenCalls).toEqual([])
    panel.dispose()
  })

  it('never calls plugin or jobs operations on open, refresh or close', async () => {
    const fake = new FakeAdminClient()
    const panel = openPanel(fake)
    await waitFor(() => document.querySelector('.admin-status-row') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="admin-refresh"]')!.click()
    await waitFor(() => document.querySelector('.admin-status-row') !== null)
    expect(fake.forbiddenCalls).toEqual([])
    panel.dispose()
    expect(fake.forbiddenCalls).toEqual([])
  })

  it('sends only remote-permitted workspace fields and grant parameters', async () => {
    const fake = new FakeAdminClient()
    const panel = openPanel(fake)
    await waitFor(() => document.querySelector('.admin-workspace-row') !== null)

    const row = document.querySelector<HTMLElement>('.admin-workspace-row')!
    const label = row.querySelector<HTMLInputElement>('.admin-workspace-label')!
    label.value = 'Renamed'
    const writeScope = row.querySelector<HTMLInputElement>('.admin-workspace-scope[data-scope="fs.write"]')!
    writeScope.checked = false
    const enabled = row.querySelector<HTMLInputElement>('.admin-workspace-enabled')!
    enabled.checked = true
    const force = document.querySelector<HTMLInputElement>('[data-role="admin-workspace-force"]')!
    force.checked = true
    row.querySelector<HTMLButtonElement>('[data-action="admin-workspace-save"]')!.click()
    await waitFor(() => fake.workspaceUpdateCalls.length === 1)
    const update = fake.workspaceUpdateCalls[0]!
    expect(update).toEqual({
      workspaceId: 'ws-home',
      label: 'Renamed',
      scopes: ['fs.read'],
      enabled: true,
      force: true,
    })
    expect('root' in update).toBe(false)
    expect('default' in update).toBe(false)

    await waitFor(() => document.querySelector('[data-action="admin-grant-set"]') !== null)
    const pluginInput = document.querySelector<HTMLInputElement>('[data-role="admin-grant-plugin"]')!
    const workspaceInput = document.querySelector<HTMLInputElement>('[data-role="admin-grant-workspace"]')!
    pluginInput.value = 'fs'
    workspaceInput.value = 'ws-home'
    document.querySelector<HTMLInputElement>('.admin-grant-scope[data-scope="fs.read"]')!.checked = true
    document.querySelector<HTMLInputElement>('[data-role="admin-grant-force"]')!.checked = true
    document.querySelector<HTMLButtonElement>('[data-action="admin-grant-set"]')!.click()
    await waitFor(() => fake.grantSetCalls.length === 1)
    expect(fake.grantSetCalls[0]).toEqual({
      pluginId: 'fs',
      workspaceId: 'ws-home',
      scopes: ['fs.read'],
      force: true,
    })
    panel.dispose()
  })

  it('renders hostile workspace names as text, never HTML', async () => {
    const fake = new FakeAdminClient()
    fake.workspaces.workspaces = [workspace({ label: '<img src=x onerror="window.__xss=1">' })]
    const panel = openPanel(fake)
    await waitFor(() => document.querySelector('.admin-workspace-row') !== null)
    expect(document.querySelector('.admin-panel img')).toBeNull()
    expect(document.querySelector('.admin-panel script')).toBeNull()
    expect(document.querySelector('.admin-workspaces')?.textContent).toContain(
      '<img src=x onerror="window.__xss=1">',
    )
    expect((window as unknown as { __xss?: number }).__xss).toBeUndefined()
    panel.dispose()
  })

  it('shows load errors while still rendering sections whose calls succeeded', async () => {
    const fake = new FakeAdminClient()
    fake.statusError = new Error('status unavailable')
    const panel = openPanel(fake)
    await waitFor(() => document.querySelector('.admin-error') !== null)
    expect(document.querySelector('.admin-error')?.textContent).toContain('status unavailable')
    expect(document.querySelector('.admin-workspaces')?.textContent).toContain('Home')
    expect(document.querySelector('.admin-grants')?.textContent).toContain('fs @ ws-home')
    expect(document.querySelector('.admin-devices')?.textContent).toContain('Tablet')
    panel.dispose()
  })

  it('closes on close button and Escape, calls onClose, and stays closed after dispose', async () => {
    const fake = new FakeAdminClient()
    let closed = 0
    const panel = openPanel(fake, () => {
      closed++
    })
    await waitFor(() => document.querySelector('.admin-overlay') !== null)
    document.querySelector<HTMLButtonElement>('[data-action="admin-close"]')!.click()
    expect(document.querySelector('.admin-overlay')).toBeNull()
    expect(panel.isOpen).toBe(false)
    expect(closed).toBe(1)

    panel.open()
    expect(panel.isOpen).toBe(true)
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(panel.isOpen).toBe(false)
    expect(document.querySelector('.admin-overlay')).toBeNull()
    expect(closed).toBe(2)

    panel.dispose()
    panel.open()
    expect(panel.isOpen).toBe(false)
    expect(document.querySelector('.admin-overlay')).toBeNull()
    expect(fake.forbiddenCalls).toEqual([])
  })
})
