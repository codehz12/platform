import type { FsEntryKind } from './parse'

/** Human-readable labels for `fs.v1` entry kinds. */
export const ENTRY_KIND_LABELS: Record<FsEntryKind, string> = {
  file: '文件',
  dir: '目录',
  symlink: '符号链接',
  other: '其他',
}

export function formatEntryKind(kind: FsEntryKind): string {
  return ENTRY_KIND_LABELS[kind]
}

/** Byte size with binary units; only used for `kind: 'file'` entries. */
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '—'
  if (bytes < 1024) return `${Math.trunc(bytes)} B`
  const units = ['KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let value = bytes
  let unit = -1
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit += 1
  }
  const digits = value >= 100 ? 0 : value >= 10 ? 1 : 2
  return `${value.toFixed(digits)} ${units[unit]}`
}

function pad2(value: number): string {
  return String(value).padStart(2, '0')
}

/**
 * Formats an mtime in the browser's local timezone as `YYYY-MM-DD HH:mm`.
 * (The work item asks for local time; seconds are not needed for a file list.)
 */
export function formatLocalTime(ms: number): string {
  const date = new Date(ms)
  if (Number.isNaN(date.getTime())) return '—'
  return `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(
    date.getDate(),
  )} ${pad2(date.getHours())}:${pad2(date.getMinutes())}`
}

/** Readable labels for the capability error codes the Renderer surfaces. */
export const FS_ERROR_LABELS: Record<string, string> = {
  'fs.invalid_path': '路径无效',
  'fs.outside_root': '路径超出工作区根',
  'fs.invalid_argument': '参数无效',
  'fs.invalid_cursor': '分页游标无效',
  'fs.not_found': '路径不存在',
  'fs.exists': '目标已存在',
  'fs.not_dir': '路径不是目录',
  'fs.is_dir': '目标是一个目录',
  'fs.not_empty': '目录非空',
  'fs.permission_denied': '没有权限',
  'fs.conflict': '目标冲突',
  'fs.not_supported': '不支持该类型',
  'fs.too_large': '内容过大',
  'fs.io': '文件系统 I/O 错误',
  'fs.upload_not_found': '上传已失效',
  'fs.upload_mismatch': '上传参数不一致',
  'fs.size_mismatch': '大小不一致',
  'fs.hash_mismatch': '校验失败',
  'client.not_connected': '连接未就绪',
  'client.connection_lost': '连接已断开',
  'client.timeout': '请求超时',
  'client.protocol_error': '协议错误',
  'client.tls': 'TLS 连接失败',
  'instance.not_found': '文件实例不存在',
  'instance.stopped': '文件实例已停止',
  'host.unavailable': '宿主功能不可用',
  'host.permission_denied': '宿主权限被拒绝',
}

/** The `code` of a ProtoError/ClientError-shaped value, when present. */
export function errorCodeOf(error: unknown): string | undefined {
  if (typeof error !== 'object' || error === null) return undefined
  const code = (error as { code?: unknown }).code
  return typeof code === 'string' && code.length > 0 ? code : undefined
}

export function messageOf(error: unknown): string {
  if (typeof error === 'string') return error
  if (typeof error === 'object' && error !== null) {
    const message = (error as { message?: unknown }).message
    if (typeof message === 'string') return message
  }
  return ''
}

/**
 * Readable, safe text for an error. Server `message` is included as plain
 * text (callers put it in textContent); the code is always shown so failures
 * are not swallowed. Never returns HTML.
 */
export function describeFsError(error: unknown): string {
  const code = errorCodeOf(error)
  const message = messageOf(error)
  if (code !== undefined) {
    const label = FS_ERROR_LABELS[code] ?? '操作失败'
    return message.length > 0 ? `${label}（${code}）：${message}` : `${label}（${code}）`
  }
  if (message.length > 0) return message
  return '操作失败'
}

export function isErrorCode(error: unknown, code: string): boolean {
  return errorCodeOf(error) === code
}

export function isAbortError(error: unknown): boolean {
  return error instanceof Error && error.name === 'TransferAborted'
}
