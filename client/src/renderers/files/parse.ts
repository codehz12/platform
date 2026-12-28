import { isSafeRelativePath, isValidSegment } from './paths'

/**
 * Renderer-local validation of `fs.v1` JSON results. The Shell passes the
 * connection outcome straight through, so the files Renderer treats server
 * data as untrusted input: malformed results become a visible error, never an
 * uncaught exception or a DOM injection.
 */

export type FsEntryKind = 'file' | 'dir' | 'symlink' | 'other'

export interface FsEntry {
  name: string
  kind: FsEntryKind
  /** Present only for `kind: 'file'`. */
  size?: number
  mtimeMs?: number
}

export interface FsListResult {
  path: string
  entries: FsEntry[]
  nextCursor: string | null
}

export interface FsUploadResultInfo {
  uploadId: string
  path?: string
  offset: number
  size: number
}

export interface FsDownloadResultInfo {
  path?: string
  size: number
  mtimeMs: number
}

export type FsParseErrorCode =
  | 'invalid_result'
  | 'invalid_path'
  | 'invalid_entry'
  | 'invalid_cursor'
  | 'invalid_upload'
  | 'invalid_download'

export class FsResultParseError extends Error {
  readonly code: FsParseErrorCode

  constructor(code: FsParseErrorCode, message: string) {
    super(message)
    this.name = 'FsResultParseError'
    this.code = code
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function recordOf(value: unknown, code: FsParseErrorCode, what: string): Record<string, unknown> {
  if (!isRecord(value)) {
    throw new FsResultParseError(code, `${what} 返回格式异常：result 不是对象`)
  }
  return value
}

function requireString(
  record: Record<string, unknown>,
  key: string,
  code: FsParseErrorCode,
  what: string,
): string {
  const value = record[key]
  if (typeof value !== 'string') {
    throw new FsResultParseError(code, `${what} 返回格式异常：缺少字符串字段 ${key}`)
  }
  return value
}

function optionalString(
  record: Record<string, unknown>,
  key: string,
  code: FsParseErrorCode,
  what: string,
): string | undefined {
  const value = record[key]
  if (value === undefined) return undefined
  if (typeof value !== 'string') {
    throw new FsResultParseError(code, `${what} 返回格式异常：字段 ${key} 不是字符串`)
  }
  return value
}

function requireNonNegativeSafeInteger(
  record: Record<string, unknown>,
  key: string,
  code: FsParseErrorCode,
  what: string,
): number {
  const value = record[key]
  if (
    typeof value !== 'number' ||
    !Number.isSafeInteger(value) ||
    value < 0
  ) {
    throw new FsResultParseError(
      code,
      `${what} 返回格式异常：字段 ${key} 必须是非负整数`,
    )
  }
  return value
}

function optionalFiniteNumber(
  record: Record<string, unknown>,
  key: string,
  code: FsParseErrorCode,
  what: string,
): number | undefined {
  const value = record[key]
  if (value === undefined) return undefined
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    throw new FsResultParseError(code, `${what} 返回格式异常：字段 ${key} 不是有效数字`)
  }
  return value
}

const ENTRY_KINDS: readonly FsEntryKind[] = ['file', 'dir', 'symlink', 'other']

function parseEntry(value: unknown, index: number, what: string): FsEntry {
  const field = `entries[${index}]`
  if (!isRecord(value)) {
    throw new FsResultParseError('invalid_entry', `${what} 返回格式异常：${field} 不是对象`)
  }
  const name = value.name
  if (typeof name !== 'string' || !isValidSegment(name)) {
    throw new FsResultParseError(
      'invalid_entry',
      `${what} 返回格式异常：${field}.name 不是合法的单段名称`,
    )
  }
  const kind = value.kind
  if (typeof kind !== 'string' || !ENTRY_KINDS.includes(kind as FsEntryKind)) {
    throw new FsResultParseError(
      'invalid_entry',
      `${what} 返回格式异常：${field}.kind 不是 file/dir/symlink/other`,
    )
  }
  const entry: FsEntry = { name, kind: kind as FsEntryKind }
  const mtimeMs = optionalFiniteNumber(value, 'mtimeMs', 'invalid_entry', what)
  if (mtimeMs !== undefined) entry.mtimeMs = mtimeMs
  if (kind === 'file') {
    if (value.size !== undefined) {
      const size = value.size
      if (typeof size !== 'number' || !Number.isSafeInteger(size) || size < 0) {
        throw new FsResultParseError(
          'invalid_entry',
          `${what} 返回格式异常：${field}.size 必须是非负整数`,
        )
      }
      entry.size = size
    }
  }
  return entry
}

/** Parses/validates a `fs.v1/list` result. */
export function parseListResult(result: unknown): FsListResult {
  const what = 'fs.v1/list'
  const record = recordOf(result, 'invalid_result', what)
  const path = requireString(record, 'path', 'invalid_path', what)
  if (!isSafeRelativePath(path)) {
    throw new FsResultParseError(
      'invalid_path',
      `${what} 返回格式异常：path 不是安全的工作区相对路径`,
    )
  }
  const entriesRaw = record.entries
  if (!Array.isArray(entriesRaw)) {
    throw new FsResultParseError('invalid_result', `${what} 返回格式异常：entries 不是数组`)
  }
  const entries = entriesRaw.map((value, index) => parseEntry(value, index, what))

  let nextCursor: string | null = null
  const cursorRaw = record.nextCursor
  if (cursorRaw !== undefined && cursorRaw !== null) {
    if (typeof cursorRaw !== 'string') {
      throw new FsResultParseError(
        'invalid_cursor',
        `${what} 返回格式异常：nextCursor 必须是字符串或 null`,
      )
    }
    // An empty cursor cannot advance pagination; treat it like "no more".
    nextCursor = cursorRaw.length > 0 ? cursorRaw : null
  }

  return { path, entries, nextCursor }
}

/** Parses/validates a `fs.v1/upload` result (streams are checked by caller). */
export function parseUploadResult(result: unknown): FsUploadResultInfo {
  const what = 'fs.v1/upload'
  const record = recordOf(result, 'invalid_upload', what)
  const uploadId = requireString(record, 'uploadId', 'invalid_upload', what)
  if (uploadId.length === 0) {
    throw new FsResultParseError('invalid_upload', `${what} 返回格式异常：uploadId 为空`)
  }
  const offset = requireNonNegativeSafeInteger(record, 'offset', 'invalid_upload', what)
  const size = requireNonNegativeSafeInteger(record, 'size', 'invalid_upload', what)
  if (offset > size) {
    throw new FsResultParseError('invalid_upload', `${what} 返回格式异常：offset 大于 size`)
  }
  const path = optionalString(record, 'path', 'invalid_upload', what)
  return { uploadId, ...(path !== undefined ? { path } : {}), offset, size }
}

/** Parses/validates a `fs.v1/download` result (streams are checked by caller). */
export function parseDownloadResult(result: unknown): FsDownloadResultInfo {
  const what = 'fs.v1/download'
  const record = recordOf(result, 'invalid_download', what)
  const size = requireNonNegativeSafeInteger(record, 'size', 'invalid_download', what)
  const mtimeMs = requireFiniteNumber(record, 'mtimeMs', 'invalid_download', what)
  const path = optionalString(record, 'path', 'invalid_download', what)
  return { ...(path !== undefined ? { path } : {}), size, mtimeMs }
}

function requireFiniteNumber(
  record: Record<string, unknown>,
  key: string,
  code: FsParseErrorCode,
  what: string,
): number {
  const value = record[key]
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    throw new FsResultParseError(code, `${what} 返回格式异常：缺少数字字段 ${key}`)
  }
  return value
}
