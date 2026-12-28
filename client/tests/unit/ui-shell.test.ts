// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'
import {
  LAYOUT_SCHEMA_VERSION,
  type LayoutDocument,
  type ViewDefinition,
} from '../../src/persistence'
import { RendererRegistryImpl } from '../../src/renderers'
import { Shell } from '../../src/app/shell'
import { LocalLayoutStore } from '../../src/app/layout-store'
import { StatusBar } from '../../src/app/ui/status-bar'
import { ShellUi, type ShellUiHandlers } from '../../src/app/ui/shell-ui'
import { TabStrip, summarizeTabs } from '../../src/app/ui/tabs'
import { FakeConnection, RecordingRenderer, createTestHost } from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

function terminalView(viewId: string, title = '终端'): ViewDefinition {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    viewId,
    renderer: 'terminal',
    binding: { capability: 'pty.v1', instanceId: `pty-${viewId}` },
    title,
  }
}

function filesView(viewId: string, title = '文件'): ViewDefinition {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    viewId,
    renderer: 'files',
    binding: { capability: 'fs.v1', instanceId: 'fs-1' },
    title,
  }
}

function layoutWithTabs(): LayoutDocument {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    tabs: [
      { tabId: 'tab-1', title: '终端', root: { type: 'view', viewId: 'view-1' } },
      { tabId: 'tab-2', title: '文件', root: { type: 'view', viewId: 'view-2' } },
    ],
    activeTabId: 'tab-1',
    views: {
      'view-1': terminalView('view-1'),
      'view-2': filesView('view-2'),
    },
  }
}

function nestedLayout(): LayoutDocument {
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
            { type: 'view', viewId: 'view-a' },
            {
              type: 'split',
              direction: 'column',
              children: [
                { type: 'view', viewId: 'view-b' },
                { type: 'view', viewId: 'view-c' },
              ],
            },
          ],
        },
      },
      { tabId: 'tab-other', title: '其他', root: { type: 'view', viewId: 'view-d' } },
    ],
    activeTabId: 'tab-main',
    views: {
      'view-a': terminalView('view-a'),
      'view-b': filesView('view-b'),
      'view-c': terminalView('view-c'),
      'view-d': filesView('view-d'),
    },
  }
}

function createRoot(): HTMLElement {
  const root = document.createElement('div')
  document.body.append(root)
  return root
}

function click(root: ParentNode, selector: string): void {
  const element = root.querySelector<HTMLButtonElement>(selector)
  if (!element) throw new Error(`missing element: ${selector}`)
  element.click()
}

async function flush(rounds = 20): Promise<void> {
  for (let i = 0; i < rounds; i += 1) {
    await Promise.resolve()
  }
}

afterEach(() => {
  document.body.replaceChildren()
})

