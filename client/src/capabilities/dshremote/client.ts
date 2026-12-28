import {
  protocolError,
  requireArray,
  requireRecordValue,
  requireResult,
} from '../result'

export const DSHREMOTE_CAPABILITY = 'dshremote.v1' as const

export type DshRemoteMessageKind =
  | 'user'
  | 'context'
  | 'assistant'
  | 'tool_call'
  | 'tool_result'

export interface DshRemoteSession {
  sessionId: string
  title?: string
  updatedAt: number
  running: boolean
  blank: boolean
  agentAvailable: boolean
  formatStatus?: string
  parentSessionId?: string
  origin?: string
}

export interface DshRemoteListResult {
  sessions: DshRemoteSession[]
  total: number
  offset: number
  limit: number
  hasMore: boolean
  nextOffset?: number
  generatedAtMs: number
}

export interface DshRemoteAttachmentCounts {
  images: number
  files: number
}

export interface DshRemoteMessage {
  kind: DshRemoteMessageKind
  seq?: number
  time?: number
  text?: string
  truncated?: boolean
  toolName?: string
  toolCalls?: string[]
  isError?: boolean
  attachments?: DshRemoteAttachmentCounts
}

export interface DshRemoteSnapshotResult {
  sessionId: string
  cursor: number
  hasMore: boolean
  messages: DshRemoteMessage[]
  omittedRecords?: number
  truncated?: boolean
  generatedAtMs: number
}

/** The narrow request surface used by the renderer and tests. */
export interface DshRemoteRequester {
  request(
    capability: string,
    op: string,
    init?: { params?: Record<string, unknown> },
  ): Promise<{ result: unknown }>
}

const SESSION_ID_PATTERN = /^[A-Za-z0-9._:-]{1,200}$/

export function isDshRemoteSessionId(value: string): boolean {
  return SESSION_ID_PATTERN.test(value) && value.length <= 200
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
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
  minimum = 0,
  maximum = Number.MAX_SAFE_INTEGER,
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

function optionalInteger(
  record: Record<string, unknown>,
  key: string,
  operation: string,
  field: string,
  minimum = 0,
  maximum = Number.MAX_SAFE_INTEGER,
): number | undefined {
  if (record[key] === undefined) return undefined
  return requireInteger(record[key], operation, field, minimum, maximum)
}

function requireBooleanField(
  record: Record<string, unknown>,
  key: string,
  operation: string,
  field: string,
): boolean {
  if (typeof record[key] !== 'boolean') {
    protocolError(operation, `result field "${field}" must be a boolean`, { field })
  }
  return record[key]
}

function requireStringField(
  record: Record<string, unknown>,
  key: string,
  operation: string,
  field: string,
  nonEmpty = false,
): string {
  const value = record[key]
  if (typeof value !== 'string' || (nonEmpty && value.length === 0)) {
    protocolError(
      operation,
      `result field "${field}" must be a ${nonEmpty ? 'non-empty ' : ''}string`,
      { field },
    )
  }
  return value
}

function optionalStringField(
  record: Record<string, unknown>,
  key: string,
  operation: string,
  field: string,
): string | undefined {
  if (record[key] === undefined) return undefined
  return requireStringField(record, key, operation, field)
}

function parseSession(
  value: unknown,
  operation: string,
  field: string,
): DshRemoteSession {
  const item = requireRecordValue(value, operation, field)
  assertKnownKeys(
    item,
    [
      'sessionId',
      'title',
      'updatedAt',
      'running',
      'blank',
      'agentAvailable',
      'formatStatus',
      'parentSessionId',
      'origin',
    ],
    operation,
    field,
  )
  const sessionId = requireStringField(item, 'sessionId', operation, `${field}.sessionId`, true)
  if (!isDshRemoteSessionId(sessionId)) {
    protocolError(operation, `result field "${field}.sessionId" is not a valid session id`, {
      field: `${field}.sessionId`,
    })
  }
  const title = optionalStringField(item, 'title', operation, `${field}.title`)
  const updatedAt = requireInteger(
    item.updatedAt,
    operation,
    `${field}.updatedAt`,
    0,
  )
  const running = requireBooleanField(item, 'running', operation, `${field}.running`)
  const blank = requireBooleanField(item, 'blank', operation, `${field}.blank`)
  const agentAvailable = requireBooleanField(
    item,
    'agentAvailable',
    operation,
    `${field}.agentAvailable`,
  )
  const formatStatus = optionalStringField(item, 'formatStatus', operation, `${field}.formatStatus`)
  const parentSessionId = optionalStringField(
    item,
    'parentSessionId',
    operation,
    `${field}.parentSessionId`,
  )
  if (parentSessionId !== undefined && !isDshRemoteSessionId(parentSessionId)) {
    protocolError(operation, `result field "${field}.parentSessionId" is not a valid session id`, {
      field: `${field}.parentSessionId`,
    })
  }
  const origin = optionalStringField(item, 'origin', operation, `${field}.origin`)
  return {
    sessionId,
    ...(title !== undefined ? { title } : {}),
    updatedAt,
    running,
    blank,
    agentAvailable,
    ...(formatStatus !== undefined ? { formatStatus } : {}),
    ...(parentSessionId !== undefined ? { parentSessionId } : {}),
    ...(origin !== undefined ? { origin } : {}),
  }
}

function parseList(
  result: unknown,
  operation: string,
): DshRemoteListResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(
    result,
    ['sessions', 'total', 'offset', 'limit', 'hasMore', 'nextOffset', 'generatedAtMs'],
    operation,
    'result',
  )
  const rawSessions = requireArray(result, 'sessions', operation)
  if (rawSessions.length > 50) {
    protocolError(operation, 'result field "sessions" exceeds the server limit', {
      field: 'sessions',
    })
  }
  const sessions = rawSessions.map((value, index) =>
    parseSession(value, operation, `sessions[${index}]`),
  )
  const total = requireInteger(result.total, operation, 'total', 0)
  const offset = requireInteger(result.offset, operation, 'offset', 0, 10_000)
  const limit = requireInteger(result.limit, operation, 'limit', 1, 50)
  const hasMore = requireBooleanField(result, 'hasMore', operation, 'hasMore')
  const nextOffset = optionalInteger(result, 'nextOffset', operation, 'nextOffset')
  if (nextOffset !== undefined && (!hasMore || nextOffset < offset + sessions.length)) {
    protocolError(operation, 'result field "nextOffset" is inconsistent with hasMore', {
      field: 'nextOffset',
    })
  }
  const generatedAtMs = requireInteger(result.generatedAtMs, operation, 'generatedAtMs', 0)
  return {
    sessions,
    total,
    offset,
    limit,
    hasMore,
    ...(nextOffset !== undefined ? { nextOffset } : {}),
    generatedAtMs,
  }
}

