import {
  createPublicKey,
  verify as nodeVerify,
  type JsonWebKey as NodeJsonWebKey,
} from 'node:crypto'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { IDBFactory } from 'fake-indexeddb'
import {
  AUTH_ERROR_CODES,
  AUTH_SIGNATURE_DOMAIN,
  AuthClientImpl,
  BrowserDeviceKeyStore,
  DEFAULT_TOKEN_REFRESH_SKEW_MS,
  DEVICE_DB_NAME,
  DEVICE_DB_VERSION,
  DEVICE_ID_RECORD,
  DEVICE_KEYPAIR_RECORD,
  DEVICE_STORE_NAME,
  MemoryTokenStore,
  buildAuthSigningInput,
  decodeBase64Url,
  encodeBase64Url,
  readPairingFragment,
  takePairingFragment,
  clearPairingFragment,
} from '../../src/auth'
import { BrowserIndexedDb } from '../../src/persistence/idb'
import type { StorageLike } from '../../src/persistence/storage'

interface TestClock {
  now: () => number
  set: (value: number) => void
}

function createClock(start = 1_000_000): TestClock {
  let value = start
  return {
    now: () => value,
    set: (next) => {
      value = next
    },
  }
}

interface RecordedRequest {
  url: string
  init: RequestInit | undefined
  body: unknown
}

type FetchHandler = (url: string, init: RequestInit) => Response | Promise<Response>

interface Router {
  fetch: typeof fetch
  requests: RecordedRequest[]
  setHandler: (handler: FetchHandler) => void
}

function createRouter(): Router {
  const requests: RecordedRequest[] = []
  let handler: FetchHandler = () => jsonResponse({})
  const fetchImpl = async (
    input: RequestInfo | URL,
    init?: RequestInit,
  ): Promise<Response> => {
    const url =
      typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
    let body: unknown
    if (typeof init?.body === 'string') {
      try {
        body = JSON.parse(init.body)
      } catch {
        body = init.body
      }
    }
    requests.push({ url, init, body })
    return handler(url, init ?? {})
  }
  return {
    fetch: fetchImpl as typeof fetch,
    requests,
    setHandler: (next) => {
      handler = next
    },
  }
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  })
}

function errorResponse(
  code: string,
  message: string,
  status: number,
  options: { retryable?: boolean; details?: Record<string, unknown> } = {},
): Response {
  return jsonResponse(
    {
      error: {
        code,
        message,
        retryable: options.retryable ?? false,
        ...(options.details !== undefined ? { details: options.details } : {}),
      },
    },
    status,
  )
}

function getHeader(init: RequestInit | undefined, name: string): string | null {
  const headers = init?.headers
  if (headers === undefined) return null
  if (headers instanceof Headers) return headers.get(name)
  if (Array.isArray(headers)) {
    for (const pair of headers) {
      if (pair[0]?.toLowerCase() === name.toLowerCase()) return pair[1] ?? null
    }
    return null
  }
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() === name.toLowerCase()) return value
  }
  return null
}

function expectJsonPost(request: RecordedRequest): void {
  expect(request.init?.method).toBe('POST')
  expect(getHeader(request.init, 'content-type')).toBe('application/json')
  expect(request.init?.cache).toBe('no-store')
}

interface AuthHarness {
  auth: AuthClientImpl
  deviceKeys: BrowserDeviceKeyStore
  tokenStore: MemoryTokenStore
  router: Router
  factory: IDBFactory
  clock: TestClock
}

function createHarness(options: { clock?: TestClock; factory?: IDBFactory } = {}): AuthHarness {
  const clock = options.clock ?? createClock()
  const factory = options.factory ?? new IDBFactory()
  const router = createRouter()
  const deviceKeys = new BrowserDeviceKeyStore({ factory })
  const tokenStore = new MemoryTokenStore()
  const auth = new AuthClientImpl({
    fetch: router.fetch,
    deviceKeys,
    tokenStore,
    clock: clock.now,
  })
  return { auth, deviceKeys, tokenStore, router, factory, clock }
}

function deterministicNonce(seed = 1): Uint8Array {
  const nonce = new Uint8Array(32)
  for (let index = 0; index < nonce.length; index += 1) {
    nonce[index] = (index * 13 + seed) & 0xff
  }
  return nonce
}

interface FlowOptions {
  nonces?: Uint8Array[]
  tokens?: string[]
  ttlMs?: number
  pairDeviceId?: string
  challengeResponse?: (call: number) => Response | undefined
  tokenResponse?: (call: number, body: Record<string, unknown>) => Response | undefined
}

