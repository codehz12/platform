import {
  isRecord,
  protocolError,
  requireArray,
  requireBoolean,
  requireRecordValue,
  requireResult,
  requireString,
} from '../result'

/** Platform-reserved capability for server-side URL download tasks. */
export const WEBTASK_CAPABILITY = 'webtask.v1' as const

/** Maximum URL length accepted by probe/download (mirrors browser.v1). */
export const WEBTASK_MAX_URL_LENGTH = 8192

export const WEBTASK_JOB_STATES = [
  'queued',
  'running',
  'succeeded',
  'failed',
  'canceled',
] as const

export type WebtaskJobState = (typeof WEBTASK_JOB_STATES)[number]

export const WEBTASK_ACTIVE_STATES: readonly WebtaskJobState[] = [
  'queued',
  'running',
]

export interface WebtaskProbeResult {
  direct: boolean
  reason: string
  status: number
  contentType: string
  filename: string
  size: number
  finalUrl: string
}

export interface WebtaskDownloadResult {
  jobId: string
}

/** Result of `webtask.v1/retry`: the newly created job id. */
export interface WebtaskRetryResult {
  jobId: string
}

export interface WebtaskStatusResult {
  jobId: string
  state: WebtaskJobState
  bytes: number
  total: number
  path: string
  error: string
}

export interface WebtaskCancelResult {
  jobId: string
  state: WebtaskJobState
}

/**
 * One retained download job as returned by `webtask.v1/list`. It mirrors the
 * status projection plus job timestamps and never carries a URL or content.
 */
export interface WebtaskJobInfo {
  jobId: string
  state: WebtaskJobState
  bytes: number
  total: number
  path: string
  error: string
  createdAtMs: number
  finishedAtMs: number
  /** True only while this process still holds enough state to retry the job. */
  retryable: boolean
}

export interface WebtaskListResult {
  jobs: WebtaskJobInfo[]
}

/**
 * Narrow request surface used by Renderer and tests. It matches the
 * Connection/ViewHost outcome shape without depending on transport or
 * renderer types.
 */
export interface WebtaskRequester {
  request(
    capability: string,
    op: string,
    init?: { params?: Record<string, unknown> },
  ): Promise<{ result: unknown }>
}

/** Readable labels for the `webtask.*` capability error codes. */
export const WEBTASK_ERROR_LABELS: Record<string, string> = {
  'webtask.invalid_request': '请求参数无效',
  'webtask.unsupported_url': '不支持的 URL（仅 http/https）',
  'webtask.private_address': '目标地址不是公网地址',
  'webtask.auth_required': '目标需要登录',
  'webtask.html_page': '目标是网页而不是可直接取回的文件',
  'webtask.too_large': '文件过大',
  'webtask.not_found': '资源不存在',
  'webtask.not_retryable': '任务当前不可重试',
  'webtask.not_direct': '目标不是可直接取回的文件',
  'webtask.exists': '目标文件已存在',
  'webtask.workspace_unavailable': '工作区不可用',
  'webtask.network': '网络错误',
  'webtask.timeout': '取回超时',
  'webtask.canceled': '取回已取消',
  'webtask.interrupted': '取回被服务重启中断，需重新发起',
  'webtask.io': '文件写入失败',
  'client.not_connected': '连接未就绪',
  'client.connection_lost': '连接已断开',
  'client.timeout': '请求超时',
  'client.protocol_error': '协议错误',
  'capability.unsupported': '服务端不支持从网页取回',
}

/**
 * Readable labels for probe `reason` values. The server may emit either a
 * bare reason (`auth_required`) or its namespaced capability error code
 * (`webtask.auth_required`); both are accepted.
 */
export const WEBTASK_REASON_LABELS: Record<string, string> = {
  auth_required: '需要登录（无会话访问被拒绝）',
  attachment: '页面返回了附件下载',
  content_type: '服务器直接返回文件内容',
  http_status: '目标返回非成功状态',
  html_page: '返回的是网页，需要浏览器打开并人工确认',
  private: '地址指向私网/本机，服务器无法访问',
  private_address: '地址指向私网/本机，服务器无法访问',
  network: '网络请求失败',
  timeout: '探测超时',
  unsupported_url: '仅支持 http/https URL',
  invalid_request: '请求无效',
  too_large: '文件过大',
  not_found: '资源不存在',
  not_direct: '服务器未判定为可直接取回',
  redirect: '重定向次数过多或目标被拒绝',
  http_error: '目标返回了错误状态',
  exists: '目标文件已存在',
  interrupted: '取回被服务重启中断，需重新发起',
}