describe('ShellUi toolbar, tabs and status', () => {
  it('renders toolbar buttons, tab titles and status, and forwards clicks to handlers', () => {
    const connection = new FakeConnection()
    connection.status = 'ready'
    const calls: string[] = []
    const handlers: ShellUiHandlers = {
      newTerminal: () => calls.push('new-terminal'),
      openFiles: () => calls.push('open-files'),
      stopActiveTerminal: () => calls.push('stop-terminal'),
      splitActiveView: (direction) => calls.push(`split:${direction}`),
      activateTab: (tabId) => calls.push(`activate:${tabId}`),
      closeTab: (tabId) => calls.push(`close-tab:${tabId}`),
      closeView: (viewId) => calls.push(`close-view:${viewId}`),
      focusView: (viewId) => calls.push(`focus:${viewId}`),
    }
    const ui = new ShellUi(connection, handlers)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    expect(root.querySelector('[data-action="new-terminal"]')?.textContent).toBe('新建终端')
    expect(root.querySelector('[data-action="terminal-instances"]')?.textContent).toBe('已有终端')
    expect(root.querySelector('[data-action="open-files"]')?.textContent).toBe('打开文件')
    expect(root.querySelector('[data-action="stop-terminal"]')?.textContent).toBe('结束终端')
    expect(root.querySelector('[data-action="split-right"]')?.textContent).toBe('向右分屏')
    expect(root.querySelector('[data-action="split-down"]')?.textContent).toBe('向下分屏')
    expect(root.querySelector('[data-tab-id="tab-1"] .tab-select')?.textContent).toBe('终端')
    expect(root.querySelector('[data-tab-id="tab-2"] .tab-select')?.textContent).toBe('文件')
    expect(root.querySelector('.connection-status')?.textContent).toBe('已连接')
    expect(
      root.querySelector<HTMLButtonElement>('[data-action="stop-terminal"]')?.disabled,
    ).toBe(false)

    expect(
      root.querySelector<HTMLButtonElement>('[data-action="split-right"]')?.disabled,
    ).toBe(false)
    expect(
      root.querySelector<HTMLButtonElement>('[data-action="split-down"]')?.disabled,
    ).toBe(false)

    click(root, '[data-action="new-terminal"]')
    click(root, '[data-action="open-files"]')
    click(root, '[data-action="stop-terminal"]')
    click(root, '[data-action="split-right"]')
    click(root, '[data-action="split-down"]')
    click(root, '[data-tab-id="tab-2"] .tab-select')
    click(root, '[data-tab-id="tab-1"] .tab-close')
    expect(calls).toEqual([
      'new-terminal',
      'open-files',
      'stop-terminal',
      'split:row',
      'split:column',
      'activate:tab-2',
      'close-tab:tab-1',
    ])

    // Activating a files-only tab disables the stop-terminal toolbar button.
    layout.activateTab('tab-2')
    ui.update(layout)
    expect(
      root.querySelector<HTMLButtonElement>('[data-action="stop-terminal"]')?.disabled,
    ).toBe(true)
  })

  it('shows the P1 workspace selector, disables unavailable workspaces, and hides it on P0 fallback', () => {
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
      selectWorkspace: (workspaceId) => calls.push(`workspace:${workspaceId}`),
    })
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    const bar = root.querySelector<HTMLElement>('.shell-workspace-selector')!
    const select = root.querySelector<HTMLSelectElement>('[data-role="workspace-select"]')!
    expect(bar.hidden).toBe(true)

    ui.setWorkspaces({
      workspaces: [
        { workspaceId: 'ws-home', label: 'Home', state: 'available', scopes: ['fs.read'] },
        { workspaceId: 'ws-missing', label: 'Old', state: 'missing', scopes: [] },
        { workspaceId: 'ws-locked', label: 'Locked', state: 'inaccessible', scopes: [] },
        { workspaceId: 'ws-work', label: 'Work', state: 'available', scopes: ['fs.read', 'fs.write'] },
      ],
      selectedWorkspaceId: 'ws-home',
    })
    expect(bar.hidden).toBe(false)
    expect(select.hidden).toBe(false)
    expect([...select.options].map((option) => option.textContent)).toEqual([
      'Home',
      'Old（缺失）',
      'Locked（不可访问）',
      'Work',
    ])
    expect(select.value).toBe('ws-home')
    expect(select.options[1]?.disabled).toBe(true)
    expect(select.options[2]?.disabled).toBe(true)
    expect(select.options[3]?.disabled).toBe(false)

    select.value = 'ws-work'
    select.dispatchEvent(new Event('change'))
    expect(calls).toEqual(['workspace:ws-work'])

    // With no available workspace the selector still shows the list state but
    // offers no selectable workspace and never defaults to an unavailable one.
    ui.setWorkspaces({
      workspaces: [
        { workspaceId: 'ws-missing', label: 'Old', state: 'missing', scopes: [] },
      ],
    })
    expect(bar.hidden).toBe(false)
    expect(select.options[0]?.textContent).toBe('无可用工作区')
    expect(select.options[0]?.disabled).toBe(true)
    expect(select.value).toBe('')

    // P0 fallback / empty list hides the control entirely.
    ui.setWorkspaces({ workspaces: [] })
    expect(bar.hidden).toBe(true)
    expect(select.hidden).toBe(true)
  })

  it('renders the terminal instance panel and forwards open/stop/refresh actions', () => {
    const connection = new FakeConnection()
    const calls: string[] = []
    const ui = new ShellUi(connection, {
      newTerminal: () => calls.push('new-terminal'),
      openFiles: () => calls.push('open-files'),
      stopActiveTerminal: () => calls.push('stop-terminal'),
      listTerminalInstances: () => calls.push('list-instances'),
      openTerminalInstance: (instanceId) => calls.push(`open:${instanceId}`),
      stopTerminalInstance: (instanceId) => calls.push(`stop:${instanceId}`),
      activateTab: () => undefined,
      closeTab: () => undefined,
      closeView: () => undefined,
      focusView: () => undefined,
    })
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    click(root, '[data-action="terminal-instances"]')
    expect(calls).toEqual(['list-instances'])
    expect(ui.terminalInstancesOpen()).toBe(false)

    ui.showTerminalInstances({
      instances: [
        {
          instanceId: 'pty-a',
          title: '终端 · src',
          detail: '80×24 · 已打开 1 个视图',
          openViews: 1,
        },
        {
          instanceId: 'pty-b',
          title: '终端 · /',
          detail: '100×30 · 已打开 0 个视图',
          openViews: 0,
        },
      ],
    })
    expect(ui.terminalInstancesOpen()).toBe(true)
    const rows = root.querySelectorAll('.shell-terminal-instance')
    expect(rows).toHaveLength(2)
    expect(rows[0]?.querySelector('.shell-terminal-instance-title')?.textContent).toBe('终端 · src')
    expect(rows[0]?.querySelector('[data-action="open-terminal-instance"]')?.textContent).toBe(
      '再开视图',
    )
    expect(rows[1]?.querySelector('[data-action="open-terminal-instance"]')?.textContent).toBe(
      '打开视图',
    )
    expect(root.querySelector('.shell-terminal-instance img')).toBeNull()

    click(root, '[data-instance-id="pty-a"] [data-action="open-terminal-instance"]')
    click(root, '[data-instance-id="pty-b"] [data-action="stop-terminal-instance"]')
    click(root, '[data-action="refresh-terminal-instances"]')
    expect(calls).toEqual([
      'list-instances',
      'open:pty-a',
      'stop:pty-b',
      'list-instances',
    ])

    ui.showTerminalInstances({ loading: true, instances: [] })
    expect(root.querySelector('.shell-terminal-list')?.textContent).toContain('正在读取')
    ui.showTerminalInstances({ error: 'list failed', instances: [] })
    expect(root.querySelector('.shell-terminal-panel-error')?.textContent).toBe('list failed')
    expect(root.querySelector<HTMLElement>('.shell-terminal-panel-error')?.hidden).toBe(false)

    click(root, '[data-action="close-terminal-instances"]')
    expect(ui.terminalInstancesOpen()).toBe(false)
    expect(root.querySelector<HTMLElement>('.shell-terminal-panel')?.hidden).toBe(true)
    ui.unmount()
  })

  it('renders hostterm rows without a stop action and passes capability on open', () => {
    const connection = new FakeConnection()
    const calls: string[] = []
    const ui = new ShellUi(connection, {
      newTerminal: () => undefined,
      openFiles: () => undefined,
      stopActiveTerminal: () => undefined,
      openTerminalInstance: (instanceId, capability) =>
        calls.push(`open:${instanceId}:${capability ?? ''}`),
      activateTab: () => undefined,
      closeTab: () => undefined,
      closeView: () => undefined,
      focusView: () => undefined,
    })
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)
    ui.showTerminalInstances({
      instances: [
        {
          instanceId: 'ht-1',
          capability: 'hostterm.v1',
          title: '主机会话 · work',
          detail: 'tmux · 120×36',
          openViews: 0,
        },
      ],
    })
    const row = root.querySelector('.shell-terminal-instance')
    expect(row?.querySelector('.shell-terminal-instance-title')?.textContent).toBe(
      '主机会话 · work',
    )
    expect(row?.querySelector('[data-action="stop-terminal-instance"]')).toBeNull()
    row?.querySelector<HTMLButtonElement>('[data-action="open-terminal-instance"]')?.click()
    expect(calls).toEqual(['open:ht-1:hostterm.v1'])
    ui.unmount()
  })

  it('disables the split buttons when there is no active view', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({
      initial: { schemaVersion: LAYOUT_SCHEMA_VERSION, tabs: [], views: {} },
    })
    const root = createRoot()
    ui.mount(root, layout)

    expect(
      root.querySelector<HTMLButtonElement>('[data-action="split-right"]')?.disabled,
    ).toBe(true)
    expect(
      root.querySelector<HTMLButtonElement>('[data-action="split-down"]')?.disabled,
    ).toBe(true)
    expect(
      root.querySelector<HTMLButtonElement>('[data-action="stop-terminal"]')?.disabled,
    ).toBe(true)
    ui.unmount()
  })

  it('updates tab titles from layout and never renders titles as HTML', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    const title = '<img src=x onerror="boom()">'
    layout.setViewTitle('view-2', title)
    ui.update(layout)

    expect(root.querySelector('[data-tab-id="tab-2"] .tab-select')?.textContent).toBe(title)
    expect(root.querySelector('img')).toBeNull()
    ui.unmount()
  })

  it('shows notices/errors as text and hides them when cleared', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    ui.showNotice('layout reset')
    ui.showError('<script>alert(1)</script>')
    const notice = root.querySelector<HTMLElement>('.shell-notice')
    const error = root.querySelector<HTMLElement>('.shell-error')
    expect(notice?.hidden).toBe(false)
    expect(notice?.textContent).toBe('layout reset')
    expect(error?.hidden).toBe(false)
    expect(error?.textContent).toBe('<script>alert(1)</script>')
    expect(root.querySelector('script')).toBeNull()

    ui.showNotice(undefined)
    ui.showError(undefined)
    expect(notice?.hidden).toBe(true)
    expect(error?.hidden).toBe(true)
    ui.unmount()
  })

  it('subscribes and unsubscribes the StatusBar to real connection status events', () => {
    const connection = new FakeConnection()
    const container = document.createElement('div')
    const bar = new StatusBar(connection)
    bar.mount(container)

    expect(connection.listenerCount).toBe(1)
    expect(container.textContent).toBe('已断开')

    connection.emit('connecting')
    expect(container.textContent).toBe('连接中')
    connection.emit('authenticating')
    expect(container.textContent).toBe('认证中')
    connection.emit('reconnecting')
    expect(container.textContent).toBe('重连中')
    connection.emit('blocked')
    expect(container.textContent).toBe('连接被阻止')
    connection.emit('ready')
    expect(container.textContent).toBe('已连接')

    bar.unmount()
    expect(connection.listenerCount).toBe(0)
    connection.emit('reconnecting')
    expect(container.textContent).toBe('')
  })

  it('unsubscribes the status listener and clears the DOM on unmount', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)
    expect(connection.listenerCount).toBe(1)

    ui.unmount()

    expect(connection.listenerCount).toBe(0)
    expect(root.childElementCount).toBe(0)
  })
})

