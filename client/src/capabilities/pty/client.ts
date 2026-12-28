import type { Connection } from '../../transport/connection'
import type { StreamHandle } from '../../transport/stream'
import { isWorkspaceId } from '../../protocol/workspace-id'
import {
  protocolError,
  requireArray,
  requireBoolean,
  requireNumber,
  requireRecordValue,
  requireResult,
  requireString,
  streamHandleFromOutcome,
} from '../result'

export const PTY_CAPABILITY = 'pty.v1' as const

export interface PtyCreateParams {
  /** P1 top-level envelope field, NOT a create param; omitted on P0 servers. */
  workspaceId?: string
  /** Workspace-relative working directory; defaults to the workspace root. */
  cwd?: string
  cols?: number
  rows?: number
}

export interface PtyInstanceInfo {
  instanceId: string
  /** P1 workspace binding; absent on P0 servers. */
  workspaceId?: string
  state: 'running'
  cwd: string
  cols: number
  rows: number
  createdAtMs: number
}

export type PtyCreateResult = PtyInstanceInfo

export interface PtyListResult {
  instances: PtyInstanceInfo[]
}

export interface PtyAttachOptions {
  cols?: number
  rows?: number
  /** P1: ask for the visible-screen snapshot instead of the P0 reset frame. */
  restore?: 'live' | 'snapshot'
  /** Envelope label only; the server never uses it for routing. */
  viewId?: string
}

/** `pty.v1/attach` creates a new output/input stream pair per call. */
export interface PtyAttachResult {
  cols: number
  rows: number
  output: StreamHandle
  input: StreamHandle
}

export interface PtyResizeResult {
  cols: number
  rows: number
}

export interface PtyStopResult {
  stopped: boolean
}

/**
 * Thin typed wrapper around `pty.v1` operations (design/capabilities/pty/operations.md).
 *
 * Every method forwards the request through Connection.request with the
 * instance id in the envelope (never in `params`) and returns only after the
 * result has been validated and mapped. Malformed results/streams raise
 * `client.protocol_error`; server errors are re-thrown unchanged and are never
 * retried here. New streams returned by `attach` are already attached by the
 * connection layer, so this client never calls `stream.attach` on them.
 */
export class PtyClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  async create(params: PtyCreateParams = {}): Promise<PtyCreateResult> {
    const operation = 'pty.v1/create'
    const requestParams: Record<string, unknown> = {}
    if (params.cwd !== undefined) requestParams.cwd = params.cwd
    if (params.cols !== undefined) requestParams.cols = params.cols
    if (params.rows !== undefined) requestParams.rows = params.rows

    const outcome = await this.connection.request(PTY_CAPABILITY, 'create', {
      ...(params.workspaceId !== undefined ? { workspaceId: params.workspaceId } : {}),
      params: requestParams,
    })
    const result = requireResult(outcome, operation)
    return mapPtyInstance(result, operation, 'result')
  }

  async list(): Promise<PtyListResult> {
    const operation = 'pty.v1/list'
    const outcome = await this.connection.request(PTY_CAPABILITY, 'list')
    const result = requireResult(outcome, operation)
    const rawInstances = requireArray(result, 'instances', operation)
    const instances = rawInstances.map((value, index) =>
      mapPtyInstance(value, operation, `instances[${index}]`),
    )
    return { instances }
  }

  async attach(
    instanceId: string,
    options: PtyAttachOptions = {},
  ): Promise<PtyAttachResult> {
    const operation = 'pty.v1/attach'
    const params: Record<string, unknown> = {}
    if (options.cols !== undefined) params.cols = options.cols
    if (options.rows !== undefined) params.rows = options.rows
    if (options.restore === 'snapshot' || options.restore === 'live') {
      params.restore = options.restore
    }

    const outcome = await this.connection.request(PTY_CAPABILITY, 'attach', {
      instanceId,
      ...(options.viewId !== undefined ? { viewId: options.viewId } : {}),
      params,
    })
    const result = requireResult(outcome, operation)
    const cols = requireNumber(result, 'cols', operation)
    const rows = requireNumber(result, 'rows', operation)
    const output = streamHandleFromOutcome(outcome, 'output', operation, {
      direction: 'server->client',
      content: 'pty.output',
    })
    const input = streamHandleFromOutcome(outcome, 'input', operation, {
      direction: 'client->server',
      content: 'pty.input',
    })
    return { cols, rows, output, input }
  }

  async resize(instanceId: string, cols: number, rows: number): Promise<PtyResizeResult> {
    const operation = 'pty.v1/resize'
    const outcome = await this.connection.request(PTY_CAPABILITY, 'resize', {
      instanceId,
      params: { cols, rows },
    })
    const result = requireResult(outcome, operation)
    return {
      cols: requireNumber(result, 'cols', operation),
      rows: requireNumber(result, 'rows', operation),
    }
  }

  async stop(instanceId: string): Promise<PtyStopResult> {
    const operation = 'pty.v1/stop'
    const outcome = await this.connection.request(PTY_CAPABILITY, 'stop', {
      instanceId,
    })
    const result = requireResult(outcome, operation)
    return { stopped: requireBoolean(result, 'stopped', operation) }
  }
}

function mapPtyInstance(
  value: unknown,
  operation: string,
  field: string,
): PtyInstanceInfo {
  const item = requireRecordValue(value, operation, field)
  const instanceId = requireString(item, 'instanceId', operation, {
    field: `${field}.instanceId`,
    nonEmpty: true,
  })
  const state = requireString(item, 'state', operation, { field: `${field}.state` })
  if (state !== 'running') {
    protocolError(operation, `result field "${field}.state" must be "running"`, {
      field: `${field}.state`,
    })
  }
  const cwd = requireString(item, 'cwd', operation, { field: `${field}.cwd` })
  const cols = requireNumber(item, 'cols', operation, `${field}.cols`)
  const rows = requireNumber(item, 'rows', operation, `${field}.rows`)
  const createdAtMs = requireNumber(item, 'createdAtMs', operation, `${field}.createdAtMs`)
  const workspaceId = optionalWorkspaceId(item, operation, `${field}.workspaceId`)
  return {
    instanceId,
    ...(workspaceId !== undefined ? { workspaceId } : {}),
    state: 'running',
    cwd,
    cols,
    rows,
    createdAtMs,
  }
}

function optionalWorkspaceId(
  item: Record<string, unknown>,
  operation: string,
  field: string,
): string | undefined {
  const value = item.workspaceId
  if (value === undefined) return undefined
  if (!isWorkspaceId(value)) {
    protocolError(operation, `result field "${field}" is not a valid workspace id`, {
      field,
    })
  }
  return value
}
