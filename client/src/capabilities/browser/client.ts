import {
  isRecord,
  protocolError,
  requireArray,
  requireBoolean,
  requireRecordValue,
  requireResult,
  requireString,
} from '../result'

export const BROWSER_CAPABILITY = 'browser.v1' as const

/** Fallback viewport (CSS px) used before the first snapshot arrives. */
export const BROWSER_VIEWPORT_WIDTH = 412
export const BROWSER_VIEWPORT_HEIGHT = 732

/** Inclusive integer bounds accepted by the `resize` operation (CSS px). */
export const BROWSER_MIN_WIDTH = 240
export const BROWSER_MAX_WIDTH = 1024
export const BROWSER_MIN_HEIGHT = 240
export const BROWSER_MAX_HEIGHT = 1600

/** Maximum number of elements the server returns in one snapshot. */
export const BROWSER_MAX_ELEMENTS = 80
/** Protocol payload limit for a JPEG snapshot. */
export const BROWSER_MAX_SCREENSHOT_BYTES = 60 * 1024
/** Maximum URL accepted by open/navigate. */
export const BROWSER_MAX_URL_LENGTH = 8192
/** Maximum text accepted by type. */
export const BROWSER_MAX_TEXT_LENGTH = 4096
/** Inclusive scroll delta range accepted by scroll. */
export const BROWSER_MAX_SCROLL = 2000

export const BROWSER_KEYS = [
  'Enter',
  'Backspace',
  'Tab',
  'Escape',
  'ArrowUp',
  'ArrowDown',
  'ArrowLeft',
  'ArrowRight',
  'Home',
  'End',
] as const

export type BrowserKey = (typeof BROWSER_KEYS)[number]

export interface BrowserElement {
  id: number
  tag: string
  role: string
  name: string
  x: number
  y: number
  width: number
  height: number
}

export interface BrowserSnapshot {
  url: string
  title: string
  width: number
  height: number
  elements: BrowserElement[]
  elementsTruncated: boolean
  screenshot: Uint8Array
}

export interface BrowserCloseResult {
  closed: true
}

/**
 * Narrow request surface used by the Renderer and tests. It matches the
 * Connection/ViewHost outcome shape (a JSON result plus optional binary
 * payload) without depending on transport or renderer types.
 */
export interface BrowserRequester {
  request(
    capability: string,
    op: string,
    init?: { params?: Record<string, unknown> },
  ): Promise<{ result: unknown; payload?: Uint8Array }>
}

const KNOWN_SNAPSHOT_KEYS = [
  'url',
  'title',
  'width',
  'height',
  'elements',
  'elementsTruncated',
] as const

const KNOWN_ELEMENT_KEYS = [
  'id',
  'tag',
  'role',
  'name',
  'x',
  'y',
  'width',
  'height',
] as const

const KEY_SET = new Set<string>(BROWSER_KEYS)

export function isBrowserHttpUrl(value: string): boolean {
  if (
    typeof value !== 'string' ||
    value.length === 0 ||
    value.length > BROWSER_MAX_URL_LENGTH
  ) {
    return false
  }
  let url: URL
  try {
    url = new URL(value)
  } catch {
    return false
  }
  return (url.protocol === 'http:' || url.protocol === 'https:') && url.hostname !== ''
}

export function isBrowserKey(value: string): value is BrowserKey {
  return typeof value === 'string' && KEY_SET.has(value)
}

function assertKnownKeys(
  value: Record<string, unknown>,
  allowed: readonly string[],
  operation: string,
  field: string,
): void {
  const known = new Set(allowed)
  for (const key of Object.keys(value)) {
    if (!known.has(key)) {
      protocolError(operation, `result field "${field}.${key}" is not recognized`, {
        field: `${field}.${key}`,
      })
    }
  }
}

function requireInteger(
  value: unknown,
  operation: string,
  field: string,
  minimum: number,
  maximum: number,
): number {
  if (
    typeof value !== 'number' ||
    !Number.isFinite(value) ||
    !Number.isInteger(value) ||
    value < minimum ||
    value > maximum
  ) {
    protocolError(operation, `result field "${field}" must be an integer in range`, {
      field,
    })
  }
  return value
}

function requireFiniteNumber(
  value: unknown,
  operation: string,
  field: string,
  minimum: number,
  maximum: number,
): number {
  if (
    typeof value !== 'number' ||
    !Number.isFinite(value) ||
    value < minimum ||
    value > maximum
  ) {
    protocolError(operation, `result field "${field}" must be a finite number in range`, {
      field,
    })
  }
  return value
}