const WEBTASK_REASON_DEFAULT = '服务器未判定为可直接取回'
const WEBTASK_ERROR_DEFAULT = '取回失败'

const JOB_STATE_SET = new Set<string>(WEBTASK_JOB_STATES)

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

function requireNonNegativeNumber(
  record: Record<string, unknown>,
  key: string,
  operation: string,
  field: string = key,
): number {
  const value = record[key]
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) {
    protocolError(operation, `result field "${field}" must be a non-negative number`, {
      field,
    })
  }
  return value
}

function requireJobId(
  record: Record<string, unknown>,
  operation: string,
  field = 'jobId',
): string {
  return requireString(record, 'jobId', operation, { field, nonEmpty: true })
}

function requireJobState(
  record: Record<string, unknown>,
  operation: string,
  field = 'state',
): WebtaskJobState {
  const state = requireString(record, 'state', operation, { field })
  if (!JOB_STATE_SET.has(state)) {
    protocolError(operation, `result field "${field}" is not a known job state`, {
      field,
    })
  }
  return state as WebtaskJobState
}

function requireMatchingJobId(
  record: Record<string, unknown>,
  operation: string,
  expected: string,
): string {
  const jobId = requireJobId(record, operation)
  if (jobId !== expected) {
    protocolError(operation, 'result jobId does not match the requested job', {
      field: 'jobId',
    })
  }
  return jobId
}

function parseProbeResult(
  result: unknown,
  operation: string,
): WebtaskProbeResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(
    result,
    [
      'direct',
      'reason',
      'status',
      'contentType',
      'filename',
      'size',
      'finalUrl',
    ],
    operation,
    'result',
  )
  return {
    direct: requireBoolean(result, 'direct', operation, 'direct'),
    reason: requireString(result, 'reason', operation, { field: 'reason' }),
    status: requireNonNegativeNumber(result, 'status', operation, 'status'),
    contentType: requireString(result, 'contentType', operation, {
      field: 'contentType',
    }),
    filename: requireString(result, 'filename', operation, { field: 'filename' }),
    size: requireNonNegativeNumber(result, 'size', operation, 'size'),
    finalUrl: requireString(result, 'finalUrl', operation, { field: 'finalUrl' }),
  }
}

function parseDownloadResult(
  result: unknown,
  operation: string,
): WebtaskDownloadResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(result, ['jobId'], operation, 'result')
  return { jobId: requireJobId(result, operation) }
}

function parseRetryResult(
  result: unknown,
  operation: string,
): WebtaskRetryResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(result, ['jobId'], operation, 'result')
  return { jobId: requireJobId(result, operation) }
}

function parseStatusResult(
  result: unknown,
  operation: string,
  expectedJobId: string,
): WebtaskStatusResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(
    result,
    ['jobId', 'state', 'bytes', 'total', 'path', 'error'],
    operation,
    'result',
  )
  const jobId = requireMatchingJobId(result, operation, expectedJobId)
  return {
    jobId,
    state: requireJobState(result, operation),
    bytes: requireNonNegativeNumber(result, 'bytes', operation, 'bytes'),
    total: requireNonNegativeNumber(result, 'total', operation, 'total'),
    path: requireString(result, 'path', operation, { field: 'path' }),
    error: requireString(result, 'error', operation, { field: 'error' }),
  }
}

function parseCancelResult(
  result: unknown,
  operation: string,
  expectedJobId: string,
): WebtaskCancelResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(result, ['jobId', 'state'], operation, 'result')
  const jobId = requireMatchingJobId(result, operation, expectedJobId)
  return {
    jobId,
    state: requireJobState(result, operation),
  }
}