function createAuthFlow(clock: TestClock, options: FlowOptions = {}) {
  const nonces = options.nonces ?? [deterministicNonce()]
  const tokens = options.tokens ?? ['token-1']
  const ttlMs = options.ttlMs ?? 3_600_000
  const deviceId = options.pairDeviceId ?? 'device-1'
  const counters = { pair: 0, challenge: 0, token: 0 }
  const challengeBodies: Record<string, unknown>[] = []
  const tokenBodies: Record<string, unknown>[] = []

  const handler: FetchHandler = (url, init) => {
    let body: Record<string, unknown> = {}
    if (typeof init.body === 'string') {
      try {
        body = JSON.parse(init.body) as Record<string, unknown>
      } catch {
        body = {}
      }
    }
    if (url === '/api/pair') {
      counters.pair += 1
      return jsonResponse({ deviceId })
    }
    if (url === '/api/auth/challenge') {
      counters.challenge += 1
      challengeBodies.push(body)
      const override = options.challengeResponse?.(counters.challenge)
      if (override !== undefined) return override
      const nonceBytes = nonces[Math.min(counters.challenge - 1, nonces.length - 1)] as Uint8Array
      return jsonResponse({
        nonce: encodeBase64Url(nonceBytes),
        expiresAtMs: clock.now() + 120_000,
      })
    }
    if (url === '/api/auth/token') {
      counters.token += 1
      tokenBodies.push(body)
      const override = options.tokenResponse?.(counters.token, body)
      if (override !== undefined) return override
      const token = tokens[Math.min(counters.token - 1, tokens.length - 1)] as string
      return jsonResponse({ token, expiresAtMs: clock.now() + ttlMs })
    }
    throw new Error(`unexpected request to ${url}`)
  }

  return { handler, counters, nonces, tokens, challengeBodies, tokenBodies }
}

async function pairWithFlow(
  harness: AuthHarness,
  flow: ReturnType<typeof createAuthFlow>,
): Promise<void> {
  harness.router.setHandler(flow.handler)
  await harness.auth.pair('pair-code', 'Test Device')
}

function nodeVerifyP1363(jwk: JsonWebKey, data: Uint8Array, signature: Uint8Array): boolean {
  const publicKey = createPublicKey({
    key: jwk as unknown as NodeJsonWebKey,
    format: 'jwk',
  })
  return nodeVerify(
    'sha256',
    data,
    { key: publicKey, dsaEncoding: 'ieee-p1363' },
    signature,
  )
}

async function rejection(operation: () => Promise<unknown>): Promise<unknown> {
  let rejected = false
  try {
    await operation()
  } catch (error) {
    rejected = true
    return error
  }
  if (!rejected) throw new Error('expected operation to reject')
  throw new Error('unreachable')
}

function toCryptoBuffer(bytes: Uint8Array): Uint8Array<ArrayBuffer> {
  const copy = new Uint8Array(new ArrayBuffer(bytes.byteLength))
  copy.set(bytes)
  return copy
}

async function verifyTokenSignature(
  harness: AuthHarness,
  nonceBytes: Uint8Array,
  tokenBody: Record<string, unknown>,
): Promise<void> {
  expect(typeof tokenBody.signature).toBe('string')
  const signature = decodeBase64Url(tokenBody.signature as string)
  expect(signature.length).toBe(64)
  const signingInput = buildAuthSigningInput(nonceBytes)
  const pair = await harness.deviceKeys.load()
  expect(pair).toBeDefined()
  expect(
    await globalThis.crypto.subtle.verify(
      { name: 'ECDSA', hash: { name: 'SHA-256' } },
      pair!.publicKey,
      toCryptoBuffer(signature),
      toCryptoBuffer(signingInput),
    ),
  ).toBe(true)
  const jwk = await harness.deviceKeys.exportPublicKeyJwk(pair!)
  expect(nodeVerifyP1363(jwk, signingInput, signature)).toBe(true)
}

class MemoryStorage implements StorageLike {
  readonly entries = new Map<string, string>()

  getItem(key: string): string | null {
    return this.entries.get(key) ?? null
  }

  setItem(key: string, value: string): void {
    this.entries.set(key, value)
  }

