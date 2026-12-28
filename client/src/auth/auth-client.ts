import { ClientError } from '../protocol/errors'
import { PERSISTENCE_ERROR_CODES } from '../persistence/storage'
import { decodeBase64Url, encodeBase64Url } from './base64url'
import {
  BrowserDeviceKeyStore,
  MemoryDeviceIdStore,
  type DeviceIdStore,
  type DeviceKeyPair,
  type DeviceKeyStore,
} from './device-key'
import { AUTH_ERROR_CODES } from './errors'
import { MemoryTokenStore, type AuthToken, type TokenStore } from './token-store'

export type AuthState = 'unpaired' | 'ready' | 'revoked' | 'error'

/**
 * Auth interface consumed by the connection layer only (frozen in
 * design/plan/client-implementation.md §3). Token material never leaves the
 * auth module through the Host API or RendererContext.
 *
 * `initialize` is an optional preload helper; ensureToken performs the same
 * lazy device lookup itself, so callers need not use it.
 */
export interface AuthClient {
  readDeviceId(): string | undefined
  pair(code: string, deviceName: string): Promise<void>
  ensureToken(): Promise<AuthToken>
  invalidateToken(): void
  state(): AuthState
  initialize?(): Promise<void>
}

export interface AuthClientOptions {
  /** fetch used for the three same-origin auth endpoints (default: global fetch). */
  fetch?: typeof fetch
  deviceKeys?: DeviceKeyStore
  /**
   * Optional deviceId persistence adapter. When omitted, the device key store
   * is used if it exposes the device-id methods (BrowserDeviceKeyStore does),
   * otherwise a memory-only fallback keeps tests simple.
   */
  deviceIds?: DeviceIdStore
  tokenStore?: TokenStore
  clock?: () => number
  /** Refresh a cached token this many ms before its expiresAtMs. */
  tokenRefreshSkewMs?: number
}

/** Domain separation prefix for challenge signatures (pairing.md §3). */
export const AUTH_SIGNATURE_DOMAIN = 'platform-auth-v1'
export const DEFAULT_TOKEN_REFRESH_SKEW_MS = 30_000

const PAIR_ENDPOINT = '/api/pair'
const CHALLENGE_ENDPOINT = '/api/auth/challenge'
const TOKEN_ENDPOINT = '/api/auth/token'

const SIGNING_PREFIX = new TextEncoder().encode(AUTH_SIGNATURE_DOMAIN)

/**
 * Builds `ASCII("platform-auth-v1") || 0x00 || nonceBytes`, the exact byte
 * string the server verifies. Exported for unit tests and cross-checking.
 */
export function buildAuthSigningInput(nonceBytes: Uint8Array): Uint8Array {
  const input = new Uint8Array(SIGNING_PREFIX.length + 1 + nonceBytes.length)
  input.set(SIGNING_PREFIX, 0)
  input[SIGNING_PREFIX.length] = 0
  input.set(nonceBytes, SIGNING_PREFIX.length + 1)
  return input
}

/**
 * Real auth client: pairing, challenge signing and in-memory token caching.
 *
 * State lifecycle:
 * - `unpaired` — no stored/known device binding (or pairing failed and the
 *   previous local binding was cleared);
 * - `ready` — a device keypair + deviceId are loaded and usable;
 * - `revoked` — the server answered `auth.revoked`; no further token requests
 *   are made until the device is paired again;
 * - `error` — a local storage/crypto failure or a token attempt failed
 *   (network, rate limit, bad response, `auth.failed`, ...).
 */
export class AuthClientImpl implements AuthClient {
  readonly deviceKeys: DeviceKeyStore
  readonly tokenStore: TokenStore

  private readonly deviceIds: DeviceIdStore
  private readonly fetchImpl: typeof fetch | undefined
  private readonly now: () => number
  private readonly tokenRefreshSkewMs: number

  private stateValue: AuthState = 'unpaired'
  private deviceId: string | undefined
  private keyPair: DeviceKeyPair | undefined
  private loaded = false
  private loading: Promise<void> | undefined

