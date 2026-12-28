import { afterEach, describe, expect, it, vi } from 'vitest'
import { IDBFactory } from 'fake-indexeddb'
import { ClientError } from '../../src/protocol/errors'
import {
  BrowserIndexedDb,
  BrowserLayoutStore,
  BrowserPreferences,
  LAYOUT_SCHEMA_VERSION,
  LAYOUT_STORAGE_KEY,
  MAX_LAYOUT_DEPTH,
  PERSISTENCE_ERROR_CODES,
  parseLayout,
  serializeLayout,
  type LayoutDocument,
  type LayoutNode,
  type StorageLike,
  type ViewDefinition,
} from '../../src/persistence'

function namedError(message: string, name: string): Error {
  const error = new Error(message)
  error.name = name
  return error
}

class MemoryStorage implements StorageLike {
  readonly entries = new Map<string, string>()
  failGet = false
  failSet = false
  failRemove = false

  getItem(key: string): string | null {
    if (this.failGet) throw namedError('get blocked', 'SecurityError')
    return this.entries.get(key) ?? null
  }

  setItem(key: string, value: string): void {
    if (this.failSet) throw namedError('quota exceeded', 'QuotaExceededError')
    this.entries.set(key, value)
  }

  removeItem(key: string): void {
    if (this.failRemove) throw namedError('remove blocked', 'SecurityError')
    this.entries.delete(key)
  }
}

async function rejection(operation: () => Promise<unknown>): Promise<unknown> {
  try {
    await operation()
  } catch (error) {
    return error
  }
  throw new Error('expected operation to reject')
}

function captureThrow(operation: () => unknown): unknown {
  try {
    operation()
  } catch (error) {
    return error
  }
  throw new Error('expected operation to throw')
}

function view(viewId: string, patch: Partial<ViewDefinition> = {}): ViewDefinition {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    viewId,
    renderer: 'terminal',
    binding: { capability: 'pty.v1', instanceId: `pty-${viewId}` },
    title: '终端',
    ...patch,
  }
}

