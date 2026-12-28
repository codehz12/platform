// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { Shell } from '../../src/app/shell'
import { LocalLayoutStore } from '../../src/app/layout-store'
import { RendererRegistryImpl } from '../../src/renderers'
import { ShellUi } from '../../src/app/ui/shell-ui'
import { createTestHost } from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

function statusResult() {
  return {
    ready: true,
    revision: 1,
    workspaces: [],
    instances: { total: 0, byCapability: {} },
    plugins: [],
    devices: { total: 0, admin: 0, revoked: 0 },
    jobs: { running: 0 },
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for management shell integration')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('Shell unified management integration', () => {
  it('opens one overlay lazily, reaches plugins from the tab, and closes when capability is lost', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['platform.admin.v1']
    const registry = new RendererRegistryImpl()
    const layout = new LocalLayoutStore()
    const ui = new ShellUi(connection)
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: registry,
      layout,
      ui,
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)

    const adminButton = root.querySelector<HTMLButtonElement>('[data-action="admin"]')!
    expect(adminButton.hidden).toBe(false)
    expect(adminButton.disabled).toBe(false)
    expect(root.querySelector('[data-action="plugins"]')).toBeNull()

    connection.enqueueOutcome({ result: statusResult(), streams: {} })
    connection.enqueueOutcome({ result: { instances: [] }, streams: {} })
    connection.enqueueOutcome({ result: { plugins: [] }, streams: {} })
    connection.enqueueOutcome({ result: { devices: [] }, streams: {} })
    adminButton.click()
    await waitFor(() => document.querySelector('[data-role="management-overlay"]') !== null)
    expect(document.querySelector('[data-role="management-overlay"]')?.getAttribute('aria-label')).toBe('管理')
    expect(connection.calls.map((call) => call.op)).toEqual([
      'status.get',
      'instances.list',
      'plugins.list',
      'devices.list',
    ])
    expect(Object.keys(layout.snapshot().views)).toEqual([])
    expect(layout.snapshot().tabs).toEqual([])

    // Malformed admin data/plugin data are not needed; cached status/plugins
    // are reused when the plugins tab lazily loads only available/jobs.
    connection.enqueueOutcome({ result: { plugins: [] }, streams: {} })
    connection.enqueueOutcome({ result: { jobs: [] }, streams: {} })
    document
      .querySelector<HTMLButtonElement>('[data-action="management-tab"][data-tab="plugins"]')!
      .click()
    await waitFor(() => document.querySelector('.management-plugin-host .plugin-center') !== null)
    expect(document.querySelector('[data-role="plugin-center-overlay"]')).toBeNull()
    expect(connection.calls.map((call) => call.op)).toEqual([
      'status.get',
      'instances.list',
      'plugins.list',
      'devices.list',
      'plugins.available',
      'jobs.list',
    ])

    document
      .querySelector<HTMLButtonElement>('[data-action="management-close"]')!
      .click()
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()

    // Reopen and lose the capability: the overlay closes and the entry hides.
    connection.enqueueOutcome({ result: statusResult(), streams: {} })
    connection.enqueueOutcome({ result: { instances: [] }, streams: {} })
    connection.enqueueOutcome({ result: { plugins: [] }, streams: {} })
    connection.enqueueOutcome({ result: { devices: [] }, streams: {} })
    adminButton.click()
    await waitFor(() => document.querySelector('[data-role="management-overlay"]') !== null)
    connection.capabilities = []
    connection.emit('ready')
    await waitFor(() => document.querySelector('[data-role="management-overlay"]') === null)
    expect(root.querySelector<HTMLButtonElement>('[data-action="admin"]')?.hidden).toBe(true)
    await shell.unmount()
  })

  it('injects webtask jobs and explicit reconnect into management when capabilities allow', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['platform.admin.v1', 'webtask.v1']
    const connect = vi.fn()
    ;(connection as unknown as { connect: () => void }).connect = connect
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: new RendererRegistryImpl(),
      layout: new LocalLayoutStore(),
      ui: new ShellUi(connection),
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)
    const adminButton = root.querySelector<HTMLButtonElement>('[data-action="admin"]')!

    connection.enqueueOutcome({ result: statusResult(), streams: {} })
    connection.enqueueOutcome({ result: { instances: [] }, streams: {} })
    connection.enqueueOutcome({ result: { plugins: [] }, streams: {} })
    connection.enqueueOutcome({ result: { devices: [] }, streams: {} })
    connection.enqueueOutcome({
      result: {
        jobs: [
          {
            jobId: 'dl-1',
            state: 'running',
            bytes: 10,
            total: 100,
            path: 'docs/a.bin',
            error: '',
            createdAtMs: 1,
            finishedAtMs: 0,
            retryable: false,
          },
        ],
      },
      streams: {},
    })
    adminButton.click()
    await waitFor(
      () =>
        document
          .querySelector('[data-role="management-attention"]')
          ?.textContent?.includes('下载任务进行中') === true,
    )
    const listCall = connection.calls.find(
      (call) => call.capability === 'webtask.v1' && call.op === 'list',
    )
    expect(listCall?.init).toEqual({ params: {} })
    expect(connect).not.toHaveBeenCalled()
    document.querySelector<HTMLButtonElement>('[data-action="management-reconnect"]')!.click()
    expect(connect).toHaveBeenCalledTimes(1)
    document.querySelector<HTMLButtonElement>('[data-action="management-close"]')!.click()
    await shell.unmount()
  })

  it('shows a disabled 管理 entry with the remote-off reason and makes no AdminService call', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.role = 'admin'
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: new RendererRegistryImpl(),
      layout: new LocalLayoutStore(),
      ui: new ShellUi(connection),
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)
    const admin = root.querySelector<HTMLButtonElement>('[data-action="admin"]')!
    expect(admin.hidden).toBe(false)
    expect(admin.disabled).toBe(true)
    expect(root.querySelector('[data-role="management-reason"]')?.textContent).toContain('[admin] remote=true')
    admin.click()
    await new Promise((resolve) => setTimeout(resolve, 10))
    expect(document.querySelector('[data-role="management-overlay"]')).toBeNull()
    expect(connection.calls.map((call) => call.op)).toEqual([])
    await shell.unmount()
  })

  it('hides the entry for an ordinary operator and for connections without platform.admin.v1', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.role = 'operator'
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: new RendererRegistryImpl(),
      layout: new LocalLayoutStore(),
      ui: new ShellUi(connection),
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)
    expect(root.querySelector<HTMLButtonElement>('[data-action="admin"]')?.hidden).toBe(true)
    await shell.unmount()
  })
})
