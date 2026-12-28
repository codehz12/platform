import { describe, expect, it } from 'vitest'
import {
  LAYOUT_SCHEMA_VERSION,
  type LayoutDocument,
  type LayoutStore as LayoutPersistence,
  type ViewDefinition,
} from '../../src/persistence'
import {
  RendererRegistryImpl,
  type Renderer,
  type RendererContext,
  type ViewBinding,
} from '../../src/renderers'
import type { Connection } from '../../src/transport'
import { ClientError } from '../../src/protocol/errors'
import { LocalLayoutStore, createEmptyLayoutDocument } from '../../src/app/layout-store'
import { LAYOUT_RESET_MESSAGE, Shell } from '../../src/app/shell'
import type { ExtensionsState, ShellUiPort, TerminalInstancesState, WorkspacesState } from '../../src/app/ui/shell-ui'
import {
  RecordingRenderer,
  createTestHost,
  FakeConnection,
} from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

class FakeShellUi implements ShellUiPort {
  readonly mountedRoots: HTMLElement[] = []
  updates = 0
  readonly notices: Array<string | undefined> = []
  readonly errors: Array<string | undefined> = []
  readonly viewStates = new Map<string, { status: string; message?: string }>()
  terminalInstances?: TerminalInstancesState
  workspacesState?: WorkspacesState
  extensionsState?: ExtensionsState
  adminAvailable?: boolean
  terminalPanelOpen = false
  handlers?: Parameters<NonNullable<ShellUiPort['setHandlers']>>[0]
  private readonly containers = new Map<string, HTMLElement>()

  mount(root: HTMLElement): void {
    this.mountedRoots.push(root)
  }

  update(): void {
    this.updates += 1
  }

  viewContainer(viewId: string): HTMLElement {
    const existing = this.containers.get(viewId)
    if (existing) return existing
    const container = {} as HTMLElement
    this.containers.set(viewId, container)
    return container
  }

  containerFor(viewId: string): HTMLElement | undefined {
    return this.containers.get(viewId)
  }

  removeViewContainer(viewId: string): void {
    this.containers.delete(viewId)
  }

  unmount(): void {
    this.containers.clear()
  }

  setHandlers(handlers: Parameters<NonNullable<ShellUiPort['setHandlers']>>[0]): void {
    this.handlers = handlers
  }

  showNotice(message: string | undefined): void {
    this.notices.push(message)
  }

  showError(message: string | undefined): void {
    this.errors.push(message)
  }

  setViewState(viewId: string, status: string, message?: string): void {
    this.viewStates.set(viewId, { status, ...(message !== undefined ? { message } : {}) })
  }

  showTerminalInstances(state: TerminalInstancesState): void {
    this.terminalInstances = state
    this.terminalPanelOpen = true
  }

  terminalInstancesOpen(): boolean {
    return this.terminalPanelOpen
  }

  setWorkspaces(state: WorkspacesState): void {
    this.workspacesState = state
  }

  setExtensions(state: ExtensionsState): void {
    this.extensionsState = state
  }

  showExtensions(state: ExtensionsState): void {
    this.extensionsState = state
  }

  setAdminAvailable(available: boolean): void {
    this.adminAvailable = available
  }

  setManagementAccess(access: { visible: boolean }): void {
    this.adminAvailable = access.visible
  }
}

interface TestPersistence extends LayoutPersistence {
  readonly saves: LayoutDocument[]
  readonly loads: number
}

function createPersistence(initial: LayoutDocument | undefined): TestPersistence {
  const saves: LayoutDocument[] = []
  let loads = 0
  return {
    saves,
    get loads(): number {
      return loads
    },
    async load() {
      loads += 1
      return initial
    },
    async save(document) {
      saves.push(document)
    },
    async clear() {},
  }
}

interface SetupOptions {
  initial?: LayoutDocument
  persistence?: LayoutPersistence
  createRenderer?: (id: 'terminal' | 'files' | 'extension') => Renderer
  connection?: Connection
  confirm?: (message: string) => boolean
}

function setup(options: SetupOptions = {}) {
  const scripted = options.connection ? undefined : new ScriptedConnection()
  if (scripted !== undefined) {
    scripted.p0WorkspaceFallback = true
    scripted.p0ExtensionFallback = true
  }
  const connection = options.connection ?? (scripted as ScriptedConnection)
  const registry = new RendererRegistryImpl()
  const created: RecordingRenderer[] = []
  registry.register({
    id: 'terminal',
    create: () => {
      const renderer = options.createRenderer
        ? options.createRenderer('terminal')
        : new RecordingRenderer()
      created.push(renderer as RecordingRenderer)
      return renderer
    },
  })
  registry.register({
    id: 'files',
    create: () => {
      const renderer = options.createRenderer
        ? options.createRenderer('files')
        : new RecordingRenderer()
      created.push(renderer as RecordingRenderer)
      return renderer
    },
  })
  registry.register({
    id: 'extension',
    create: () => {
      const renderer = options.createRenderer
        ? options.createRenderer('extension')
        : new RecordingRenderer()
      created.push(renderer as RecordingRenderer)
      return renderer
    },
  })
  let tabCounter = 0
  let viewCounter = 0
  const layout = new LocalLayoutStore({
    ...(options.initial ? { initial: options.initial } : {}),
    ...(options.persistence ? { persistence: options.persistence } : {}),
    newTabId: () => `tab-${++tabCounter}`,
  })
  const ui = new FakeShellUi()
  const shell = new Shell({
    connection,
    host: createTestHost(),
    renderers: registry,
    layout,
    ui,
    confirm: options.confirm ?? (() => true),
    newViewId: () => `view-${++viewCounter}`,
  })
  return {
    shell,
    layout,
    ui,
    created,
    connection,
    scripted,
    requests: scripted?.calls ?? [],
  }
}

const TERMINAL_RESULT = {
  instanceId: 'pty-1',
  state: 'running' as const,
  cwd: '',
  cols: 80,
  rows: 24,
  createdAtMs: 1_766_000_000_000,
}

function savedLayout(overrides: Partial<LayoutDocument> = {}): LayoutDocument {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    tabs: [
      {
        tabId: 'tab-initial',
        title: '终端',
        root: { type: 'view', viewId: 'view-initial' },
      },
    ],
    activeTabId: 'tab-initial',
    views: {
      'view-initial': {
        schemaVersion: LAYOUT_SCHEMA_VERSION,
        viewId: 'view-initial',
        renderer: 'terminal',
        binding: { capability: 'pty.v1', instanceId: 'pty-initial' },
        title: '终端',
      },
    },
    ...overrides,
  }
}

async function flush(rounds = 20): Promise<void> {
  for (let i = 0; i < rounds; i += 1) {
    await Promise.resolve()
  }
}

const root = {} as HTMLElement