function validLayout(): LayoutDocument {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    tabs: [
      {
        tabId: 'tab-1',
        title: '主',
        root: {
          type: 'split',
          direction: 'row',
          children: [
            { type: 'view', viewId: 'v1' },
            { type: 'view', viewId: 'v2' },
          ],
        },
      },
      {
        tabId: 'tab-2',
        title: '次',
        root: { type: 'view', viewId: 'v2' },
      },
    ],
    activeTabId: 'tab-1',
    views: {
      v1: view('v1'),
      v2: view('v2', {
        renderer: 'files',
        binding: { capability: 'fs.v1', instanceId: 'fs-1', target: 'src' },
        title: '文件',
      }),
    },
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('BrowserIndexedDb', () => {
  it('lazily creates configured stores and round-trips values', async () => {
    const factory = new IDBFactory()
    const db = new BrowserIndexedDb({
      name: 'platform-test-db',
      version: 1,
      stores: ['one', 'two'],
      factory,
    })

    // First operation lazily opens; concurrent opens share one request.
    await Promise.all([db.open(), db.open()])
    await db.open()

    await db.set('one', 'key', { a: 1 })
    await db.set('two', 'list', [1, 2, 3])
    expect(await db.get('one', 'key')).toEqual({ a: 1 })
    expect(await db.get('two', 'list')).toEqual([1, 2, 3])
    expect(await db.get('one', 'missing')).toBeUndefined()

    await db.set('one', 'key', { a: 2 })
    expect(await db.get('one', 'key')).toEqual({ a: 2 })

    await db.delete('one', 'key')
    expect(await db.get('one', 'key')).toBeUndefined()
    await db.delete('one', 'never-existed')

    db.close()
    db.close()
    await db.open()
    expect(await db.get('two', 'list')).toEqual([1, 2, 3])
    db.close()
  })

  it('keeps data across handles on the same factory', async () => {
    const factory = new IDBFactory()
    const first = new BrowserIndexedDb({ name: 'persist-db', stores: ['s'], factory })
    await first.set('s', 'k', { nested: { ok: true } })
    first.close()

    const second = new BrowserIndexedDb({ name: 'persist-db', stores: ['s'], factory })
    expect(await second.get('s', 'k')).toEqual({ nested: { ok: true } })
    second.close()
  })

  it('reports a missing object store explicitly', async () => {
    const db = new BrowserIndexedDb({
      name: 'missing-store-db',
      stores: ['present'],
      factory: new IDBFactory(),
    })
    await db.set('present', 'k', 'v')
    await expect(db.get('absent', 'k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.missingStore,
    })
    await expect(db.set('absent', 'k', 'v')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.missingStore,
    })
    await expect(db.delete('absent', 'k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.missingStore,
    })
    db.close()
  })

  it('refuses an existing database that lacks a configured store', async () => {
    const factory = new IDBFactory()
    const creator = new BrowserIndexedDb({
      name: 'schema-mismatch-db',
      stores: ['present'],
      factory,
    })
    await creator.open()
    creator.close()

    const mismatch = new BrowserIndexedDb({
      name: 'schema-mismatch-db',
      version: 1,
      stores: ['present', 'extra'],
      factory,
    })
    await expect(mismatch.open()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.schemaMismatch,
    })
  })

  it('reports unavailable IndexedDB explicitly', async () => {
    vi.stubGlobal('indexedDB', undefined)
    const db = new BrowserIndexedDb({ name: 'no-indexeddb', stores: ['s'] })
    await expect(db.open()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
    await expect(db.get('s', 'k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
  })

  it('rejects failed transactions with a storage error and remains usable', async () => {
    const db = new BrowserIndexedDb({
      name: 'transaction-error-db',
      stores: ['s'],
      factory: new IDBFactory(),
    })
    const error = await rejection(() => db.set('s', 'bad', () => undefined))
    expect(error).toBeInstanceOf(ClientError)
    expect(error).toMatchObject({ code: PERSISTENCE_ERROR_CODES.operationFailed })

    await db.set('s', 'good', 'value')
    expect(await db.get('s', 'good')).toBe('value')
    db.close()
  })
})

describe('layout schema', () => {
  it('round-trips a valid layout document', () => {
    const doc = validLayout()
    const raw = serializeLayout(doc)
    expect(parseLayout(raw)).toEqual(doc)
  })

  it('returns undefined for absent, corrupt and unknown-schema JSON', () => {
    expect(parseLayout(null)).toBeUndefined()
    expect(parseLayout('')).toBeUndefined()
    expect(parseLayout('{')).toBeUndefined()
    expect(parseLayout('null')).toBeUndefined()
    expect(parseLayout('[]')).toBeUndefined()
    expect(parseLayout('"text"')).toBeUndefined()
    expect(parseLayout('{"schemaVersion":1}')).toBeUndefined()
    expect(parseLayout('{"schemaVersion":2,"tabs":[],"views":{}}')).toBeUndefined()
  })

  it('preserves optional workspaceId on bindings and still parses old layouts without it', () => {
    const oldDoc = validLayout()
    const parsedOld = parseLayout(JSON.stringify(oldDoc))
    expect(parsedOld?.views.v2?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-1',
      target: 'src',
    })

    const scoped = validLayout()
    scoped.views.v2!.binding = {
      capability: 'fs.v1',
      instanceId: 'fs-1',
      target: 'src',
      workspaceId: 'ws-home',
    }
    const parsed = parseLayout(JSON.stringify(scoped))
    expect(parsed?.views.v2?.binding).toEqual({
      capability: 'fs.v1',
      instanceId: 'fs-1',
      target: 'src',
      workspaceId: 'ws-home',
    })
    expect(parseLayout(serializeLayout(parsed!))?.views.v2?.binding.workspaceId).toBe(
      'ws-home',
    )
  })

  it('rejects structurally invalid documents', () => {
    const invalidCases: Array<[string, string]> = [
      ['schema version string', docsWith((doc) => { doc.schemaVersion = '1' })],
      ['tabs missing', docsWith((doc) => { delete doc.tabs })],
      ['tabs not array', docsWith((doc) => { doc.tabs = {} })],
      ['views missing', docsWith((doc) => { delete doc.views })],
      ['views is array', docsWith((doc) => { doc.views = [] })],
      ['activeTabId dangling', docsWith((doc) => { doc.activeTabId = 'missing' })],
      ['activeTabId null', docsWith((doc) => { doc.activeTabId = null })],
      ['duplicate tabId', docsWith((doc) => { doc.tabs[1].tabId = 'tab-1' })],
      ['empty tabId', docsWith((doc) => { doc.tabs[0].tabId = '' })],
      ['non-string tab title', docsWith((doc) => { doc.tabs[0].title = 5 })],
      ['missing root', docsWith((doc) => { delete doc.tabs[0].root })],
      ['unknown node type', docsWith((doc) => { doc.tabs[0].root = { type: 'grid' } })],
      ['invalid split direction', docsWith((doc) => { doc.tabs[0].root.direction = 'grid' })],
      ['empty split children', docsWith((doc) => { doc.tabs[0].root.children = [] })],
      ['children not array', docsWith((doc) => { doc.tabs[0].root.children = {} })],
      ['view node references missing view', docsWith((doc) => { doc.tabs[0].root.children[0].viewId = 'missing' })],
      ['view node viewId not a string', docsWith((doc) => { doc.tabs[0].root.children[0].viewId = 1 })],
      ['unknown renderer', docsWith((doc) => { doc.views.v1.renderer = 'bogus' })],
      ['view schema version', docsWith((doc) => { doc.views.v1.schemaVersion = 2 })],
      ['missing binding', docsWith((doc) => { delete doc.views.v1.binding })],
      ['invalid capability', docsWith((doc) => { doc.views.v1.binding.capability = 'shell.v1' })],
      [
        'invalid workspaceId',
        docsWith((doc) => {
          doc.views.v2.binding.workspaceId = 'Home'
        }),
      ],
      ['empty instanceId', docsWith((doc) => { doc.views.v1.binding.instanceId = '' })],
      ['non-string target', docsWith((doc) => { doc.views.v2.binding.target = 1 })],
      ['non-string view title', docsWith((doc) => { doc.views.v1.title = null })],
      ['view key mismatch', docsWith((doc) => { doc.views.v1.viewId = 'other' })],
      ['empty view id', docsWith((doc) => { doc.views.v1.viewId = '' })],
    ]
    for (const [name, raw] of invalidCases) {
      expect(parseLayout(raw), name).toBeUndefined()
    }
  })

  it('rejects excessively deep (and therefore cyclic) trees on parse', () => {
    let root: LayoutNode = { type: 'view', viewId: 'v1' }
    for (let depth = 0; depth < MAX_LAYOUT_DEPTH + 5; depth += 1) {
      root = { type: 'split', direction: 'row', children: [root] }
    }
    const doc = validLayout()
    doc.tabs = [{ tabId: 'deep', title: 'deep', root }]
    expect(parseLayout(JSON.stringify(doc))).toBeUndefined()
  })

  it('strips unknown properties so layout storage only holds layout data', () => {
    const doc = validLayout() as LayoutDocument & { token?: string }
    doc.token = 'secret-token'
    ;(doc.views.v1 as ViewDefinition & { streamId?: string }).streamId = 'stream-1'
    const raw = serializeLayout(doc)
    expect(raw).not.toContain('secret-token')
    expect(raw).not.toContain('stream-1')
    const roundTripped = parseLayout(raw)
    expect(roundTripped).toEqual(validLayout())
    expect(roundTripped).not.toHaveProperty('token')
    expect(roundTripped?.views.v1).not.toHaveProperty('streamId')
  })

  it('throws client.layout_invalid when serializing invalid or cyclic documents', () => {
    const invalid = {
      ...validLayout(),
      tabs: [
        {
          tabId: 'tab-1',
          title: 'bad',
          root: { type: 'split', direction: 'grid', children: [] },
        },
      ],
    } as unknown as LayoutDocument
    expect(captureThrow(() => serializeLayout(invalid))).toMatchObject({
      code: PERSISTENCE_ERROR_CODES.invalidLayout,
    })

    const cyclicRoot = { type: 'split', direction: 'row', children: [] } as unknown as {
      type: 'split'
      direction: 'row'
      children: unknown[]
    }
    cyclicRoot.children.push(cyclicRoot)
    const cyclic = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-1', title: 'cycle', root: cyclicRoot }],
      views: { v1: view('v1') },
    } as unknown as LayoutDocument
    const error = captureThrow(() => serializeLayout(cyclic))
    expect(error).toBeInstanceOf(ClientError)
    expect(error).toMatchObject({ code: PERSISTENCE_ERROR_CODES.invalidLayout })
  })
})