const MESSAGE_KINDS = new Set<DshRemoteMessageKind>([
  'user',
  'context',
  'assistant',
  'tool_call',
  'tool_result',
])

function parseMessage(
  value: unknown,
  operation: string,
  field: string,
): DshRemoteMessage {
  const item = requireRecordValue(value, operation, field)
  assertKnownKeys(
    item,
    ['kind', 'seq', 'time', 'text', 'truncated', 'toolName', 'toolCalls', 'isError', 'attachments'],
    operation,
    field,
  )
  const kindRaw = requireStringField(item, 'kind', operation, `${field}.kind`, true)
  if (!MESSAGE_KINDS.has(kindRaw as DshRemoteMessageKind)) {
    protocolError(operation, `result field "${field}.kind" is not supported`, {
      field: `${field}.kind`,
    })
  }
  const kind = kindRaw as DshRemoteMessageKind
  const seq = optionalInteger(item, 'seq', operation, `${field}.seq`, 0)
  const time = optionalInteger(item, 'time', operation, `${field}.time`, 0)
  const text = optionalStringField(item, 'text', operation, `${field}.text`)
  const truncated =
    item.truncated === undefined
      ? undefined
      : requireBooleanField(item, 'truncated', operation, `${field}.truncated`)
  const toolName = optionalStringField(item, 'toolName', operation, `${field}.toolName`)
  let toolCalls: string[] | undefined
  if (item.toolCalls !== undefined) {
    if (!Array.isArray(item.toolCalls) || !item.toolCalls.every((entry) => typeof entry === 'string')) {
      protocolError(operation, `result field "${field}.toolCalls" must be a string array`, {
        field: `${field}.toolCalls`,
      })
    }
    toolCalls = [...item.toolCalls]
  }
  const isError =
    item.isError === undefined
      ? undefined
      : requireBooleanField(item, 'isError', operation, `${field}.isError`)
  let attachments: DshRemoteAttachmentCounts | undefined
  if (item.attachments !== undefined) {
    const att = requireRecordValue(item.attachments, operation, `${field}.attachments`)
    assertKnownKeys(att, ['images', 'files'], operation, `${field}.attachments`)
    attachments = {
      images: requireInteger(att.images, operation, `${field}.attachments.images`, 0),
      files: requireInteger(att.files, operation, `${field}.attachments.files`, 0),
    }
  }
  return {
    kind,
    ...(seq !== undefined ? { seq } : {}),
    ...(time !== undefined ? { time } : {}),
    ...(text !== undefined ? { text } : {}),
    ...(truncated !== undefined ? { truncated } : {}),
    ...(toolName !== undefined ? { toolName } : {}),
    ...(toolCalls !== undefined ? { toolCalls } : {}),
    ...(isError !== undefined ? { isError } : {}),
    ...(attachments !== undefined ? { attachments } : {}),
  }
}