describe('ShellUi view containers', () => {
  it('shows only the active tab views, hides inactive ones and removes closed views', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    ui.viewContainer('view-1')
    ui.viewContainer('view-2')
    const wrapper1 = root.querySelector<HTMLElement>('[data-view-id="view-1"]')
    const wrapper2 = root.querySelector<HTMLElement>('[data-view-id="view-2"]')
    expect(wrapper1?.hidden).toBe(false)
    expect(wrapper2?.hidden).toBe(true)

    layout.activateTab('tab-2')
    ui.update(layout)
    expect(wrapper1?.hidden).toBe(true)
    expect(wrapper2?.hidden).toBe(false)

    layout.removeView('view-1')
    ui.update(layout)
    expect(root.querySelector('[data-view-id="view-1"]')).toBeNull()
    expect(root.querySelector('[data-view-id="view-2"]')).not.toBeNull()
    ui.unmount()
  })

  it('renders per-view error/ended banners and removes them with the container', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)

    ui.setViewState('view-1', 'error', '<b>boom</b>')
    ui.viewContainer('view-1')
    const banner = root.querySelector<HTMLElement>(
      '[data-view-id="view-1"] .shell-view-banner',
    )
    expect(banner?.hidden).toBe(false)
    expect(banner?.textContent).toBe('视图错误：<b>boom</b>')
    expect(root.querySelector('b')).toBeNull()

    ui.setViewState('view-1', 'ready')
    expect(banner?.hidden).toBe(true)

    ui.setViewState('view-1', 'ended')
    expect(banner?.textContent).toBe('终端已结束')

    ui.removeViewContainer('view-1')
    expect(root.querySelector('[data-view-id="view-1"]')).toBeNull()
    ui.unmount()
  })
  it('renders the active layout tree as nested row/column split containers and hides inactive tabs', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: nestedLayout() })
    const root = createRoot()
    ui.mount(root, layout)

    const mountA = ui.viewContainer('view-a')
    ui.viewContainer('view-b')
    ui.viewContainer('view-c')
    ui.viewContainer('view-d')
    const wrapperA = root.querySelector<HTMLElement>('[data-view-id="view-a"]')!
    const wrapperB = root.querySelector<HTMLElement>('[data-view-id="view-b"]')!
    const wrapperC = root.querySelector<HTMLElement>('[data-view-id="view-c"]')!
    const wrapperD = root.querySelector<HTMLElement>('[data-view-id="view-d"]')!
    const viewLayer = root.querySelector<HTMLElement>('.shell-view-layer')!
    const tree = root.querySelector<HTMLElement>('.shell-layout')!
    const wrappers = [wrapperA, wrapperB, wrapperC, wrapperD]
    for (const wrapper of wrappers) expect(wrapper.parentElement).toBe(viewLayer)

    expect(tree.getAttribute('data-tab-id')).toBe('tab-main')
    const row = tree.firstElementChild as HTMLElement
    expect(row.classList.contains('shell-split-row')).toBe(true)
    expect(row.getAttribute('data-split-direction')).toBe('row')
    const [firstChild, column] = [...row.children] as HTMLElement[]
    expect(firstChild.getAttribute('data-view-slot')).toBe('view-a')
    expect(wrapperA.contains(mountA)).toBe(true)
    expect(column.classList.contains('shell-split-column')).toBe(true)
    expect(column.getAttribute('data-split-direction')).toBe('column')
    expect([...column.children].map((el) => el.getAttribute('data-view-slot'))).toEqual([
      'view-b',
      'view-c',
    ])
    expect(wrapperA.hidden).toBe(false)
    expect(wrapperB.hidden).toBe(false)
    expect(wrapperC.hidden).toBe(false)
    expect(wrapperD.hidden).toBe(true)
    // Wrappers are overlaid in the stable layer, never reparented into slots.
    expect(tree.querySelector('[data-view-id]')).toBeNull()

    // The current active View is highlighted; ShellUi can retarget it.
    expect(wrapperA.classList.contains('view-active')).toBe(true)
    ui.setActiveView('view-b')
    expect(wrapperB.classList.contains('view-active')).toBe(true)
    expect(wrapperA.classList.contains('view-active')).toBe(false)

    // Switching tabs only toggles visibility; wrappers stay in the stable layer.
    layout.activateTab('tab-other')
    ui.update(layout)
    const otherTree = root.querySelector<HTMLElement>('.shell-layout')!
    expect(otherTree.getAttribute('data-tab-id')).toBe('tab-other')
    expect(otherTree.firstElementChild?.getAttribute('data-view-slot')).toBe('view-d')
    expect(wrapperD.hidden).toBe(false)
    expect(wrapperA.hidden).toBe(true)
    expect(wrapperB.hidden).toBe(true)
    expect(wrapperC.hidden).toBe(true)
    for (const wrapper of wrappers) expect(wrapper.parentElement).toBe(viewLayer)

    layout.activateTab('tab-main')
    ui.update(layout)
    const restoredTree = root.querySelector<HTMLElement>('.shell-layout')!
    const restoredRow = restoredTree.firstElementChild as HTMLElement
    expect(restoredRow.classList.contains('shell-split-row')).toBe(true)
    expect(root.querySelector('[data-view-id="view-a"]')).toBe(wrapperA)
    expect(root.querySelector('[data-view-id="view-b"]')).toBe(wrapperB)
    expect(root.querySelector('[data-view-id="view-c"]')).toBe(wrapperC)
    for (const wrapper of wrappers) expect(wrapper.parentElement).toBe(viewLayer)
    expect(wrapperA.hidden).toBe(false)
    expect(wrapperD.hidden).toBe(true)
    ui.unmount()
  })

  it('reflows nested splits when a view closes and keeps geometry when a container is released', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: nestedLayout() })
    const root = createRoot()
    ui.mount(root, layout)
    ui.viewContainer('view-a')
    ui.viewContainer('view-b')
    ui.viewContainer('view-c')
    ui.viewContainer('view-d')
    layout.removeView('view-b')
    ui.removeViewContainer('view-b')
    ui.update(layout)

    const row = root.querySelector<HTMLElement>('.shell-layout')!.firstElementChild as HTMLElement
    expect(row.classList.contains('shell-split-row')).toBe(true)
    expect([...row.children].map((el) => el.getAttribute('data-view-slot'))).toEqual([
      'view-a',
      'view-c',
    ])
    expect(root.querySelector('[data-view-id="view-b"]')).toBeNull()
    expect(root.querySelector('.shell-split-column')).toBeNull()

    // Releasing a container whose View is still in the layout leaves the leaf
    // slot in place so the split geometry stays stable; recreating the
    // container replaces the slot.
    ui.removeViewContainer('view-a')
    const rowAfterRelease = root
      .querySelector<HTMLElement>('.shell-layout')!
      .firstElementChild as HTMLElement
    expect(root.querySelector('[data-view-id="view-a"]')).toBeNull()
    expect(rowAfterRelease.children[0]?.classList.contains('shell-view-slot')).toBe(true)
    expect(rowAfterRelease.children[0]?.getAttribute('data-view-slot')).toBe('view-a')
    expect(rowAfterRelease.children[1]?.getAttribute('data-view-slot')).toBe('view-c')

    const remountA = ui.viewContainer('view-a')
    const wrapperA2 = root.querySelector<HTMLElement>('[data-view-id="view-a"]')!
    const rowAfterRemount = root
      .querySelector<HTMLElement>('.shell-layout')!
      .firstElementChild as HTMLElement
    expect(root.querySelector('[data-view-slot="view-a"]')).not.toBeNull()
    expect(wrapperA2.contains(remountA)).toBe(true)
    expect(wrapperA2.parentElement).toBe(root.querySelector('.shell-view-layer'))
    expect(rowAfterRemount.children[0]?.getAttribute('data-view-slot')).toBe('view-a')
    expect(rowAfterRemount.children[1]?.getAttribute('data-view-slot')).toBe('view-c')
    ui.unmount()
  })
})

