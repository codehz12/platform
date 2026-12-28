import { ClientError } from '../protocol/errors'
import { isWorkspaceId } from '../protocol/workspace-id'
import {
  isStorageLike,
  resolveLocalStorage,
  PERSISTENCE_ERROR_CODES,
  type StorageLike,
} from './storage'

/**
 * Schema version for locally persisted layout/View definitions. A mismatch or
 * corrupt value discards the local layout and notifies the user; it never
 * affects the server Session (design/client/shell.md).
 */
export const LAYOUT_SCHEMA_VERSION = 1 as const

/** localStorage key used by BrowserLayoutStore. */
export const LAYOUT_STORAGE_KEY = 'platform.layout'

/**
 * Rejects layout trees deeper than this. JSON.parse output is acyclic, but
 * serializeLayout accepts caller objects, so the bound also stops cyclic trees.
 */
export const MAX_LAYOUT_DEPTH = 64

/** P0 built-in renderer identifiers (kept local to avoid renderers→persistence deps). */
export type LayoutRendererId = 'terminal' | 'files' | 'extension' | 'webapp' | 'dshremote' | 'browser'

export type LayoutCapabilityId = 'pty.v1' | 'hostterm.v1' | 'fs.v1' | 'extension.v1' | 'webapp.v1' | 'dshremote.v1' | 'browser.v1'

/** Frozen by design/plan/client-implementation.md §3. */
export interface ViewBinding {
  capability: LayoutCapabilityId
  /** For extension/webapp Views this is the stable extensionId/appId (never a resource URL); browser uses `browser`. */
  instanceId: string
  target?: string
  /** P1 workspace binding (files Views); absent in P0 layouts. */
  workspaceId?: string
}

/** Frozen by design/plan/client-implementation.md §3. */
export interface ViewDefinition {
  schemaVersion: typeof LAYOUT_SCHEMA_VERSION
  viewId: string
  renderer: LayoutRendererId
  binding: ViewBinding
  title: string
}

/**
 * Geometry tree owned by the Shell. Leaves reference ViewDefinitions by
 * `viewId`; the tree never stores streamIds, cursors or terminal contents.
 */
export type LayoutNode =
  | { type: 'view'; viewId: string }
  | { type: 'split'; direction: 'row' | 'column'; children: LayoutNode[] }

export interface LayoutTab {
  tabId: string
  title: string
  root: LayoutNode
}

export interface LayoutDocument {
  schemaVersion: typeof LAYOUT_SCHEMA_VERSION
  tabs: LayoutTab[]
  activeTabId?: string
  views: Record<string, ViewDefinition>
}

export type LayoutLoadStatus = 'loaded' | 'missing' | 'invalid'

/** Rich load result used to distinguish first-run absence from corrupt data. */
export interface LayoutLoadOutcome {
  readonly status: LayoutLoadStatus
  readonly document?: LayoutDocument
}

export interface LayoutStore {
  load(): Promise<LayoutDocument | undefined>
  save(doc: LayoutDocument): Promise<void>
  clear(): Promise<void>
  /**
   * Optional richer load (additive; BrowserLayoutStore implements it).
   * `missing` means no value was ever stored; `invalid` means stored data was
   * present but corrupt, malformed or had an unknown schema version.
   */
  loadOutcome?(): Promise<LayoutLoadOutcome>
}

/**
 * Decodes/validates stored JSON; invalid data or unknown schema → undefined
 * (never throws). Only the known layout fields are returned, so stray extra
 * properties (for example business state or stream ids) are never surfaced.
 */
export function parseLayout(raw: string | null): LayoutDocument | undefined {
  if (typeof raw !== 'string' || raw.length === 0) return undefined
  let value: unknown
  try {
    value = JSON.parse(raw)
  } catch {
    return undefined
  }
  return normalizeLayoutDocument(value)
}