  constructor(options: AuthClientOptions = {}) {
    this.deviceKeys = options.deviceKeys ?? new BrowserDeviceKeyStore()
    this.deviceIds =
      options.deviceIds ?? deviceIdStoreFrom(this.deviceKeys) ?? new MemoryDeviceIdStore()
    this.tokenStore = options.tokenStore ?? new MemoryTokenStore()
    this.fetchImpl = options.fetch
    this.now = options.clock ?? (() => Date.now())
    this.tokenRefreshSkewMs =
      options.tokenRefreshSkewMs ?? DEFAULT_TOKEN_REFRESH_SKEW_MS
  }

  readDeviceId(): string | undefined {
    return this.deviceId
  }

  state(): AuthState {
    return this.stateValue
  }

  invalidateToken(): void {
    this.tokenStore.clear()
  }

  /** Optional preload; ensureToken lazily does the same work on first use. */
  async initialize(): Promise<void> {
    await this.ensureDeviceLoaded()
  }

  /**
   * Registers this browser with a pairing code.
   *
   * A fresh keypair is generated and any previous local device binding is
   * cleared first, so the old deviceId can never be paired with a new key.
   * On success the new deviceId + keypair are stored, cached tokens are
   * dropped and state becomes `ready`. No token is fetched here; the
   * connection layer calls ensureToken when it needs one.
   */
  async pair(code: string, deviceName: string): Promise<void> {
    if (typeof code !== 'string' || code.trim().length === 0) {
      throw new ClientError(
        AUTH_ERROR_CODES.invalidPairingCode,
        'pairing code must not be empty',
      )
    }

    try {
      this.invalidateToken()
    } catch (error) {
      this.stateValue = 'error'
      throw toStorageError(error, 'failed to discard the cached token before pairing')
    }

    this.deviceId = undefined
    this.keyPair = undefined
    this.loaded = true
    this.stateValue = 'unpaired'

    try {
      // Remove the previous binding (keypair + deviceId) before generating the
      // new key, so a failed pairing can never leave the old deviceId usable
      // with a different key.
      await this.deviceKeys.clear()
      await this.deviceIds.clearDeviceId()
    } catch (error) {
      this.stateValue = 'error'
      throw toStorageError(error, 'failed to clear the previous device binding')
    }

    try {
      const keyPair = await this.deviceKeys.generate()
      this.keyPair = keyPair
      const publicKey = sanitizePublicJwk(
        await this.deviceKeys.exportPublicKeyJwk(keyPair),
      )
      const name = typeof deviceName === 'string' ? deviceName : ''

      const payload = await this.postJson(PAIR_ENDPOINT, { code, name, publicKey })
      const deviceId = readDeviceIdFromPairResponse(payload)

      try {
        await this.deviceIds.writeDeviceId(deviceId)
      } catch (error) {
        this.stateValue = 'error'
        throw toStorageError(
          error,
          'device pairing succeeded but its id could not be stored locally; pair again',
        )
      }

      this.deviceId = deviceId
      this.keyPair = keyPair
      this.loaded = true
      // Pairing invalidates any token from a previous device binding.
      this.invalidateToken()
      this.stateValue = 'ready'
    } catch (error) {
      const failure = toClientError(
        error,
        AUTH_ERROR_CODES.unexpected,
        'device pairing failed',
      )
      if (failure.code === 'auth.revoked') {
        this.stateValue = 'revoked'
        try {
          this.invalidateToken()
        } catch {
          // The device is revoked; failing to clear an in-memory cache must not
          // hide the authoritative auth.revoked error.
        }
      } else if (isInfrastructureError(failure.code)) {
        this.stateValue = 'error'
      } else {
        // Expected pairing failures (bad code, rate limit, network, ...) leave
        // the device unpaired, never "ready".
        this.stateValue = 'unpaired'
      }
      throw failure
    }
  }