describe('TabStrip', () => {
  it('renders local tabs with activate/close buttons and no server interaction', () => {
    const calls: string[] = []
    const strip = new TabStrip({
      activateTab: (tabId) => calls.push(`activate:${tabId}`),
      closeTab: (tabId) => calls.push(`close:${tabId}`),
    })
    const layout = layoutWithTabs()
    const snapshot = {
      ...layout,
      views: {
        ...layout.views,
        'view-1': { ...terminalView('view-1'), title: 'bash' },
      },
    }
    const container = document.createElement('div')
    strip.mount(container)
    strip.update(summarizeTabs(snapshot))

    const tabs = container.querySelectorAll('.tab')
    expect(tabs).toHaveLength(2)
    expect(tabs[0]?.classList.contains('tab-active')).toBe(true)
    expect(container.querySelector('.tab-select')?.textContent).toBe('bash')

    container
      .querySelector<HTMLButtonElement>('[data-tab-id="tab-2"] .tab-select')
      ?.click()
    container
      .querySelector<HTMLButtonElement>('[data-tab-id="tab-2"] .tab-close')
      ?.click()
    expect(calls).toEqual(['activate:tab-2', 'close:tab-2'])

    strip.unmount()
    expect(container.childElementCount).toBe(0)
  })
})

describe('Shell with the real ShellUi', () => {
  function setupRealUiShell() {
    const scripted = new ScriptedConnection()
    scripted.p0WorkspaceFallback = true
    scripted.p0ExtensionFallback = true
    const registry = new RendererRegistryImpl()
    registry.register({ id: 'terminal', create: () => new RecordingRenderer() })
    registry.register({ id: 'files', create: () => new RecordingRenderer() })
    let tabCounter = 0
    let viewCounter = 0
    const layout = new LocalLayoutStore({ newTabId: () => `tab-${++tabCounter}` })
    const shell = new Shell({
      connection: scripted,
      host: createTestHost(),
      renderers: registry,
      layout,
      confirm: () => true,
      newViewId: () => `view-${++viewCounter}`,
    })
    const root = createRoot()
    return { scripted, layout, shell, root }
  }

  it('creates a terminal from the toolbar, stops only after the button, and closes the tab without stop', async () => {
    const { scripted, layout, shell, root } = setupRealUiShell()
    await shell.mount(root)

    scripted.enqueueOutcome({
      result: {
        instanceId: 'pty-1',
        state: 'running',
        cwd: '',
        cols: 80,
        rows: 24,
        createdAtMs: 1,
      },
      streams: {},
    })
    click(root, '[data-action="new-terminal"]')
    await flush()
    expect(layout.tabs).toHaveLength(1)
    expect(layout.getView('view-1')?.binding.instanceId).toBe('pty-1')
    expect(root.querySelector('.tab-select')?.textContent).toBe('终端')
    expect(root.querySelector('[data-view-id="view-1"]')).not.toBeNull()

    scripted.enqueueOutcome({ result: { stopped: true }, streams: {} })
    click(root, '[data-action="stop-terminal"]')
    await flush()
    expect(scripted.calls.map((call) => call.op)).toEqual(['create', 'stop'])
    expect(shell.viewState('view-1')?.status).toBe('ended')
    expect(
      root.querySelector('[data-view-id="view-1"] .shell-view-banner')?.textContent,
    ).toBe('终端已结束')

    click(root, '.tab-close')
    await flush()
    expect(layout.tabs).toHaveLength(0)
    expect(root.querySelector('[data-view-id="view-1"]')).toBeNull()
    // Closing only unmounted; no extra stop was sent.
    expect(scripted.calls.map((call) => call.op)).toEqual(['create', 'stop'])
    expect(scripted.calls.some((call) => call.op === 'remove')).toBe(false)
  })

  it('splits from the toolbar into nested row/column layout and closes without stop', async () => {
    const { scripted, layout, shell, root } = setupRealUiShell()
    await shell.mount(root)

    scripted.enqueueOutcome({
      result: {
        instanceId: 'pty-1',
        state: 'running',
        cwd: '',
        cols: 80,
        rows: 24,
        createdAtMs: 1,
      },
      streams: {},
    })
    click(root, '[data-action="new-terminal"]')
    await flush()
    scripted.enqueueOutcome({
      result: {
        instanceId: 'pty-2',
        state: 'running',
        cwd: '',
        cols: 80,
        rows: 24,
        createdAtMs: 2,
      },
      streams: {},
    })
    click(root, '[data-action="split-right"]')
    await flush()

    expect(scripted.calls.map((call) => call.op)).toEqual(['create', 'create'])
    const firstRow = root
      .querySelector<HTMLElement>('.shell-layout')!
      .firstElementChild as HTMLElement
    expect(firstRow.classList.contains('shell-split-row')).toBe(true)
    expect([...firstRow.children].map((el) => el.getAttribute('data-view-slot'))).toEqual([
      'view-1',
      'view-2',
    ])
    expect(shell.focus.current).toBe('view-2')
    expect(
      root.querySelector('[data-view-id="view-2"]')?.classList.contains('view-active'),
    ).toBe(true)

    // Clicking a pane makes it the active View; the next split targets it.
    click(root, '[data-view-id="view-1"]')
    expect(shell.focus.current).toBe('view-1')
    expect(
      root.querySelector('[data-view-id="view-1"]')?.classList.contains('view-active'),
    ).toBe(true)
    expect(
      root.querySelector('[data-view-id="view-2"]')?.classList.contains('view-active'),
    ).toBe(false)
    click(root, '[data-view-id="view-2"]')
    expect(shell.focus.current).toBe('view-2')
    expect(
      root.querySelector('[data-view-id="view-2"]')?.classList.contains('view-active'),
    ).toBe(true)

    scripted.enqueueOutcome({
      result: {
        instanceId: 'pty-3',
        state: 'running',
        cwd: '',
        cols: 80,
        rows: 24,
        createdAtMs: 3,
      },
      streams: {},
    })
    click(root, '[data-action="split-down"]')
    await flush()

    expect(scripted.calls.map((call) => call.op)).toEqual([
      'create',
      'create',
      'create',
    ])
    const row = root
      .querySelector<HTMLElement>('.shell-layout')!
      .firstElementChild as HTMLElement
    const [left, column] = [...row.children] as HTMLElement[]
    expect(left.getAttribute('data-view-slot')).toBe('view-1')
    expect(column.classList.contains('shell-split-column')).toBe(true)
    expect(column.getAttribute('data-split-direction')).toBe('column')
    expect([...column.children].map((el) => el.getAttribute('data-view-slot'))).toEqual([
      'view-2',
      'view-3',
    ])
    expect(
      root.querySelector('[data-view-id="view-3"]')?.classList.contains('view-active'),
    ).toBe(true)
    expect(shell.focus.current).toBe('view-3')

    click(root, '.tab-close')
    await flush()
    expect(layout.tabs).toHaveLength(0)
    expect(root.querySelector('[data-view-id]')).toBeNull()
    expect(scripted.calls.map((call) => call.op)).toEqual([
      'create',
      'create',
      'create',
    ])
    expect(scripted.calls.some((call) => call.op === 'stop')).toBe(false)
  })

})