describe('Shell local view lifecycle', () => {
  it('opens, splits, focuses and closes views without sending server requests', async () => {
    const { shell, layout, created, requests } = setup()
    const view = shell.createViewDefinition('terminal', 'pty-1', {
      viewId: 'view-1',
    })
    expect(view).toEqual({
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      viewId: 'view-1',
      renderer: 'terminal',
      binding: { capability: 'pty.v1', instanceId: 'pty-1' },
      title: '终端',
    })

    const container = {} as HTMLElement
    await shell.openView(view, container)
    expect(layout.getView('view-1')).toBeDefined()
    expect(layout.activeTabId).toBe('tab-1')
    expect(shell.focus.current).toBe('view-1')
    expect(shell.viewState('view-1')?.status).toBe('ready')
    expect(created).toHaveLength(1)
    expect(created[0]?.mountArgs?.ctx.viewId).toBe('view-1')

    const second = shell.createViewDefinition('terminal', 'pty-2', {
      viewId: 'view-2',
    })
    await shell.openView(second, container, {
      kind: 'split',
      targetViewId: 'view-1',
      direction: 'column',
    })
    expect(layout.getTab('tab-1')?.root).toEqual({
      type: 'split',
      direction: 'column',
      children: [
        { type: 'view', viewId: 'view-1' },
        { type: 'view', viewId: 'view-2' },
      ],
    })
    expect(created).toHaveLength(2)
    expect(shell.focus.current).toBe('view-2')
    expect(shell.focusView('view-1')).toBe(true)
    expect(shell.focus.current).toBe('view-1')
    expect(shell.activateTab('tab-1')).toBe(true)

    await shell.closeView('view-1')
    expect(created[0]?.unmountCalls).toBe(1)
    expect(layout.getView('view-1')).toBeUndefined()
    expect(shell.viewState('view-1')).toBeUndefined()
    expect(layout.getView('view-2')).toBeDefined()
    expect(shell.focus.current).toBeUndefined()
    expect(requests).toHaveLength(0)
  })

  it('mounts saved layout views through ViewHost when Shell.mount runs', async () => {
    const { shell, ui, created, requests } = setup({ initial: savedLayout() })

    await shell.mount(root)

    expect(ui.mountedRoots).toEqual([root])
    expect(created).toHaveLength(1)
    expect(created[0]?.mountArgs?.ctx.viewId).toBe('view-initial')
    expect(created[0]?.mountArgs?.container).toBe(ui.containerFor('view-initial'))
    expect(shell.viewState('view-initial')?.status).toBe('ready')
    expect(requests).toHaveLength(0)
    expect(shell.layoutReset).toBe(false)
  })

  it('keeps other views mounting when one renderer mount fails', async () => {
    class FailingRenderer extends RecordingRenderer {
      override async mount(
        _container: HTMLElement,
        _ctx: RendererContext,
        _binding: ViewBinding,
      ): Promise<void> {
        throw new Error('mount failed')
      }
    }

    const initial = savedLayout({
      tabs: [
        {
          tabId: 'tab-initial',
          title: '终端',
          root: {
            type: 'split',
            direction: 'row',
            children: [
              { type: 'view', viewId: 'view-a' },
              { type: 'view', viewId: 'view-b' },
            ],
          },
        },
      ],
      views: {
        'view-a': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-a',
          renderer: 'terminal',
          binding: { capability: 'pty.v1', instanceId: 'pty-a' },
          title: '终端',
        },
        'view-b': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-b',
          renderer: 'terminal',
          binding: { capability: 'pty.v1', instanceId: 'pty-b' },
          title: '终端',
        },
      },
    })

    let count = 0
    const { shell, created, ui } = setup({
      initial,
      createRenderer: () => {
        count += 1
        return count === 1 ? new FailingRenderer() : new RecordingRenderer()
      },
    })

    await shell.mount(root)
    expect(created).toHaveLength(2)
    expect(shell.viewState('view-a')?.status).toBe('error')
    expect(shell.viewState('view-b')?.status).toBe('ready')
    expect(ui.viewStates.get('view-a')?.status).toBe('error')
    expect(ui.viewStates.get('view-b')?.status).toBe('ready')
  })

  it('routes host title updates into local layout only', () => {
    const { shell, layout, requests } = setup()
    const view = shell.createViewDefinition('terminal', 'pty-1', {
      viewId: 'view-1',
    })
    layout.openTab(view)

    expect(shell.setViewTitle('view-1', 'bash')).toBe(true)
    expect(layout.getView('view-1')?.title).toBe('bash')
    expect(shell.setViewTitle('missing', 'x')).toBe(false)
    expect(requests).toHaveLength(0)
  })
})

describe('Shell open/close semantics', () => {
  it('openTerminal creates via pty.create then opens+mounts a real view bound to instanceId', async () => {
    const { shell, layout, ui, created, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })

    const view = await shell.openTerminal()

    expect(view?.binding).toEqual({ capability: 'pty.v1', instanceId: 'pty-1' })
    expect(requests).toEqual([
      {
        capability: 'pty.v1',
        op: 'create',
        init: { params: { cols: 80, rows: 24 } },
      },
    ])
    expect(layout.tabs).toHaveLength(1)
    expect(layout.activeTabId).toBe('tab-1')
    expect(created).toHaveLength(1)
    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })
    expect(shell.viewState(view?.viewId ?? '')).toMatchObject({ status: 'ready' })
    expect(ui.errors.at(-1)).toBeUndefined()
  })

  it('openTerminal create failure writes no fake view and never retries automatically', async () => {
    const { shell, layout, ui, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueError(
      new ClientError('client.timeout', 'request timed out', true, { outcome: 'unknown' }),
    )

    const view = await shell.openTerminal()
    await flush()

    expect(view).toBeUndefined()
    expect(layout.tabs).toHaveLength(0)
    expect(layout.views).toEqual({})
    expect(requests).toHaveLength(1)
    expect(
      ui.errors.some(
        (message) =>
          message?.includes('结果未知') === true &&
          message.includes('client.timeout') &&
          message.includes('request timed out'),
      ),
    ).toBe(true)
  })

  it('openTerminal keeps the real view in error when mount/attach fails and never stops/creates', async () => {
    class FailingRenderer extends RecordingRenderer {
      override async mount(): Promise<void> {
        throw new Error('attach failed')
      }
    }
    const { shell, layout, ui, scripted, requests } = setup({
      createRenderer: () => new FailingRenderer(),
    })
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })

    const view = await shell.openTerminal()

    expect(view?.binding.instanceId).toBe('pty-1')
    expect(layout.getView(view?.viewId ?? '')?.binding.instanceId).toBe('pty-1')
    expect(shell.viewState(view?.viewId ?? '')?.status).toBe('error')
    expect(ui.errors.at(-1)).toContain('attach failed')
    expect(requests).toHaveLength(1)
    expect(requests[0]?.op).toBe('create')

    // Closing the failed view detaches locally but never calls pty.stop.
    await shell.closeView(view?.viewId ?? '')
    expect(requests).toHaveLength(1)
  })

  it('openFiles resolves fs.instances once per connection and opens file views at a path', async () => {
    const { shell, layout, created, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
      streams: {},
    })

    const first = await shell.openFiles()
    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
    expect(first?.renderer).toBe('files')
    expect(first?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-1',
      target: '',
    })

    const second = await shell.openFiles({ target: 'src/lib' })
    expect(requests).toHaveLength(1)
    expect(second?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-1',
      target: 'src/lib',
    })
    expect(layout.tabs).toHaveLength(2)
    expect(created).toHaveLength(2)
    expect(created[0]?.mountArgs?.binding).toEqual(first?.binding)
    expect(created[1]?.mountArgs?.binding).toEqual(second?.binding)
  })

  it('openFiles failure writes no fake view and shows the error', async () => {
    const { shell, layout, ui, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueError(
      new ClientError('capability.unavailable', 'files plugin unavailable', true),
    )

    const view = await shell.openFiles()

    expect(view).toBeUndefined()
    expect(layout.tabs).toHaveLength(0)
    expect(requests).toHaveLength(1)
    expect(ui.errors.at(-1)).toContain('打开文件失败')
    expect(ui.errors.at(-1)).toContain('capability.unavailable')
  })

  it('closing a terminal tab only unmounts and detaches; it never calls pty.stop', async () => {
    const { shell, layout, created, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    const view = await shell.openTerminal()
    const tabId = layout.activeTabId

    await shell.closeTab(tabId as string)
    await flush()

    expect(view).toBeDefined()
    expect(created[0]?.unmountCalls).toBe(1)
    expect(layout.getView(view?.viewId ?? '')).toBeUndefined()
    expect(layout.tabs).toHaveLength(0)
    expect(requests.map((call) => call.op)).toEqual(['create'])
  })

  it('closing a files view only unmounts; it never deletes files or stops fs', async () => {
    const { shell, layout, created, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
      streams: {},
    })
    const view = await shell.openFiles({ target: 'docs' })

    await shell.closeView(view?.viewId ?? '')
    await flush()

    expect(created[0]?.unmountCalls).toBe(1)
    expect(layout.getView(view?.viewId ?? '')).toBeUndefined()
    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
  })
})