/**
 * Validates and serializes a layout document. Invalid documents (wrong
 * schema, bad split, dangling view reference, cyclic/deep tree, ...) throw a
 * local `client.layout_invalid` error instead of producing corrupt storage.
 */
export function serializeLayout(doc: LayoutDocument): string {
  const normalized = normalizeLayoutDocument(doc)
  if (normalized === undefined) {
    throw new ClientError(
      PERSISTENCE_ERROR_CODES.invalidLayout,
      'cannot serialize an invalid layout document',
    )
  }
  return JSON.stringify(normalized)
}

export interface BrowserLayoutStoreOptions {
  storage?: StorageLike | null
  key?: string
}

/**
 * Stores the schema-versioned layout in localStorage. Only layout/view
 * definitions are stored: never tokens, stream cursors, terminal screens,
 * file contents or other server business state.
 */
export class BrowserLayoutStore implements LayoutStore {
  private readonly storageOverride: StorageLike | null | undefined
  private readonly key: string

  constructor(options: BrowserLayoutStoreOptions | StorageLike = {}) {
    if (isStorageLike(options)) {
      this.storageOverride = options
      this.key = LAYOUT_STORAGE_KEY
      return
    }
    this.storageOverride = options.storage
    this.key = options.key ?? LAYOUT_STORAGE_KEY
  }

  async loadOutcome(): Promise<LayoutLoadOutcome> {
    const storage = resolveLocalStorage(this.storageOverride)
    let raw: string | null
    try {
      raw = storage.getItem(this.key)
    } catch (error) {
      throw localStorageError(error, 'read', this.key)
    }
    if (raw === null || raw === undefined) {
      return { status: 'missing' }
    }
    const document = parseLayout(raw)
    if (document === undefined) {
      return { status: 'invalid' }
    }
    return { status: 'loaded', document }
  }

  async load(): Promise<LayoutDocument | undefined> {
    const outcome = await this.loadOutcome()
    return outcome.status === 'loaded' ? outcome.document : undefined
  }

  async save(doc: LayoutDocument): Promise<void> {
    // Validate before touching storage so corrupt layouts are never written.
    const serialized = serializeLayout(doc)
    const storage = resolveLocalStorage(this.storageOverride)
    try {
      storage.setItem(this.key, serialized)
    } catch (error) {
      throw localStorageError(error, 'write', this.key)
    }
  }

  async clear(): Promise<void> {
    const storage = resolveLocalStorage(this.storageOverride)
    try {
      storage.removeItem(this.key)
    } catch (error) {
      throw localStorageError(error, 'remove', this.key)
    }
  }
}

function normalizeLayoutDocument(value: unknown): LayoutDocument | undefined {
  if (!isRecord(value)) return undefined
  if (value.schemaVersion !== LAYOUT_SCHEMA_VERSION) return undefined
  if (!Array.isArray(value.tabs) || !isRecord(value.views)) return undefined

  let activeTabId: string | undefined
  if (value.activeTabId !== undefined) {
    if (typeof value.activeTabId !== 'string' || value.activeTabId.length === 0) {
      return undefined
    }
    activeTabId = value.activeTabId
  }

  const viewEntries: Array<[string, ViewDefinition]> = []
  for (const [viewId, rawView] of Object.entries(value.views)) {
    if (viewId.length === 0) return undefined
    const view = normalizeViewDefinition(rawView)
    if (view === undefined) return undefined
    if (view.viewId !== viewId) return undefined
    viewEntries.push([viewId, view])
  }
  const views = Object.fromEntries(viewEntries) as Record<string, ViewDefinition>

  const tabs: LayoutTab[] = []
  const tabIds = new Set<string>()
  for (const rawTab of value.tabs) {
    const tab = normalizeTab(rawTab, views)
    if (tab === undefined) return undefined
    if (tabIds.has(tab.tabId)) return undefined
    tabIds.add(tab.tabId)
    tabs.push(tab)
  }

  if (activeTabId !== undefined && !tabIds.has(activeTabId)) return undefined

  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    tabs,
    ...(activeTabId !== undefined ? { activeTabId } : {}),
    views,
  }
}