  /**
   * Returns a fresh access token, refreshing via challenge/sign/token when the
   * in-memory cache is missing or expires within the refresh skew.
   */
  async ensureToken(): Promise<AuthToken> {
    if (this.stateValue === 'revoked') {
      throw new ClientError(
        'auth.revoked',
        'device has been revoked; pair this device again',
      )
    }

    let cached: AuthToken | undefined
    try {
      cached = this.tokenStore.get()
    } catch (error) {
      this.stateValue = 'error'
      throw toStorageError(error, 'failed to read the in-memory token cache')
    }
    if (cached !== undefined && isTokenFresh(cached, this.now(), this.tokenRefreshSkewMs)) {
      return cached
    }

    try {
      await this.ensureDeviceLoaded()

      // Re-read through state(): another concurrent call may have observed
      // auth.revoked while this call was awaiting the stored device record.
      if (this.state() === 'revoked') {
        throw new ClientError(
          'auth.revoked',
          'device has been revoked; pair this device again',
        )
      }

      const deviceId = this.deviceId
      const keyPair = this.keyPair
      if (deviceId === undefined || keyPair === undefined) {
        this.stateValue = 'unpaired'
        throw new ClientError(
          AUTH_ERROR_CODES.notPaired,
          'device is not paired; pair this device before requesting a token',
        )
      }

      const token = await this.requestToken(deviceId, keyPair)
      this.stateValue = 'ready'
      return token
    } catch (error) {
      const failure = toClientError(
        error,
        AUTH_ERROR_CODES.unexpected,
        'failed to obtain an access token',
      )
      if (failure.code === 'auth.revoked') {
        this.stateValue = 'revoked'
        try {
          this.invalidateToken()
        } catch {
          // Keep the authoritative auth.revoked error.
        }
      } else if (failure.code === AUTH_ERROR_CODES.notPaired) {
        this.stateValue = 'unpaired'
      } else {
        this.stateValue = 'error'
      }
      throw failure
    }
  }

  /** Challenge → sign → token. Retries a whole round at most once on auth.expired. */
  private async requestToken(deviceId: string, keyPair: DeviceKeyPair): Promise<AuthToken> {
    let retriedExpired = false
    for (;;) {
      try {
        const challenge = await this.requestChallenge(deviceId)
        const signature = await this.signChallenge(keyPair, challenge.nonceBytes)
        const payload = await this.postJson(TOKEN_ENDPOINT, {
          deviceId,
          nonce: challenge.nonce,
          signature,
        })
        const token = readTokenResponse(payload)
        try {
          this.tokenStore.set(token)
        } catch (error) {
          throw toStorageError(error, 'failed to cache the issued token in memory')
        }
        return token
      } catch (error) {
        const failure = toClientError(
          error,
          AUTH_ERROR_CODES.unexpected,
          'failed to obtain an access token',
        )
        if (failure.code === 'auth.expired' && !retriedExpired) {
          // The challenge expired or was unknown (e.g. server restarted).
          // Request a new challenge once; never loop.
          retriedExpired = true
          continue
        }
        throw failure
      }
    }
  }

  private async requestChallenge(
    deviceId: string,
  ): Promise<{ nonce: string; nonceBytes: Uint8Array }> {
    const payload = await this.postJson(CHALLENGE_ENDPOINT, { deviceId })
    if (!isRecord(payload) || typeof payload.nonce !== 'string' || payload.nonce.length === 0) {
      throw badResponse('challenge response did not include a nonce')
    }
    if (
      'expiresAtMs' in payload &&
      (typeof payload.expiresAtMs !== 'number' || !Number.isFinite(payload.expiresAtMs))
    ) {
      throw badResponse('challenge response expiresAtMs is not a number')
    }
    let nonceBytes: Uint8Array
    try {
      nonceBytes = decodeBase64Url(payload.nonce)
    } catch {
      throw badResponse('challenge nonce is not unpadded base64url')
    }
    if (nonceBytes.length === 0) {
      throw badResponse('challenge nonce is empty')
    }
    return { nonce: payload.nonce, nonceBytes }
  }

