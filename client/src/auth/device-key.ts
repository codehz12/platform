import { ClientError } from '../protocol/errors'
import { BrowserIndexedDb, type IndexedDbHandle } from '../persistence/idb'
import { PERSISTENCE_ERROR_CODES } from '../persistence/storage'
import { AUTH_ERROR_CODES } from './errors'

/**
 * WebCrypto parameters for the device identity key (design/security/pairing.md):
 * ECDSA P-256, private key generated non-extractable.
 */
export const DEVICE_KEY_PARAMS = {
  name: 'ECDSA',
  namedCurve: 'P-256',
} as const

export const DEVICE_KEY_EXTRACTABLE = false

export type DeviceKeyPair = CryptoKeyPair

/** IndexedDB coordinates for the device credential record. */
export const DEVICE_DB_NAME = 'platform-device'
export const DEVICE_DB_VERSION = 1
export const DEVICE_STORE_NAME = 'device'
export const DEVICE_KEYPAIR_RECORD = 'keypair'
export const DEVICE_ID_RECORD = 'deviceId'

/**
 * Device key generation, storage (IndexedDB in the browser) and signing.
 * The private key never leaves the auth module.
 *
 * Optional device-id methods are implemented by BrowserDeviceKeyStore so the
 * keypair and the server-assigned deviceId live in the same origin-scoped
 * IndexedDB. AuthClient can also take a separate DeviceIdStore injection.
 */
export interface DeviceKeyStore {
  load(): Promise<DeviceKeyPair | undefined>
  generate(): Promise<DeviceKeyPair>
  exportPublicKeyJwk(pair: DeviceKeyPair): Promise<JsonWebKey>
  /** Signs arbitrary bytes with ECDSA/SHA-256 (WebCrypto P1363 r||s). */
  sign(pair: DeviceKeyPair, data: Uint8Array): Promise<Uint8Array>
  /** Removes the stored keypair (BrowserDeviceKeyStore also removes deviceId). */
  clear(): Promise<void>
  readDeviceId?(): Promise<string | undefined>
  writeDeviceId?(deviceId: string): Promise<void>
  clearDeviceId?(): Promise<void>
}

/** Read/write access to the server-assigned deviceId (same origin). */
export interface DeviceIdStore {
  readDeviceId(): Promise<string | undefined>
  writeDeviceId(deviceId: string): Promise<void>
  clearDeviceId(): Promise<void>
}

/** Fallback used when an injected DeviceKeyStore has no deviceId methods. */
export class MemoryDeviceIdStore implements DeviceIdStore {
  private deviceId: string | undefined

  async readDeviceId(): Promise<string | undefined> {
    return this.deviceId
  }

  async writeDeviceId(deviceId: string): Promise<void> {
    this.deviceId = deviceId
  }

  async clearDeviceId(): Promise<void> {
    this.deviceId = undefined
  }
}

export interface BrowserDeviceKeyStoreOptions {
  /** Inject a wrapped IndexedDB (tests, or a shared connection). */
  db?: IndexedDbHandle
  dbName?: string
  storeName?: string
  /** Inject an IDBFactory instead of using globalThis.indexedDB. */
  factory?: IDBFactory
}

export class BrowserDeviceKeyStore implements DeviceKeyStore, DeviceIdStore {
  private readonly db: IndexedDbHandle
  private readonly storeName: string

  constructor(options: BrowserDeviceKeyStoreOptions = {}) {
    this.storeName = options.storeName ?? DEVICE_STORE_NAME
    this.db =
      options.db ??
      new BrowserIndexedDb({
        name: options.dbName ?? DEVICE_DB_NAME,
        version: DEVICE_DB_VERSION,
        stores: [this.storeName],
        ...(options.factory ? { factory: options.factory } : {}),
      })
  }

  async load(): Promise<DeviceKeyPair | undefined> {
    const record = await this.readRecord<unknown>(DEVICE_KEYPAIR_RECORD)
    if (record === undefined) return undefined
    if (!isDeviceKeyPair(record)) {
      throw new ClientError(
        AUTH_ERROR_CODES.deviceKeyCorrupt,
        'stored device key is invalid or exportable; pair this device again',
      )
    }
    return record
  }

  async generate(): Promise<DeviceKeyPair> {
    const subtle = requireSubtle()
    let generated: CryptoKeyPair
    try {
      generated = (await subtle.generateKey(
        DEVICE_KEY_PARAMS,
        DEVICE_KEY_EXTRACTABLE,
        ['sign', 'verify'],
      )) as CryptoKeyPair
    } catch (error) {
      throw toCryptoError(error, 'failed to generate the device key')
    }
    if (!generated || !isDeviceKeyPair(generated)) {
      throw new ClientError(
        AUTH_ERROR_CODES.cryptoFailed,
        'generated device private key is not a non-extractable P-256 key',
      )
    }
    await this.writeRecord(DEVICE_KEYPAIR_RECORD, generated)
    return generated
  }

  async exportPublicKeyJwk(pair: DeviceKeyPair): Promise<JsonWebKey> {
    if (!isDeviceKeyPair(pair)) {
      throw new ClientError(
        AUTH_ERROR_CODES.cryptoFailed,
        'cannot export a public key from an invalid device keypair',
      )
    }
    const subtle = requireSubtle()
    let jwk: JsonWebKey
    try {
      jwk = await subtle.exportKey('jwk', pair.publicKey)
    } catch (error) {
      throw toCryptoError(error, 'failed to export the device public key')
    }
    if (
      jwk.kty !== 'EC' ||
      jwk.crv !== 'P-256' ||
      typeof jwk.x !== 'string' ||
      jwk.x.length === 0 ||
      typeof jwk.y !== 'string' ||
      jwk.y.length === 0
    ) {
      throw new ClientError(
        AUTH_ERROR_CODES.cryptoFailed,
        'device public key is not an EC P-256 JWK',
      )
    }
    // Only the public coordinates leave the auth module; never `d`, key_ops,
    // ext, alg or any other member WebCrypto may include.
    return { kty: 'EC', crv: 'P-256', x: jwk.x, y: jwk.y }
  }