function mapListJob(
  value: unknown,
  operation: string,
  field: string,
): WebtaskJobInfo {
  const item = requireRecordValue(value, operation, field)
  assertKnownKeys(
    item,
    [
      'jobId',
      'state',
      'bytes',
      'total',
      'path',
      'error',
      'createdAtMs',
      'finishedAtMs',
      'retryable',
    ],
    operation,
    field,
  )
  return {
    jobId: requireJobId(item, operation, `${field}.jobId`),
    state: requireJobState(item, operation, `${field}.state`),
    bytes: requireNonNegativeNumber(item, 'bytes', operation, `${field}.bytes`),
    total: requireNonNegativeNumber(item, 'total', operation, `${field}.total`),
    path: requireString(item, 'path', operation, { field: `${field}.path` }),
    error: requireString(item, 'error', operation, { field: `${field}.error` }),
    createdAtMs: requireNonNegativeNumber(
      item,
      'createdAtMs',
      operation,
      `${field}.createdAtMs`,
    ),
    finishedAtMs: requireNonNegativeNumber(
      item,
      'finishedAtMs',
      operation,
      `${field}.finishedAtMs`,
    ),
    retryable: requireBoolean(item, 'retryable', operation, `${field}.retryable`),
  }
}

/**
 * Strict parser for `webtask.v1/list`. Every job requires all nine fields,
 * non-empty jobId, known state, non-negative numeric counters/timestamps,
 * a boolean retryable flag and no unknown keys; malformed payloads become
 * local protocol errors.
 */
export function parseWebtaskListResult(
  result: unknown,
  operation: string = `${WEBTASK_CAPABILITY}/list`,
): WebtaskListResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(result, ['jobs'], operation, 'result')
  const rawJobs = requireArray(result, 'jobs', operation)
  return {
    jobs: rawJobs.map((value, index) =>
      mapListJob(value, operation, `jobs[${index}]`),
    ),
  }
}

/** True for an absolute http/https URL within the protocol length bound. */
export function isWebtaskHttpUrl(value: string): boolean {
  if (
    typeof value !== 'string' ||
    value.length === 0 ||
    value.length > WEBTASK_MAX_URL_LENGTH
  ) {
    return false
  }
  let url: URL
  try {
    url = new URL(value)
  } catch {
    return false
  }
  return (
    (url.protocol === 'http:' || url.protocol === 'https:') &&
    url.hostname.length > 0
  )
}

/** True while a job may still make progress (queued/running). */
export function isWebtaskActiveState(state: WebtaskJobState): boolean {
  return state === 'queued' || state === 'running'
}

/**
 * True only for a failed/canceled job that the server marked retryable. The
 * server sets the flag only while it still holds the job's URL/workspace in
 * memory, so a missing flag also suppresses retry after a server restart.
 */
export function isWebtaskRetryableJob(
  state: WebtaskJobState,
  retryable: boolean,
): boolean {
  return retryable && (state === 'failed' || state === 'canceled')
}

function reasonCode(reason: string): string {
  const trimmed = reason.trim()
  return trimmed.startsWith('webtask.')
    ? trimmed.slice('webtask.'.length)
    : trimmed
}

/**
 * Human-readable probe reason. Unknown reasons are shown verbatim (never
 * interpreted as HTML by callers), and an empty reason means "not direct".
 */
export function formatWebtaskReason(reason: string): string {
  const code = reasonCode(reason)
  if (code.length === 0) return WEBTASK_REASON_DEFAULT
  return WEBTASK_REASON_LABELS[code] ?? reason.trim()
}

function errorInfo(error: unknown): { code?: string; message?: string } {
  if (typeof error === 'string') return { message: error }
  if (typeof error !== 'object' || error === null) return {}
  const code = (error as { code?: unknown }).code
  const message = (error as { message?: unknown }).message
  return {
    ...(typeof code === 'string' && code.length > 0 ? { code } : {}),
    ...(typeof message === 'string' && message.length > 0 ? { message } : {}),
  }
}

/** Readable text for an error thrown by a webtask request. */
export function describeWebtaskError(error: unknown): string {
  const { code, message } = errorInfo(error)
  if (code !== undefined) {
    const label = WEBTASK_ERROR_LABELS[code] ?? WEBTASK_ERROR_DEFAULT
    return message !== undefined ? `${label}（${code}）：${message}` : `${label}（${code}）`
  }
  if (message !== undefined) return message
  return WEBTASK_ERROR_DEFAULT
}

/**
 * Readable text for the `error` string carried by a job status. Servers may
 * return a bare code, a namespaced code, `code: detail`, or plain prose.
 */
