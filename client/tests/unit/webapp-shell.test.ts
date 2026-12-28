// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { Shell } from '../../src/app/shell'
import { LocalLayoutStore } from '../../src/app/layout-store'
import { RendererRegistryImpl } from '../../src/renderers'
import { ShellUi } from '../../src/app/ui/shell-ui'
import { createTestHost, FakeConnection, RecordingRenderer } from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

function listResult(state: 'ready' | 'unavailable' = 'ready') {
  return {
    result: {
      apps: [{ appId: 'dsh', name: 'DSH Web', pluginId: 'dsh', state }],
    },
    streams: {},
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for webapp shell integration')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('Shell webapp integration', () => {
  it('shows the webapp entry only with webapp.v1 and opens a local View without capability create', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['webapp.v1']
    const registry = new RendererRegistryImpl()
    registry.register({ id: 'webapp', create: () => new RecordingRenderer() })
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
    connection.enqueueOutcome(listResult())
    await shell.mount(root)

    const button = root.querySelector<HTMLButtonElement>('[data-action="webapps"]')
    const homeButton = root.querySelector<HTMLButtonElement>('[data-action="empty-webapps"]')
    expect(button?.textContent).toBe('应用')
    expect(button?.hidden).toBe(false)
    expect(homeButton?.hidden).toBe(false)
    expect(connection.calls.map((call) => call.op)).toEqual(['list'])

    connection.enqueueOutcome(listResult())
    button!.click()
    await waitFor(() => root.querySelector('[data-app-id="dsh"]') !== null)
    expect(root.querySelector<HTMLElement>('.shell-webapp-panel')?.hidden).toBe(false)
    expect(connection.calls.map((call) => call.op)).toEqual(['list', 'list'])

    root.querySelector<HTMLButtonElement>('[data-action="open-webapp"]')!.click()
    await waitFor(() => Object.keys(layout.snapshot().views).length > 0)
    const view = Object.values(layout.snapshot().views)[0]
    expect(view?.renderer).toBe('webapp')
    expect(view?.binding).toEqual({ capability: 'webapp.v1', instanceId: 'dsh' })
    expect(view?.title).toBe('DSH Web')
    expect(connection.calls.some((call) => call.op === 'create')).toBe(false)
    await shell.unmount()
  })

  it('hides the chooser and entry when webapp.v1 disappears', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['webapp.v1']
    const ui = new ShellUi(connection)
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: new RendererRegistryImpl(),
      layout: new LocalLayoutStore(),
      ui,
    })
    const root = document.createElement('div')
    document.body.append(root)
    connection.enqueueOutcome(listResult())
    await shell.mount(root)
    connection.enqueueOutcome(listResult())
    root.querySelector<HTMLButtonElement>('[data-action="webapps"]')!.click()
    await waitFor(() => root.querySelector('[data-app-id="dsh"]') !== null)
    expect(root.querySelector<HTMLElement>('.shell-webapp-panel')?.hidden).toBe(false)

    connection.capabilities = []
    connection.emit('ready')
    await waitFor(() => root.querySelector<HTMLButtonElement>('[data-action="webapps"]')?.hidden === true)
    expect(root.querySelector<HTMLElement>('.shell-webapp-panel')?.hidden).toBe(true)
    expect(root.querySelector<HTMLButtonElement>('[data-action="empty-webapps"]')?.hidden).toBe(true)
    await shell.unmount()
  })

  it('hides the webapp entry and does not list when the capability is absent', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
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
    expect(root.querySelector<HTMLButtonElement>('[data-action="webapps"]')?.hidden).toBe(true)
    expect(root.querySelector<HTMLButtonElement>('[data-action="empty-webapps"]')?.hidden).toBe(true)
    expect(connection.calls).toEqual([])
    await shell.unmount()
  })

  it('disables unavailable app rows in the chooser', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['webapp.v1']
    const ui = new ShellUi(connection)
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: new RendererRegistryImpl(),
      layout: new LocalLayoutStore(),
      ui,
    })
    const root = document.createElement('div')
    document.body.append(root)
    connection.enqueueOutcome(listResult('unavailable'))
    await shell.mount(root)
    connection.enqueueOutcome(listResult('unavailable'))
    root.querySelector<HTMLButtonElement>('[data-action="webapps"]')!.click()
    await waitFor(() => root.querySelector('[data-app-id="dsh"]') !== null)
    const open = root.querySelector<HTMLButtonElement>('[data-action="open-webapp"]')
    expect(open?.disabled).toBe(true)
    expect(open?.textContent).toBe('不可用')
    expect(root.querySelector('.shell-webapp-row')?.textContent).toContain('不可用')
    await shell.unmount()
  })

  it('shows both DSH and code-server and opens the selected app by appId', () => {
    const connection = new FakeConnection()
    connection.status = 'ready'
    const calls: string[] = []
    const ui = new ShellUi(connection, {
      newTerminal: () => undefined,
      openFiles: () => undefined,
      stopActiveTerminal: () => undefined,
      activateTab: () => undefined,
      closeTab: () => undefined,
      closeView: () => undefined,
      focusView: () => undefined,
      listWebapps: () => calls.push('list-webapps'),
      openWebapp: (appId) => calls.push(`open-webapp:${appId}`),
    })
    const layout = new LocalLayoutStore()
    const root = document.createElement('div')
    document.body.append(root)
    ui.mount(root, layout)
    ui.setWebappAvailable(true)
    ui.showWebapps({
      apps: [
        { appId: 'dsh', name: 'DSH', pluginId: 'dsh', state: 'ready' },
        { appId: 'code-server', name: 'code-server', pluginId: 'code-server', state: 'ready' },
      ],
    })
    const panel = root.querySelector<HTMLElement>('.shell-webapp-panel')
    expect(panel?.textContent).toContain('DSH')
    expect(panel?.textContent).toContain('code-server')
    panel?.querySelector<HTMLButtonElement>('[data-app-id="code-server"] [data-action="open-webapp"]')?.click()
    expect(calls).toContain('open-webapp:code-server')
    ui.unmount()
  })

  it('shows a chooser entry and delegates openWebapp for a ready app', () => {
    const connection = new FakeConnection()
    connection.status = 'ready'
    const calls: string[] = []
    const ui = new ShellUi(connection, {
      newTerminal: () => undefined,
      openFiles: () => undefined,
      stopActiveTerminal: () => undefined,
      activateTab: () => undefined,
      closeTab: () => undefined,
      closeView: () => undefined,
      focusView: () => undefined,
      listWebapps: () => calls.push('list-webapps'),
      openWebapp: (appId) => calls.push(`open-webapp:${appId}`),
    })
    const layout = new LocalLayoutStore({
      initial: {
        schemaVersion: 1,
        tabs: [{ tabId: 't1', title: 't', root: { type: 'view', viewId: 'v1' } }],
        views: {
          v1: {
            schemaVersion: 1,
            viewId: 'v1',
            renderer: 'terminal',
            binding: { capability: 'pty.v1', instanceId: 'pty-1' },
            title: '终端',
          },
        },
      },
    })
    const root = document.createElement('div')
    document.body.append(root)
    ui.mount(root, layout)
    const button = root.querySelector<HTMLButtonElement>('[data-action="webapps"]')
    expect(button?.hidden).toBe(true)
    ui.setWebappAvailable(true)
    expect(button?.hidden).toBe(false)
    button?.click()
    expect(calls).toContain('list-webapps')
    ui.showWebapps({
      apps: [
        { appId: 'dsh', name: 'DSH Web', pluginId: 'dsh', state: 'ready' },
        { appId: 'broken', name: 'Broken', pluginId: 'broken', state: 'unavailable' },
      ],
    })
    const panel = root.querySelector<HTMLElement>('.shell-webapp-panel')
    expect(panel?.hidden).toBe(false)
    expect(panel?.textContent).toContain('DSH Web')
    expect(panel?.textContent).toContain('不可用')
    const open = panel?.querySelector<HTMLButtonElement>('[data-app-id="dsh"] [data-action="open-webapp"]')
    open?.click()
    expect(calls).toContain('open-webapp:dsh')
    expect(panel?.hidden).toBe(true)
    ui.unmount()
  })
})