describe('ShellUi P1g extension chooser and admin button', () => {
  it('shows the admin button only when available and opens extension views from the chooser', () => {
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
      listExtensions: () => calls.push('list-extensions'),
      openExtension: (extensionId) => calls.push(`open-extension:${extensionId}`),
      openAdmin: () => calls.push('open-admin'),
    })
    const root = createRoot()
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    ui.mount(root, layout)

    const adminButton = root.querySelector<HTMLButtonElement>('[data-action="admin"]')
    const extensionButton = root.querySelector<HTMLButtonElement>('[data-action="extensions"]')
    expect(adminButton?.hidden).toBe(true)
    expect(extensionButton?.hidden).toBe(true)

    ui.setAdminAvailable(true)
    expect(adminButton?.hidden).toBe(false)
    adminButton?.click()
    expect(calls).toContain('open-admin')

    ui.setExtensions({
      extensions: [
        {
          extensionId: 'dev.example.echo',
          pluginId: 'dev.example.echo',
          name: 'Echo',
          version: '1.0.0',
          mode: 'declarative',
        },
      ],
    })
    expect(extensionButton?.hidden).toBe(false)
    extensionButton?.click()
    expect(calls).toContain('list-extensions')

    ui.showExtensions({
      extensions: [
        {
          extensionId: 'dev.example.echo',
          pluginId: 'dev.example.echo',
          name: 'Echo',
          version: '1.0.0',
          mode: 'declarative',
        },
      ],
    })
    const panel = root.querySelector<HTMLElement>('.shell-extension-panel')
    expect(panel?.hidden).toBe(false)
    expect(panel?.textContent).toContain('Echo')
    expect(panel?.textContent).toContain('dev.example.echo')
    panel?.querySelector<HTMLButtonElement>('[data-action="open-extension"]')?.click()
    expect(calls).toContain('open-extension:dev.example.echo')
    expect(panel?.hidden).toBe(true)
    ui.unmount()
  })
})