  private async signChallenge(
    keyPair: DeviceKeyPair,
    nonceBytes: Uint8Array,
  ): Promise<string> {
    const input = buildAuthSigningInput(nonceBytes)
    let signature: Uint8Array
    try {
      signature = await this.deviceKeys.sign(keyPair, input)
    } catch (error) {
      if (error instanceof ClientError) throw error
      throw new ClientError(
        AUTH_ERROR_CODES.signingFailed,
        'failed to sign the authentication challenge with the device key',
      )
    }
    if (!(signature instanceof Uint8Array) || signature.length === 0) {
      throw new ClientError(
        AUTH_ERROR_CODES.signingFailed,
        'device key signature is empty',
      )
    }
    return encodeBase64Url(signature)
  }

  private async ensureDeviceLoaded(): Promise<void> {
    if (this.loaded) return
    if (this.stateValue === 'revoked') return
    if (this.loading === undefined) {
      this.loading = this.loadDeviceState().finally(() => {
        this.loading = undefined
      })
    }
    await this.loading
  }

  private async loadDeviceState(): Promise<void> {
    let pair: DeviceKeyPair | undefined
    let deviceId: string | undefined
    try {
      ;[pair, deviceId] = await Promise.all([
        this.deviceKeys.load(),
        this.deviceIds.readDeviceId(),
      ])
    } catch (error) {
      this.stateValue = 'error'
      throw toStorageError(error, 'failed to load stored device credentials')
    }

    if (pair !== undefined && deviceId !== undefined) {
      this.keyPair = pair
      this.deviceId = deviceId
      this.loaded = true
      this.stateValue = 'ready'
      return
    }

    if (pair === undefined && deviceId === undefined) {
      this.keyPair = undefined
      this.deviceId = undefined
      this.loaded = true
      this.stateValue = 'unpaired'
      return
    }

    if (deviceId !== undefined && pair === undefined) {
      // The key disappeared (or storage was cleared). The deviceId is useless
      // without its key: drop the stale binding and tell the caller to pair
      // again instead of silently pretending to be paired.
      try {
        await this.deviceIds.clearDeviceId()
      } catch (error) {
        this.stateValue = 'error'
        throw toStorageError(error, 'failed to discard an unusable device binding')
      }
      this.keyPair = undefined
      this.deviceId = undefined
      this.loaded = true
      this.stateValue = 'unpaired'
      throw new ClientError(
        AUTH_ERROR_CODES.notPaired,
        'stored device key is missing; pair this device again',
      )
    }

    // A key without a device binding is a leftover from a failed/partial
    // pairing. It cannot authenticate, so report unpaired rather than ready.
    this.keyPair = pair
    this.deviceId = undefined
    this.loaded = true
    this.stateValue = 'unpaired'
    throw new ClientError(
      AUTH_ERROR_CODES.notPaired,
      'device is not paired; pair this device first',
    )
  }

  private async postJson(path: string, body: unknown): Promise<unknown> {
    const fetchImpl = this.resolveFetch()
    let bodyText: string
    try {
      bodyText = JSON.stringify(body)
    } catch {
      throw new ClientError(
        AUTH_ERROR_CODES.unexpected,
        'failed to encode the authentication request body',
      )
    }

    let response: Response
    try {
      response = await fetchImpl(path, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: bodyText,
        cache: 'no-store',
      })
    } catch (error) {
      if (error instanceof ClientError) throw error
      throw new ClientError(
        AUTH_ERROR_CODES.network,
        'authentication request failed: network error',
        true,
      )
    }

    const status = response.status
    const ok =
      typeof status === 'number'
        ? status >= 200 && status < 300
        : response.ok === true

    let payload: unknown
    let parsed = true
    try {
      if (typeof response.json === 'function') {
        payload = await response.json()
      } else if (typeof response.text === 'function') {
        payload = JSON.parse(await response.text())
      } else {
        parsed = false
      }
    } catch {
      parsed = false
    }