function normalizeViewDefinition(value: unknown): ViewDefinition | undefined {
  if (!isRecord(value)) return undefined
  if (value.schemaVersion !== LAYOUT_SCHEMA_VERSION) return undefined
  if (!isNonEmptyString(value.viewId)) return undefined
  if (typeof value.title !== 'string') return undefined

  const renderer = value.renderer
  if (renderer !== 'terminal' && renderer !== 'files' && renderer !== 'extension' && renderer !== 'webapp' && renderer !== 'dshremote' && renderer !== 'browser') return undefined

  if (!isRecord(value.binding)) return undefined
  const binding = value.binding
  const capability = binding.capability
  if (capability !== 'pty.v1' && capability !== 'hostterm.v1' && capability !== 'fs.v1' && capability !== 'extension.v1' && capability !== 'webapp.v1' && capability !== 'dshremote.v1' && capability !== 'browser.v1') return undefined
  if (!isNonEmptyString(binding.instanceId)) return undefined
  const rawTarget = binding.target
  if (rawTarget !== undefined && typeof rawTarget !== 'string') return undefined
  // The browser View persists no URL/page state: any stored target is dropped
  // rather than surfaced as binding state.
  const target = renderer === 'browser' ? undefined : rawTarget
  // dshremote target is a stable server session id (or empty for no target).
  if (renderer === 'dshremote' && target !== undefined && target !== '' && !/^[A-Za-z0-9._:-]{1,200}$/.test(target)) return undefined
  const workspaceId = binding.workspaceId
  if (workspaceId !== undefined && !isWorkspaceId(workspaceId)) return undefined

  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    viewId: value.viewId,
    renderer,
    binding: {
      capability,
      instanceId: binding.instanceId,
      ...(target !== undefined ? { target } : {}),
      ...(workspaceId !== undefined ? { workspaceId } : {}),
    },
    title: value.title,
  }
}

function normalizeTab(
  value: unknown,
  views: Readonly<Record<string, ViewDefinition>>,
): LayoutTab | undefined {
  if (!isRecord(value)) return undefined
  if (!isNonEmptyString(value.tabId)) return undefined
  if (typeof value.title !== 'string') return undefined
  const root = normalizeLayoutNode(value.root, views, 0)
  if (root === undefined) return undefined
  return { tabId: value.tabId, title: value.title, root }
}

function normalizeLayoutNode(
  value: unknown,
  views: Readonly<Record<string, ViewDefinition>>,
  depth: number,
): LayoutNode | undefined {
  if (depth > MAX_LAYOUT_DEPTH) return undefined
  if (!isRecord(value)) return undefined

  if (value.type === 'view') {
    if (!isNonEmptyString(value.viewId)) return undefined
    if (!Object.prototype.hasOwnProperty.call(views, value.viewId)) return undefined
    return { type: 'view', viewId: value.viewId }
  }

  if (value.type === 'split') {
    const direction = value.direction
    if (direction !== 'row' && direction !== 'column') return undefined
    if (!Array.isArray(value.children) || value.children.length === 0) return undefined
    const children: LayoutNode[] = []
    for (const child of value.children) {
      const normalized = normalizeLayoutNode(child, views, depth + 1)
      if (normalized === undefined) return undefined
      children.push(normalized)
    }
    return { type: 'split', direction, children }
  }

  return undefined
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isNonEmptyString(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0
}

function localStorageError(error: unknown, operation: string, key: string): ClientError {
  if (error instanceof ClientError) return error
  const name = error instanceof Error && error.name.length > 0 ? ` (${error.name})` : ''
  return new ClientError(
    PERSISTENCE_ERROR_CODES.operationFailed,
    `localStorage ${operation} failed for key "${key}"${name}`,
  )
}
