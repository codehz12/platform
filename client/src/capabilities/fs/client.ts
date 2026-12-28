import type { Connection } from '../../transport/connection'
import type { StreamHandle } from '../../transport/stream'
import { isWorkspaceId } from '../../protocol/workspace-id'
import {
  outcomePayload,
  protocolError,
  requireArray,
  requireNumber,
  requireRecordValue,
  requireResult,
  requireString,
  requireStringOrNull,
  streamHandleFromOutcome,
  type JsonObject,
} from '../result'

export const FS_CAPABILITY = 'fs.v1' as const

export interface FsInstance {
  instanceId: string
  label: string
  /** P1 workspace binding; absent on P0 servers. */
  workspaceId?: string
  /** P1 effective fs scopes for this instance; absent on P0 servers. */
  scopes?: string[]
}

export interface FsInstancesResult {
  instances: FsInstance[]
}

export type FsEntryKind = 'file' | 'dir' | 'symlink' | 'other'

export interface FsEntry {
  name: string
  kind: FsEntryKind
  /** Present only for `kind: 'file'`. */
  size?: number
  mtimeMs: number
}

export interface FsListParams {
  path: string
  cursor?: string
  limit?: number
}

export interface FsListResult {
  path: string
  entries: FsEntry[]
  nextCursor: string | null
}

export interface FsStatParams {
  path: string
}

export interface FsStatResult {
  path: string
  kind: 'file' | 'dir' | 'other'
  size?: number
  mtimeMs: number
}

export interface FsReadParams {
  path: string
  offset?: number
  limit?: number
}

export interface FsReadResult {
  path: string
  size: number
  mtimeMs: number
  offset: number
  /** Binary payload returned alongside the JSON result. */
  payload: Uint8Array
}

export interface FsWriteParams {
  path: string
  overwrite?: boolean
}

export interface FsWriteResult {
  path: string
  size: number
  mtimeMs: number
}

export interface FsMkdirParams {
  path: string
}

export interface FsRenameParams {
  from: string
  to: string
  overwrite?: boolean
}

export interface FsRemoveParams {
  path: string
  recursive?: boolean
}

export interface FsDownloadParams {
  path: string
  offset?: number
}

export interface FsDownloadResult {
  path: string
  size: number
  mtimeMs: number
  data: StreamHandle
}

export interface FsUploadParams {
  path: string
  size: number
  sha256?: string
  overwrite?: boolean
  uploadId?: string
}

export interface FsUploadResult {
  uploadId: string
  path: string
  offset: number
  size: number
  data: StreamHandle
}

export interface FsUploadCommitParams {
  uploadId: string
}

export interface FsUploadCommitResult {
  path: string
  size: number
  mtimeMs: number
}

export interface FsUploadCancelParams {
  uploadId: string
}

/**
 * Thin typed wrapper around `fs.v1` operations (design/capabilities/fs/operations.md).
 *
 * Instance-scoped methods take `instanceId` first and pass it in the request
 * envelope, never in `params`. Results, entries and stream descriptors are
 * validated before being returned; malformed replies raise
 * `client.protocol_error`, server errors are re-thrown unchanged and are never
 * retried here. Read payloads stay raw bytes, and write payloads are forwarded
 * without copying or modifying them.
 */
