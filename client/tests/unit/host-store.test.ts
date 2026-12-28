import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  BrowserLocalStore,
  LOCAL_STORE_KEY_PREFIX,
  type StorageLike,
} from '../../src/host'
import { ClientError } from '../../src/protocol/errors'
import { rejectionOf } from './support/capabilities'

function namedError(name: string, message = 'storage failure'): Error {
  const error = new Error(message)
  error.name = name
  return error
}

class MemoryStorage implements StorageLike {
  readonly entries = new Map<string, string>()
  failGet: Error | null = null
  failSet: Error | null = null
  failRemove: Error | null = null

  getItem(key: string): string | null {
    if (this.failGet) throw this.failGet
    return this.entries.get(key) ?? null
  }

  setItem(key: string, value: string): void {
    if (this.failSet) throw this.failSet
    this.entries.set(key, value)
  }

  removeItem(key: string): void {
    if (this.failRemove) throw this.failRemove
    this.entries.delete(key)
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('BrowserLocalStore', () => {
  it('stores namespaced JSON values under platform:<namespace>:<key>', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLocalStore(storage)

    expect(await store.get('view:a', 'sort')).toBeUndefined()
    await store.set('view:a', 'sort', 'name')
    expect(storage.entries.get(`${LOCAL_STORE_KEY_PREFIX}:view:a:sort`)).toBe('"name"')
    expect(await store.get('view:a', 'sort')).toBe('name')

    const settings = { nested: [true, 1], mode: 'dark' }
    await store.set('view:a', 'settings', settings)
    expect(storage.entries.get(`${LOCAL_STORE_KEY_PREFIX}:view:a:settings`)).toBe(
      JSON.stringify(settings),
    )
    expect(await store.get('view:a', 'settings')).toEqual(settings)

    await store.set('view:a', 'sort', 'size')
    expect(await store.get('view:a', 'sort')).toBe('size')
    await store.remove('view:a', 'sort')
    expect(await store.get('view:a', 'sort')).toBeUndefined()
    expect(storage.entries.has(`${LOCAL_STORE_KEY_PREFIX}:view:a:sort`)).toBe(false)
    await store.remove('view:a', 'sort')
  })

  it('isolates namespaces that share the same key', async () => {
    const storage = new MemoryStorage()
    const first = new BrowserLocalStore(storage)
    const second = new BrowserLocalStore(storage)

    await first.set('view:a', 'sort', 'name')
    await second.set('view:b', 'sort', 'size')
    await first.set('other', 'sort', { by: 'mtime' })

    expect(await first.get('view:a', 'sort')).toBe('name')
    expect(await second.get('view:b', 'sort')).toBe('size')
    expect(await first.get('other', 'sort')).toEqual({ by: 'mtime' })

    await first.remove('view:a', 'sort')
    expect(await first.get('view:a', 'sort')).toBeUndefined()
    expect(await second.get('view:b', 'sort')).toBe('size')
    expect(await first.get('other', 'sort')).toEqual({ by: 'mtime' })
    expect(storage.entries.size).toBe(2)
  })

  it('accepts an options object and resolves global localStorage lazily', async () => {
    const storage = new MemoryStorage()
    // Constructed before localStorage is stubbed; resolution happens per call.
    const store = new BrowserLocalStore()
    vi.stubGlobal('localStorage', storage)
    await store.set('ns', 'k', 1)
    expect(storage.entries.get(`${LOCAL_STORE_KEY_PREFIX}:ns:k`)).toBe('1')
    expect(await store.get('ns', 'k')).toBe(1)

    const viaOptions = new BrowserLocalStore({ storage })
    await viaOptions.set('ns', 'k2', 2)
    expect(await viaOptions.get('ns', 'k2')).toBe(2)
  })

  it('returns undefined for absent and corrupt JSON', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLocalStore(storage)

    storage.entries.set(`${LOCAL_STORE_KEY_PREFIX}:ns:bad`, '{')
    expect(await store.get('ns', 'bad')).toBeUndefined()

    storage.entries.set(`${LOCAL_STORE_KEY_PREFIX}:ns:empty`, '')
    expect(await store.get('ns', 'empty')).toBeUndefined()

    storage.entries.set(`${LOCAL_STORE_KEY_PREFIX}:ns:undefined`, 'undefined')
    expect(await store.get('ns', 'undefined')).toBeUndefined()

    storage.entries.set(`${LOCAL_STORE_KEY_PREFIX}:ns:null`, 'null')
    expect(await store.get('ns', 'null')).toBeNull()
  })

  it('rejects values JSON cannot represent without storing them', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLocalStore(storage)
    const circular: Record<string, unknown> = {}
    circular.self = circular

    const cases: unknown[] = [undefined, circular, BigInt(1), () => undefined, Symbol('x')]
    for (const value of cases) {
      const error = await rejectionOf(() => store.set('ns', 'bad', value))
      expect(error).toBeInstanceOf(ClientError)
      expect(error).toMatchObject({
        code: 'host.unavailable',
        details: { operation: 'store.write', reason: 'invalid_value' },
      })
    }
    expect(storage.entries.size).toBe(0)
  })

  it('maps unavailable localStorage to host.unavailable', async () => {
    const unavailable = async (store: BrowserLocalStore): Promise<void> => {
      for (const run of [
        () => store.get('ns', 'k'),
        () => store.set('ns', 'k', 1),
        () => store.remove('ns', 'k'),
      ]) {
        const error = await rejectionOf(run)
        expect(error).toBeInstanceOf(ClientError)
        expect(error).toMatchObject({
          code: 'host.unavailable',
          details: { operation: 'store.resolve', reason: 'unavailable' },
        })
      }
    }

    await unavailable(new BrowserLocalStore(null))
    await unavailable(new BrowserLocalStore({ storage: null }))

    vi.stubGlobal('localStorage', undefined)
    await unavailable(new BrowserLocalStore())
  })

  it('maps quota, denied and generic storage failures without leaking values', async () => {
    const storage = new MemoryStorage()
    const store = new BrowserLocalStore(storage)

    storage.failSet = namedError('QuotaExceededError')
    const quota = await rejectionOf(() => store.set('ns', 'token', 'secret-token'))
    expect(quota).toBeInstanceOf(ClientError)
    expect(quota).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'store.write', reason: 'quota' },
    })
    expect(JSON.stringify({ message: (quota as Error).message, details: (quota as ClientError).details })).not.toContain(
      'secret-token',
    )

    storage.failSet = namedError('SecurityError')
    const denied = await rejectionOf(() => store.set('ns', 'k', 'v'))
    expect(denied).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'store.write', reason: 'permission_denied' },
    })

    storage.failSet = namedError('UnknownError')
    const generic = await rejectionOf(() => store.set('ns', 'k', 'v'))
    expect(generic).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'store.write', reason: 'storage_error', errorName: 'UnknownError' },
    })

    storage.failSet = null
    storage.failGet = namedError('SecurityError')
    const readDenied = await rejectionOf(() => store.get('ns', 'k'))
    expect(readDenied).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'store.read', reason: 'permission_denied' },
    })

    storage.failGet = namedError('UnknownError')
    const readFailed = await rejectionOf(() => store.get('ns', 'k'))
    expect(readFailed).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'store.read', reason: 'storage_error' },
    })

    storage.failGet = null
    storage.failRemove = namedError('SecurityError')
    const removeDenied = await rejectionOf(() => store.remove('ns', 'k'))
    expect(removeDenied).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'store.remove', reason: 'permission_denied' },
    })
  })
})