describe('ShellUi terminal discovery hint', () => {
  it('explains that host mux discovery is disabled while still listing pty instances', () => {
    const connection = new FakeConnection()
    connection.status = 'ready'
    const ui = new ShellUi(connection, {
      newTerminal: () => undefined,
      openFiles: () => undefined,
      stopActiveTerminal: () => undefined,
      activateTab: () => undefined,
      closeTab: () => undefined,
      closeView: () => undefined,
      focusView: () => undefined,
    })
    const root = createRoot()
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    ui.mount(root, layout)
    ui.showTerminalInstances({
      hosttermEnabled: false,
      instances: [
        {
          instanceId: 'pty-1',
          title: '终端 · /',
          detail: '80×24 · 已打开 0 个视图',
          openViews: 0,
          capability: 'pty.v1',
        },
      ],
    })
    const panel = root.querySelector<HTMLElement>('.shell-terminal-panel')
    expect(panel?.hidden).toBe(false)
    expect(panel?.textContent).toContain('终端 · /')
    expect(panel?.textContent).toContain('未启用主机会话发现')
    expect(panel?.textContent).toContain('tmux/screen')
    ui.unmount()
  })
})

describe('ShellUi empty-state home surface', () => {
  it('shows an inviting home without creating tabs or views and forwards quick actions', () => {
    const connection = new FakeConnection()
    connection.status = 'ready'
    const calls: string[] = []
    const ui = new ShellUi(connection, {
      newTerminal: () => calls.push('new-terminal'),
      openFiles: () => calls.push('open-files'),
      stopActiveTerminal: () => undefined,
      activateTab: () => undefined,
      closeTab: () => undefined,
      closeView: () => undefined,
      focusView: () => undefined,
      listTerminalInstances: () => calls.push('find-terminal'),
      listExtensions: () => calls.push('list-extensions'),
      openAdmin: () => calls.push('open-admin'),
    })
    const layout = new LocalLayoutStore({
      initial: { schemaVersion: LAYOUT_SCHEMA_VERSION, tabs: [], views: {} },
    })
    const root = createRoot()
    ui.mount(root, layout)

    const home = root.querySelector<HTMLElement>('[data-role="shell-home"]')
    expect(home?.hidden).toBe(false)
    expect(home?.querySelector('.shell-home-title')?.textContent).toBe('开始工作')
    expect(home?.textContent).toContain('还没有打开的视图')
    expect(home?.textContent).toContain('续接已有终端')
    expect(layout.tabs).toHaveLength(0)
    expect(Object.keys(layout.views)).toHaveLength(0)
    expect(root.querySelectorAll('.tab')).toHaveLength(0)
    expect(root.querySelector('.shell-layout')).not.toBeNull()
    expect(root.querySelector('.shell-views')?.classList.contains('shell-home-active')).toBe(true)

    const newTerminal = home?.querySelector<HTMLButtonElement>('[data-action="empty-new-terminal"]')
    const findTerminal = home?.querySelector<HTMLButtonElement>('[data-action="empty-find-terminal"]')
    const openFiles = home?.querySelector<HTMLButtonElement>('[data-action="empty-open-files"]')
    const extensions = home?.querySelector<HTMLButtonElement>('[data-action="empty-extensions"]')
    const admin = home?.querySelector<HTMLButtonElement>('[data-action="empty-admin"]')
    expect(newTerminal).not.toBeNull()
    expect(findTerminal).not.toBeNull()
    expect(openFiles).not.toBeNull()
    expect(extensions?.hidden).toBe(true)
    expect(admin?.hidden).toBe(true)
    expect(newTerminal?.getAttribute('aria-label')).toContain('新建终端')
    expect(findTerminal?.getAttribute('title')).toContain('已有终端')

    newTerminal?.click()
    findTerminal?.click()
    openFiles?.click()
    expect(calls).toEqual(['new-terminal', 'find-terminal', 'open-files'])

    ui.setExtensions({
      extensions: [
        {
          extensionId: 'dev.example.echo',
          pluginId: 'dev.example.echo',
          name: 'Echo',
          version: '1.0.0',
          mode: 'declarative',
        },
      ],
    })
    expect(extensions?.hidden).toBe(false)
    extensions?.click()
    expect(calls).toContain('list-extensions')

    ui.setAdminAvailable(true)
    expect(admin?.hidden).toBe(false)
    admin?.click()
    expect(calls).toContain('open-admin')

    ui.setExtensions({ extensions: [] })
    ui.setAdminAvailable(false)
    expect(extensions?.hidden).toBe(true)
    expect(admin?.hidden).toBe(true)
    // Quick actions never fake a tab/view; the home remains until layout changes.
    expect(layout.tabs).toHaveLength(0)
    expect(home?.hidden).toBe(false)
    ui.unmount()
  })

  it('hides the home once the layout has a tab and view, and shows it again after removal', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({
      initial: { schemaVersion: LAYOUT_SCHEMA_VERSION, tabs: [], views: {} },
    })
    const root = createRoot()
    ui.mount(root, layout)
    const home = root.querySelector<HTMLElement>('[data-role="shell-home"]')!
    const views = root.querySelector<HTMLElement>('.shell-views')!
    expect(home.hidden).toBe(false)
    expect(views.classList.contains('shell-home-active')).toBe(true)

    layout.openTab(terminalView('view-1'), { tabId: 'tab-1' })
    ui.update(layout)
    expect(layout.tabs).toHaveLength(1)
    expect(home.hidden).toBe(true)
    expect(views.classList.contains('shell-home-active')).toBe(false)
    expect(root.querySelector('.shell-layout')).not.toBeNull()

    layout.removeView('view-1')
    ui.update(layout)
    expect(layout.tabs).toHaveLength(0)
    expect(home.hidden).toBe(false)
    expect(views.classList.contains('shell-home-active')).toBe(true)
    ui.unmount()
  })

  it('shows the home when tabs exist but no views are defined', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const tabsWithoutViews = new LocalLayoutStore({
      initial: {
        schemaVersion: LAYOUT_SCHEMA_VERSION,
        tabs: [{ tabId: 'tab-empty', title: '空', root: { type: 'view', viewId: 'missing' } }],
        activeTabId: 'tab-empty',
        views: {},
      },
    })
    const root = createRoot()
    ui.mount(root, tabsWithoutViews)
    expect(root.querySelector<HTMLElement>('[data-role="shell-home"]')?.hidden).toBe(false)
    expect(root.querySelector('.shell-views')?.classList.contains('shell-home-active')).toBe(true)
    expect(root.querySelector('.shell-layout')).not.toBeNull()
    ui.unmount()
  })
})