describe('Shell split actions', () => {
  it('splits the active terminal by creating a new instance beside it', async () => {
    const { shell, layout, created, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    const first = await shell.openTerminal()
    const firstId = first?.viewId ?? ''

    scripted?.enqueueOutcome({
      result: { ...TERMINAL_RESULT, instanceId: 'pty-2' },
      streams: {},
    })
    const second = await shell.splitActiveView('row')

    expect(second?.renderer).toBe('terminal')
    expect(second?.binding.instanceId).toBe('pty-2')
    expect(second?.binding.instanceId).not.toBe(first?.binding.instanceId)
    expect(requests.map((call) => call.op)).toEqual(['create', 'create'])
    expect(requests.every((call) => call.capability === 'pty.v1')).toBe(true)
    expect(requests.some((call) => call.init?.params && 'argv' in call.init.params)).toBe(
      false,
    )
    expect(layout.getTab(layout.activeTabId as string)?.root).toEqual({
      type: 'split',
      direction: 'row',
      children: [
        { type: 'view', viewId: firstId },
        { type: 'view', viewId: second?.viewId },
      ],
    })
    expect(shell.focus.current).toBe(second?.viewId)
    expect(created).toHaveLength(2)
    expect(created[1]?.mountArgs?.binding.instanceId).toBe('pty-2')
    expect(shell.viewState(second?.viewId ?? '')?.status).toBe('ready')
  })

  it('splits relative to the currently active nested view and direction', async () => {
    const { shell, layout, scripted } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    const first = await shell.openTerminal()
    scripted?.enqueueOutcome({
      result: { ...TERMINAL_RESULT, instanceId: 'pty-2' },
      streams: {},
    })
    const second = await shell.splitActiveView('row')
    scripted?.enqueueOutcome({
      result: { ...TERMINAL_RESULT, instanceId: 'pty-3' },
      streams: {},
    })
    const third = await shell.splitActiveView('column')

    expect(shell.focus.current).toBe(third?.viewId)
    expect(layout.getTab(layout.activeTabId as string)?.root).toEqual({
      type: 'split',
      direction: 'row',
      children: [
        { type: 'view', viewId: first?.viewId },
        {
          type: 'split',
          direction: 'column',
          children: [
            { type: 'view', viewId: second?.viewId },
            { type: 'view', viewId: third?.viewId },
          ],
        },
      ],
    })
  })

  it('leaves no fake view when a terminal split create times out and never retries', async () => {
    const { shell, layout, created, ui, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    const first = await shell.openTerminal()
    scripted?.enqueueError(
      new ClientError('client.timeout', 'split create timed out', true, {
        outcome: 'unknown',
      }),
    )

    const second = await shell.splitActiveView('row')
    await flush()

    expect(second).toBeUndefined()
    expect(layout.tabs).toHaveLength(1)
    expect(Object.keys(layout.views)).toEqual([first?.viewId])
    expect(requests.map((call) => call.op)).toEqual(['create', 'create'])
    expect(created).toHaveLength(1)
    expect(ui.errors.at(-1)).toContain('分屏终端创建失败')
    expect(ui.errors.at(-1)).toContain('结果未知')
    expect(ui.errors.at(-1)).toContain('client.timeout')

    await flush()
    expect(requests).toHaveLength(2)
  })

  it('splits a files view at the active target using the resolved default instance, never creating one', async () => {
    const { shell, layout, created, scripted, requests } = setup()
    const base = shell.createViewDefinition('files', 'fs-old', {
      viewId: 'view-files',
      target: 'docs',
      title: 'docs',
    })
    await shell.openView(base, {} as HTMLElement)
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-default', label: 'workspace' }] },
      streams: {},
    })

    const second = await shell.splitActiveView('column')

    expect(second?.renderer).toBe('files')
    expect(second?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-default',
      target: 'docs',
    })
    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
    expect(requests.some((call) => call.op === 'create')).toBe(false)
    expect(layout.getTab(layout.activeTabId as string)?.root).toEqual({
      type: 'split',
      direction: 'column',
      children: [
        { type: 'view', viewId: 'view-files' },
        { type: 'view', viewId: second?.viewId },
      ],
    })
    expect(shell.focus.current).toBe(second?.viewId)
    expect(created).toHaveLength(2)
  })

  it('reuses the cached files instance and current path when splitting a files view', async () => {
    const { shell, layout, created, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
      streams: {},
    })
    const first = await shell.openFiles({ target: 'docs' })
    const ctx = created[0]?.mountArgs?.ctx as RendererContext
    ctx.setViewTarget?.('src/lib')

    const second = await shell.splitActiveView('row')

    expect(second?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-1',
      target: 'src/lib',
    })
    expect(first?.binding.target).toBe('docs')
    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
    expect(layout.getView(second?.viewId ?? '')?.binding.target).toBe('src/lib')
  })

  it('leaves no fake view when split files instances resolution fails', async () => {
    const { shell, layout, created, ui, scripted, requests } = setup()
    const base = shell.createViewDefinition('files', 'fs-old', {
      viewId: 'view-files',
      target: 'docs',
    })
    await shell.openView(base, {} as HTMLElement)
    scripted?.enqueueError(
      new ClientError('capability.unavailable', 'files plugin unavailable', true),
    )

    const second = await shell.splitActiveView('row')
    await flush()

    expect(second).toBeUndefined()
    expect(Object.keys(layout.views)).toEqual(['view-files'])
    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
    expect(requests.some((call) => call.op === 'create')).toBe(false)
    expect(created).toHaveLength(1)
    expect(ui.errors.at(-1)).toContain('分屏文件视图失败')
    expect(ui.errors.at(-1)).toContain('capability.unavailable')
  })

  it('rejects split with no active view without sending requests', async () => {
    const { shell, layout, ui, requests } = setup()
    await shell.mount(root)

    await expect(shell.splitActiveView('row')).resolves.toBeUndefined()

    expect(layout.tabs).toHaveLength(0)
    expect(requests).toHaveLength(0)
    expect(ui.errors.at(-1)).toContain('当前没有活动视图')
  })
})