  removeItem(key: string): void {
    this.entries.delete(key)
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('MemoryTokenStore', () => {
  it('caches tokens in memory and never touches Web Storage', () => {
    const storage = new MemoryStorage()
    vi.stubGlobal('localStorage', storage)
    const store = new MemoryTokenStore()
    expect(store.get()).toBeUndefined()

    const token = { token: 'memory-token', expiresAtMs: 1234 }
    store.set(token)
    // Caller mutation must not affect the cached copy.
    token.token = 'mutated'
    expect(store.get()).toEqual({ token: 'memory-token', expiresAtMs: 1234 })

    store.set({ token: 'second', expiresAtMs: 5678 })
    expect(store.get()).toEqual({ token: 'second', expiresAtMs: 5678 })
    store.clear()
    expect(store.get()).toBeUndefined()
    expect(storage.entries.size).toBe(0)
  })
})

describe('pairing fragment', () => {
  it('reads only #pair=... and ignores the query string', () => {
    expect(readPairingFragment('#pair=abc123')).toBe('abc123')
    expect(readPairingFragment('#foo=1&pair=xyz&bar=2')).toBe('xyz')
    expect(readPairingFragment('#pair=abc%2Ddef')).toBe('abc-def')
    expect(readPairingFragment('#other=abc')).toBeUndefined()
    expect(readPairingFragment('#pair=')).toBeUndefined()
    expect(readPairingFragment('#pair')).toBeUndefined()
    expect(readPairingFragment('#Pair=abc')).toBeUndefined()
    expect(readPairingFragment('')).toBeUndefined()
    // A query-string-only code must never be read as a fragment code.
    expect(readPairingFragment('?pair=querycode')).toBeUndefined()
    // Location-like objects are accepted; only their hash is inspected.
    expect(readPairingFragment({ hash: '#pair=from-hash' })).toBe('from-hash')
  })

  it('clears the fragment while preserving pathname and search', () => {
    const replaceState = vi.fn()
    clearPairingFragment(
      { replaceState },
      { pathname: '/app', search: '?tab=1' },
      { historyState: true },
    )
    expect(replaceState).toHaveBeenCalledWith({ historyState: true }, '', '/app?tab=1')
    const url = replaceState.mock.calls[0]?.[2]
    expect(String(url)).not.toContain('pair')
    expect(String(url)).not.toContain('#')
  })

  it('reads then clears the fragment in one step and never logs the code', () => {
    const replaceState = vi.fn()
    const log = vi.spyOn(console, 'log').mockImplementation(() => {})
    const target = {
      location: { pathname: '/app', search: '?x=1', hash: '#pair=secret-code' },
      history: { state: { seed: 1 }, replaceState },
    }
    expect(takePairingFragment(target)).toBe('secret-code')
    expect(replaceState).toHaveBeenCalledWith({ seed: 1 }, '', '/app?x=1')
    expect(log).not.toHaveBeenCalled()

    replaceState.mockClear()
    const noFragment = {
      location: { pathname: '/app', search: '', hash: '' },
      history: { replaceState },
    }
    expect(takePairingFragment(noFragment)).toBeUndefined()
    expect(replaceState).not.toHaveBeenCalled()
  })

  it('does not read the query string when both query and fragment are present', () => {
    const replaceState = vi.fn()
    const target = {
      location: { pathname: '/', search: '?pair=query-code', hash: '#pair=fragment-code' },
      history: { replaceState },
    }
    expect(takePairingFragment(target)).toBe('fragment-code')
    expect(replaceState).toHaveBeenCalledWith(undefined, '', '/?pair=query-code')
  })
})

describe('AuthClientImpl.pair', () => {
  it('registers a device, stores keypair + deviceId and never fetches a token', async () => {
    const harness = createHarness()
    let pairBody: Record<string, unknown> = {}
    harness.router.setHandler((url, init) => {
      expect(url).toBe('/api/pair')
      pairBody = JSON.parse(String(init.body)) as Record<string, unknown>
      return jsonResponse({ deviceId: 'device-1' })
    })

    await harness.auth.pair('pair-code', 'My Tablet')
    const request = harness.router.requests[0]!
    expectJsonPost(request)
    expect(harness.router.requests).toHaveLength(1)

    expect(pairBody.code).toBe('pair-code')
    expect(pairBody.name).toBe('My Tablet')
    const publicKey = pairBody.publicKey as Record<string, unknown>
    expect(Object.keys(publicKey).sort()).toEqual(['crv', 'kty', 'x', 'y'])
    expect(publicKey).toMatchObject({ kty: 'EC', crv: 'P-256' })
    expect(publicKey).not.toHaveProperty('d')
    expect(harness.router.requests[0]!.url).toBe('/api/pair')

    expect(harness.auth.state()).toBe('ready')
    expect(harness.auth.readDeviceId()).toBe('device-1')
    expect(harness.tokenStore.get()).toBeUndefined()

    const storedPair = await harness.deviceKeys.load()
    expect(storedPair).toBeDefined()
    expect(await harness.deviceKeys.readDeviceId()).toBe('device-1')
    expect(await harness.deviceKeys.exportPublicKeyJwk(storedPair!)).toEqual(publicKey)
    // Pairing does not fetch a token; the connection layer calls ensureToken.
    expect(harness.router.requests.map((entry) => entry.url)).toEqual(['/api/pair'])
  })

  it('allows an empty device name', async () => {
    const harness = createHarness()
    harness.router.setHandler(() => jsonResponse({ deviceId: 'device-empty-name' }))
    await harness.auth.pair('pair-code', '')
    expect((harness.router.requests[0]!.body as Record<string, unknown>).name).toBe('')
    expect(harness.auth.state()).toBe('ready')
  })

  it('rejects an empty pairing code locally without touching storage or network', async () => {
    const harness = createHarness()
    const error = await rejection(() => harness.auth.pair('', 'Device'))
    expect(error).toMatchObject({ code: AUTH_ERROR_CODES.invalidPairingCode })
    await expect(harness.auth.pair('   ', 'Device')).rejects.toMatchObject({
      code: AUTH_ERROR_CODES.invalidPairingCode,
    })
    expect(harness.router.requests).toHaveLength(0)
    expect(harness.auth.state()).toBe('unpaired')
    expect(await harness.deviceKeys.load()).toBeUndefined()
  })

  it('preserves server error codes/messages/details and does not become ready', async () => {
    const cases: Array<{
      status: number
      code: string
      retryable: boolean
    }> = [
      { status: 400, code: 'auth.invalid_request', retryable: false },
      { status: 401, code: 'auth.failed', retryable: false },
      { status: 429, code: 'auth.rate_limited', retryable: true },
      { status: 503, code: 'unavailable', retryable: true },
    ]
    for (const entry of cases) {
      const harness = createHarness()
      harness.router.setHandler(() =>
        errorResponse(entry.code, `server says ${entry.code}`, entry.status, {
          retryable: entry.retryable,
          details: { reason: 'test' },
        }),
      )
      const error = await rejection(() =>
        harness.auth.pair('pair-secret-code', 'Device'),
      )
      expect(error).toMatchObject({
        code: entry.code,
        message: `server says ${entry.code}`,
        retryable: entry.retryable,
        details: { reason: 'test' },
      })
      expect((error as Error).message).not.toContain('pair-secret-code')
      expect(harness.router.requests).toHaveLength(1)
      expect(harness.auth.state()).toBe('unpaired')
      expect(harness.auth.state()).not.toBe('ready')
      expect(harness.auth.readDeviceId()).toBeUndefined()
      expect(await harness.deviceKeys.readDeviceId()).toBeUndefined()
    }
  })

  it('sets state revoked on auth.revoked and refuses further token requests', async () => {
    const harness = createHarness()
    harness.router.setHandler(() =>
      errorResponse('auth.revoked', 'device revoked', 403),
    )
    await expect(harness.auth.pair('pair-code', 'Device')).rejects.toMatchObject({
      code: 'auth.revoked',
    })
    expect(harness.auth.state()).toBe('revoked')
    const requestCount = harness.router.requests.length
    await expect(harness.auth.ensureToken()).rejects.toMatchObject({
      code: 'auth.revoked',
    })
    expect(harness.router.requests).toHaveLength(requestCount)
    expect(harness.auth.readDeviceId()).toBeUndefined()
  })

  it('turns a network failure into an explicit client error', async () => {
    const harness = createHarness()
    harness.router.setHandler(() => {
      throw new TypeError('socket down')
    })
    const error = await rejection(() =>
      harness.auth.pair('pair-secret-code', 'Device'),
    )
    expect(error).toMatchObject({
      code: AUTH_ERROR_CODES.network,
      retryable: true,
    })
    expect((error as Error).message).not.toContain('pair-secret-code')
    expect(harness.auth.state()).toBe('unpaired')
    expect(harness.auth.state()).not.toBe('ready')
  })

  it('rejects a 2xx response with invalid JSON or missing deviceId', async () => {
    for (const response of [
      new Response('not json', { status: 200 }),
      jsonResponse({}),
      jsonResponse({ deviceId: '' }),
      jsonResponse({ deviceId: 42 }),
    ]) {
      const harness = createHarness()
      harness.router.setHandler(() => response.clone())
      await expect(harness.auth.pair('pair-code', 'Device')).rejects.toMatchObject({
        code: AUTH_ERROR_CODES.badResponse,
      })
      expect(harness.auth.state()).toBe('unpaired')
      expect(harness.auth.readDeviceId()).toBeUndefined()
    }
  })

  it('reports a non-2xx response without a valid error envelope', async () => {
    for (const [status, expectedRetryable] of [
      [500, true],
      [401, false],
    ] as const) {
      const harness = createHarness()
      harness.router.setHandler(
        () => new Response('upstream exploded', { status }),
      )
      const error = await rejection(() => harness.auth.pair('pair-code', 'Device'))
      expect(error).toMatchObject({
        code: AUTH_ERROR_CODES.httpError,
        retryable: expectedRetryable,
      })
      expect((error as Error).message).not.toContain('pair-code')
      expect(harness.auth.state()).toBe('unpaired')
    }
  })

  it('re-pairing generates a new key/deviceId and drops the old token', async () => {
    const harness = createHarness()
    let pairCalls = 0
    harness.router.setHandler(() => {
      pairCalls += 1
      return jsonResponse({ deviceId: `device-${pairCalls}` })
    })

    await harness.auth.pair('code-1', 'First')
    const firstPublicKey = (harness.router.requests[0]!.body as Record<string, unknown>)
      .publicKey as Record<string, unknown>
    expect(harness.auth.readDeviceId()).toBe('device-1')

    harness.tokenStore.set({
      token: 'stale-token',
      expiresAtMs: harness.clock.now() + 3_600_000,
    })
    await harness.auth.pair('code-2', 'Second')
    expect(harness.auth.readDeviceId()).toBe('device-2')
    expect(harness.auth.state()).toBe('ready')
    expect(harness.tokenStore.get()).toBeUndefined()

    const secondPublicKey = (harness.router.requests[1]!.body as Record<string, unknown>)
      .publicKey as Record<string, unknown>
    expect(secondPublicKey).not.toEqual(firstPublicKey)
    expect(await harness.deviceKeys.readDeviceId()).toBe('device-2')
    const storedPair = await harness.deviceKeys.load()
    expect(await harness.deviceKeys.exportPublicKeyJwk(storedPair!)).toEqual(secondPublicKey)
  })

  it('clears the old local binding when re-pairing fails', async () => {
    const harness = createHarness()
    let pairCalls = 0
    harness.router.setHandler(() => {
      pairCalls += 1
      if (pairCalls === 1) return jsonResponse({ deviceId: 'device-1' })
      return errorResponse('auth.failed', 'bad pairing code', 401)
    })
    await harness.auth.pair('code-1', 'First')
    expect(await harness.deviceKeys.readDeviceId()).toBe('device-1')

    await expect(harness.auth.pair('bad-code', 'Second')).rejects.toMatchObject({
      code: 'auth.failed',
    })
    expect(harness.auth.state()).toBe('unpaired')
    expect(harness.auth.readDeviceId()).toBeUndefined()
    expect(await harness.deviceKeys.readDeviceId()).toBeUndefined()
  })

  it('never persists the pairing code, token, nonce or signature outside memory', async () => {
    const storage = new MemoryStorage()
    vi.stubGlobal('localStorage', storage)
    const log = vi.spyOn(console, 'log').mockImplementation(() => {})
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const error = vi.spyOn(console, 'error').mockImplementation(() => {})
    const harness = createHarness()
    const nonceBytes = deterministicNonce(7)
    const flow = createAuthFlow(harness.clock, {
      nonces: [nonceBytes],
      tokens: ['token-secret-1'],
    })
    await pairWithFlow(harness, flow)
    const token = await harness.auth.ensureToken()
    const tokenBody = flow.tokenBodies[0] as Record<string, unknown>
    const signature = tokenBody.signature as string

    expect(storage.entries.size).toBe(0)
    const rawDb = new BrowserIndexedDb({
      name: DEVICE_DB_NAME,
      version: DEVICE_DB_VERSION,
      stores: [DEVICE_STORE_NAME],
      factory: harness.factory,
    })
    const storedPair = await rawDb.get(DEVICE_STORE_NAME, DEVICE_KEYPAIR_RECORD)
    const storedDeviceId = await rawDb.get(DEVICE_STORE_NAME, DEVICE_ID_RECORD)
    rawDb.close()
    expect(storedPair).toBeDefined()
    expect(storedDeviceId).toBe('device-1')
    const dump = JSON.stringify([storedPair, storedDeviceId])
    expect(dump).not.toContain('pair-code')
    expect(dump).not.toContain(token.token)
    expect(dump).not.toContain(encodeBase64Url(nonceBytes))
    expect(dump).not.toContain(signature)

    for (const request of harness.router.requests) {
      expect(request.url).not.toContain('pair-code')
      expect(request.url).not.toContain(token.token)
    }
    expect(log).not.toHaveBeenCalled()
    expect(warn).not.toHaveBeenCalled()
    expect(error).not.toHaveBeenCalled()
  })
})

describe('AuthClientImpl.ensureToken', () => {
  it('runs challenge → signature → token with the frozen encoding', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const nonceBytes = deterministicNonce(3)
    const nonce = encodeBase64Url(nonceBytes)
    const issued = { token: 'token-abc', expiresAtMs: clock.now() + 3_600_000 }
    const flow = createAuthFlow(clock, {
      nonces: [nonceBytes],
      tokens: [issued.token],
      ttlMs: 3_600_000,
    })
    await pairWithFlow(harness, flow)
    const before = harness.router.requests.length

    const token = await harness.auth.ensureToken()
    expect(token.token).toBe(issued.token)
    expect(token.expiresAtMs).toBe(issued.expiresAtMs)

    const calls = harness.router.requests.slice(before)
    expect(calls.map((entry) => entry.url)).toEqual([
      '/api/auth/challenge',
      '/api/auth/token',
    ])
    for (const call of calls) expectJsonPost(call)
    expect(calls[0]!.body).toEqual({ deviceId: 'device-1' })
    const tokenBody = calls[1]!.body as Record<string, unknown>
    expect(tokenBody.deviceId).toBe('device-1')
    expect(tokenBody.nonce).toBe(nonce)
    expect(tokenBody.signature).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(tokenBody.signature).not.toContain('=')

    // Exact domain separation: ASCII("platform-auth-v1") || 0x00 || nonce.
    const signingInput = buildAuthSigningInput(nonceBytes)
    expect(Array.from(signingInput.slice(0, AUTH_SIGNATURE_DOMAIN.length))).toEqual(
      Array.from(new TextEncoder().encode('platform-auth-v1')),
    )
    expect(signingInput[AUTH_SIGNATURE_DOMAIN.length]).toBe(0)
    expect(Array.from(signingInput.slice(AUTH_SIGNATURE_DOMAIN.length + 1))).toEqual(
      Array.from(nonceBytes),
    )
    await verifyTokenSignature(harness, nonceBytes, tokenBody)

    expect(harness.auth.state()).toBe('ready')
    expect(harness.tokenStore.get()).toEqual(token)
    expect(flow.counters.pair).toBe(1)
    expect(flow.counters.challenge).toBe(1)
    expect(flow.counters.token).toBe(1)
  })

  it('reuses a fresh in-memory token without any request', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock)
    await pairWithFlow(harness, flow)
    const first = await harness.auth.ensureToken()
    const requestCount = harness.router.requests.length

    await clock.set(clock.now() + 1000)
    expect(await harness.auth.ensureToken()).toEqual(first)
    expect(harness.router.requests).toHaveLength(requestCount)
    expect(flow.counters.challenge).toBe(1)
    expect(flow.counters.token).toBe(1)
  })

