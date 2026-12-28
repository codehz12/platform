import { ClientError } from '../protocol/errors'
import { PERSISTENCE_ERROR_CODES } from './storage'

export interface IndexedDbOptions {
  name: string
  version?: number
  /** Object stores to create (on upgrade) and require when opening. */
  stores?: readonly string[]
  /** IDBFactory injection (defaults to globalThis.indexedDB). */
  factory?: IDBFactory
}

/** Minimal promise wrapper around IndexedDB. */
export interface IndexedDbHandle {
  open(): Promise<void>
  get<T>(storeName: string, key: string): Promise<T | undefined>
  set(storeName: string, key: string, value: unknown): Promise<void>
  delete(storeName: string, key: string): Promise<void>
  close(): void
}

/**
 * Lazy, idempotent IndexedDB wrapper. `open()` creates the configured object
 * stores on upgrade, requires them when opening an existing database and
 * shares one concurrent open request. Reads/writes resolve only after the
 * transaction completes, so callers never mistake a queued write for a
 * durable one.
 */
export class BrowserIndexedDb implements IndexedDbHandle {
  readonly name: string
  readonly version: number

  private readonly stores: readonly string[]
  private readonly factoryOverride: IDBFactory | undefined
  private db: IDBDatabase | undefined
  private opening: Promise<IDBDatabase> | undefined
  private closeGeneration = 0

  constructor(options: IndexedDbOptions) {
    this.name = options.name
    this.version = options.version ?? 1
    this.stores = Array.from(new Set(options.stores ?? []))
    this.factoryOverride = options.factory
  }

  async open(): Promise<void> {
    if (this.db !== undefined) return
    if (this.opening === undefined) {
      const generation = this.closeGeneration
      const opening = this.openDatabase().then((db) => {
        if (this.closeGeneration !== generation) {
          // close() was called while the open request was in flight.
          try {
            db.close()
          } catch {
            // Already closed.
          }
          throw new ClientError(
            PERSISTENCE_ERROR_CODES.operationFailed,
            `IndexedDB database "${this.name}" was closed while opening`,
          )
        }
        this.db = db
        return db
      })
      this.opening = opening
      // Avoid an unhandled rejection placeholder; the caller awaits this
      // promise and the finally block clears the shared slot.
      void opening.catch(() => undefined)
    }
    const opening = this.opening
    try {
      await opening
    } finally {
      if (this.opening === opening) {
        this.opening = undefined
      }
    }
  }

  async get<T>(storeName: string, key: string): Promise<T | undefined> {
    return this.runTransaction<T | undefined>(storeName, 'readonly', (store) =>
      store.get(key),
    )
  }

  async set(storeName: string, key: string, value: unknown): Promise<void> {
    await this.runTransaction<unknown>(storeName, 'readwrite', (store) =>
      store.put(value, key),
    )
  }

  async delete(storeName: string, key: string): Promise<void> {
    await this.runTransaction<unknown>(storeName, 'readwrite', (store) =>
      store.delete(key),
    )
  }

  close(): void {
    this.closeGeneration += 1
    if (this.db !== undefined) {
      const db = this.db
      this.db = undefined
      db.close()
    }
  }