describe('Shell terminal instance panel and reattachment', () => {
  it('openExistingTerminal opens a view for an existing instance without create or stop', async () => {
    const { shell, layout, created, requests } = setup()
    await shell.mount(root)

    const view = await shell.openExistingTerminal('pty-existing', '旧终端')

    expect(view?.binding).toEqual({ capability: 'pty.v1', instanceId: 'pty-existing' })
    expect(view?.renderer).toBe('terminal')
    expect(view?.title).toBe('旧终端')
    expect(layout.tabs).toHaveLength(1)
    expect(created).toHaveLength(1)
    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'pty.v1',
      instanceId: 'pty-existing',
    })
    expect(shell.viewState(view?.viewId ?? '')?.status).toBe('ready')
    expect(requests).toEqual([])
  })

  it('refreshTerminalInstances lists running instances and counts attached views', async () => {
    const { shell, ui, scripted, requests } = setup()
    await shell.mount(root)
    await shell.openExistingTerminal('pty-a')
    scripted?.enqueueOutcome({
      result: {
        instances: [
          { instanceId: 'pty-a', state: 'running', cwd: 'src', cols: 80, rows: 24, createdAtMs: 1 },
          { instanceId: 'pty-b', state: 'running', cwd: '', cols: 100, rows: 30, createdAtMs: 2 },
        ],
      },
      streams: {},
    })

    await shell.refreshTerminalInstances()

    expect(requests).toEqual([{ capability: 'pty.v1', op: 'list' }])
    expect(ui.terminalInstances?.loading).toBeUndefined()
    expect(ui.terminalInstances?.error).toBeUndefined()
    expect(ui.terminalInstances?.instances).toHaveLength(2)
    expect(ui.terminalInstances?.instances[0]).toMatchObject({
      instanceId: 'pty-a',
      title: '终端 · src',
      openViews: 1,
    })
    expect(ui.terminalInstances?.instances[1]).toMatchObject({
      instanceId: 'pty-b',
      title: '终端 · /',
      openViews: 0,
    })
    expect(ui.terminalInstances?.instances[0]?.detail).toContain('80×24')
    expect(ui.terminalInstances?.instances[0]?.detail).toContain('已打开 1 个视图')
    expect(ui.terminalPanelOpen).toBe(true)
  })

  it('refreshTerminalInstances reports list errors without altering local views', async () => {
    const { shell, layout, ui, scripted } = setup()
    await shell.mount(root)
    const view = await shell.openExistingTerminal('pty-a')
    scripted?.enqueueError(new ClientError('client.timeout', 'list timed out', true))

    await shell.refreshTerminalInstances()

    expect(ui.terminalInstances?.instances).toEqual([])
    expect(ui.terminalInstances?.error).toContain('list timed out')
    expect(layout.getView(view?.viewId ?? '')).toBeDefined()
  })

  it('merges optional hostterm sessions and opens a hostterm view without create', async () => {
    const { shell, ui, scripted, created, requests } = setup()
    scripted!.capabilities = ['hostterm.v1']
    await shell.mount(root)
    scripted!.enqueueOutcome({
      result: {
        instances: [
          { instanceId: 'pty-a', state: 'running', cwd: 'src', cols: 80, rows: 24, createdAtMs: 1 },
        ],
      },
      streams: {},
    })
    scripted!.enqueueOutcome({
      result: {
        sessions: [
          {
            instanceId: 'ht-1',
            source: 'tmux',
            name: 'work',
            cwd: '/home/u/work',
            cols: 120,
            rows: 36,
            attachedClients: 1,
          },
        ],
      },
      streams: {},
    })

    await shell.refreshTerminalInstances()

    expect(requests).toEqual([
      { capability: 'pty.v1', op: 'list' },
      { capability: 'hostterm.v1', op: 'list' },
    ])
    expect(ui.terminalInstances?.instances).toHaveLength(2)
    const host = ui.terminalInstances?.instances.find((item) => item.instanceId === 'ht-1')
    expect(host).toMatchObject({
      capability: 'hostterm.v1',
      title: '主机会话 · work',
      openViews: 0,
    })
    expect(host?.detail).toContain('tmux')
    expect(host?.detail).toContain('/home/u/work')
    // Opening a host session creates a local hostterm-bound View only.
    ui.terminalPanelOpen = false
    const view = await shell.openExistingTerminal('ht-1', '主机会话', 'hostterm.v1')
    expect(view?.binding).toEqual({ capability: 'hostterm.v1', instanceId: 'ht-1' })
    expect(created).toHaveLength(1)
    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'hostterm.v1',
      instanceId: 'ht-1',
    })
    expect(requests).toHaveLength(2)
  })

  it('shows pty instances even when the optional hostterm list fails', async () => {
    const { shell, ui, scripted } = setup()
    scripted!.capabilities = ['hostterm.v1']
    await shell.mount(root)
    scripted!.enqueueOutcome({
      result: {
        instances: [
          { instanceId: 'pty-a', state: 'running', cwd: '', cols: 80, rows: 24, createdAtMs: 1 },
        ],
      },
      streams: {},
    })
    scripted!.enqueueError(new ClientError('capability.unavailable', 'hostterm unavailable', true))

    await shell.refreshTerminalInstances()

    expect(ui.terminalInstances?.instances).toHaveLength(1)
    expect(ui.terminalInstances?.instances[0]?.capability).toBe('pty.v1')
    expect(ui.terminalInstances?.error).toContain('主机会话列表不可用')
  })

  it('stopTerminalInstance can stop an orphan instance with no local view', async () => {
    const { shell, ui, scripted, requests } = setup({ confirm: () => true })
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { stopped: true }, streams: {} })

    await expect(shell.stopTerminalInstance('pty-orphan')).resolves.toBe(true)

    expect(requests).toEqual([
      { capability: 'pty.v1', op: 'stop', init: { instanceId: 'pty-orphan' } },
    ])
    expect(ui.errors.at(-1)).toBeUndefined()
    expect(ui.terminalInstances).toBeUndefined()
  })
})

describe('Shell explicit stopTerminal', () => {
  it('requires confirmation, explains the instance-wide effect, and sends pty.stop once', async () => {
    const messages: string[] = []
    let answer = false
    const { shell, scripted, requests, created } = setup({
      confirm: (message) => {
        messages.push(message)
        return answer
      },
    })
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    const view = await shell.openTerminal()
    const viewId = view?.viewId ?? ''

    answer = false
    await expect(shell.stopTerminal(viewId)).resolves.toBe(false)
    expect(messages).toHaveLength(1)
    expect(messages[0]).toContain('所有 View')
    expect(requests.map((call) => call.op)).toEqual(['create'])
    expect(shell.viewState(viewId)?.status).toBe('ready')

    answer = true
    scripted?.enqueueOutcome({ result: { stopped: true }, streams: {} })
    await expect(shell.stopTerminal(viewId)).resolves.toBe(true)
    expect(messages).toHaveLength(2)
    expect(requests).toEqual([
      {
        capability: 'pty.v1',
        op: 'create',
        init: { params: { cols: 80, rows: 24 } },
      },
      {
        capability: 'pty.v1',
        op: 'stop',
        init: { instanceId: 'pty-1' },
      },
    ])
    expect(shell.viewState(viewId)?.status).toBe('ended')
    // The View is left mounted (the Renderer can show the exit), not implicitly
    // detached; a later close on the now-ended view is a local-only unmount.
    expect(created[0]?.unmountCalls).toBe(0)

    // A second explicit click does not send another stop request.
    await expect(shell.stopTerminal(viewId)).resolves.toBe(false)
    expect(requests.map((call) => call.op)).toEqual(['create', 'stop'])
  })

  it('treats a timeout/connection-lost stop as unknown and never retries or repeats it', async () => {
    const messages: string[] = []
    const { shell, ui, scripted, requests } = setup({
      confirm: (message) => {
        messages.push(message)
        return true
      },
    })
    await shell.mount(root)
    scripted?.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    const view = await shell.openTerminal()
    const viewId = view?.viewId ?? ''
    scripted?.enqueueError(
      new ClientError('client.timeout', 'stop timed out', true, { outcome: 'unknown' }),
    )

    await expect(shell.stopTerminal(viewId)).resolves.toBe(false)
    expect(shell.viewState(viewId)?.status).toBe('ready')
    expect(ui.errors.some((message) => message?.includes('结束终端结果未知') === true)).toBe(
      true,
    )
    expect(ui.errors.at(-1)).toContain('client.timeout')
    expect(requests.map((call) => call.op)).toEqual(['create', 'stop'])

    // No automatic retry and no duplicate stop from a repeated explicit click.
    await flush()
    await expect(shell.stopTerminal(viewId)).resolves.toBe(false)
    await flush()
    expect(requests.map((call) => call.op)).toEqual(['create', 'stop'])
    expect(messages).toHaveLength(1)
  })

  it('does not stop non-terminal views', async () => {
    const { shell, scripted, requests } = setup()
    await shell.mount(root)
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
      streams: {},
    })
    const view = await shell.openFiles()

    await expect(shell.stopTerminal(view?.viewId ?? '')).resolves.toBe(false)
    expect(requests.map((call) => call.op)).toEqual(['instances'])
  })
})

