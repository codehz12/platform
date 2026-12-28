/**
 * Minimal WebCrypto SHA-256 helper used for per-chunk `fs.chunk` digests
 * (design/capabilities/fs/streams.md). The Renderer never stores credentials;
 * this only hashes payload bytes in memory.
 */

export interface SubtleCryptoLike {
  digest(algorithm: string, data: Uint8Array): Promise<ArrayBuffer>
}

export interface CryptoLike {
  readonly subtle?: SubtleCryptoLike | null
}

/** Lowercase hex encoding (64 characters for SHA-256). */
export function toHex(bytes: Uint8Array): string {
  let out = ''
  for (let index = 0; index < bytes.length; index += 1) {
    out += bytes[index].toString(16).padStart(2, '0')
  }
  return out
}

/**
 * Computes the lowercase SHA-256 hex digest of `data`.
 *
 * `cryptoImpl` is injectable for tests (the browser uses `globalThis.crypto`).
 * The input is copied into a fresh ArrayBuffer-backed view so callers may
 * reuse their buffer and so TypeScript/lib.dom see a plain BufferSource.
 */
export async function sha256Hex(
  data: Uint8Array,
  cryptoImpl: CryptoLike | null | undefined,
): Promise<string> {
  const subtle = cryptoImpl?.subtle
  if (!subtle || typeof subtle.digest !== 'function') {
    throw new Error('WebCrypto SHA-256 is unavailable (crypto.subtle)')
  }
  const input = new Uint8Array(data.byteLength)
  input.set(data)
  const digest = await subtle.digest('SHA-256', input)
  return toHex(new Uint8Array(digest))
}
