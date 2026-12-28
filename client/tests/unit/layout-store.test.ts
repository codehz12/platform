import { describe, expect, it } from 'vitest'
import {
  LAYOUT_SCHEMA_VERSION,
  type LayoutDocument,
  type LayoutStore as LayoutPersistence,
  type ViewDefinition,
} from '../../src/persistence'
import {
  LocalLayoutStore,
  createEmptyLayoutDocument,
} from '../../src/app/layout-store'

function view(viewId: string): ViewDefinition {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    viewId,
    renderer: 'terminal',
    binding: { capability: 'pty.v1', instanceId: `pty-${viewId}` },
    title: '终端',
  }
}

describe('LocalLayoutStore', () => {
  it('opens tabs, splits and collapses without any server request', () => {
    let counter = 0
    const store = new LocalLayoutStore({ newTabId: () => `tab-${++counter}` })

    const first = store.openTab(view('v1'))
    expect(first).toMatchObject({ tabId: 'tab-1', title: '终端' })
    expect(store.activeTabId).toBe('tab-1')
    expect(store.getView('v1')?.binding.instanceId).toBe('pty-v1')

    const splitTab = store.splitView('v1', 'row', view('v2'))
    expect(splitTab.root).toEqual({
      type: 'split',
      direction: 'row',
      children: [
        { type: 'view', viewId: 'v1' },
        { type: 'view', viewId: 'v2' },
      ],
    })
    expect(store.getView('v2')).toBeDefined()

    const changes: number[] = []
    store.onChange(() => changes.push(1))
    expect(store.setViewTitle('v2', '文件')).toBe(true)
    expect(store.getView('v2')?.title).toBe('文件')
    expect(changes).toHaveLength(1)

    expect(store.removeView('v1')).toBe(true)
    expect(store.getTab('tab-1')?.root).toEqual({ type: 'view', viewId: 'v2' })
    expect(store.removeView('v2')).toBe(true)
    expect(store.tabs).toHaveLength(0)
    expect(store.activeTabId).toBeUndefined()
  })

  it('tracks the active tab locally', () => {
    let counter = 0
    const store = new LocalLayoutStore({ newTabId: () => `tab-${++counter}` })
    store.openTab(view('v1'))
    store.openTab(view('v2'))
    expect(store.activeTabId).toBe('tab-2')
    expect(store.activateTab('tab-1')).toBe(true)
    expect(store.activeTabId).toBe('tab-1')
    expect(store.activateTab('missing')).toBe(false)
  })

  it('rejects duplicate views and missing split targets', () => {
    const store = new LocalLayoutStore({ newTabId: () => 'tab-1' })
    store.openTab(view('v1'))
    expect(() => store.openTab(view('v1'))).toThrow('layout view already exists: v1')
    expect(() => store.splitView('missing', 'column', view('v2'))).toThrow(
      'layout view not found: missing',
    )
    expect(() => store.splitView('v1', 'column', view('v1'))).toThrow(
      'layout view already exists: v1',
    )
  })

  it('loads and saves through the persistence adapter', async () => {
    const persisted: LayoutDocument = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-a', title: '终端', root: { type: 'view', viewId: 'v1' } }],
      activeTabId: 'tab-a',
      views: { v1: view('v1') },
    }
    let saved: LayoutDocument | undefined
    const persistence: LayoutPersistence = {
      async load() {
        return persisted
      },
      async save(document) {
        saved = document
      },
      async clear() {},
    }

    const store = new LocalLayoutStore({ persistence })
    const loaded = await store.load()
    expect(loaded.reset).toBe(false)
    expect(store.tabs).toHaveLength(1)
    expect(store.getView('v1')).toBeDefined()

    store.setViewTitle('v1', '新标题')
    await store.save()
    expect(saved?.views.v1?.title).toBe('新标题')
    expect(saved?.views.v1).not.toBe(store.getView('v1'))
  })

  it('keeps first-run missing storage quiet and reports only invalid data as reset', async () => {
    const missing: LayoutPersistence = {
      async load() {
        return undefined
      },
      async loadOutcome() {
        return { status: 'missing' }
      },
      async save() {},
      async clear() {},
    }
    const missingStore = new LocalLayoutStore({ persistence: missing })
    const first = await missingStore.load()
    expect(first.reset).toBe(false)
    expect(first.status).toBe('missing')
    expect(first.document.tabs).toEqual([])
    expect(first.document.views).toEqual({})

    const invalid: LayoutPersistence = {
      async load() {
        return undefined
      },
      async loadOutcome() {
        return { status: 'invalid' }
      },
      async save() {},
      async clear() {},
    }
    const invalidStore = new LocalLayoutStore({ persistence: invalid })
    const bad = await invalidStore.load()
    expect(bad.reset).toBe(true)
    expect(bad.status).toBe('invalid')
    expect(bad.document.tabs).toEqual([])
    expect(bad.document.views).toEqual({})

    // Legacy adapters without loadOutcome treat undefined as quiet absence.
    const legacy: LayoutPersistence = {
      async load() {
        return undefined
      },
      async save() {},
      async clear() {},
    }
    const legacyLoaded = await new LocalLayoutStore({ persistence: legacy }).load()
    expect(legacyLoaded.reset).toBe(false)
    expect(legacyLoaded.status).toBe('missing')
  })

  it('drops unknown-schema persisted layouts and reports a reset', async () => {
    const persistence: LayoutPersistence = {
      async load() {
        return {
          ...createEmptyLayoutDocument(),
          schemaVersion: LAYOUT_SCHEMA_VERSION + 1,
        } as unknown as LayoutDocument
      },
      async save() {},
      async clear() {},
    }
    const store = new LocalLayoutStore({ persistence })
    const loaded = await store.load()
    expect(loaded.reset).toBe(true)
    expect(loaded.status).toBe('invalid')
    expect(store.tabs).toHaveLength(0)
    expect(store.views).toEqual({})
  })
})


describe('LocalLayoutStore binding updates', () => {
  it('updates view target/instanceId, notifies once and ignores missing views', () => {
    let counter = 0
    const store = new LocalLayoutStore({ newTabId: () => `tab-${++counter}` })
    store.openTab(view('v1'))
    const changes: number[] = []
    store.onChange(() => changes.push(1))

    expect(store.setViewTarget('v1', 'src/lib')).toBe(true)
    expect(store.getView('v1')?.binding).toEqual({
      capability: 'pty.v1',
      instanceId: 'pty-v1',
      target: 'src/lib',
    })
    expect(changes).toHaveLength(1)

    // Same value: still success, but no redundant change notification.
    expect(store.setViewTarget('v1', 'src/lib')).toBe(true)
    expect(changes).toHaveLength(1)

    expect(store.setViewTarget('v1', '')).toBe(true)
    expect(store.getView('v1')?.binding.target).toBe('')
    expect(changes).toHaveLength(2)

    expect(store.setViewInstanceId('v1', 'pty-new')).toBe(true)
    expect(store.getView('v1')?.binding.instanceId).toBe('pty-new')
    expect(store.setViewInstanceId('v1', 'pty-new')).toBe(true)
    expect(changes).toHaveLength(3)

    expect(store.setViewTarget('missing', 'x')).toBe(false)
    expect(store.setViewInstanceId('missing', 'x')).toBe(false)
    expect(changes).toHaveLength(3)
  })
})