function docsWith(mutator: (doc: Record<string, any>) => void): string {
  const doc = validLayout() as unknown as Record<string, any>
  mutator(doc)
  return JSON.stringify(doc)
}

describe('BrowserLayoutStore', () => {
  it('saves, loads and clears through localStorage', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLayoutStore({ storage, key: 'custom.layout' })
    const doc = validLayout()

    expect(await store.load()).toBeUndefined()
    await store.save(doc)
    expect(storage.entries.get('custom.layout')).toBe(serializeLayout(doc))
    expect(await store.load()).toEqual(doc)
    await store.clear()
    expect(storage.entries.has('custom.layout')).toBe(false)
    expect(await store.load()).toBeUndefined()
  })

  it('uses platform.layout by default and can resolve global localStorage lazily', async () => {
    const storage = new MemoryStorage()
    // Constructed before localStorage exists; resolution happens per call.
    const store = new BrowserLayoutStore()
    vi.stubGlobal('localStorage', storage)
    await store.save(validLayout())
    expect(storage.entries.has(LAYOUT_STORAGE_KEY)).toBe(true)
    expect(await store.load()).toEqual(validLayout())

    const direct = new BrowserLayoutStore(storage)
    await direct.save(validLayout())
    expect(storage.entries.has(LAYOUT_STORAGE_KEY)).toBe(true)
  })

  it('treats corrupt stored JSON or unknown schema as absent', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLayoutStore({ storage })
    storage.entries.set(LAYOUT_STORAGE_KEY, '{not json')
    expect(await store.load()).toBeUndefined()
    storage.entries.set(LAYOUT_STORAGE_KEY, JSON.stringify({ schemaVersion: 2 }))
    expect(await store.load()).toBeUndefined()
    storage.entries.set(LAYOUT_STORAGE_KEY, JSON.stringify(validLayout()))
    expect(await store.load()).toEqual(validLayout())
  })

  it('distinguishes first-run absence from corrupt stored data via loadOutcome', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLayoutStore({ storage })

    expect(await store.loadOutcome()).toEqual({ status: 'missing' })
    expect(await store.load()).toBeUndefined()

    storage.entries.set(LAYOUT_STORAGE_KEY, '{not json')
    expect(await store.loadOutcome()).toEqual({ status: 'invalid' })
    storage.entries.set(LAYOUT_STORAGE_KEY, '')
    expect(await store.loadOutcome()).toEqual({ status: 'invalid' })
    storage.entries.set(
      LAYOUT_STORAGE_KEY,
      JSON.stringify({ schemaVersion: LAYOUT_SCHEMA_VERSION + 1 }),
    )
    expect(await store.loadOutcome()).toEqual({ status: 'invalid' })

    storage.entries.set(LAYOUT_STORAGE_KEY, JSON.stringify(validLayout()))
    expect(await store.loadOutcome()).toEqual({
      status: 'loaded',
      document: validLayout(),
    })

    await store.clear()
    expect(await store.loadOutcome()).toEqual({ status: 'missing' })
  })

  it('never writes an invalid layout to storage', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLayoutStore({ storage })
    const invalid = {
      ...validLayout(),
      schemaVersion: LAYOUT_SCHEMA_VERSION + 1,
    } as unknown as LayoutDocument
    await expect(store.save(invalid)).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.invalidLayout,
    })
    expect(storage.entries.size).toBe(0)
  })

  it('reports unavailable localStorage and storage exceptions', async () => {
    vi.stubGlobal('localStorage', undefined)
    const unavailable = new BrowserLayoutStore()
    await expect(unavailable.load()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
    await expect(unavailable.loadOutcome()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
    await expect(unavailable.save(validLayout())).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
    await expect(unavailable.clear()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })

    vi.stubGlobal('localStorage', new MemoryStorage())
    const explicitUnavailable = new BrowserLayoutStore({ storage: null })
    await expect(explicitUnavailable.load()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })

    const storage = new MemoryStorage()
    const store = new BrowserLayoutStore({ storage })
    storage.failGet = true
    await expect(store.load()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
    await expect(store.loadOutcome()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
    storage.failGet = false
    storage.failSet = true
    await expect(store.save(validLayout())).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
    storage.failSet = false
    storage.failRemove = true
    await expect(store.clear()).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
  })
})

