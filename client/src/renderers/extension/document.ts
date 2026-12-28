/** Declarative extension document limits (frozen P1g schema). */
export const MAX_EXTENSION_BLOCKS = 200
export const MAX_EXTENSION_STRING = 8192
export const MAX_EXTENSION_LIST_ITEMS = 500
export const MAX_EXTENSION_COLUMNS = 32
export const MAX_EXTENSION_ROWS = 500

export type ExtensionStatusTone = 'info' | 'error' | 'warn'

export type ExtensionDeclarativeBlock =
  | { type: 'heading'; text: string }
  | { type: 'text'; text: string }
  | { type: 'list'; items: string[] }
  | { type: 'table'; columns: string[]; rows: string[][] }
  | { type: 'status'; text: string; tone: ExtensionStatusTone }
  | { type: 'button'; label: string; action: { type: 'copyText'; text: string } }

export interface ExtensionDeclarativeDocument {
  title?: string
  blocks: ExtensionDeclarativeBlock[]
}

export class ExtensionDocumentError extends Error {
  constructor() {
    super('invalid extension document')
    this.name = 'ExtensionDocumentError'
  }
}

function invalid(): never {
  throw new ExtensionDocumentError()
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function readString(value: unknown, options: { nonEmpty?: boolean } = {}): string {
  if (typeof value !== 'string' || value.length > MAX_EXTENSION_STRING) invalid()
  if (options.nonEmpty === true && value.length === 0) invalid()
  return value
}

function readRecord(value: unknown): Record<string, unknown> {
  if (!isRecord(value)) invalid()
  return value
}

function readArray(value: unknown): unknown[] {
  if (!Array.isArray(value)) invalid()
  return value
}

function readStringArray(value: unknown, maxItems: number): string[] {
  const raw = readArray(value)
  if (raw.length > maxItems) invalid()
  return raw.map((item) => readString(item))
}

/**
 * Parses and validates a declarative extension document. The P1 schema is
 * intentionally small and strict: unknown block or action types are rejected,
 * as is oversized/untyped data. The caller renders the returned model with
 * DOM text nodes only; this function never executes or interprets markup.
 */
export function parseExtensionDocument(raw: string): ExtensionDeclarativeDocument {
  let value: unknown
  try {
    value = JSON.parse(raw)
  } catch {
    invalid()
  }
  const doc = readRecord(value)
  if (doc.schemaVersion !== 1) invalid()

  let title: string | undefined
  if (doc.title !== undefined) {
    title = readString(doc.title)
  }

  const rawBlocks = readArray(doc.blocks)
  if (rawBlocks.length > MAX_EXTENSION_BLOCKS) invalid()
  const blocks = rawBlocks.map((rawBlock): ExtensionDeclarativeBlock => {
    const block = readRecord(rawBlock)
    const type = readString(block.type, { nonEmpty: true })
    switch (type) {
      case 'heading':
        return { type, text: readString(block.text) }
      case 'text':
        return { type, text: readString(block.text) }
      case 'list':
        return { type, items: readStringArray(block.items, MAX_EXTENSION_LIST_ITEMS) }
      case 'table': {
        const columns = readStringArray(block.columns, MAX_EXTENSION_COLUMNS)
        const rawRows = readArray(block.rows)
        if (rawRows.length > MAX_EXTENSION_ROWS) invalid()
        const rows = rawRows.map((rawRow): string[] => {
          const row = readArray(rawRow)
          if (row.length !== columns.length) invalid()
          return row.map((cell) => readString(cell))
        })
        return { type, columns, rows }
      }
      case 'status': {
        const text = readString(block.text)
        let tone: ExtensionStatusTone = 'info'
        if (block.tone !== undefined) {
          if (block.tone !== 'info' && block.tone !== 'error' && block.tone !== 'warn') {
            invalid()
          }
          tone = block.tone
        }
        return { type, text, tone }
      }
      case 'button': {
        const label = readString(block.label)
        const action = readRecord(block.action)
        const actionType = readString(action.type, { nonEmpty: true })
        if (actionType !== 'copyText') invalid()
        return {
          type,
          label,
          action: { type: actionType, text: readString(action.text) },
        }
      }
      default:
        invalid()
    }
  })

  return {
    ...(title !== undefined ? { title } : {}),
    blocks,
  }
}