describe('Shell page restore, target persistence and layout persistence', () => {
  it('re-resolves the default files instance on restore and updates the saved binding', async () => {
    const initial: LayoutDocument = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-initial', title: '文件', root: { type: 'view', viewId: 'view-file' } }],
      activeTabId: 'tab-initial',
      views: {
        'view-file': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-file',
          renderer: 'files',
          binding: { capability: 'fs.v1', instanceId: 'fs-old', target: 'docs' },
          title: 'docs',
        },
      },
    }
    const persistence = createPersistence(initial)
    const { shell, layout, created, scripted, requests } = setup({ persistence })
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-new', label: 'workspace' }] },
      streams: {},
    })

    await shell.mount(root)
    await flush()

    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
    expect(layout.getView('view-file')?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-new',
      target: 'docs',
    })
    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-new',
      target: 'docs',
    })
    expect(persistence.saves.at(-1)?.views['view-file']?.binding.instanceId).toBe('fs-new')
  })

  it('keeps and mounts the saved files view when fs.instances fails, without create', async () => {
    const initial: LayoutDocument = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-initial', title: '文件', root: { type: 'view', viewId: 'view-file' } }],
      activeTabId: 'tab-initial',
      views: {
        'view-file': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-file',
          renderer: 'files',
          binding: { capability: 'fs.v1', instanceId: 'fs-old', target: 'docs' },
          title: 'docs',
        },
      },
    }
    const { shell, layout, created, scripted, requests } = setup({ initial: initial })
    scripted?.enqueueError(
      new ClientError('capability.unavailable', 'files plugin unavailable', true),
    )

    await shell.mount(root)

    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
    expect(layout.getView('view-file')?.binding.instanceId).toBe('fs-old')
    expect(created[0]?.mountArgs?.binding.instanceId).toBe('fs-old')
    expect(requests.some((call) => call.op === 'create')).toBe(false)
  })

  it('restores terminal views with the saved instanceId and never calls create', async () => {
    const { shell, created, requests } = setup({ initial: savedLayout() })

    await shell.mount(root)

    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'pty.v1',
      instanceId: 'pty-initial',
    })
    expect(requests).toHaveLength(0)
  })

  it('marks a restored terminal view as ended when attach reports not_found/stopped', async () => {
    class MissingTerminalRenderer extends RecordingRenderer {
      override async mount(): Promise<void> {
        throw new ClientError('instance.not_found', 'terminal instance not found', false)
      }
    }
    const { shell, ui, scripted, requests } = setup({
      initial: savedLayout(),
      createRenderer: () => new MissingTerminalRenderer(),
    })

    await shell.mount(root)

    expect(shell.viewState('view-initial')?.status).toBe('ended')
    expect(ui.viewStates.get('view-initial')?.status).toBe('ended')
    expect(ui.viewStates.get('view-initial')?.message).toContain('instance.not_found')
    expect(requests).toHaveLength(0)
    expect(scripted?.calls.some((call) => call.op === 'create')).toBe(false)
  })

  it('setViewTarget updates binding.target/title and persists it (root stored as empty)', async () => {
    const initial: LayoutDocument = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-initial', title: '文件', root: { type: 'view', viewId: 'view-file' } }],
      activeTabId: 'tab-initial',
      views: {
        'view-file': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-file',
          renderer: 'files',
          binding: { capability: 'fs.v1', instanceId: 'fs-1', target: '' },
          title: '/',
        },
      },
    }
    const persistence = createPersistence(initial)
    const { shell, layout, created, scripted, requests } = setup({ persistence })
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-1', label: 'workspace' }] },
      streams: {},
    })
    await shell.mount(root)
    await flush()
    const ctx = created[0]?.mountArgs?.ctx as RendererContext
    expect(ctx.setViewTarget).toBeTypeOf('function')

    ctx.setViewTarget?.('src/lib')
    await flush()
    expect(layout.getView('view-file')?.binding.target).toBe('src/lib')
    expect(layout.getView('view-file')?.title).toBe('src/lib')
    expect(persistence.saves.at(-1)?.views['view-file']?.binding.target).toBe('src/lib')

    ctx.setViewTarget?.('')
    await flush()
    expect(layout.getView('view-file')?.binding.target).toBe('')
    expect(persistence.saves.at(-1)?.views['view-file']?.binding.target).toBe('')
    // Only the one-time fs.instances request; navigation stays local.
    expect(requests).toEqual([{ capability: 'fs.v1', op: 'instances' }])
  })

  it('persists every layout change and unsubscribes on unmount', async () => {
    const persistence = createPersistence(createEmptyLayoutDocument())
    const { shell, layout } = setup({ persistence })
    await shell.mount(root)
    await flush()
    const afterLoad = persistence.saves.length

    const view: ViewDefinition = shell.createViewDefinition('terminal', 'pty-1', {
      viewId: 'view-1',
    })
    layout.openTab(view)
    await flush()
    expect(persistence.saves.length).toBeGreaterThan(afterLoad)
    expect(persistence.saves.at(-1)?.views['view-1']?.binding.instanceId).toBe('pty-1')

    const beforeUnmount = persistence.saves.length
    await shell.unmount()
    layout.setViewTitle('view-1', 'changed after unmount')
    await flush()
    expect(persistence.saves.length).toBe(beforeUnmount)
  })

  it('starts quietly on first run when no layout was ever persisted', async () => {
    const saves: LayoutDocument[] = []
    const persistence: LayoutPersistence = {
      async load() {
        return undefined
      },
      async loadOutcome() {
        return { status: 'missing' }
      },
      async save(document) {
        saves.push(document)
      },
      async clear() {},
    }
    const { shell, ui, requests } = setup({ persistence })

    await shell.mount(root)

    expect(shell.layoutReset).toBe(false)
    expect(shell.layoutResetNotice).toBeUndefined()
    expect(ui.notices).toHaveLength(0)
    expect(saves).toHaveLength(0)
    expect(requests).toHaveLength(0)
  })

  it('reports invalid stored layout through loadOutcome and rewrites an empty layout', async () => {
    const saves: LayoutDocument[] = []
    const persistence: LayoutPersistence = {
      async load() {
        return undefined
      },
      async loadOutcome() {
        return { status: 'invalid' }
      },
      async save(document) {
        saves.push(document)
      },
      async clear() {},
    }
    const { shell, ui, requests } = setup({ persistence })

    await shell.mount(root)

    expect(shell.layoutReset).toBe(true)
    expect(shell.layoutResetNotice).toBe(LAYOUT_RESET_MESSAGE)
    expect(ui.notices).toContain(LAYOUT_RESET_MESSAGE)
    expect(saves).toHaveLength(1)
    expect(saves[0]?.tabs).toEqual([])
    expect(requests).toHaveLength(0)
  })

  it('records a reset layout and surfaces a notice when stored data is corrupt', async () => {
    const persistence = createPersistence({
      ...createEmptyLayoutDocument(),
      schemaVersion: LAYOUT_SCHEMA_VERSION + 1,
    } as unknown as LayoutDocument)
    const { shell, ui, requests } = setup({ persistence })

    await shell.mount(root)

    expect(shell.layoutReset).toBe(true)
    expect(shell.layoutResetNotice).toBe(LAYOUT_RESET_MESSAGE)
    expect(ui.notices).toContain(LAYOUT_RESET_MESSAGE)
    expect(persistence.saves).toHaveLength(1)
    expect(persistence.saves[0]?.tabs).toEqual([])
    expect(persistence.saves[0]?.views).toEqual({})
    expect(requests).toHaveLength(0)
  })

  it('unsubscribes the Shell connection status listener on unmount', async () => {
    const connection = new FakeConnection()
    connection.status = 'ready'
    const { shell } = setup({ connection })

    await shell.mount(root)
    expect(connection.listenerCount).toBe(1)
    await shell.unmount()
    expect(connection.listenerCount).toBe(0)
  })
})


