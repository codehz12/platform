// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import { Shell } from '../../src/app/shell'
import { LocalLayoutStore } from '../../src/app/layout-store'
import { RendererRegistryImpl, type Renderer, type ViewBinding } from '../../src/renderers'
import { ShellUi } from '../../src/app/ui/shell-ui'
import { createTestHost } from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

class RecordingDshRemoteRenderer implements Renderer {
  readonly id = 'dshremote' as const
  mounts = 0

  async mount(_container: HTMLElement, _ctx: unknown, _binding: ViewBinding): Promise<void> {
    this.mounts += 1
  }

  async unmount(): Promise<void> {
    // no-op
  }
}

function registry(): { registry: RendererRegistryImpl; renderer: RecordingDshRemoteRenderer } {
  const renderer = new RecordingDshRemoteRenderer()
  const reg = new RendererRegistryImpl()
  reg.register({ id: 'dshremote', create: () => renderer })
  return { registry: reg, renderer }
}

function view(viewId: string) {
  return {
    schemaVersion: 1 as const,
    viewId,
    renderer: 'dshremote' as const,
    title: 'DSH 任务',
    binding: { capability: 'dshremote.v1' as const, instanceId: 'dsh' },
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for dshremote shell integration')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('Shell dshremote integration', () => {
  it('shows the task entry only with dshremote.v1 and opens a local read-only View', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['dshremote.v1']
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

    const button = root.querySelector<HTMLButtonElement>('[data-action="dshremote"]')
    const homeButton = root.querySelector<HTMLButtonElement>('[data-action="empty-dshremote"]')
    expect(button?.textContent).toBe('任务')
    expect(button?.hidden).toBe(false)
    expect(homeButton?.hidden).toBe(false)
    expect(connection.calls).toEqual([])

    button!.click()
    await waitFor(() => Object.keys(layout.snapshot().views).length === 1)
    const viewDef = Object.values(layout.snapshot().views)[0]
    expect(viewDef?.renderer).toBe('dshremote')
    expect(viewDef?.binding).toEqual({ capability: 'dshremote.v1', instanceId: 'dsh' })
    expect(viewDef?.title).toBe('DSH 任务')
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

  it('activates an existing dshremote View in an inactive tab', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['dshremote.v1']
    const { registry: reg } = registry()
    const initial = {
      schemaVersion: 1 as const,
      tabs: [
        { tabId: 'tab-task', title: '任务', root: { type: 'view' as const, viewId: 'view-task' } },
        { tabId: 'tab-other', title: '其他', root: { type: 'view' as const, viewId: 'view-other' } },
      ],
      activeTabId: 'tab-other',
      views: { 'view-task': view('view-task'), 'view-other': view('view-other') },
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
    root.querySelector<HTMLButtonElement>('[data-action="dshremote"]')!.click()
    await waitFor(() => layout.snapshot().activeTabId === 'tab-task')
    expect(Object.keys(layout.snapshot().views)).toHaveLength(2)
    expect(shell.focus.current).toBe('view-task')
    await shell.unmount()
  })

  it('hides the task entry without dshremote.v1, including after reconnect capability loss', async () => {
    const connection = new ScriptedConnection()
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    connection.capabilities = ['dshremote.v1']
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
    expect(root.querySelector<HTMLButtonElement>('[data-action="dshremote"]')?.hidden).toBe(false)
    connection.capabilities = []
    connection.emit('ready')
    await waitFor(
      () => root.querySelector<HTMLButtonElement>('[data-action="dshremote"]')?.hidden === true,
    )
    expect(root.querySelector<HTMLButtonElement>('[data-action="empty-dshremote"]')?.hidden).toBe(true)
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
    expect(absentRoot.querySelector<HTMLButtonElement>('[data-action="dshremote"]')?.hidden).toBe(true)
    expect(absentRoot.querySelector<HTMLButtonElement>('[data-action="empty-dshremote"]')?.hidden).toBe(true)
    await absentShell.unmount()
  })
})