export class FsClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  async instances(): Promise<FsInstancesResult> {
    const operation = 'fs.v1/instances'
    const outcome = await this.connection.request(FS_CAPABILITY, 'instances')
    const result = requireResult(outcome, operation)
    const rawInstances = requireArray(result, 'instances', operation)
    const instances = rawInstances.map((value, index): FsInstance => {
      const field = `instances[${index}]`
      const item = requireRecordValue(value, operation, field)
      const instance: FsInstance = {
        instanceId: requireString(item, 'instanceId', operation, {
          field: `${field}.instanceId`,
          nonEmpty: true,
        }),
        label: requireString(item, 'label', operation, { field: `${field}.label` }),
      }
      if (item.workspaceId !== undefined) {
        if (!isWorkspaceId(item.workspaceId)) {
          protocolError(
            operation,
            `result field "${field}.workspaceId" is not a valid workspace id`,
            { field: `${field}.workspaceId` },
          )
        }
        instance.workspaceId = item.workspaceId
      }
      if (item.scopes !== undefined) {
        const rawScopes = requireArray(item, 'scopes', operation, `${field}.scopes`)
        instance.scopes = rawScopes.map((scope, scopeIndex) => {
          if (typeof scope !== 'string' || scope.length === 0) {
            protocolError(
              operation,
              `result field "${field}.scopes[${scopeIndex}]" must be a non-empty string`,
              { field: `${field}.scopes[${scopeIndex}]` },
            )
          }
          return scope
        })
      }
      return instance
    })
    return { instances }
  }

  async list(instanceId: string, params: FsListParams): Promise<FsListResult> {
    const operation = 'fs.v1/list'
    const requestParams: Record<string, unknown> = { path: params.path }
    if (params.cursor !== undefined) requestParams.cursor = params.cursor
    if (params.limit !== undefined) requestParams.limit = params.limit

    const outcome = await this.connection.request(FS_CAPABILITY, 'list', {
      instanceId,
      params: requestParams,
    })
    const result = requireResult(outcome, operation)
    const path = requireString(result, 'path', operation)
    const rawEntries = requireArray(result, 'entries', operation)
    const entries = rawEntries.map((value, index) =>
      mapEntry(value, operation, `entries[${index}]`),
    )
    const nextCursor = requireStringOrNull(result, 'nextCursor', operation)
    return { path, entries, nextCursor }
  }

  async stat(instanceId: string, params: FsStatParams): Promise<FsStatResult> {
    const operation = 'fs.v1/stat'
    const outcome = await this.connection.request(FS_CAPABILITY, 'stat', {
      instanceId,
      params: { path: params.path },
    })
    const result = requireResult(outcome, operation)
    return mapStat(result, operation)
  }

  async read(instanceId: string, params: FsReadParams): Promise<FsReadResult> {
    const operation = 'fs.v1/read'
    const requestParams: Record<string, unknown> = { path: params.path }
    if (params.offset !== undefined) requestParams.offset = params.offset
    if (params.limit !== undefined) requestParams.limit = params.limit

    const outcome = await this.connection.request(FS_CAPABILITY, 'read', {
      instanceId,
      params: requestParams,
    })
    const result = requireResult(outcome, operation)
    const path = requireString(result, 'path', operation)
    const size = requireNumber(result, 'size', operation)
    const mtimeMs = requireNumber(result, 'mtimeMs', operation)
    const offset = requireNumber(result, 'offset', operation)
    const payload = outcomePayload(outcome, operation)
    return { path, size, mtimeMs, offset, payload }
  }

  async write(
    instanceId: string,
    params: FsWriteParams,
    payload: Uint8Array,
  ): Promise<FsWriteResult> {
    const operation = 'fs.v1/write'
    const requestParams: Record<string, unknown> = { path: params.path }
    if (params.overwrite !== undefined) requestParams.overwrite = params.overwrite

    const outcome = await this.connection.request(FS_CAPABILITY, 'write', {
      instanceId,
      params: requestParams,
      payload,
    })
    const result = requireResult(outcome, operation)
    return {
      path: requireString(result, 'path', operation),
      size: requireNumber(result, 'size', operation),
      mtimeMs: requireNumber(result, 'mtimeMs', operation),
    }
  }

  async mkdir(instanceId: string, params: FsMkdirParams): Promise<void> {
    await this.connection.request(FS_CAPABILITY, 'mkdir', {
      instanceId,
      params: { path: params.path },
    })
  }

  async rename(instanceId: string, params: FsRenameParams): Promise<void> {
    const requestParams: Record<string, unknown> = {
      from: params.from,
      to: params.to,
    }
    if (params.overwrite !== undefined) requestParams.overwrite = params.overwrite

    await this.connection.request(FS_CAPABILITY, 'rename', {
      instanceId,
      params: requestParams,
    })
  }

  async remove(instanceId: string, params: FsRemoveParams): Promise<void> {
    const requestParams: Record<string, unknown> = { path: params.path }
    if (params.recursive !== undefined) requestParams.recursive = params.recursive

    await this.connection.request(FS_CAPABILITY, 'remove', {
      instanceId,
      params: requestParams,
    })
  }

  async download(instanceId: string, params: FsDownloadParams): Promise<FsDownloadResult> {
    const operation = 'fs.v1/download'
    const requestParams: Record<string, unknown> = { path: params.path }
    if (params.offset !== undefined) requestParams.offset = params.offset

    const outcome = await this.connection.request(FS_CAPABILITY, 'download', {
      instanceId,
      params: requestParams,
    })
    const result = requireResult(outcome, operation)
    const path = requireString(result, 'path', operation)
    const size = requireNumber(result, 'size', operation)
    const mtimeMs = requireNumber(result, 'mtimeMs', operation)
    const data = streamHandleFromOutcome(outcome, 'data', operation, {
      direction: 'server->client',
      content: 'fs.chunk',
    })
    return { path, size, mtimeMs, data }
  }

  async upload(instanceId: string, params: FsUploadParams): Promise<FsUploadResult> {
    const operation = 'fs.v1/upload'
    const requestParams: Record<string, unknown> = {
      path: params.path,
      size: params.size,
    }
    if (params.sha256 !== undefined) requestParams.sha256 = params.sha256
    if (params.overwrite !== undefined) requestParams.overwrite = params.overwrite
    if (params.uploadId !== undefined) requestParams.uploadId = params.uploadId

    const outcome = await this.connection.request(FS_CAPABILITY, 'upload', {
      instanceId,
      params: requestParams,
    })
    const result = requireResult(outcome, operation)
    const uploadId = requireString(result, 'uploadId', operation, { nonEmpty: true })
    const path = requireString(result, 'path', operation)
    const offset = requireNumber(result, 'offset', operation)
    const size = requireNumber(result, 'size', operation)
    const data = streamHandleFromOutcome(outcome, 'data', operation, {
      direction: 'client->server',
      content: 'fs.chunk',
    })
    return { uploadId, path, offset, size, data }
  }

  async uploadCommit(
    instanceId: string,
    params: FsUploadCommitParams,
  ): Promise<FsUploadCommitResult> {
    const operation = 'fs.v1/uploadCommit'
    const outcome = await this.connection.request(FS_CAPABILITY, 'uploadCommit', {
      instanceId,
      params: { uploadId: params.uploadId },
    })
    const result = requireResult(outcome, operation)
    return {
      path: requireString(result, 'path', operation),
      size: requireNumber(result, 'size', operation),
      mtimeMs: requireNumber(result, 'mtimeMs', operation),
    }
  }

  async uploadCancel(instanceId: string, params: FsUploadCancelParams): Promise<void> {
    await this.connection.request(FS_CAPABILITY, 'uploadCancel', {
      instanceId,
      params: { uploadId: params.uploadId },
    })
  }
}