describe('ShellUi toolbar hierarchy', () => {
  it('groups primary and secondary actions and supplies accessible labels without removing buttons', () => {
    const connection = new FakeConnection()
    const ui = new ShellUi(connection)
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    const root = createRoot()
    ui.mount(root, layout)
    const toolbar = root.querySelector<HTMLElement>('.shell-toolbar')!
    expect(toolbar.getAttribute('aria-label')).toBe('工具栏')
    expect(root.querySelector('.shell-toolbar-separator')?.getAttribute('role')).toBe('separator')

    for (const action of ['new-terminal', 'terminal-instances', 'open-files']) {
      const button = toolbar.querySelector<HTMLButtonElement>(`[data-action="${action}"]`)!
      expect(button.classList.contains('toolbar-primary-group')).toBe(true)
      expect(button.dataset.group).toBe('primary')
      expect(button.title).not.toBe('')
      expect(button.getAttribute('aria-label')).toBe(button.title)
    }
    for (const action of [
      'stop-terminal',
      'split-right',
      'split-down',
      'extensions',
      'webapps',
      'dshremote',
      'browser',
      'admin',
    ]) {
      const button = toolbar.querySelector<HTMLButtonElement>(`[data-action="${action}"]`)!
      expect(button.classList.contains('toolbar-secondary-group')).toBe(true)
      expect(button.dataset.group).toBe('secondary')
      expect(button.title).not.toBe('')
      expect(button.getAttribute('aria-label')).toBe(button.title)
    }
    const newTerminal = toolbar.querySelector<HTMLButtonElement>('[data-action="new-terminal"]')!
    expect(newTerminal.classList.contains('toolbar-primary-emphasis')).toBe(true)
    expect(toolbar.querySelector<HTMLButtonElement>('[data-action="stop-terminal"]')?.classList.contains('toolbar-secondary-start')).toBe(true)
    // All existing buttons remain in the toolbar and clickable.
    expect(toolbar.querySelectorAll('[data-action]')).toHaveLength(11)
    ui.unmount()
  })
})


