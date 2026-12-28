import {
  PROTOCOL_ERROR_CODES,
  frameCodecError,
  type ProtocolErrorCode,
} from './errors'
import { DEFAULT_LIMITS } from './limits'
import { PROTOCOL_VERSION, type FrameMessage, type Header, type Kind, type Limits } from './types'

/**
 * Wire frame: 4-byte big-endian header length + UTF-8 JSON header + payload
 * (design/protocol/README.md §2). Mirrors the Go `pkg/protocol` Encode/Decode
 * validation order and error codes:
 *
 * - missing/zero `v` or empty/non-string `kind` -> `protocol.bad_frame`
 * - `v` other than 1 -> `protocol.version_mismatch`
 * - unknown kind -> `protocol.unsupported`
 * - oversized header/payload, bad UTF-8/JSON, trailing data -> `protocol.bad_frame`
 *
 * Kind-specific required fields (requestId, hello.auth, ...) are left to the
 * connection layer. Unknown JSON fields are preserved (ignored by consumers);
 * `ok:false` and server errors come through unchanged. The payload is opaque
 * bytes and is copied, never decoded as UTF-8.
 */

const KNOWN_KINDS: ReadonlySet<string> = new Set<Kind>([
  'hello',
  'welcome',
  'request',
  'result',
  'frame',
  'ack',
  'ping',
  'pong',
])

const encoder = new TextEncoder()
// Keep a leading BOM in the decoded string so JSON.parse rejects it like Go.
const decoder = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true })

function effectiveLimits(limits: Limits): Limits {
  return {
    ...limits,
    maxHeader: limits.maxHeader > 0 ? limits.maxHeader : DEFAULT_LIMITS.maxHeader,
    maxPayload: limits.maxPayload > 0 ? limits.maxPayload : DEFAULT_LIMITS.maxPayload,
  }
}

function badFrame(message: string, details?: Record<string, unknown>): never {
  throw frameCodecError(PROTOCOL_ERROR_CODES.badFrame, message, details)
}