export function describeWebtaskFailure(error: string): string {
  const trimmed = error.trim()
  if (trimmed.length === 0) return WEBTASK_ERROR_DEFAULT
  const direct = WEBTASK_ERROR_LABELS[trimmed]
  if (direct !== undefined) return `${direct}（${trimmed}）`
  const match = /^(webtask\.[a-z_]+)(?::\s*(.*))?$/i.exec(trimmed)
  if (match !== null) {
    const code = match[1] ?? ''
    const label = WEBTASK_ERROR_LABELS[code] ?? WEBTASK_ERROR_DEFAULT
    const detail = match[2]?.trim() ?? ''
    return detail.length > 0 ? `${label}（${code}）：${detail}` : `${label}（${code}）`
  }
  return trimmed
}

/**
 * Typed client for the platform-reserved `webtask.v1` capability: probe a URL
 * for direct server-side download, start a download job, poll its status,
 * retry a failed/canceled job and cancel it. Every result is strictly
 * validated; malformed responses become local `client.protocol_error`
 * failures and no server value is treated as markup.
 */
export class WebtaskClient {
  protected readonly connection: WebtaskRequester

  constructor(connection: WebtaskRequester) {
    this.connection = connection
  }

  async probe(url: string): Promise<WebtaskProbeResult> {
    const operation = `${WEBTASK_CAPABILITY}/probe`
    if (!isWebtaskHttpUrl(url)) {
      protocolError(operation, 'url must be an http/https URL', { field: 'url' })
    }
    const outcome = await this.connection.request(WEBTASK_CAPABILITY, 'probe', {
      params: { url },
    })
    return parseProbeResult(requireResult(outcome, operation), operation)
  }

  async download(
    url: string,
    workspaceId: string,
    path: string,
  ): Promise<WebtaskDownloadResult> {
    const operation = `${WEBTASK_CAPABILITY}/download`
    if (!isWebtaskHttpUrl(url)) {
      protocolError(operation, 'url must be an http/https URL', { field: 'url' })
    }
    if (typeof workspaceId !== 'string' || workspaceId.length === 0) {
      protocolError(operation, 'workspaceId must be a non-empty string', {
        field: 'workspaceId',
      })
    }
    if (typeof path !== 'string' || path.length === 0) {
      protocolError(operation, 'path must be a non-empty workspace-relative path', {
        field: 'path',
      })
    }
    const outcome = await this.connection.request(WEBTASK_CAPABILITY, 'download', {
      params: { url, workspaceId, path },
    })
    return parseDownloadResult(requireResult(outcome, operation), operation)
  }

  async status(jobId: string): Promise<WebtaskStatusResult> {
    const operation = `${WEBTASK_CAPABILITY}/status`
    if (typeof jobId !== 'string' || jobId.length === 0) {
      protocolError(operation, 'jobId must be a non-empty string', { field: 'jobId' })
    }
    const outcome = await this.connection.request(WEBTASK_CAPABILITY, 'status', {
      params: { jobId },
    })
    return parseStatusResult(requireResult(outcome, operation), operation, jobId)
  }

  async list(): Promise<WebtaskListResult> {
    const operation = `${WEBTASK_CAPABILITY}/list`
    const outcome = await this.connection.request(WEBTASK_CAPABILITY, 'list', {
      params: {},
    })
    return parseWebtaskListResult(requireResult(outcome, operation), operation)
  }

  async retry(jobId: string): Promise<WebtaskRetryResult> {
    const operation = `${WEBTASK_CAPABILITY}/retry`
    if (typeof jobId !== 'string' || jobId.length === 0) {
      protocolError(operation, 'jobId must be a non-empty string', { field: 'jobId' })
    }
    const outcome = await this.connection.request(WEBTASK_CAPABILITY, 'retry', {
      params: { jobId },
    })
    return parseRetryResult(requireResult(outcome, operation), operation)
  }

  async cancel(jobId: string): Promise<WebtaskCancelResult> {
    const operation = `${WEBTASK_CAPABILITY}/cancel`
    if (typeof jobId !== 'string' || jobId.length === 0) {
      protocolError(operation, 'jobId must be a non-empty string', { field: 'jobId' })
    }
    const outcome = await this.connection.request(WEBTASK_CAPABILITY, 'cancel', {
      params: { jobId },
    })
    return parseCancelResult(requireResult(outcome, operation), operation, jobId)
  }
}
