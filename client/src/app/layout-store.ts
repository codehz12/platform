import {
  LAYOUT_SCHEMA_VERSION,
  type LayoutDocument,
  type LayoutLoadStatus,
  type LayoutNode,
  type LayoutStore as LayoutPersistence,
  type LayoutTab,
  type ViewDefinition,
} from '../persistence'
import type { Unsubscribe } from '../renderers'
import { createLocalId } from './ids'
import {
  collectViewIds,
  removeLayoutView,
  splitLayoutNode,
  type SplitDirection,
} from './ui/split'

export interface LocalLayoutStoreOptions {
  /** Optional schema-versioned persistence adapter (BrowserLayoutStore later). */
  persistence?: LayoutPersistence
  initial?: LayoutDocument
  /** Test seam for deterministic tab ids. */
  newTabId?: () => string
}

export interface LayoutLoadResult {
  readonly document: LayoutDocument
  /**
   * True only when stored data existed but was corrupt, malformed or had an
   * unknown schema (and was therefore reset). First-run absence is quiet.
   */
  readonly reset: boolean
  /** Additive load status: `loaded`, quietly `missing`, or `invalid` (reset). */
  readonly status?: LayoutLoadStatus
}

export function createEmptyLayoutDocument(): LayoutDocument {
  return { schemaVersion: LAYOUT_SCHEMA_VERSION, tabs: [], views: {} }
}

export function cloneLayoutDocument(document: LayoutDocument): LayoutDocument {
  return {
    schemaVersion: document.schemaVersion,
    tabs: document.tabs.map((tab) => ({
      tabId: tab.tabId,
      title: tab.title,
      root: cloneLayoutNode(tab.root),
    })),
    ...(document.activeTabId !== undefined ? { activeTabId: document.activeTabId } : {}),
    views: Object.fromEntries(
      Object.entries(document.views).map(([viewId, view]) => [
        viewId,
        cloneViewDefinition(view),
      ]),
    ),
  }
}

function cloneLayoutNode(node: LayoutNode): LayoutNode {
  if (node.type === 'view') return { type: 'view', viewId: node.viewId }
  return {
    type: 'split',
    direction: node.direction,
    children: node.children.map(cloneLayoutNode),
  }
}

function cloneViewDefinition(view: ViewDefinition): ViewDefinition {
  return {
    schemaVersion: view.schemaVersion,
    viewId: view.viewId,
    renderer: view.renderer,
    binding: { ...view.binding },
    title: view.title,
  }
}

/**
 * Shell-owned layout state: tabs, the split tree and view definitions.
 *
 * All mutations here are local UI operations and never produce a server
 * request. Persistence is optional and only called by load()/save(); it stores
 * layout/View definitions and never stream ids, cursors or terminal contents.
 */
export class LocalLayoutStore {
  private document: LayoutDocument
  private readonly persistence?: LayoutPersistence
  private readonly newTabId: () => string
  private readonly changeListeners = new Set<() => void>()

  constructor(options: LocalLayoutStoreOptions = {}) {
    this.persistence = options.persistence
    this.document = options.initial
      ? cloneLayoutDocument(options.initial)
      : createEmptyLayoutDocument()
    this.newTabId = options.newTabId ?? (() => createLocalId('tab'))
  }

  get tabs(): readonly LayoutTab[] {
    return this.document.tabs
  }

  get views(): Readonly<Record<string, ViewDefinition>> {
    return this.document.views
  }

  get activeTabId(): string | undefined {
    return this.document.activeTabId
  }

  getView(viewId: string): ViewDefinition | undefined {
    return this.document.views[viewId]
  }

  getTab(tabId: string): LayoutTab | undefined {
    return this.document.tabs.find((tab) => tab.tabId === tabId)
  }

  snapshot(): LayoutDocument {
    return cloneLayoutDocument(this.document)
  }

  onChange(fn: () => void): Unsubscribe {
    this.changeListeners.add(fn)
    return () => {
      this.changeListeners.delete(fn)
    }
  }

  /**
   * Loads the persisted layout. First-run absence is quiet (`reset: false`);
   * stored data that is corrupt/malformed or has an unknown schema resets to
   * an empty layout with `reset: true`. Legacy stores without `loadOutcome`
   * treat `load() === undefined` as absence and validate any returned document.
   */
  async load(): Promise<LayoutLoadResult> {
    if (!this.persistence) {
      return { document: this.snapshot(), reset: false, status: 'loaded' }
    }

    let status: LayoutLoadStatus
    let persisted: LayoutDocument | undefined
    if (typeof this.persistence.loadOutcome === 'function') {
      const outcome = await this.persistence.loadOutcome()
      status = outcome.status
      persisted = outcome.status === 'loaded' ? outcome.document : undefined
    } else {
      persisted = await this.persistence.load()
      status = persisted === undefined ? 'missing' : 'loaded'
    }

    if (status === 'missing') {
      // First run (or explicitly cleared storage): start empty without any
      // reset notice. The document only changes if something was in memory.
      this.document = createEmptyLayoutDocument()
      this.notify()
      return { document: this.snapshot(), reset: false, status: 'missing' }
    }

    if (
      status !== 'loaded' ||
      persisted === undefined ||
      (persisted as { schemaVersion?: unknown }).schemaVersion !== LAYOUT_SCHEMA_VERSION
    ) {
      this.document = createEmptyLayoutDocument()
      this.notify()
      return { document: this.snapshot(), reset: true, status: 'invalid' }
    }

    const document = cloneLayoutDocument(persisted)
    const activeTabId = document.activeTabId
    if (
      activeTabId !== undefined &&
      !document.tabs.some((tab) => tab.tabId === activeTabId)
    ) {
      document.activeTabId = undefined
    }
    this.document = document
    this.notify()
    return { document: this.snapshot(), reset: false, status: 'loaded' }
  }