function protocolFailure(
  code: ProtocolErrorCode,
  message: string,
  details?: Record<string, unknown>,
): never {
  throw frameCodecError(code, message, details)
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/**
 * Validate the two fields shared by every kind. Values arrive untyped from
 * `JSON.parse` (decode) or from callers (encode), so everything is checked
 * defensively. `v` must be an integer: the Go decoder rejects non-integers as
 * a bad frame before comparing the version.
 */
function validateEnvelope(v: unknown, kind: unknown): void {
  if (typeof v !== 'number' || !Number.isFinite(v) || !Number.isInteger(v)) {
    badFrame('header is missing a valid protocol version')
  }
  if (v === 0) {
    badFrame('header is missing protocol version')
  }
  if (v !== PROTOCOL_VERSION) {
    protocolFailure(
      PROTOCOL_ERROR_CODES.versionMismatch,
      `unsupported protocol version ${v} (want ${PROTOCOL_VERSION})`,
    )
  }
  if (typeof kind !== 'string' || kind.length === 0) {
    badFrame('header is missing kind')
  }
  if (!KNOWN_KINDS.has(kind)) {
    protocolFailure(
      PROTOCOL_ERROR_CODES.unsupported,
      `unsupported message kind ${JSON.stringify(kind)}`,
    )
  }
}

/**
 * Encode a header and optional binary payload. Returns a freshly allocated
 * frame; neither the header nor the payload is mutated, and the payload bytes
 * are copied verbatim.
 */
export function encodeFrame(
  header: Header,
  payload: Uint8Array = new Uint8Array(0),
  limits: Limits = DEFAULT_LIMITS,
): Uint8Array {
  const effective = effectiveLimits(limits)

  validateEnvelope(header.v, header.kind)

  if (!(payload instanceof Uint8Array)) {
    badFrame('payload must be a Uint8Array')
  }
  if (payload.byteLength > effective.maxPayload) {
    badFrame(
      `payload length ${payload.byteLength} exceeds maxPayload ${effective.maxPayload}`,
      { length: payload.byteLength, maxPayload: effective.maxPayload },
    )
  }

  let json: string
  try {
    const encoded = JSON.stringify(header)
    if (typeof encoded !== 'string') {
      badFrame('header is not JSON-serializable')
    }
    json = encoded
  } catch (error) {
    badFrame(`cannot encode header: ${error instanceof Error ? error.message : String(error)}`)
  }

  const headerBytes = encoder.encode(json)
  if (headerBytes.byteLength > effective.maxHeader) {
    badFrame(
      `header length ${headerBytes.byteLength} exceeds maxHeader ${effective.maxHeader}`,
      { length: headerBytes.byteLength, maxHeader: effective.maxHeader },
    )
  }
  // The length prefix is only 4 bytes; protocol limits are far below that,
  // but guard explicitly against truncation.
  if (headerBytes.byteLength > 0xffffffff) {
    badFrame('header length exceeds the 4-byte length prefix')
  }

  const frame = new Uint8Array(4 + headerBytes.byteLength + payload.byteLength)
  new DataView(frame.buffer, frame.byteOffset, 4).setUint32(0, headerBytes.byteLength, false)
  frame.set(headerBytes, 4)
  frame.set(payload, 4 + headerBytes.byteLength)
  return frame
}

/**
 * Decode one wire frame. The returned payload is a copy; header fields the
 * client does not know are carried through untouched.
 *
 * Note on numbers: the JSON header is parsed with `JSON.parse`, so integers
 * outside the IEEE-754 safe range (> 2^53 - 1) lose precision. The Go peer
 * uses `json.Decoder.UseNumber`; this client keeps the ordinary JS behavior
 * because protocol `seq`/`v` and manifest fields are small in P0. Payloads
 * are never affected.
 */
export function decodeFrame(
  data: Uint8Array,
  limits: Limits = DEFAULT_LIMITS,
): FrameMessage {
  const effective = effectiveLimits(limits)

  if (!(data instanceof Uint8Array)) {
    badFrame('frame must be a Uint8Array')
  }
  if (data.byteLength < 4) {
    badFrame('frame is shorter than the 4-byte header length prefix')
  }

  const headerLength =
    ((data[0]! << 24) | (data[1]! << 16) | (data[2]! << 8) | data[3]!) >>> 0
  if (headerLength > effective.maxHeader) {
    badFrame(
      `header length ${headerLength} exceeds maxHeader ${effective.maxHeader}`,
      { length: headerLength, maxHeader: effective.maxHeader },
    )
  }
  if (headerLength > data.byteLength - 4) {
    badFrame(
      `header length ${headerLength} exceeds remaining frame bytes ${data.byteLength - 4}`,
      { length: headerLength, available: data.byteLength - 4 },
    )
  }

  const headerEnd = 4 + headerLength
  const payloadLength = data.byteLength - headerEnd
  if (payloadLength > effective.maxPayload) {
    badFrame(
      `payload length ${payloadLength} exceeds maxPayload ${effective.maxPayload}`,
      { length: payloadLength, maxPayload: effective.maxPayload },
    )
  }

  let headerText: string
  try {
    headerText = decoder.decode(data.subarray(4, headerEnd))
  } catch {
    badFrame('header is not valid UTF-8')
  }

  let parsed: unknown
  try {
    // JSON.parse rejects trailing non-whitespace tokens (including a second
    // JSON value), matching the Go decoder's trailing-data check.
    parsed = JSON.parse(headerText)
  } catch (error) {
    badFrame(
      `invalid JSON header: ${error instanceof Error ? error.message : String(error)}`,
    )
  }

  if (!isRecord(parsed)) {
    badFrame('header is not a JSON object')
  }

  validateEnvelope(parsed.v, parsed.kind)

  const payload = data.slice(headerEnd)
  return { header: parsed as unknown as Header, payload }
}
