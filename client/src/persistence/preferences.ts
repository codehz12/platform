import { ClientError } from '../protocol/errors'
import {
  resolveLocalStorage,
  PERSISTENCE_ERROR_CODES,
  type StorageLike,
} from './storage'

/** Local UI preferences exposed through the persistence layer. */
export interface Preferences {
  get<T>(key: string): Promise<T | undefined>
  set(key: string, value: unknown): Promise<void>
  remove(key: string): Promise<void>
}

/**
 * JSON preferences in localStorage under `<namespace>:<key>`. Intended for UI
 * preferences only; tokens, device keys and server business state must never
 * be passed here. A corrupt JSON value reads as undefined rather than
 * throwing.
 */
export class BrowserPreferences implements Preferences {
  readonly namespace: string

  private readonly storageOverride: StorageLike | null | undefined

  constructor(namespace = 'preferences', storage?: StorageLike | null) {
    this.namespace = namespace
    this.storageOverride = storage
  }

  async get<T>(key: string): Promise<T | undefined> {
    const storage = resolveLocalStorage(this.storageOverride)
    const storageKey = this.storageKey(key)
    let raw: string | null
    try {
      raw = storage.getItem(storageKey)
    } catch (error) {
      throw preferenceStorageError(error, 'read', storageKey)
    }
    if (raw === null) return undefined
    try {
      return JSON.parse(raw) as T
    } catch {
      // Corrupt preferences fall back to "not set"; the caller decides on a
      // default and can write a fresh value.
      return undefined
    }
  }

  async set(key: string, value: unknown): Promise<void> {
    const storageKey = this.storageKey(key)
    let serialized: string | undefined
    try {
      serialized = JSON.stringify(value)
    } catch (error) {
      const name = error instanceof Error && error.name.length > 0 ? ` (${error.name})` : ''
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.invalidPreferenceValue,
        `preference value is not JSON-serializable${name}`,
      )
    }
    if (serialized === undefined) {
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.invalidPreferenceValue,
        'preference value is not JSON-serializable',
      )
    }
    const storage = resolveLocalStorage(this.storageOverride)
    try {
      storage.setItem(storageKey, serialized)
    } catch (error) {
      throw preferenceStorageError(error, 'write', storageKey)
    }
  }

  async remove(key: string): Promise<void> {
    const storage = resolveLocalStorage(this.storageOverride)
    const storageKey = this.storageKey(key)
    try {
      storage.removeItem(storageKey)
    } catch (error) {
      throw preferenceStorageError(error, 'remove', storageKey)
    }
  }

  private storageKey(key: string): string {
    return `${this.namespace}:${key}`
  }
}

function preferenceStorageError(
  error: unknown,
  operation: string,
  key: string,
): ClientError {
  if (error instanceof ClientError) return error
  const name = error instanceof Error && error.name.length > 0 ? ` (${error.name})` : ''
  return new ClientError(
    PERSISTENCE_ERROR_CODES.operationFailed,
    `localStorage ${operation} failed for preference key "${key}"${name}`,
  )
}