function parseElement(
  value: unknown,
  operation: string,
  field: string,
): BrowserElement {
  const item = requireRecordValue(value, operation, field)
  assertKnownKeys(item, KNOWN_ELEMENT_KEYS, operation, field)
  // The id is only used to key the DOM list; a positive integer is required.
  const idValue = item.id
  if (
    typeof idValue !== 'number' ||
    !Number.isFinite(idValue) ||
    !Number.isInteger(idValue) ||
    idValue < 1
  ) {
    protocolError(operation, `result field "${field}.id" must be a positive integer`, {
      field: `${field}.id`,
    })
  }
  return {
    id: idValue,
    tag: requireString(item, 'tag', operation, {
      field: `${field}.tag`,
      nonEmpty: true,
    }),
    role: requireString(item, 'role', operation, {
      field: `${field}.role`,
      nonEmpty: true,
    }),
    name: requireString(item, 'name', operation, { field: `${field}.name` }),
    x: requireFiniteNumber(item.x, operation, `${field}.x`, -1_000_000, 1_000_000),
    y: requireFiniteNumber(item.y, operation, `${field}.y`, -1_000_000, 1_000_000),
    width: requireFiniteNumber(item.width, operation, `${field}.width`, 0, 1_000_000),
    height: requireFiniteNumber(item.height, operation, `${field}.height`, 0, 1_000_000),
  }
}

function parseSnapshotResult(result: Record<string, unknown>, operation: string): Omit<BrowserSnapshot, 'screenshot'> {
  assertKnownKeys(result, KNOWN_SNAPSHOT_KEYS, operation, 'result')
  const url = requireString(result, 'url', operation, { field: 'url', nonEmpty: true })
  const title = requireString(result, 'title', operation, { field: 'title' })
  const width = requireInteger(result.width, operation, 'width', 1, 10_000)
  const height = requireInteger(result.height, operation, 'height', 1, 10_000)
  const rawElements = requireArray(result, 'elements', operation)
  if (rawElements.length > BROWSER_MAX_ELEMENTS) {
    protocolError(operation, 'result field "elements" exceeds the server limit', {
      field: 'elements',
    })
  }
  const elements = rawElements.map((value, index) =>
    parseElement(value, operation, `elements[${index}]`),
  )
  const elementsTruncated = requireBoolean(
    result,
    'elementsTruncated',
    operation,
    'elementsTruncated',
  )
  return { url, title, width, height, elements, elementsTruncated }
}

function requireScreenshotPayload(
  outcome: Record<string, unknown>,
  operation: string,
): Uint8Array {
  const payload = outcome.payload
  if (!(payload instanceof Uint8Array)) {
    protocolError(operation, 'snapshot payload must be a non-empty Uint8Array', {
      field: 'payload',
    })
  }
  if (payload.byteLength === 0) {
    protocolError(operation, 'snapshot payload must not be empty', { field: 'payload' })
  }
  if (payload.byteLength > BROWSER_MAX_SCREENSHOT_BYTES) {
    protocolError(operation, 'snapshot payload exceeds the protocol limit', {
      field: 'payload',
    })
  }
  return payload
}

function parseSnapshotOutcome(outcome: unknown, operation: string): BrowserSnapshot {
  if (!isRecord(outcome)) {
    protocolError(operation, 'request outcome must be an object')
  }
  const result = requireResult(outcome, operation)
  const snapshot = parseSnapshotResult(result, operation)
  const screenshot = requireScreenshotPayload(outcome, operation)
  return { ...snapshot, screenshot }
}

function parseCloseOutcome(outcome: unknown, operation: string): BrowserCloseResult {
  if (!isRecord(outcome)) {
    protocolError(operation, 'request outcome must be an object')
  }
  const result = requireResult(outcome, operation)
  assertKnownKeys(result, ['closed'], operation, 'result')
  if (result.closed !== true) {
    protocolError(operation, 'result field "closed" must be true', { field: 'closed' })
  }
  // close returns no screenshot; a non-empty payload violates the contract.
  const payload = outcome.payload
  if (payload !== undefined) {
    if (!(payload instanceof Uint8Array)) {
      protocolError(operation, 'close payload must be absent', { field: 'payload' })
    }
    if (payload.byteLength > 0) {
      protocolError(operation, 'close result must not include a payload', {
        field: 'payload',
      })
    }
  }
  return { closed: true }
}

function validateUrl(value: unknown, operation: string): string {
  if (typeof value !== 'string' || !isBrowserHttpUrl(value)) {
    protocolError(operation, 'url must be an http/https URL', { field: 'url' })
  }
  return value
}

function requireCoordinate(
  value: unknown,
  operation: string,
  field: string,
  maximum: number,
): number {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0 || value > maximum) {
    protocolError(operation, `${field} must be a finite coordinate inside the viewport`, {
      field,
    })
  }
  return value
}

