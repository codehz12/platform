// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { Shell } from '../../src/app/shell'
import { LocalLayoutStore } from '../../src/app/layout-store'
import { RendererRegistryImpl, type Renderer, type ViewBinding } from '../../src/renderers'
import { ShellUi } from '../../src/app/ui/shell-ui'
import { createTestHost } from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

class RecordingBrowserRenderer implements Renderer {
  readonly id = 'browser' as const
  mounts = 0

  async mount(_container: HTMLElement, _ctx: unknown, _binding: ViewBinding): Promise<void> {
    this.mounts += 1
  }

  async unmount(): Promise<void> {
    // no-op
  }
}

class RecordingTerminalRenderer implements Renderer {
  readonly id = 'terminal' as const
  mounts = 0

  async mount(_container: HTMLElement, _ctx: unknown, _binding: ViewBinding): Promise<void> {
    this.mounts += 1
  }

  async unmount(): Promise<void> {
    // no-op
  }
}

function registry(browser = new RecordingBrowserRenderer()): {
  registry: RendererRegistryImpl
  renderer: RecordingBrowserRenderer
} {
  const reg = new RendererRegistryImpl()
  reg.register({ id: 'browser', create: () => browser })
  reg.register({ id: 'terminal', create: () => new RecordingTerminalRenderer() })
  return { registry: reg, renderer: browser }
}

function browserView(viewId: string) {
  return {
    schemaVersion: 1 as const,
    viewId,
    renderer: 'browser' as const,
    title: '浏览器',
    binding: { capability: 'browser.v1' as const, instanceId: 'browser' },
  }
}

function terminalView(viewId: string) {
  return {
    schemaVersion: 1 as const,
    viewId,
    renderer: 'terminal' as const,
    title: '终端',
    binding: { capability: 'pty.v1' as const, instanceId: 'term-1' },
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for browser shell integration')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

function connectionWithBrowser(): ScriptedConnection {
  const connection = new ScriptedConnection()
  connection.p0WorkspaceFallback = true
  connection.p0ExtensionFallback = true
  connection.capabilities = ['browser.v1']
  return connection
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('Shell browser integration', () => {
  it('shows the browser entries only with browser.v1 and opens a local browser View', async () => {
    const connection = connectionWithBrowser()
    const { registry: reg, renderer } = registry()
    const layout = new LocalLayoutStore()
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: reg,
      layout,
      ui: new ShellUi(connection),
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)

    const button = root.querySelector<HTMLButtonElement>('[data-action="browser"]')
    const homeButton = root.querySelector<HTMLButtonElement>('[data-action="empty-browser"]')
    expect(button?.textContent).toBe('浏览器')
    expect(button?.hidden).toBe(false)
    expect(homeButton?.textContent).toBe('浏览器')
    expect(homeButton?.hidden).toBe(false)
    expect(connection.calls).toEqual([])

    button!.click()
    await waitFor(() => Object.keys(layout.snapshot().views).length === 1)
    const viewDef = Object.values(layout.snapshot().views)[0]
    expect(viewDef?.renderer).toBe('browser')
    expect(viewDef?.binding).toEqual({ capability: 'browser.v1', instanceId: 'browser' })
    expect(viewDef?.title).toBe('浏览器')
    expect(renderer.mounts).toBe(1)
    expect(connection.calls).toEqual([])

    // Clicking again activates the existing View rather than creating another.
    button!.click()
    await waitFor(() => layout.snapshot().activeTabId !== undefined)
    expect(Object.keys(layout.snapshot().views)).toHaveLength(1)
    expect(renderer.mounts).toBe(1)
    expect(shell.focus.current).toBe(viewDef?.viewId)
    await shell.unmount()
  })

  it('activates an existing browser View in an inactive tab without creating another', async () => {
    const connection = connectionWithBrowser()
    const { registry: reg } = registry()
    const initial = {
      schemaVersion: 1 as const,
      tabs: [
        { tabId: 'tab-browser', title: '浏览器', root: { type: 'view' as const, viewId: 'view-browser' } },
        { tabId: 'tab-other', title: '终端', root: { type: 'view' as const, viewId: 'view-other' } },
      ],
      activeTabId: 'tab-other',
      views: { 'view-browser': browserView('view-browser'), 'view-other': terminalView('view-other') },
    }
    const layout = new LocalLayoutStore({ initial })
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: reg,
      layout,
      ui: new ShellUi(connection),
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)
    expect(layout.snapshot().activeTabId).toBe('tab-other')
    root.querySelector<HTMLButtonElement>('[data-action="browser"]')!.click()
    await waitFor(() => layout.snapshot().activeTabId === 'tab-browser')
    expect(Object.keys(layout.snapshot().views)).toHaveLength(2)
    expect(shell.focus.current).toBe('view-browser')
    await shell.unmount()
  })

  it('hides the browser entries without browser.v1, after reconnect capability loss, and when not ready', async () => {
    const connection = connectionWithBrowser()
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: registry().registry,
      layout: new LocalLayoutStore(),
      ui: new ShellUi(connection),
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)
    expect(root.querySelector<HTMLButtonElement>('[data-action="browser"]')?.hidden).toBe(false)
    expect(root.querySelector<HTMLButtonElement>('[data-action="empty-browser"]')?.hidden).toBe(false)

    connection.capabilities = []
    connection.emit('ready')
    await waitFor(
      () => root.querySelector<HTMLButtonElement>('[data-action="browser"]')?.hidden === true,
    )
    expect(root.querySelector<HTMLButtonElement>('[data-action="empty-browser"]')?.hidden).toBe(true)
    // Programmatic open is also gated.
    expect(await shell.openBrowser()).toBeUndefined()
    await shell.unmount()

    const absent = new ScriptedConnection()
    absent.p0WorkspaceFallback = true
    absent.p0ExtensionFallback = true
    const absentShell = new Shell({
      connection: absent,
      host: createTestHost(),
      renderers: registry().registry,
      layout: new LocalLayoutStore(),
      ui: new ShellUi(absent),
    })
    const absentRoot = document.createElement('div')
    document.body.append(absentRoot)
    await absentShell.mount(absentRoot)
    expect(absentRoot.querySelector<HTMLButtonElement>('[data-action="browser"]')?.hidden).toBe(true)
    expect(absentRoot.querySelector<HTMLButtonElement>('[data-action="empty-browser"]')?.hidden).toBe(true)
    expect(absent.calls).toEqual([])
    await absentShell.unmount()

    // Capability present but the connection is not ready: the entry stays hidden.
    const disconnected = connectionWithBrowser()
    disconnected.emit('reconnecting')
    const disconnectedShell = new Shell({
      connection: disconnected,
      host: createTestHost(),
      renderers: registry().registry,
      layout: new LocalLayoutStore(),
      ui: new ShellUi(disconnected),
    })
    const disconnectedRoot = document.createElement('div')
    document.body.append(disconnectedRoot)
    await disconnectedShell.mount(disconnectedRoot)
    expect(disconnectedRoot.querySelector<HTMLButtonElement>('[data-action="browser"]')?.hidden).toBe(true)
    expect(disconnectedRoot.querySelector<HTMLButtonElement>('[data-action="empty-browser"]')?.hidden).toBe(true)
    disconnected.emit('ready')
    await waitFor(
      () => disconnectedRoot.querySelector<HTMLButtonElement>('[data-action="browser"]')?.hidden === false,
    )
    expect(disconnectedRoot.querySelector<HTMLButtonElement>('[data-action="empty-browser"]')?.hidden).toBe(false)
    await disconnectedShell.unmount()
  })
})