describe('Shell reconnect files reconciliation', () => {
  function fileAndTerminalLayout(): LayoutDocument {
    return {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [
        {
          tabId: 'tab-main',
          title: '分屏',
          root: {
            type: 'split',
            direction: 'row',
            children: [
              { type: 'view', viewId: 'view-file' },
              { type: 'view', viewId: 'view-term' },
            ],
          },
        },
      ],
      activeTabId: 'tab-main',
      views: {
        'view-file': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-file',
          renderer: 'files',
          binding: { capability: 'fs.v1', instanceId: 'fs-old', target: 'docs' },
          title: 'docs',
        },
        'view-term': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-term',
          renderer: 'terminal',
          binding: { capability: 'pty.v1', instanceId: 'pty-term' },
          title: '终端',
        },
      },
    }
  }

  const FS_OLD = {
    result: { instances: [{ instanceId: 'fs-old', label: 'workspace' }] },
    streams: {},
  }
  const FS_NEW = {
    result: { instances: [{ instanceId: 'fs-new', label: 'workspace' }] },
    streams: {},
  }

  it('re-resolves files views after reconnect, remounts only changed bindings, and leaves terminals alone', async () => {
    const persistence = createPersistence(fileAndTerminalLayout())
    const { shell, layout, created, scripted, requests } = setup({ persistence })
    scripted?.enqueueOutcome(FS_OLD)
    await shell.mount(root)
    await flush()
    expect(created.map((renderer) => renderer.mountArgs?.ctx.viewId)).toEqual([
      'view-file',
      'view-term',
    ])
    const oldFileRenderer = created[0]
    const terminalRenderer = created[1]
    expect(oldFileRenderer?.mountArgs?.binding.instanceId).toBe('fs-old')

    scripted?.emit('reconnecting')
    scripted?.enqueueOutcome(FS_NEW)
    scripted?.emit('ready')
    await flush(60)

    const fileRenderers = created.filter(
      (renderer) => renderer.mountArgs?.ctx.viewId === 'view-file',
    )
    const terminalRenderers = created.filter(
      (renderer) => renderer.mountArgs?.ctx.viewId === 'view-term',
    )
    expect(fileRenderers).toHaveLength(2)
    expect(oldFileRenderer?.unmountCalls).toBe(1)
    expect(fileRenderers[1]?.mountArgs?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-new',
      target: 'docs',
    })
    expect(terminalRenderers).toHaveLength(1)
    expect(terminalRenderer?.unmountCalls).toBe(0)
    expect(terminalRenderer?.mountArgs?.binding.instanceId).toBe('pty-term')
    expect(layout.getView('view-file')?.binding.instanceId).toBe('fs-new')
    expect(layout.getView('view-term')?.binding.instanceId).toBe('pty-term')
    expect(shell.viewState('view-file')?.status).toBe('ready')
    expect(shell.viewState('view-term')?.status).toBe('ready')
    expect(requests.map((call) => `${call.capability}/${call.op}`)).toEqual([
      'fs.v1/instances',
      'fs.v1/instances',
    ])
    expect(requests.some((call) => call.op === 'create')).toBe(false)
    expect(requests.some((call) => call.op === 'stop')).toBe(false)
    expect(persistence.saves.at(-1)?.views['view-file']?.binding.instanceId).toBe('fs-new')

    // The re-resolved default instance is cached for this connection.
    const extra = await shell.openFiles()
    expect(extra?.binding.instanceId).toBe('fs-new')
    expect(requests).toHaveLength(2)
  })

  it('does not remount files views when the re-resolved instance id is unchanged', async () => {
    const { shell, layout, created, scripted, requests } = setup({
      initial: fileAndTerminalLayout(),
    })
    scripted?.enqueueOutcome(FS_OLD)
    await shell.mount(root)
    await flush()
    const before = created.length

    scripted?.emit('reconnecting')
    scripted?.enqueueOutcome(FS_OLD)
    scripted?.emit('ready')
    await flush(60)

    expect(created).toHaveLength(before)
    expect(created[0]?.unmountCalls).toBe(0)
    expect(layout.getView('view-file')?.binding.instanceId).toBe('fs-old')
    expect(requests.map((call) => call.op)).toEqual(['instances', 'instances'])

    // A duplicate ready (already ready) must not trigger another resolve cycle.
    scripted?.emit('ready')
    await flush(40)
    expect(requests).toHaveLength(2)
    expect(created).toHaveLength(before)
  })

  it('keeps the old files view mounted and shows an error when reconnect re-resolution fails', async () => {
    const { shell, layout, created, ui, scripted, requests } = setup({
      initial: fileAndTerminalLayout(),
    })
    scripted?.enqueueOutcome(FS_OLD)
    await shell.mount(root)
    await flush()

    scripted?.emit('reconnecting')
    scripted?.enqueueError(
      new ClientError('capability.unavailable', 'files plugin unavailable', true),
    )
    scripted?.emit('ready')
    await flush(60)

    expect(created).toHaveLength(2)
    expect(created[0]?.unmountCalls).toBe(0)
    expect(layout.getView('view-file')?.binding.instanceId).toBe('fs-old')
    expect(shell.viewState('view-file')?.status).toBe('ready')
    expect(ui.errors.at(-1)).toContain('重连后解析文件实例失败')
    expect(ui.errors.at(-1)).toContain('capability.unavailable')
    expect(requests.map((call) => call.op)).toEqual(['instances', 'instances'])
    expect(requests.some((call) => call.op === 'create')).toBe(false)
  })

  it('does not double-remount or loop when a second reconnect arrives while resolving', async () => {
    const { shell, layout, created, scripted, requests } = setup({
      initial: fileAndTerminalLayout(),
    })
    scripted?.enqueueOutcome(FS_OLD)
    await shell.mount(root)
    await flush()

    scripted?.emit('reconnecting')
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-stale-1', label: 'workspace' }] },
      streams: {},
    })
    scripted?.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-stale-2', label: 'workspace' }] },
      streams: {},
    })
    scripted?.emit('ready')
    scripted?.emit('reconnecting')
    scripted?.emit('ready')
    await flush(100)

    const fileRenderers = created.filter(
      (renderer) => renderer.mountArgs?.ctx.viewId === 'view-file',
    )
    expect(fileRenderers).toHaveLength(2)
    expect(created[0]?.unmountCalls).toBe(1)
    expect(fileRenderers[1]?.mountArgs?.binding.instanceId).toBe('fs-stale-2')
    expect(layout.getView('view-file')?.binding.instanceId).toBe('fs-stale-2')
    expect(requests.map((call) => call.op)).toEqual([
      'instances',
      'instances',
      'instances',
    ])
    // Give any accidental loop a chance to run; nothing more should happen.
    await flush(80)
    expect(created.filter((renderer) => renderer.mountArgs?.ctx.viewId === 'view-file')).toHaveLength(
      2,
    )
    expect(requests).toHaveLength(3)
    expect(requests.some((call) => call.op === 'create' || call.op === 'stop')).toBe(false)
  })
})