function requireViewportDimension(
  value: unknown,
  operation: string,
  field: string,
  minimum: number,
  maximum: number,
): number {
  if (
    typeof value !== 'number' ||
    !Number.isFinite(value) ||
    !Number.isInteger(value) ||
    value < minimum ||
    value > maximum
  ) {
    protocolError(operation, `${field} must be an integer between ${minimum} and ${maximum}`, {
      field,
    })
  }
  return value
}

/**
 * Typed client for the platform-reserved `browser.v1` capability. It wraps a
 * single server-side browser session keyed by the View id (injected by the
 * Shell), strictly validates snapshot metadata and keeps the JPEG screenshot
 * as raw bytes; it never trusts server strings as markup.
 */
export class BrowserClient {
  protected readonly connection: BrowserRequester
  /**
   * Viewport of the most recent snapshot. Click validation uses this so a
   * resized viewport (up to the protocol bounds) accepts coordinates outside
   * the 412x732 default.
   */
  private viewportWidth = BROWSER_VIEWPORT_WIDTH
  private viewportHeight = BROWSER_VIEWPORT_HEIGHT

  constructor(connection: BrowserRequester) {
    this.connection = connection
  }

  private async snapshotOp(
    op: string,
    init?: { params?: Record<string, unknown> },
  ): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/${op}`
    const outcome = await this.connection.request(BROWSER_CAPABILITY, op, init)
    const snapshot = parseSnapshotOutcome(outcome, operation)
    this.viewportWidth = snapshot.width
    this.viewportHeight = snapshot.height
    return snapshot
  }

  async open(url?: string): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/open`
    if (url === undefined) return this.snapshotOp('open')
    return this.snapshotOp('open', { params: { url: validateUrl(url, operation) } })
  }

  async navigate(url: string): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/navigate`
    return this.snapshotOp('navigate', { params: { url: validateUrl(url, operation) } })
  }

  async snapshot(): Promise<BrowserSnapshot> {
    return this.snapshotOp('snapshot')
  }

  /**
   * Resize the server-side viewport. The response is a normal snapshot whose
   * width/height must match the new viewport; the screenshot is parsed with
   * the same strict metadata/binary checks as every other snapshot op.
   */
  async resize(width: number, height: number): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/resize`
    return this.snapshotOp('resize', {
      params: {
        width: requireViewportDimension(
          width,
          operation,
          'width',
          BROWSER_MIN_WIDTH,
          BROWSER_MAX_WIDTH,
        ),
        height: requireViewportDimension(
          height,
          operation,
          'height',
          BROWSER_MIN_HEIGHT,
          BROWSER_MAX_HEIGHT,
        ),
      },
    })
  }

  async click(x: number, y: number): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/click`
    return this.snapshotOp('click', {
      params: {
        x: requireCoordinate(x, operation, 'x', this.viewportWidth),
        y: requireCoordinate(y, operation, 'y', this.viewportHeight),
      },
    })
  }

  async type(text: string): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/type`
    if (typeof text !== 'string' || text.length > BROWSER_MAX_TEXT_LENGTH) {
      protocolError(operation, 'text must be a string of at most 4096 characters', {
        field: 'text',
      })
    }
    return this.snapshotOp('type', { params: { text } })
  }

  async key(key: string): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/key`
    if (!isBrowserKey(key)) {
      protocolError(operation, 'key is not supported', { field: 'key' })
    }
    return this.snapshotOp('key', { params: { key } })
  }

  async scroll(dy: number): Promise<BrowserSnapshot> {
    const operation = `${BROWSER_CAPABILITY}/scroll`
    if (
      typeof dy !== 'number' ||
      !Number.isFinite(dy) ||
      !Number.isInteger(dy) ||
      Math.abs(dy) > BROWSER_MAX_SCROLL
    ) {
      protocolError(operation, 'dy must be an integer between -2000 and 2000', {
        field: 'dy',
      })
    }
    return this.snapshotOp('scroll', { params: { dy } })
  }

  async back(): Promise<BrowserSnapshot> {
    return this.snapshotOp('back')
  }

  async forward(): Promise<BrowserSnapshot> {
    return this.snapshotOp('forward')
  }

  async reload(): Promise<BrowserSnapshot> {
    return this.snapshotOp('reload')
  }

  async close(): Promise<BrowserCloseResult> {
    const operation = `${BROWSER_CAPABILITY}/close`
    const outcome = await this.connection.request(BROWSER_CAPABILITY, 'close')
    return parseCloseOutcome(outcome, operation)
  }
}