  async save(): Promise<void> {
    if (!this.persistence) return
    await this.persistence.save(this.snapshot())
  }

  /** Creates a tab containing `view` and activates it. */
  openTab(
    view: ViewDefinition,
    options: { tabId?: string; title?: string } = {},
  ): LayoutTab {
    this.assertNewView(view)
    const tabId = options.tabId ?? this.newTabId()
    if (this.document.tabs.some((tab) => tab.tabId === tabId)) {
      throw new Error(`layout tab already exists: ${tabId}`)
    }
    const tab: LayoutTab = {
      tabId,
      title: options.title ?? view.title,
      root: { type: 'view', viewId: view.viewId },
    }
    this.document.views[view.viewId] = cloneViewDefinition(view)
    this.document.tabs.push(tab)
    this.document.activeTabId = tabId
    this.notify()
    return tab
  }

  /** Adds `view` by splitting the leaf of `targetViewId` in its current tab. */
  splitView(
    targetViewId: string,
    direction: SplitDirection,
    view: ViewDefinition,
  ): LayoutTab {
    this.assertNewView(view)
    const target = this.findTabContainingView(targetViewId)
    if (!target) {
      throw new Error(`layout view not found: ${targetViewId}`)
    }
    const result = splitLayoutNode(target.root, targetViewId, direction, view.viewId)
    if (!result.changed) {
      throw new Error(`layout view not found: ${targetViewId}`)
    }
    target.root = result.node
    this.document.views[view.viewId] = cloneViewDefinition(view)
    this.document.activeTabId = target.tabId
    this.notify()
    return target
  }

  /** Removes a view, collapsing single-child splits and empty tabs. */
  removeView(viewId: string): boolean {
    if (!this.document.views[viewId]) return false

    const tabs: LayoutTab[] = []
    for (const tab of this.document.tabs) {
      const result = removeLayoutView(tab.root, viewId)
      if (!result.removed) {
        tabs.push(tab)
        continue
      }
      if (result.node) {
        tabs.push({ ...tab, root: result.node })
      }
    }

    delete this.document.views[viewId]
    this.document.tabs = tabs
    if (
      this.document.activeTabId !== undefined &&
      !tabs.some((tab) => tab.tabId === this.document.activeTabId)
    ) {
      this.document.activeTabId = tabs[tabs.length - 1]?.tabId
    }
    this.notify()
    return true
  }

  setViewTitle(viewId: string, title: string): boolean {
    const view = this.document.views[viewId]
    if (!view) return false
    if (view.title === title) return true
    this.document.views[viewId] = { ...view, title }
    this.notify()
    return true
  }

  /** Updates the saved binding's instanceId (page reload re-resolves fs views). */
  setViewInstanceId(viewId: string, instanceId: string): boolean {
    const view = this.document.views[viewId]
    if (!view) return false
    if (view.binding.instanceId === instanceId) return true
    this.document.views[viewId] = {
      ...view,
      binding: { ...view.binding, instanceId },
    }
    this.notify()
    return true
  }

  /** Updates the saved binding's workspaceId (P1 files View re-resolution). */
  setViewWorkspaceId(viewId: string, workspaceId: string): boolean {
    const view = this.document.views[viewId]
    if (!view) return false
    if (view.binding.workspaceId === workspaceId) return true
    this.document.views[viewId] = {
      ...view,
      binding: { ...view.binding, workspaceId },
    }
    this.notify()
    return true
  }

  /**
   * Updates the saved binding's target (the files Renderer's current path).
   * The root path is stored as the empty string so reload restores it exactly.
   */
  setViewTarget(viewId: string, target: string): boolean {
    const view = this.document.views[viewId]
    if (!view) return false
    if (view.binding.target === target) return true
    this.document.views[viewId] = {
      ...view,
      binding: { ...view.binding, target },
    }
    this.notify()
    return true
  }

  activateTab(tabId: string): boolean {
    if (!this.document.tabs.some((tab) => tab.tabId === tabId)) return false
    if (this.document.activeTabId === tabId) return true
    this.document.activeTabId = tabId
    this.notify()
    return true
  }

  private notify(): void {
    for (const fn of [...this.changeListeners]) {
      fn()
    }
  }

  private findTabContainingView(viewId: string): LayoutTab | undefined {
    return this.document.tabs.find((tab) => collectViewIds(tab.root).includes(viewId))
  }

  private assertNewView(view: ViewDefinition): void {
    if (this.document.views[view.viewId]) {
      throw new Error(`layout view already exists: ${view.viewId}`)
    }
  }
}
