import { ClientError } from '../protocol/errors'
import {
  hostPermissionDenied,
  hostUnavailable,
  isHostPermissionError,
  isHostQuotaError,
  errorNameOf,
} from './errors'

/** Default localStorage key prefix: `platform:<namespace>:<key>`. */
export const LOCAL_STORE_KEY_PREFIX = 'platform' as const

/**
 * UI-preference storage exposed to Renderers through HostAPI. Values are
 * namespaced per view/component. Business state, tokens, stream cursors and
 * device keys never belong here (design/client/host-api.md).
 */
export interface LocalStore {
  get<T>(namespace: string, key: string): Promise<T | undefined>
  set(namespace: string, key: string, value: unknown): Promise<void>
  remove(namespace: string, key: string): Promise<void>
}

/** The subset of the Web Storage API the Host API store needs. */
export interface StorageLike {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export interface BrowserLocalStoreOptions {
  /** Injectable storage; `null` forces the unavailable path. */
  storage?: StorageLike | null
}

export function isStorageLike(value: unknown): value is StorageLike {
  return (
    typeof value === 'object' &&
    value !== null &&
    typeof (value as { getItem?: unknown }).getItem === 'function' &&
    typeof (value as { setItem?: unknown }).setItem === 'function' &&
    typeof (value as { removeItem?: unknown }).removeItem === 'function'
  )
}

/**
 * localStorage-backed UI preferences under `platform:<namespace>:<key>`.
 *
 * Only JSON UI preferences belong here. Corrupt stored JSON reads as
 * `undefined` (the caller can fall back to a default and write a fresh value).
 * Missing/inaccessible storage and quota failures map to `host.unavailable`;
 * denied storage access maps to `host.permission_denied`. Values are never
 * included in error messages or details.
 */
export class BrowserLocalStore implements LocalStore {
  private readonly storageOverride: StorageLike | null | undefined

  constructor(options: BrowserLocalStoreOptions | StorageLike | null = {}) {
    if (options === null) {
      this.storageOverride = null
    } else if (isStorageLike(options)) {
      this.storageOverride = options
    } else {
      this.storageOverride = options.storage
    }
  }

  async get<T>(namespace: string, key: string): Promise<T | undefined> {
    const storage = this.resolveStorage()
    const storageKey = this.storageKey(namespace, key)
    let raw: string | null
    try {
      raw = storage.getItem(storageKey)
    } catch (error) {
      throw storageError(error, 'read')
    }
    if (raw === null || raw === undefined) return undefined
    try {
      return JSON.parse(raw) as T
    } catch {
      // Corrupt preferences fall back to "not set"; no value is logged.
      return undefined
    }
  }

  async set(namespace: string, key: string, value: unknown): Promise<void> {
    let serialized: string | undefined
    try {
      serialized = JSON.stringify(value)
    } catch (error) {
      throw invalidValueError(error)
    }
    if (serialized === undefined) throw invalidValueError(undefined)

    const storage = this.resolveStorage()
    const storageKey = this.storageKey(namespace, key)
    try {
      storage.setItem(storageKey, serialized)
    } catch (error) {
      throw storageError(error, 'write')
    }
  }

  async remove(namespace: string, key: string): Promise<void> {
    const storage = this.resolveStorage()
    const storageKey = this.storageKey(namespace, key)
    try {
      storage.removeItem(storageKey)
    } catch (error) {
      throw storageError(error, 'remove')
    }
  }

  private storageKey(namespace: string, key: string): string {
    return `${LOCAL_STORE_KEY_PREFIX}:${namespace}:${key}`
  }

  private resolveStorage(): StorageLike {
    if (this.storageOverride !== undefined) {
      if (!isStorageLike(this.storageOverride)) throw storageUnavailable()
      return this.storageOverride
    }

    let candidate: unknown
    try {
      candidate = (globalThis as { localStorage?: unknown }).localStorage
    } catch (error) {
      throw storageError(error, 'access')
    }
    if (!isStorageLike(candidate)) throw storageUnavailable()
    return candidate
  }
}

function storageUnavailable() {
  return hostUnavailable('localStorage is not available; UI preferences cannot be stored', {
    operation: 'store.resolve',
    reason: 'unavailable',
  })
}

function invalidValueError(cause: unknown) {
  return hostUnavailable(
    'UI preference value is not JSON-serializable',
    { operation: 'store.write', reason: 'invalid_value' },
    cause,
  )
}

function storageError(error: unknown, operation: 'access' | 'read' | 'write' | 'remove') {
  if (error instanceof ClientError) {
    // Injected Storage implementations should not be wrapping errors, but a
    // ClientError already carries a Host API/Client code; keep it unchanged.
    return error
  }
  const name = errorNameOf(error)
  const details: Record<string, unknown> = {
    operation: `store.${operation}`,
  }
  if (name !== undefined) details.errorName = name

  if (isHostQuotaError(error)) {
    return hostUnavailable(
      `localStorage ${operation} failed: storage quota exceeded`,
      { ...details, reason: 'quota' },
      error,
    )
  }
  if (isHostPermissionError(error)) {
    return hostPermissionDenied(
      `localStorage ${operation} was denied by the browser`,
      { ...details, reason: 'permission_denied' },
      error,
    )
  }
  return hostUnavailable(
    `localStorage ${operation} failed${name ? ` (${name})` : ''}`,
    { ...details, reason: 'storage_error' },
    error,
  )
}