  private async runTransaction<T>(
    storeName: string,
    mode: IDBTransactionMode,
    action: (store: IDBObjectStore) => IDBRequest,
  ): Promise<T> {
    await this.open()
    const db = this.db
    if (db === undefined) {
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.unavailable,
        'IndexedDB connection is not open',
      )
    }
    if (!db.objectStoreNames.contains(storeName)) {
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.missingStore,
        `IndexedDB object store "${storeName}" does not exist`,
      )
    }

    return new Promise<T>((resolve, reject) => {
      let settled = false
      let result!: T
      let transaction: IDBTransaction
      let request: IDBRequest
      try {
        transaction = db.transaction(storeName, mode)
        request = action(transaction.objectStore(storeName))
      } catch (error) {
        reject(
          toStorageError(error, `IndexedDB ${mode} transaction failed for "${storeName}"`),
        )
        return
      }

      const fail = (error: unknown): void => {
        if (settled) return
        settled = true
        reject(
          toStorageError(
            error,
            `IndexedDB ${mode} transaction failed for object store "${storeName}"`,
          ),
        )
      }

      request.onsuccess = () => {
        result = request.result as T
      }
      request.onerror = () => {
        fail(request.error)
      }
      transaction.oncomplete = () => {
        if (settled) return
        settled = true
        resolve(result)
      }
      transaction.onerror = () => {
        fail(transaction.error ?? request.error)
      }
      transaction.onabort = () => {
        fail(transaction.error ?? request.error)
      }
    })
  }

  private async openDatabase(): Promise<IDBDatabase> {
    const factory = this.resolveFactory()
    return new Promise<IDBDatabase>((resolve, reject) => {
      let settled = false
      let upgradeError: unknown

      const succeed = (db: IDBDatabase): void => {
        if (settled) {
          try {
            db.close()
          } catch {
            // Already closed.
          }
          return
        }
        settled = true
        resolve(db)
      }
      const fail = (error: unknown): void => {
        if (settled) return
        settled = true
        reject(toStorageError(error, `failed to open IndexedDB database "${this.name}"`))
      }

      let request: IDBOpenDBRequest
      try {
        request = factory.open(this.name, this.version)
      } catch (error) {
        fail(error)
        return
      }

      request.onupgradeneeded = () => {
        const db = request.result
        try {
          for (const storeName of this.stores) {
            if (!db.objectStoreNames.contains(storeName)) {
              db.createObjectStore(storeName)
            }
          }
        } catch (error) {
          // Abort the version-change transaction so a partial schema is not
          // committed, then surface the original failure.
          upgradeError = error
          try {
            request.transaction?.abort()
          } catch {
            // Ignore abort failures; onerror/onsuccess reports upgradeError.
          }
        }
      }

      request.onerror = () => {
        fail(upgradeError ?? request.error)
      }
      request.onblocked = () => {
        fail(
          new ClientError(
            PERSISTENCE_ERROR_CODES.unavailable,
            `IndexedDB open for "${this.name}" is blocked by another connection`,
          ),
        )
      }
      request.onsuccess = () => {
        const db = request.result
        if (upgradeError !== undefined) {
          try {
            db.close()
          } catch {
            // Already closed.
          }
          fail(upgradeError)
          return
        }
        const missing = this.stores.filter(
          (storeName) => !db.objectStoreNames.contains(storeName),
        )
        if (missing.length > 0) {
          try {
            db.close()
          } catch {
            // Already closed.
          }
          fail(
            new ClientError(
              PERSISTENCE_ERROR_CODES.schemaMismatch,
              `IndexedDB database "${this.name}" is missing object stores: ${missing.join(', ')}`,
            ),
          )
          return
        }
        succeed(db)
      }
    })
  }

  private resolveFactory(): IDBFactory {
    if (this.factoryOverride !== undefined) return this.factoryOverride
    let candidate: unknown
    try {
      candidate =
        typeof globalThis === 'undefined'
          ? undefined
          : (globalThis as { indexedDB?: unknown }).indexedDB
    } catch {
      candidate = undefined
    }
    if (
      typeof candidate !== 'object' ||
      candidate === null ||
      typeof (candidate as IDBFactory).open !== 'function'
    ) {
      throw new ClientError(
        PERSISTENCE_ERROR_CODES.unavailable,
        'IndexedDB is not available in this environment',
      )
    }
    return candidate as IDBFactory
  }
}

function toStorageError(error: unknown, message: string): ClientError {
  if (error instanceof ClientError) return error
  const name = error instanceof Error && error.name.length > 0 ? ` (${error.name})` : ''
  return new ClientError(PERSISTENCE_ERROR_CODES.operationFailed, `${message}${name}`)
}