function parseSnapshot(
  result: unknown,
  operation: string,
  expectedSessionId: string,
): DshRemoteSnapshotResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(
    result,
    ['sessionId', 'cursor', 'hasMore', 'messages', 'omittedRecords', 'truncated', 'generatedAtMs'],
    operation,
    'result',
  )
  const sessionId = requireStringField(result, 'sessionId', operation, 'sessionId', true)
  if (sessionId !== expectedSessionId) {
    protocolError(operation, 'result sessionId does not match the requested session', {
      field: 'sessionId',
    })
  }
  const cursor = requireInteger(result.cursor, operation, 'cursor', 0)
  const hasMore = requireBooleanField(result, 'hasMore', operation, 'hasMore')
  const rawMessages = requireArray(result, 'messages', operation)
  if (rawMessages.length > 50) {
    protocolError(operation, 'result field "messages" exceeds the server limit', {
      field: 'messages',
    })
  }
  const messages = rawMessages.map((value, index) =>
    parseMessage(value, operation, `messages[${index}]`),
  )
  const omittedRecords = optionalInteger(result, 'omittedRecords', operation, 'omittedRecords')
  const truncated =
    result.truncated === undefined
      ? undefined
      : requireBooleanField(result, 'truncated', operation, 'truncated')
  const generatedAtMs = requireInteger(result.generatedAtMs, operation, 'generatedAtMs', 0)
  return {
    sessionId,
    cursor,
    hasMore,
    messages,
    ...(omittedRecords !== undefined ? { omittedRecords } : {}),
    ...(truncated !== undefined ? { truncated } : {}),
    generatedAtMs,
  }
}

/**
 * Typed client for the platform-reserved `dshremote.v1` capability. It is
 * read-only: list and snapshot only, no prompt/cancel/control/approval ops.
 */
export class DshRemoteClient {
  protected readonly connection: DshRemoteRequester

  constructor(connection: DshRemoteRequester) {
    this.connection = connection
  }

  async list(limit?: number, offset?: number): Promise<DshRemoteListResult> {
    const operation = 'dshremote.v1/sessions.list'
    const params: Record<string, number> = {}
    if (limit !== undefined) {
      if (!Number.isInteger(limit) || limit < 1 || limit > 50) {
        protocolError(operation, 'limit must be an integer between 1 and 50', { field: 'limit' })
      }
      params.limit = limit
    }
    if (offset !== undefined) {
      if (!Number.isInteger(offset) || offset < 0 || offset > 10_000) {
        protocolError(operation, 'offset must be an integer between 0 and 10000', {
          field: 'offset',
        })
      }
      params.offset = offset
    }
    const init = Object.keys(params).length > 0 ? { params } : undefined
    const outcome = await this.connection.request(DSHREMOTE_CAPABILITY, 'sessions.list', init)
    return parseList(requireResult(outcome, operation), operation)
  }

  async snapshot(sessionId: string, maxMessages?: number): Promise<DshRemoteSnapshotResult> {
    const operation = 'dshremote.v1/sessions.snapshot'
    if (typeof sessionId !== 'string' || !isDshRemoteSessionId(sessionId)) {
      protocolError(operation, 'sessionId must be a valid session id', { field: 'sessionId' })
    }
    const params: Record<string, unknown> = { sessionId }
    if (maxMessages !== undefined) {
      if (!Number.isInteger(maxMessages) || maxMessages < 1 || maxMessages > 50) {
        protocolError(operation, 'maxMessages must be an integer between 1 and 50', {
          field: 'maxMessages',
        })
      }
      params.maxMessages = maxMessages
    }
    const outcome = await this.connection.request(DSHREMOTE_CAPABILITY, 'sessions.snapshot', {
      params,
    })
    return parseSnapshot(requireResult(outcome, operation), operation, sessionId)
  }
}
