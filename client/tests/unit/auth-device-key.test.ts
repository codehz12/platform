import {
  createPublicKey,
  verify as nodeVerify,
  type JsonWebKey as NodeJsonWebKey,
} from 'node:crypto'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { IDBFactory } from 'fake-indexeddb'
import {
  BrowserDeviceKeyStore,
  DEVICE_DB_NAME,
  DEVICE_DB_VERSION,
  DEVICE_ID_RECORD,
  DEVICE_KEYPAIR_RECORD,
  DEVICE_STORE_NAME,
} from '../../src/auth/device-key'
import { decodeBase64Url, encodeBase64Url } from '../../src/auth/base64url'
import { BrowserIndexedDb } from '../../src/persistence/idb'

function nodeVerifyP1363(
  jwk: JsonWebKey,
  data: Uint8Array,
  signature: Uint8Array,
): boolean {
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

function toCryptoBuffer(bytes: Uint8Array): Uint8Array<ArrayBuffer> {
  const copy = new Uint8Array(new ArrayBuffer(bytes.byteLength))
  copy.set(bytes)
  return copy
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('base64url helpers', () => {
  it('encodes/decodes unpadded URL-safe base64', () => {
    const sample = new Uint8Array([0xfb, 0xff])
    expect(encodeBase64Url(sample)).toBe('-_8')
    expect(Array.from(decodeBase64Url('-_8'))).toEqual([0xfb, 0xff])
    expect(encodeBase64Url(new Uint8Array())).toBe('')
    expect(Array.from(decodeBase64Url(''))).toEqual([])
    expect(encodeBase64Url(new Uint8Array([0]))).toBe('AA')

    const bytes = new Uint8Array(65)
    for (let index = 0; index < bytes.length; index += 1) bytes[index] = index * 7
    expect(Array.from(decodeBase64Url(encodeBase64Url(bytes)))).toEqual(Array.from(bytes))
  })

  it('rejects padding, standard base64 and malformed lengths', () => {
    for (const bad of ['AA==', 'A', 'a+b', 'a/b', 'A A', 'AAAA=', 'abc\n']) {
      expect(() => decodeBase64Url(bad)).toThrow()
    }
  })
})

describe('BrowserDeviceKeyStore', () => {
  it('generates a non-extractable ECDSA P-256 keypair and a public-only JWK', async () => {
    const store = new BrowserDeviceKeyStore({ factory: new IDBFactory() })
    expect(await store.load()).toBeUndefined()
    expect(await store.readDeviceId()).toBeUndefined()

    const pair = await store.generate()
    expect(pair.privateKey.type).toBe('private')
    expect(pair.publicKey.type).toBe('public')
    expect(pair.privateKey.extractable).toBe(false)
    expect(pair.publicKey.extractable).toBe(true)
    expect(pair.privateKey.algorithm).toMatchObject({ name: 'ECDSA', namedCurve: 'P-256' })

    // The private key cannot be exported through WebCrypto.
    await expect(globalThis.crypto.subtle.exportKey('jwk', pair.privateKey)).rejects.toThrow()

    const jwk = await store.exportPublicKeyJwk(pair)
    expect(Object.keys(jwk).sort()).toEqual(['crv', 'kty', 'x', 'y'])
    expect(jwk).toMatchObject({ kty: 'EC', crv: 'P-256' })
    expect(jwk).not.toHaveProperty('d')
    expect(typeof jwk.x).toBe('string')
    expect(typeof jwk.y).toBe('string')

    const data = new TextEncoder().encode('platform-auth-v1\u0000nonce')
    const signature = await store.sign(pair, data)
    expect(signature).toBeInstanceOf(Uint8Array)
    expect(signature.length).toBe(64)

    const webcryptoOk = await globalThis.crypto.subtle.verify(
      { name: 'ECDSA', hash: { name: 'SHA-256' } },
      pair.publicKey,
      toCryptoBuffer(signature),
      toCryptoBuffer(data),
    )
    expect(webcryptoOk).toBe(true)
    expect(nodeVerifyP1363(jwk, data, signature)).toBe(true)
  })

  it('persists the keypair and deviceId in IndexedDB and can sign after reload', async () => {
    const factory = new IDBFactory()
    const store = new BrowserDeviceKeyStore({ factory })
    const pair = await store.generate()
    const jwk = await store.exportPublicKeyJwk(pair)
    await store.writeDeviceId('device-42')

    const data = new TextEncoder().encode('reload-check')
    const firstSignature = await store.sign(pair, data)

    const reloaded = new BrowserDeviceKeyStore({ factory })
    const loadedPair = await reloaded.load()
    expect(loadedPair).toBeDefined()
    expect(loadedPair!.privateKey.extractable).toBe(false)
    expect(await reloaded.readDeviceId()).toBe('device-42')
    expect(await reloaded.exportPublicKeyJwk(loadedPair!)).toEqual(jwk)

    const secondSignature = await reloaded.sign(loadedPair!, data)
    expect(secondSignature.length).toBe(64)
    expect(nodeVerifyP1363(jwk, data, secondSignature)).toBe(true)
    expect(
      await globalThis.crypto.subtle.verify(
        { name: 'ECDSA', hash: { name: 'SHA-256' } },
        loadedPair!.publicKey,
        toCryptoBuffer(secondSignature),
        toCryptoBuffer(data),
      ),
    ).toBe(true)
    // Both signatures are over the same bytes, so existing authorization
    // material from before the reload still verifies with the reloaded key.
    expect(nodeVerifyP1363(jwk, data, firstSignature)).toBe(true)

    await reloaded.clear()
    expect(await reloaded.load()).toBeUndefined()
    expect(await reloaded.readDeviceId()).toBeUndefined()
  })

  it('rejects corrupt or exportable stored credentials instead of using them', async () => {
    const factory = new IDBFactory()
    const db = new BrowserIndexedDb({
      name: DEVICE_DB_NAME,
      version: DEVICE_DB_VERSION,
      stores: [DEVICE_STORE_NAME],
      factory,
    })
    const store = new BrowserDeviceKeyStore({ factory })

    await db.set(DEVICE_STORE_NAME, DEVICE_KEYPAIR_RECORD, {
      privateKey: {},
      publicKey: {},
    })
    await expect(store.load()).rejects.toMatchObject({
      code: 'client.device_key_corrupt',
    })

    // An exportable private key is not acceptable device identity material.
    const exportable = await globalThis.crypto.subtle.generateKey(
      { name: 'ECDSA', namedCurve: 'P-256' },
      true,
      ['sign', 'verify'],
    )
    await db.set(DEVICE_STORE_NAME, DEVICE_KEYPAIR_RECORD, exportable)
    await expect(store.load()).rejects.toMatchObject({
      code: 'client.device_key_corrupt',
    })

    await db.set(DEVICE_STORE_NAME, DEVICE_ID_RECORD, 123)
    await expect(store.readDeviceId()).rejects.toMatchObject({
      code: 'client.device_key_corrupt',
    })
  })

  it('works with the default constructor when global indexedDB is present', async () => {
    vi.stubGlobal('indexedDB', new IDBFactory())
    const store = new BrowserDeviceKeyStore()
    const pair = await store.generate()
    expect(pair.privateKey.extractable).toBe(false)
    const loaded = await store.load()
    expect(loaded).toBeDefined()
    expect(await store.exportPublicKeyJwk(loaded!)).toEqual(
      await store.exportPublicKeyJwk(pair),
    )
  })

  it('reports unavailable IndexedDB instead of silently dropping credentials', async () => {
    vi.stubGlobal('indexedDB', undefined)
    const store = new BrowserDeviceKeyStore()
    await expect(store.load()).rejects.toMatchObject({
      code: 'client.storage_unavailable',
    })
    await expect(store.generate()).rejects.toMatchObject({
      code: 'client.storage_unavailable',
    })
    await expect(store.readDeviceId()).rejects.toMatchObject({
      code: 'client.storage_unavailable',
    })
  })

  it('reports IndexedDB unavailable through an injected wrapper as well', async () => {
    const store = new BrowserDeviceKeyStore({ factory: new IDBFactory() })
    const unavailable = new BrowserDeviceKeyStore({
      db: {
        open: async () => {
          throw new Error('no database')
        },
        get: async () => {
          throw new Error('no database')
        },
        set: async () => {
          throw new Error('no database')
        },
        delete: async () => {
          throw new Error('no database')
        },
        close: () => undefined,
      },
    })
    await expect(unavailable.load()).rejects.toMatchObject({
      code: 'client.storage_error',
    })
    // The injected good store is unaffected.
    expect(await store.load()).toBeUndefined()
  })
})
