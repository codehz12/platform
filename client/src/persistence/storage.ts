import { ClientError } from '../protocol/errors'

/** Local (non-server) error codes for the persistence layer. */
export const PERSISTENCE_ERROR_CODES = {
  /** IndexedDB/localStorage is missing or inaccessible. */
  unavailable: 'client.storage_unavailable',
  /** A storage read/write/transaction failed. */
  operationFailed: 'client.storage_error',
  /** An object store requested for an operation does not exist. */
  missingStore: 'client.storage_store_missing',
  /** The database exists but is missing object stores configured at open. */
  schemaMismatch: 'client.storage_schema_mismatch',
  /** Persisted data is of an unexpected type/shape. */
  corrupt: 'client.storage_corrupt',
  /** serializeLayout received an invalid LayoutDocument. */
  invalidLayout: 'client.layout_invalid',
  /** A preference value is not JSON-serializable. */
  invalidPreferenceValue: 'client.preferences_invalid_value',
} as const

/** The subset of the Web Storage API the persistence layer needs. */
export interface StorageLike {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export function isStorageLike(value: unknown): value is StorageLike {
  if (typeof value !== 'object' || value === null) return false
  const candidate = value as Partial<StorageLike>
  return (
    typeof candidate.getItem === 'function' &&
    typeof candidate.setItem === 'function' &&
    typeof candidate.removeItem === 'function'
  )
}

/**
 * Resolves localStorage lazily. `explicit === undefined` means "use the
 * global"; an explicit `null` forces the unavailable path (useful in tests),
 * and an injected object is used as-is.
 */
export function resolveLocalStorage(explicit?: StorageLike | null): StorageLike {
  if (explicit !== undefined) {
    if (explicit === null) {
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.unavailable,
        'localStorage is not available',
      )
    }
    if (!isStorageLike(explicit)) {
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.unavailable,
        'localStorage is not available',
      )
    }
    return explicit
  }

  let candidate: unknown
  try {
    candidate =
      typeof globalThis === 'undefined'
        ? undefined
        : (globalThis as { localStorage?: unknown }).localStorage
  } catch {
    // Accessing localStorage can throw SecurityError (blocked cookies).
    candidate = undefined
  }
  if (!isStorageLike(candidate)) {
    throw new ClientError(
      PERSISTENCE_ERROR_CODES.unavailable,
      'localStorage is not available; local layout and preferences cannot be loaded',
    )
  }
  return candidate
}