    if (!ok) {
      if (parsed) {
        const serverError = readErrorEnvelope(payload)
        if (serverError !== undefined) throw serverError
      }
      throw new ClientError(
        AUTH_ERROR_CODES.httpError,
        `authentication request failed with HTTP ${String(status)}`,
        typeof status === 'number' && (status >= 500 || status === 429),
      )
    }

    if (!parsed) {
      throw badResponse('authentication endpoint returned an invalid JSON body')
    }
    return payload
  }

  private resolveFetch(): typeof fetch {
    const impl =
      this.fetchImpl ??
      (typeof globalThis.fetch === 'function'
        ? globalThis.fetch.bind(globalThis)
        : undefined)
    if (impl === undefined) {
      throw new ClientError(
        AUTH_ERROR_CODES.network,
        'fetch is not available in this environment',
      )
    }
    return impl
  }
}

/** Keeps only the public EC P-256 members of a JWK; `d` can never be sent. */
function sanitizePublicJwk(jwk: JsonWebKey): JsonWebKey {
  if (
    !isRecord(jwk) ||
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
  return { kty: 'EC', crv: 'P-256', x: jwk.x, y: jwk.y }
}

function readDeviceIdFromPairResponse(payload: unknown): string {
  if (!isRecord(payload) || typeof payload.deviceId !== 'string' || payload.deviceId.length === 0) {
    throw badResponse('pairing response did not include a deviceId')
  }
  return payload.deviceId
}

function readTokenResponse(payload: unknown): AuthToken {
  if (!isRecord(payload)) {
    throw badResponse('token response is not a JSON object')
  }
  if (typeof payload.token !== 'string' || payload.token.length === 0) {
    throw badResponse('token response did not include a token')
  }
  if (typeof payload.expiresAtMs !== 'number' || !Number.isFinite(payload.expiresAtMs)) {
    throw badResponse('token response expiresAtMs is not a number')
  }
  return { token: payload.token, expiresAtMs: payload.expiresAtMs }
}

function readErrorEnvelope(payload: unknown): ClientError | undefined {
  if (!isRecord(payload) || !isRecord(payload.error)) return undefined
  const { code, message, retryable, details } = payload.error
  if (typeof code !== 'string' || code.length === 0) return undefined
  if (typeof message !== 'string') return undefined
  return new ClientError(
    code,
    message,
    retryable === true,
    isRecord(details) ? details : undefined,
  )
}

function isTokenFresh(token: AuthToken, now: number, skewMs: number): boolean {
  return (
    typeof token.token === 'string' &&
    token.token.length > 0 &&
    typeof token.expiresAtMs === 'number' &&
    Number.isFinite(token.expiresAtMs) &&
    token.expiresAtMs - now > skewMs
  )
}

function badResponse(message: string): ClientError {
  return new ClientError(AUTH_ERROR_CODES.badResponse, message)
}

function toClientError(error: unknown, fallbackCode: string, message: string): ClientError {
  if (error instanceof ClientError) return error
  return new ClientError(fallbackCode, message)
}

function toStorageError(error: unknown, message: string): ClientError {
  if (error instanceof ClientError) return error
  return new ClientError(PERSISTENCE_ERROR_CODES.operationFailed, message)
}

/** Local failures that mean the client itself is broken (not an unpaired state). */
function isInfrastructureError(code: string): boolean {
  return (
    code.startsWith('client.storage') ||
    code.startsWith('client.crypto') ||
    code.startsWith('client.device') ||
    code === AUTH_ERROR_CODES.unexpected ||
    code === AUTH_ERROR_CODES.signingFailed
  )
}

function deviceIdStoreFrom(store: DeviceKeyStore): DeviceIdStore | undefined {
  if (
    typeof store.readDeviceId !== 'function' ||
    typeof store.writeDeviceId !== 'function' ||
    typeof store.clearDeviceId !== 'function'
  ) {
    return undefined
  }
  const readDeviceId = store.readDeviceId.bind(store)
  const writeDeviceId = store.writeDeviceId.bind(store)
  const clearDeviceId = store.clearDeviceId.bind(store)
  return { readDeviceId, writeDeviceId, clearDeviceId }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}