  it('refreshes inside the 30s skew and after expiry', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      nonces: [deterministicNonce(1), deterministicNonce(2), deterministicNonce(3)],
      tokens: ['token-1', 'token-2', 'token-3'],
    })
    await pairWithFlow(harness, flow)
    const first = await harness.auth.ensureToken()
    const expiresAt = first.expiresAtMs

    // Still outside the refresh skew: cached token is returned.
    await clock.set(expiresAt - DEFAULT_TOKEN_REFRESH_SKEW_MS - 1)
    expect((await harness.auth.ensureToken()).token).toBe('token-1')
    expect(flow.counters.challenge).toBe(1)

    // Exactly at the skew boundary: refresh.
    await clock.set(expiresAt - DEFAULT_TOKEN_REFRESH_SKEW_MS)
    const second = await harness.auth.ensureToken()
    expect(second.token).toBe('token-2')
    expect(flow.counters.challenge).toBe(2)
    expect(flow.counters.token).toBe(2)
    await verifyTokenSignature(
      harness,
      deterministicNonce(2),
      flow.tokenBodies[1] as Record<string, unknown>,
    )

    // Fully expired: refresh again.
    await clock.set(second.expiresAtMs + 1)
    const third = await harness.auth.ensureToken()
    expect(third.token).toBe('token-3')
    expect(flow.counters.challenge).toBe(3)
    expect(flow.counters.token).toBe(3)
  })

  it('re-challenges exactly once on auth.expired and then succeeds', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      nonces: [deterministicNonce(4), deterministicNonce(5)],
      tokens: ['token-after-expiry'],
      tokenResponse: (call) =>
        call === 1
          ? errorResponse('auth.expired', 'challenge expired', 401)
          : undefined,
    })
    await pairWithFlow(harness, flow)

    const token = await harness.auth.ensureToken()
    expect(token.token).toBe('token-after-expiry')
    expect(flow.counters.challenge).toBe(2)
    expect(flow.counters.token).toBe(2)
    expect(flow.tokenBodies[0]!.nonce).toBe(encodeBase64Url(deterministicNonce(4)))
    expect(flow.tokenBodies[1]!.nonce).toBe(encodeBase64Url(deterministicNonce(5)))
    await verifyTokenSignature(
      harness,
      deterministicNonce(4),
      flow.tokenBodies[0] as Record<string, unknown>,
    )
    await verifyTokenSignature(
      harness,
      deterministicNonce(5),
      flow.tokenBodies[1] as Record<string, unknown>,
    )
    expect(harness.auth.state()).toBe('ready')
  })

  it('re-challenges once when the challenge endpoint reports auth.expired', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      nonces: [deterministicNonce(9), deterministicNonce(10)],
      tokens: ['token-after-challenge-expiry'],
      challengeResponse: (call) =>
        call === 1
          ? errorResponse('auth.expired', 'challenge expired', 401)
          : undefined,
    })
    await pairWithFlow(harness, flow)

    const token = await harness.auth.ensureToken()
    expect(token.token).toBe('token-after-challenge-expiry')
    expect(flow.counters.challenge).toBe(2)
    expect(flow.counters.token).toBe(1)
    expect(harness.auth.state()).toBe('ready')
  })

  it('stops after a second auth.expired and never loops', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      tokenResponse: () => errorResponse('auth.expired', 'still expired', 401),
    })
    await pairWithFlow(harness, flow)

    await expect(harness.auth.ensureToken()).rejects.toMatchObject({
      code: 'auth.expired',
    })
    expect(flow.counters.challenge).toBe(2)
    expect(flow.counters.token).toBe(2)
    expect(harness.router.requests.filter((entry) => entry.url === '/api/auth/token'))
      .toHaveLength(2)
    expect(harness.auth.state()).toBe('error')
    expect(harness.tokenStore.get()).toBeUndefined()
  })

  it('does not auto-retry auth.rate_limited or auth.failed', async () => {
    const cases = [
      { status: 429, code: 'auth.rate_limited', retryable: true },
      { status: 401, code: 'auth.failed', retryable: false },
    ]
    for (const entry of cases) {
      const clock = createClock()
      const harness = createHarness({ clock })
      const flow = createAuthFlow(clock, {
        tokenResponse: () =>
          errorResponse(entry.code, `server ${entry.code}`, entry.status, {
            retryable: entry.retryable,
          }),
      })
      await pairWithFlow(harness, flow)

      const error = await rejection(() => harness.auth.ensureToken())
      expect(error).toMatchObject({
        code: entry.code,
        retryable: entry.retryable,
      })
      expect(flow.counters.challenge).toBe(1)
      expect(flow.counters.token).toBe(1)
      expect(harness.router.requests.filter((entry) => entry.url === '/api/auth/token'))
        .toHaveLength(1)
      expect(harness.auth.state()).toBe('error')
      expect(harness.tokenStore.get()).toBeUndefined()
    }
  })

  it('marks revoked, clears the cached token and stops on auth.revoked', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      tokenResponse: () => errorResponse('auth.revoked', 'device revoked', 403),
    })
    await pairWithFlow(harness, flow)
    harness.tokenStore.set({ token: 'stale', expiresAtMs: clock.now() - 1 })

    await expect(harness.auth.ensureToken()).rejects.toMatchObject({
      code: 'auth.revoked',
    })
    expect(harness.auth.state()).toBe('revoked')
    expect(harness.tokenStore.get()).toBeUndefined()

    const requestCount = harness.router.requests.length
    await expect(harness.auth.ensureToken()).rejects.toMatchObject({
      code: 'auth.revoked',
    })
    expect(harness.router.requests).toHaveLength(requestCount)
  })

  it('fails locally with client.not_paired and sends no request', async () => {
    const harness = createHarness()
    const error = await rejection(() => harness.auth.ensureToken())
    expect(error).toMatchObject({ code: AUTH_ERROR_CODES.notPaired })
    expect(harness.router.requests).toHaveLength(0)
    expect(harness.auth.state()).toBe('unpaired')
    expect(harness.auth.readDeviceId()).toBeUndefined()
  })

  it('drops a deviceId whose key is missing and reports client.not_paired', async () => {
    const harness = createHarness()
    await harness.deviceKeys.writeDeviceId('stale-device')
    const error = await rejection(() => harness.auth.ensureToken())
    expect(error).toMatchObject({ code: AUTH_ERROR_CODES.notPaired })
    expect(harness.router.requests).toHaveLength(0)
    expect(harness.auth.state()).toBe('unpaired')
    expect(harness.auth.readDeviceId()).toBeUndefined()
    expect(await harness.deviceKeys.readDeviceId()).toBeUndefined()
  })

  it('lazily loads the stored device after a reload and can initialize()', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      nonces: [deterministicNonce(6)],
      tokens: ['token-after-reload'],
    })
    await pairWithFlow(harness, flow)

    const reloadedStore = new BrowserDeviceKeyStore({ factory: harness.factory })
    const reloadedTokens = new MemoryTokenStore()
    const reloaded = new AuthClientImpl({
      fetch: harness.router.fetch,
      deviceKeys: reloadedStore,
      tokenStore: reloadedTokens,
      clock: clock.now,
    })
    expect(reloaded.readDeviceId()).toBeUndefined()
    expect(reloaded.state()).toBe('unpaired')

    const token = await reloaded.ensureToken()
    expect(token.token).toBe('token-after-reload')
    expect(reloaded.readDeviceId()).toBe('device-1')
    expect(reloaded.state()).toBe('ready')
    expect(flow.counters.pair).toBe(1)
    expect(flow.counters.challenge).toBe(1)
    await verifyTokenSignature(
      harness,
      deterministicNonce(6),
      flow.tokenBodies[0] as Record<string, unknown>,
    )

    const initializedStore = new BrowserDeviceKeyStore({ factory: harness.factory })
    const initialized = new AuthClientImpl({
      fetch: harness.router.fetch,
      deviceKeys: initializedStore,
      tokenStore: new MemoryTokenStore(),
      clock: clock.now,
    })
    await initialized.initialize?.()
    expect(initialized.readDeviceId()).toBe('device-1')
    expect(initialized.state()).toBe('ready')
  })

  it('rejects malformed challenge and token responses', async () => {
    const cases: Array<{
      name: string
      options: FlowOptions
      expectedChallengeCalls: number
      expectedTokenCalls: number
    }> = [
      {
        name: 'challenge without nonce',
        options: {
          challengeResponse: () => jsonResponse({ expiresAtMs: 2_000_000 }),
        },
        expectedChallengeCalls: 1,
        expectedTokenCalls: 0,
      },
      {
        name: 'challenge with padded/invalid nonce',
        options: { challengeResponse: () => jsonResponse({ nonce: 'a+b=' }) },
        expectedChallengeCalls: 1,
        expectedTokenCalls: 0,
      },
      {
        name: 'challenge with non-numeric expiresAtMs',
        options: {
          challengeResponse: () =>
            jsonResponse({ nonce: encodeBase64Url(deterministicNonce()), expiresAtMs: 'soon' }),
        },
        expectedChallengeCalls: 1,
        expectedTokenCalls: 0,
      },
      {
        name: 'token without token',
        options: {
          tokenResponse: () => jsonResponse({ expiresAtMs: 5_000_000 }),
        },
        expectedChallengeCalls: 1,
        expectedTokenCalls: 1,
      },
      {
        name: 'token without expiresAtMs',
        options: { tokenResponse: () => jsonResponse({ token: 't' }) },
        expectedChallengeCalls: 1,
        expectedTokenCalls: 1,
      },
    ]

    for (const entry of cases) {
      const clock = createClock()
      const harness = createHarness({ clock })
      const flow = createAuthFlow(clock, entry.options)
      await pairWithFlow(harness, flow)
      const error = await rejection(() => harness.auth.ensureToken())
      expect(error, entry.name).toMatchObject({ code: AUTH_ERROR_CODES.badResponse })
      expect(flow.counters.challenge, entry.name).toBe(entry.expectedChallengeCalls)
      expect(flow.counters.token, entry.name).toBe(entry.expectedTokenCalls)
      expect(harness.auth.state(), entry.name).toBe('error')
      expect(harness.tokenStore.get(), entry.name).toBeUndefined()
    }
  })

  it('turns a challenge network failure into an explicit non-retried error', async () => {
    const clock = createClock()
    const harness = createHarness({ clock })
    const flow = createAuthFlow(clock, {
      challengeResponse: () => {
        throw new TypeError('offline')
      },
    })
    await pairWithFlow(harness, flow)
    const requestCount = harness.router.requests.length
    const error = await rejection(() => harness.auth.ensureToken())
    expect(error).toMatchObject({
      code: AUTH_ERROR_CODES.network,
      retryable: true,
    })
    expect(harness.router.requests).toHaveLength(requestCount + 1)
    expect(flow.counters.challenge).toBe(1)
    expect(flow.counters.token).toBe(0)
    expect(harness.auth.state()).toBe('error')
    expect(harness.tokenStore.get()).toBeUndefined()
  })

  it('works with default adapters using global fetch and global IndexedDB', async () => {
    const factory = new IDBFactory()
    vi.stubGlobal('indexedDB', factory)
    const clock = createClock()
    const router = createRouter()
    vi.stubGlobal('fetch', router.fetch)
    const flow = createAuthFlow(clock, {
      nonces: [deterministicNonce(8)],
      tokens: ['default-token'],
    })
    router.setHandler(flow.handler)

    const auth = new AuthClientImpl({ clock: clock.now })
    await auth.pair('pair-code', 'Default Device')
    const token = await auth.ensureToken()
    expect(token.token).toBe('default-token')
    expect(auth.readDeviceId()).toBe('device-1')
    expect(auth.state()).toBe('ready')
    expect(flow.counters.challenge).toBe(1)
  })

  it('reports unavailable IndexedDB from the default constructor explicitly', async () => {
    vi.stubGlobal('indexedDB', undefined)
    const router = createRouter()
    const auth = new AuthClientImpl({ fetch: router.fetch, clock: createClock().now })
    await expect(auth.ensureToken()).rejects.toMatchObject({
      code: 'client.storage_unavailable',
    })
    expect(router.requests).toHaveLength(0)
    expect(auth.state()).toBe('error')
    expect(auth.readDeviceId()).toBeUndefined()
  })
})