describe('Shell P1 workspaces', () => {
  function p1Setup(options: SetupOptions = {}) {
    const result = setup(options)
    result.scripted!.p0WorkspaceFallback = false
    return result
  }

  const WS_HOME = {
    workspaceId: 'ws-home',
    label: 'Home',
    state: 'available' as const,
    scopes: ['fs.read', 'fs.write', 'fs.delete', 'pty.exec'],
  }
  const WS_WORK = {
    workspaceId: 'ws-work',
    label: 'Work',
    state: 'available' as const,
    scopes: ['fs.read', 'pty.exec'],
  }
  const WS_MISSING = {
    workspaceId: 'ws-old',
    label: 'Old',
    state: 'missing' as const,
    scopes: ['fs.read'],
  }
  const WORKSPACES = (workspaces: unknown[]) => ({
    result: { workspaces },
    streams: {},
  })
  const FS = {
    result: {
      instances: [
        {
          instanceId: 'fs-home',
          label: 'Home',
          workspaceId: 'ws-home',
          scopes: ['fs.read', 'fs.write'],
        },
        {
          instanceId: 'fs-work',
          label: 'Work',
          workspaceId: 'ws-work',
          scopes: ['fs.read'],
        },
      ],
    },
    streams: {},
  }

  function p1Layout(workspaceId?: string): LayoutDocument {
    return {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [
        {
          tabId: 'tab-main',
          title: '分屏',
          root: {
            type: 'split',
            direction: 'row',
            children: [
              { type: 'view', viewId: 'view-file' },
              { type: 'view', viewId: 'view-term' },
            ],
          },
        },
      ],
      activeTabId: 'tab-main',
      views: {
        'view-file': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-file',
          renderer: 'files',
          binding: {
            capability: 'fs.v1',
            instanceId: 'fs-old',
            target: 'docs',
            ...(workspaceId !== undefined ? { workspaceId } : {}),
          },
          title: 'docs',
        },
        'view-term': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-term',
          renderer: 'terminal',
          binding: { capability: 'pty.v1', instanceId: 'pty-term' },
          title: '终端',
        },
      },
    }
  }

  it('loads workspaces on a ready mount, preserves server order, and selects the first available one', async () => {
    const { shell, ui, scripted, requests } = p1Setup()
    scripted!.enqueueOutcome(WORKSPACES([WS_MISSING, WS_WORK, WS_HOME]))

    await shell.mount(root)

    expect(requests).toEqual([{ capability: 'platform.v1', op: 'workspaces.list' }])
    expect(ui.workspacesState?.workspaces.map((workspace) => workspace.workspaceId)).toEqual([
      'ws-old',
      'ws-work',
      'ws-home',
    ])
    expect(ui.workspacesState?.workspaces[0]?.state).toBe('missing')
    expect(ui.workspacesState?.selectedWorkspaceId).toBe('ws-work')
  })

  it('sends the selected workspaceId at the top level for new terminals, including splits', async () => {
    const { shell, ui, scripted, requests } = p1Setup()
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    await shell.mount(root)

    scripted!.enqueueOutcome({
      result: { ...TERMINAL_RESULT, instanceId: 'pty-home', workspaceId: 'ws-home' },
      streams: {},
    })
    const first = await shell.openTerminal()
    expect(first?.binding).toEqual({ capability: 'pty.v1', instanceId: 'pty-home' })
    expect(requests[1]).toEqual({
      capability: 'pty.v1',
      op: 'create',
      init: { workspaceId: 'ws-home', params: { cols: 80, rows: 24 } },
    })

    expect(shell.selectWorkspace('ws-work')).toBe(true)
    expect(ui.workspacesState?.selectedWorkspaceId).toBe('ws-work')
    scripted!.enqueueOutcome({
      result: { ...TERMINAL_RESULT, instanceId: 'pty-work', workspaceId: 'ws-work' },
      streams: {},
    })
    const second = await shell.openTerminal()
    expect(second?.binding).toEqual({ capability: 'pty.v1', instanceId: 'pty-work' })
    expect(requests[2]).toEqual({
      capability: 'pty.v1',
      op: 'create',
      init: { workspaceId: 'ws-work', params: { cols: 80, rows: 24 } },
    })

    scripted!.enqueueOutcome({
      result: { ...TERMINAL_RESULT, instanceId: 'pty-split', workspaceId: 'ws-work' },
      streams: {},
    })
    await shell.splitActiveView('row')
    expect(requests[3]).toMatchObject({
      capability: 'pty.v1',
      op: 'create',
      init: { workspaceId: 'ws-work' },
    })
  })

  it('resolves the fs instance for the selected workspace and persists workspaceId on new files views', async () => {
    const { shell, layout, ui, scripted, requests } = p1Setup()
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    await shell.mount(root)

    scripted!.enqueueOutcome(FS)
    const home = await shell.openFiles({ target: 'docs' })
    expect(home?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-home',
      workspaceId: 'ws-home',
      target: 'docs',
    })
    expect(requests).toEqual([
      { capability: 'platform.v1', op: 'workspaces.list' },
      { capability: 'fs.v1', op: 'instances' },
    ])

    // Selection is local and reuses the fs.instances cache for this connection.
    ui.handlers?.selectWorkspace?.('ws-work')
    expect(ui.workspacesState?.selectedWorkspaceId).toBe('ws-work')
    const work = await shell.openFiles()
    expect(work?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-work',
      workspaceId: 'ws-work',
      target: '',
    })
    expect(requests).toHaveLength(2)
    expect(layout.getView(work!.viewId)?.binding.workspaceId).toBe('ws-work')
  })

  it('shows a clear error and creates no View when the selected workspace has no fs instance', async () => {
    const { shell, layout, ui, scripted, requests } = p1Setup()
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    await shell.mount(root)
    expect(shell.selectWorkspace('ws-work')).toBe(true)
    scripted!.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-home', label: 'Home', workspaceId: 'ws-home' }] },
      streams: {},
    })

    await expect(shell.openFiles()).resolves.toBeUndefined()
    expect(ui.errors.at(-1)).toContain('没有可用的文件实例')
    expect(ui.errors.at(-1)).toContain('Work')
    expect(layout.tabs).toHaveLength(0)
    expect(requests.map((call) => call.op)).toEqual(['workspaces.list', 'instances'])
    expect(requests.some((call) => call.op === 'create')).toBe(false)
  })

  it('migrates a restored P0 files View to the default workspace and resolved fs instance', async () => {
    const { shell, layout, created, scripted, requests } = p1Setup({
      initial: p1Layout(),
    })
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    scripted!.enqueueOutcome(FS)

    await shell.mount(root)

    expect(requests.map((call) => ({ cap: call.capability, op: call.op }))).toEqual([
      { cap: 'platform.v1', op: 'workspaces.list' },
      { cap: 'fs.v1', op: 'instances' },
    ])
    expect(layout.getView('view-file')?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-home',
      target: 'docs',
      workspaceId: 'ws-home',
    })
    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-home',
      target: 'docs',
      workspaceId: 'ws-home',
    })
  })

  it('re-resolves files Views by workspaceId on reconnect and remounts only changed instances', async () => {
    const { shell, layout, created, scripted, requests } = p1Setup({
      initial: p1Layout('ws-home'),
    })
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    scripted!.enqueueOutcome(FS)
    await shell.mount(root)
    await flush()
    expect(created).toHaveLength(2)

    scripted!.emit('reconnecting')
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    scripted!.enqueueOutcome({
      result: {
        instances: [
          {
            instanceId: 'fs-home-2',
            label: 'Home',
            workspaceId: 'ws-home',
            scopes: ['fs.read', 'fs.write'],
          },
          {
            instanceId: 'fs-work-2',
            label: 'Work',
            workspaceId: 'ws-work',
            scopes: ['fs.read'],
          },
        ],
      },
      streams: {},
    })
    scripted!.emit('ready')
    await flush(100)

    const fileRenderers = created.filter(
      (renderer) => renderer.mountArgs?.ctx.viewId === 'view-file',
    )
    expect(fileRenderers).toHaveLength(2)
    expect(created[0]?.unmountCalls).toBe(1)
    expect(fileRenderers[1]?.mountArgs?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-home-2',
      target: 'docs',
      workspaceId: 'ws-home',
    })
    expect(layout.getView('view-file')?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-home-2',
      target: 'docs',
      workspaceId: 'ws-home',
    })
    expect(created.filter((renderer) => renderer.mountArgs?.ctx.viewId === 'view-term')).toHaveLength(
      1,
    )
    expect(requests.map((call) => call.op)).toEqual([
      'workspaces.list',
      'instances',
      'workspaces.list',
      'instances',
    ])
  })

  it('marks a files View as missing when its workspace disappears and never auto-creates', async () => {
    const { shell, ui, scripted, created, requests } = p1Setup({
      initial: p1Layout('ws-home'),
    })
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    scripted!.enqueueOutcome(FS)
    await shell.mount(root)
    await flush()

    scripted!.emit('reconnecting')
    scripted!.enqueueOutcome(
      WORKSPACES([{ ...WS_HOME, state: 'missing' }, WS_WORK]),
    )
    scripted!.enqueueOutcome({ result: { instances: [] }, streams: {} })
    scripted!.emit('ready')
    await flush(100)

    expect(ui.viewStates.get('view-file')?.status).toBe('error')
    expect(ui.viewStates.get('view-file')?.message).toContain('缺失')
    expect(
      created.filter((renderer) => renderer.mountArgs?.ctx.viewId === 'view-file'),
    ).toHaveLength(1)
    expect(requests.some((call) => call.op === 'create')).toBe(false)
  })

  it('mounts a restored files View placeholder once its workspace becomes available on reconnect', async () => {
    const { shell, ui, scripted, created } = p1Setup({
      initial: p1Layout('ws-home'),
    })
    scripted!.enqueueOutcome(
      WORKSPACES([{ ...WS_HOME, state: 'missing' }, WS_WORK]),
    )
    scripted!.enqueueOutcome({ result: { instances: [] }, streams: {} })
    await shell.mount(root)
    expect(shell.viewState('view-file')?.status).toBe('error')
    expect(
      created.filter((renderer) => renderer.mountArgs?.ctx.viewId === 'view-file'),
    ).toHaveLength(0)

    scripted!.emit('reconnecting')
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    scripted!.enqueueOutcome(FS)
    scripted!.emit('ready')
    await flush(100)

    const fileRenderers = created.filter(
      (renderer) => renderer.mountArgs?.ctx.viewId === 'view-file',
    )
    expect(fileRenderers).toHaveLength(1)
    expect(fileRenderers[0]?.mountArgs?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-home',
      target: 'docs',
      workspaceId: 'ws-home',
    })
    expect(shell.viewState('view-file')?.status).toBe('ready')
    expect(ui.viewStates.get('view-file')?.status).toBe('ready')
  })

  it('fetches workspaces on reconnect even when no files Views are mounted', async () => {
    const { shell, ui, scripted, requests } = p1Setup()
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_WORK]))
    await shell.mount(root)
    expect(requests).toHaveLength(1)

    scripted!.emit('reconnecting')
    scripted!.enqueueOutcome(WORKSPACES([WS_HOME, WS_MISSING]))
    scripted!.emit('ready')
    await flush(100)

    expect(requests.map((call) => call.op)).toEqual(['workspaces.list', 'workspaces.list'])
    expect(requests.some((call) => call.op === 'instances')).toBe(false)
    expect(ui.workspacesState?.selectedWorkspaceId).toBe('ws-home')
  })

  it('does not treat a P1 workspace-list failure as legacy P0 mode', async () => {
    const { shell, ui, scripted, requests } = p1Setup()
    scripted!.enqueueError(new ClientError('capability.unavailable', 'workspace registry down', true))
    await shell.mount(root)
    expect(requests).toEqual([{ capability: 'platform.v1', op: 'workspaces.list' }])
    expect(ui.workspacesState?.workspaces).toEqual([])
    expect(ui.errors.some((entry) => entry?.includes('读取工作区失败'))).toBe(true)

    await shell.openTerminal()
    expect(requests).toHaveLength(1)
    expect(ui.errors.at(-1)).toContain('没有可用的工作区')
  })

  it('silently falls back to P0 single-workspace behavior when workspaces.list is unsupported', async () => {
    const { shell, ui, scripted, requests } = p1Setup()
    scripted!.enqueueError(
      new ClientError('capability.unsupported', 'workspaces.list unsupported', false),
    )
    await shell.mount(root)
    expect(requests).toEqual([{ capability: 'platform.v1', op: 'workspaces.list' }])
    expect(ui.workspacesState?.workspaces).toEqual([])
    expect(ui.errors.filter((entry) => entry !== undefined)).toEqual([])

    scripted!.enqueueOutcome({ result: { ...TERMINAL_RESULT }, streams: {} })
    await shell.openTerminal()
    expect(requests[1]).toEqual({
      capability: 'pty.v1',
      op: 'create',
      init: { params: { cols: 80, rows: 24 } },
    })
  })
})