function isEntryKind(value: string): value is FsEntryKind {
  return value === 'file' || value === 'dir' || value === 'symlink' || value === 'other'
}

function isStatKind(value: string): value is FsStatResult['kind'] {
  return value === 'file' || value === 'dir' || value === 'other'
}

function mapEntry(value: unknown, operation: string, field: string): FsEntry {
  const item = requireRecordValue(value, operation, field)
  const name = requireString(item, 'name', operation, { field: `${field}.name` })
  const kindValue = requireString(item, 'kind', operation, { field: `${field}.kind` })
  if (!isEntryKind(kindValue)) {
    protocolError(
      operation,
      `result field "${field}.kind" must be one of file, dir, symlink, other`,
      { field: `${field}.kind` },
    )
  }
  const mtimeMs = requireNumber(item, 'mtimeMs', operation, `${field}.mtimeMs`)
  if (kindValue === 'file') {
    return {
      name,
      kind: kindValue,
      size: requireNumber(item, 'size', operation, `${field}.size`),
      mtimeMs,
    }
  }
  if (item.size !== undefined) {
    protocolError(operation, `result field "${field}.size" is only valid for files`, {
      field: `${field}.size`,
    })
  }
  return { name, kind: kindValue, mtimeMs }
}

function mapStat(result: JsonObject, operation: string): FsStatResult {
  const path = requireString(result, 'path', operation)
  const kindValue = requireString(result, 'kind', operation)
  if (!isStatKind(kindValue)) {
    protocolError(operation, 'result field "kind" must be one of file, dir, other', {
      field: 'kind',
    })
  }
  const mtimeMs = requireNumber(result, 'mtimeMs', operation)
  if (result.size === undefined) return { path, kind: kindValue, mtimeMs }
  if (kindValue !== 'file') {
    protocolError(operation, 'result field "size" is only valid for files', {
      field: 'size',
    })
  }
  return {
    path,
    kind: kindValue,
    size: requireNumber(result, 'size', operation),
    mtimeMs,
  }
}