describe('BrowserPreferences', () => {
  it('stores namespaced JSON values and removes them', async () => {
    const storage = new MemoryStorage()
    const prefs = new BrowserPreferences('view:1', storage)

    expect(await prefs.get('sort')).toBeUndefined()
    await prefs.set('sort', 'name')
    expect(storage.entries.get('view:1:sort')).toBe('"name"')
    expect(await prefs.get('sort')).toBe('name')

    const settings = { nested: [true, 1], mode: 'dark' }
    await prefs.set('settings', settings)
    expect(await prefs.get('settings')).toEqual(settings)

    await prefs.set('sort', 'size')
    expect(await prefs.get('sort')).toBe('size')
    await prefs.remove('sort')
    expect(await prefs.get('sort')).toBeUndefined()
    expect(storage.entries.has('view:1:sort')).toBe(false)
    await prefs.remove('sort')
  })

  it('uses the preferences namespace by default and resolves global localStorage lazily', async () => {
    const storage = new MemoryStorage()
    const prefs = new BrowserPreferences()
    vi.stubGlobal('localStorage', storage)
    await prefs.set('k', 1)
    expect(storage.entries.get('preferences:k')).toBe('1')
    expect(await prefs.get('k')).toBe(1)

    const custom = new BrowserPreferences('custom')
    await custom.set('k', { on: true })
    expect(storage.entries.get('custom:k')).toBe('{"on":true}')
  })

  it('returns undefined for corrupt JSON', async () => {
    const storage = new MemoryStorage()
    const prefs = new BrowserPreferences('ns', storage)
    storage.entries.set('ns:bad', '{')
    expect(await prefs.get('bad')).toBeUndefined()
    storage.entries.set('ns:empty', '')
    expect(await prefs.get('empty')).toBeUndefined()
  })

  it('rejects values that JSON cannot represent', async () => {
    const storage = new MemoryStorage()
    const prefs = new BrowserPreferences('ns', storage)
    const circular: Record<string, unknown> = {}
    circular.self = circular
    const cases: unknown[] = [circular, BigInt(1), undefined, () => undefined, Symbol('x')]
    for (const value of cases) {
      await expect(prefs.set('bad', value)).rejects.toMatchObject({
        code: PERSISTENCE_ERROR_CODES.invalidPreferenceValue,
      })
    }
    expect(storage.entries.size).toBe(0)
  })

  it('reports unavailable localStorage and storage exceptions', async () => {
    vi.stubGlobal('localStorage', undefined)
    const unavailable = new BrowserPreferences('ns')
    await expect(unavailable.get('k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
    await expect(unavailable.set('k', 1)).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })
    await expect(unavailable.remove('k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })

    vi.stubGlobal('localStorage', new MemoryStorage())
    const explicitlyUnavailable = new BrowserPreferences('ns', null)
    await expect(explicitlyUnavailable.get('k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.unavailable,
    })

    const storage = new MemoryStorage()
    const prefs = new BrowserPreferences('ns', storage)
    storage.failGet = true
    await expect(prefs.get('k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
    storage.failGet = false
    storage.failSet = true
    await expect(prefs.set('k', 1)).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
    storage.failSet = false
    storage.failRemove = true
    await expect(prefs.remove('k')).rejects.toMatchObject({
      code: PERSISTENCE_ERROR_CODES.operationFailed,
    })
  })
})


describe('P1 hostterm layout binding', () => {
  it('accepts a hostterm.v1 terminal binding alongside pty.v1', () => {
    const doc = validLayout()
    doc.views.v1.binding.capability = 'hostterm.v1'
    doc.views.v1.binding.instanceId = 'ht-1'
    const parsed = parseLayout(JSON.stringify(doc))
    expect(parsed?.views.v1?.binding).toEqual({
      capability: 'hostterm.v1',
      instanceId: 'ht-1',
    })
  })
})

describe('extension layout binding', () => {
  it('round-trips an extension renderer with the stable extensionId binding', () => {
    const doc = validLayout()
    doc.views.v1 = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      viewId: 'v1',
      renderer: 'extension',
      binding: {
        capability: 'extension.v1',
        instanceId: 'dev.example.echo',
      },
      title: 'Echo',
    }
    expect(parseLayout(serializeLayout(doc))).toEqual(doc)
  })

  it('rejects unknown extension capability versions', () => {
    const doc = validLayout()
    doc.views.v1 = {
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      viewId: 'v1',
      renderer: 'extension',
      binding: {
        capability: 'extension.v2' as never,
        instanceId: 'dev.example.echo',
      },
      title: 'Echo',
    }
    expect(parseLayout(JSON.stringify(doc))).toBeUndefined()
  })
})