describe('ShellUi single management entry', () => {
  it('shows one 管理 entry, disables it with a visible reason, and delegates clicks', () => {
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
      openAdmin: () => calls.push('open-admin'),
    })
    const root = createRoot()
    const layout = new LocalLayoutStore({ initial: layoutWithTabs() })
    ui.mount(root, layout)
    const admin = root.querySelector<HTMLButtonElement>('[data-action="admin"]')!
    const emptyAdmin = root.querySelector<HTMLButtonElement>('[data-action="empty-admin"]')!
    expect(root.querySelector('[data-action="plugins"]')).toBeNull()
    expect(root.querySelector('[data-action="empty-plugins"]')).toBeNull()
    expect(admin.textContent).toBe('管理')
    expect(admin.hidden).toBe(true)

    ui.setManagementAccess({
      visible: true,
      enabled: false,
      canMutate: false,
      canEditLocalOnly: false,
      reason: 'admin-remote-disabled',
      capability: 'platform.admin.v1',
      mode: 'managed',
    })
    expect(admin.hidden).toBe(false)
    expect(admin.disabled).toBe(true)
    expect(emptyAdmin.hidden).toBe(false)
    expect(emptyAdmin.disabled).toBe(true)
    expect(root.querySelector('[data-role="management-reason"]')?.textContent).toContain('[admin] remote=true')
    admin.click()
    expect(calls).toEqual([])

    ui.setManagementAccess({
      visible: true,
      enabled: true,
      canMutate: true,
      canEditLocalOnly: false,
      capability: 'platform.admin.v1',
      mode: 'managed',
    })
    expect(admin.disabled).toBe(false)
    admin.click()
    expect(calls).toEqual(['open-admin'])
    ui.unmount()
  })
})
