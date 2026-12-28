import type { Connection } from '../../transport/connection'
import type { StreamHandle } from '../../transport/stream'
import {
  protocolError,
  requireArray,
  requireNumber,
  requireRecordValue,
  requireResult,
  requireString,
  streamHandleFromOutcome,
} from '../result'

export const HOSTTERM_CAPABILITY = 'hostterm.v1' as const

export interface HosttermSessionInfo {
  instanceId: string
  source: 'tmux' | 'screen'
  name: string
  cwd?: string
  cols: number
  rows: number
  createdAtMs?: number
  attachedClients?: number
}

export interface HosttermListResult {
  sessions: HosttermSessionInfo[]
}

export interface HosttermAttachOptions {
  cols?: number
  rows?: number
  viewId?: string
}

export interface HosttermAttachResult {
  cols: number
  rows: number
  attachmentId: string
  output: StreamHandle
  input: StreamHandle
}

export interface HosttermResizeResult {
  cols: number
  rows: number
}

export interface HosttermDetachResult {
  detached: boolean
}

/** Typed wrapper around the optional `hostterm.v1` capability. */
export class HosttermClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  async list(): Promise<HosttermListResult> {
    const operation = 'hostterm.v1/list'
    const outcome = await this.connection.request(HOSTTERM_CAPABILITY, 'list')
    const result = requireResult(outcome, operation)
    const raw = requireArray(result, 'sessions', operation)
    const sessions = raw.map((value, index) =>
      mapHosttermSession(value, operation, `sessions[${index}]`),
    )
    return { sessions }
  }

  async attach(
    instanceId: string,
    options: HosttermAttachOptions = {},
  ): Promise<HosttermAttachResult> {
    const operation = 'hostterm.v1/attach'
    const params: Record<string, unknown> = {}
    if (options.cols !== undefined) params.cols = options.cols
    if (options.rows !== undefined) params.rows = options.rows
    const outcome = await this.connection.request(HOSTTERM_CAPABILITY, 'attach', {
      instanceId,
      ...(options.viewId !== undefined ? { viewId: options.viewId } : {}),
      params,
    })
    const result = requireResult(outcome, operation)
    const cols = requireNumber(result, 'cols', operation)
    const rows = requireNumber(result, 'rows', operation)
    const attachmentId = requireString(result, 'attachmentId', operation, {
      nonEmpty: true,
    })
    const output = streamHandleFromOutcome(outcome, 'output', operation, {
      direction: 'server->client',
      content: 'hostterm.output',
    })
    const input = streamHandleFromOutcome(outcome, 'input', operation, {
      direction: 'client->server',
      content: 'hostterm.input',
    })
    return { cols, rows, attachmentId, output, input }
  }

  async resize(
    instanceId: string,
    attachmentId: string,
    cols: number,
    rows: number,
  ): Promise<HosttermResizeResult> {
    const operation = 'hostterm.v1/resize'
    const outcome = await this.connection.request(HOSTTERM_CAPABILITY, 'resize', {
      instanceId,
      params: { attachmentId, cols, rows },
    })
    const result = requireResult(outcome, operation)
    return {
      cols: requireNumber(result, 'cols', operation),
      rows: requireNumber(result, 'rows', operation),
    }
  }

  async detach(
    instanceId: string,
    attachmentId: string,
  ): Promise<HosttermDetachResult> {
    const operation = 'hostterm.v1/detach'
    const outcome = await this.connection.request(HOSTTERM_CAPABILITY, 'detach', {
      instanceId,
      params: { attachmentId },
    })
    const result = requireResult(outcome, operation)
    if (typeof result.detached !== 'boolean') {
      protocolError(operation, 'result field "detached" must be a boolean', {
        field: 'detached',
      })
    }
    return { detached: result.detached }
  }
}

function mapHosttermSession(
  value: unknown,
  operation: string,
  field: string,
): HosttermSessionInfo {
  const item = requireRecordValue(value, operation, field)
  const instanceId = requireString(item, 'instanceId', operation, {
    field: `${field}.instanceId`,
    nonEmpty: true,
  })
  const source = requireString(item, 'source', operation, {
    field: `${field}.source`,
    nonEmpty: true,
  })
  if (source !== 'tmux' && source !== 'screen') {
    protocolError(operation, `result field "${field}.source" must be tmux or screen`, {
      field: `${field}.source`,
    })
  }
  const name = requireString(item, 'name', operation, { field: `${field}.name` })
  const cols = requireNumber(item, 'cols', operation, `${field}.cols`)
  const rows = requireNumber(item, 'rows', operation, `${field}.rows`)
  const session: HosttermSessionInfo = { instanceId, source, name, cols, rows }
  if ('cwd' in item && item.cwd !== undefined) {
    session.cwd = requireString(item, 'cwd', operation, { field: `${field}.cwd` })
  }
  if ('createdAtMs' in item && item.createdAtMs !== undefined) {
    session.createdAtMs = requireNumber(
      item,
      'createdAtMs',
      operation,
      `${field}.createdAtMs`,
    )
  }
  if ('attachedClients' in item && item.attachedClients !== undefined) {
    session.attachedClients = requireNumber(
      item,
      'attachedClients',
      operation,
      `${field}.attachedClients`,
    )
  }
  return session
}