  async sign(pair: DeviceKeyPair, data: Uint8Array): Promise<Uint8Array> {
    if (!isDeviceKeyPair(pair)) {
      throw new ClientError(
        AUTH_ERROR_CODES.cryptoFailed,
        'cannot sign with an invalid device keypair',
      )
    }
    if (!(data instanceof Uint8Array)) {
      throw new ClientError(
        AUTH_ERROR_CODES.signingFailed,
        'signing input must be a Uint8Array',
      )
    }
    const subtle = requireSubtle()
    // Copy into a fresh ArrayBuffer-backed view: TS models Uint8Array as
    // potentially SharedArrayBuffer-backed, which WebCrypto's BufferSource
    // type does not accept.
    const input = new Uint8Array(data.byteLength)
    input.set(data)
    let signature: ArrayBuffer
    try {
      signature = await subtle.sign(
        { name: 'ECDSA', hash: { name: 'SHA-256' } },
        pair.privateKey,
        input,
      )
    } catch (error) {
      throw toCryptoError(error, 'failed to sign with the device key')
    }
    const bytes = new Uint8Array(signature)
    if (bytes.length !== 64) {
      throw new ClientError(
        AUTH_ERROR_CODES.cryptoFailed,
        'device signature is not a 64-byte P1363 ECDSA signature',
      )
    }
    return bytes
  }

  async clear(): Promise<void> {
    // Try to remove both records even if one of the deletes fails.
    let firstError: unknown
    try {
      await this.deleteRecord(DEVICE_KEYPAIR_RECORD)
    } catch (error) {
      firstError = error
    }
    try {
      await this.deleteRecord(DEVICE_ID_RECORD)
    } catch (error) {
      if (firstError === undefined) firstError = error
    }
    if (firstError !== undefined) throw firstError
  }

  async readDeviceId(): Promise<string | undefined> {
    const value = await this.readRecord<unknown>(DEVICE_ID_RECORD)
    if (value === undefined) return undefined
    if (typeof value !== 'string' || value.length === 0) {
      throw new ClientError(
        AUTH_ERROR_CODES.deviceKeyCorrupt,
        'stored device id is invalid; pair this device again',
      )
    }
    return value
  }

  async writeDeviceId(deviceId: string): Promise<void> {
    if (typeof deviceId !== 'string' || deviceId.length === 0) {
      throw new ClientError(
        AUTH_ERROR_CODES.unexpected,
        'device id must be a non-empty string',
      )
    }
    await this.writeRecord(DEVICE_ID_RECORD, deviceId)
  }

  async clearDeviceId(): Promise<void> {
    await this.deleteRecord(DEVICE_ID_RECORD)
  }

  private async readRecord<T>(key: string): Promise<T | undefined> {
    try {
      return await this.db.get<T>(this.storeName, key)
    } catch (error) {
      throw toStorageError(error, 'failed to read stored device credentials')
    }
  }

  private async writeRecord(key: string, value: unknown): Promise<void> {
    try {
      await this.db.set(this.storeName, key, value)
    } catch (error) {
      throw toStorageError(error, 'failed to save device credentials')
    }
  }

  private async deleteRecord(key: string): Promise<void> {
    try {
      await this.db.delete(this.storeName, key)
    } catch (error) {
      throw toStorageError(error, 'failed to remove device credentials')
    }
  }
}

function requireSubtle(): SubtleCrypto {
  let subtle: SubtleCrypto | undefined
  try {
    subtle = globalThis.crypto?.subtle
  } catch {
    subtle = undefined
  }
  if (!subtle) {
    throw new ClientError(
      AUTH_ERROR_CODES.cryptoUnavailable,
      'WebCrypto is not available; the PWA requires an HTTPS secure context',
    )
  }
  return subtle
}

function toCryptoError(error: unknown, message: string): ClientError {
  if (error instanceof ClientError) return error
  return new ClientError(AUTH_ERROR_CODES.cryptoFailed, message)
}

function toStorageError(error: unknown, message: string): ClientError {
  if (error instanceof ClientError) return error
  return new ClientError(PERSISTENCE_ERROR_CODES.operationFailed, message)
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isDeviceKeyPair(value: unknown): value is DeviceKeyPair {
  if (!isRecord(value)) return false
  const privateKey = value.privateKey
  const publicKey = value.publicKey
  if (!isCryptoKeyLike(privateKey, 'private')) return false
  if (!isCryptoKeyLike(publicKey, 'public')) return false
  // The device private key must never become exportable, even if a tampered
  // IndexedDB record says otherwise.
  return privateKey.extractable === false
}

function isCryptoKeyLike(value: unknown, type: 'private' | 'public'): value is CryptoKey {
  if (!isRecord(value)) return false
  if (value.type !== type) return false
  if (typeof value.extractable !== 'boolean') return false
  const algorithm = value.algorithm
  if (!isRecord(algorithm)) return false
  return algorithm.name === 'ECDSA' && algorithm.namedCurve === 'P-256'
}
