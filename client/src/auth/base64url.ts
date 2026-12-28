/**
 * Strict, unpadded base64url helpers (RFC 4648 §5) used for challenge nonces,
 * ECDSA P1363 signatures and public JWK coordinates.
 *
 * Kept local so the auth module does not depend on Buffer (unavailable in the
 * browser) or on the looser `atob`/`btoa` implementations (which accept
 * standard base64 and padding).
 */

const ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_'

/** Encodes bytes as unpadded base64url. */
export function encodeBase64Url(bytes: Uint8Array): string {
  let out = ''
  for (let index = 0; index < bytes.length; index += 3) {
    const b0 = bytes[index] as number
    const hasB1 = index + 1 < bytes.length
    const hasB2 = index + 2 < bytes.length
    const b1 = hasB1 ? (bytes[index + 1] as number) : 0
    const b2 = hasB2 ? (bytes[index + 2] as number) : 0

    out += ALPHABET[b0 >> 2] as string
    out += ALPHABET[((b0 & 0x03) << 4) | (b1 >> 4)] as string
    if (hasB1) out += ALPHABET[((b1 & 0x0f) << 2) | (b2 >> 6)] as string
    if (hasB2) out += ALPHABET[b2 & 0x3f] as string
  }
  return out
}

/**
 * Decodes unpadded base64url. Rejects padding ('='), standard-base64
 * characters ('+'/'/'), whitespace and impossible lengths.
 */
export function decodeBase64Url(text: string): Uint8Array {
  if (typeof text !== 'string') {
    throw new TypeError('base64url input must be a string')
  }
  const length = text.length
  if (length % 4 === 1) {
    throw new Error('invalid base64url length')
  }
  const output = new Uint8Array(Math.floor((length * 3) / 4))
  let buffer = 0
  let bits = 0
  let written = 0

  for (let index = 0; index < length; index += 1) {
    const code = text.charCodeAt(index)
    let value: number
    if (code >= 0x41 && code <= 0x5a) {
      value = code - 0x41
    } else if (code >= 0x61 && code <= 0x7a) {
      value = code - 0x61 + 26
    } else if (code >= 0x30 && code <= 0x39) {
      value = code - 0x30 + 52
    } else if (code === 0x2d) {
      value = 62
    } else if (code === 0x5f) {
      value = 63
    } else {
      throw new Error('invalid base64url character')
    }
    buffer = (buffer << 6) | value
    bits += 6
    if (bits >= 8) {
      bits -= 8
      output[written] = (buffer >> bits) & 0xff
      written += 1
    }
  }
  return output.slice(0, written)
}