describe('Shell P1g extensions and remote admin availability', () => {
  it('loads extensions, exposes admin availability, and opens an extension view without create', async () => {
    const { shell, ui, scripted, layout, created, requests } = setup()
    scripted!.p0ExtensionFallback = false
    scripted!.capabilities = ['platform.admin.v1']
    scripted!.enqueueOutcome({
      result: {
        extensions: [
          {
            extensionId: 'dev.example.echo',
            pluginId: 'dev.example.echo',
            name: 'Echo',
            version: '1.0.0',
            mode: 'declarative',
            entry: 'client/extension.json',
            resourceVersion: 'abc123',
            resourcePath: '/extensions/dev.example.echo/1.0.0/abc123/client/extension.json',
            clientApi: '>=1 <2',
            clientHostApi: ['clipboard.write'],
            capabilities: ['echo.v1'],
          },
        ],
      },
      streams: {},
    })
    await shell.mount(root)
    expect(requests).toEqual([{ capability: 'platform.v1', op: 'extensions.list' }])
    expect(ui.adminAvailable).toBe(true)
    expect(ui.extensionsState?.extensions.map((item) => item.name)).toEqual(['Echo'])

    ui.handlers?.openExtension?.('dev.example.echo')
    await flush()
    const view = Object.values(layout.snapshot().views).find(
      (candidate) => candidate.renderer === 'extension',
    )
    expect(view?.binding).toEqual({
      capability: 'extension.v1',
      instanceId: 'dev.example.echo',
    })
    expect(view?.title).toBe('Echo')
    expect(created).toHaveLength(1)
    expect(created[0]?.mountArgs?.binding).toEqual({
      capability: 'extension.v1',
      instanceId: 'dev.example.echo',
    })
    // Opening a View never creates a server instance and sends no capability request.
    expect(requests).toHaveLength(1)
    expect(ui.errors.filter((entry) => entry !== undefined)).toEqual([])
  })

  it('hides extensions and admin controls when the server does not advertise them', async () => {
    const { shell, ui } = setup()
    await shell.mount(root)
    expect(ui.adminAvailable).toBe(false)
    expect(ui.extensionsState?.extensions).toEqual([])
  })
})
