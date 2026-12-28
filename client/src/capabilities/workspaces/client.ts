import type { Connection } from '../../transport/connection'
import { isWorkspaceId } from '../../protocol/workspace-id'
import {
  protocolError,
  requireArray,
  requireRecordValue,
  requireResult,
  requireString,
} from '../result'

export const PLATFORM_CAPABILITY = 'platform.v1' as const

export type WorkspaceState = 'available' | 'missing' | 'inaccessible'

export interface WorkspaceInfo {
  workspaceId: string
  label: string
  state: WorkspaceState
  scopes: string[]
}

export interface WorkspacesListResult {
  workspaces: WorkspaceInfo[]
}

function isWorkspaceState(value: string): value is WorkspaceState {
  return value === 'available' || value === 'missing' || value === 'inaccessible'
}

/**
 * Typed wrapper for the P1 `platform.v1/workspaces.list` platform operation.
 * The server orders the default workspace first; this client preserves that
 * order because the Shell uses the first usable entry as its default.
 */
export class WorkspacesClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  async list(): Promise<WorkspacesListResult> {
    const operation = 'platform.v1/workspaces.list'
    const outcome = await this.connection.request(PLATFORM_CAPABILITY, 'workspaces.list')
    const result = requireResult(outcome, operation)
    const raw = requireArray(result, 'workspaces', operation)
    const workspaces = raw.map((value, index) =>
      mapWorkspace(value, operation, `workspaces[${index}]`),
    )
    return { workspaces }
  }
}

function mapWorkspace(value: unknown, operation: string, field: string): WorkspaceInfo {
  const item = requireRecordValue(value, operation, field)
  const workspaceId = requireString(item, 'workspaceId', operation, {
    field: `${field}.workspaceId`,
    nonEmpty: true,
  })
  if (!isWorkspaceId(workspaceId)) {
    protocolError(operation, `result field "${field}.workspaceId" is not a valid workspace id`, {
      field: `${field}.workspaceId`,
    })
  }
  const label = requireString(item, 'label', operation, {
    field: `${field}.label`,
    nonEmpty: true,
  })
  const stateValue = requireString(item, 'state', operation, {
    field: `${field}.state`,
  })
  if (!isWorkspaceState(stateValue)) {
    protocolError(
      operation,
      `result field "${field}.state" must be available, missing or inaccessible`,
      { field: `${field}.state` },
    )
  }
  const rawScopes = requireArray(item, 'scopes', operation, `${field}.scopes`)
  const scopes = rawScopes.map((scope, index) => {
    if (typeof scope !== 'string' || scope.length === 0) {
      protocolError(
        operation,
        `result field "${field}.scopes[${index}]" must be a non-empty string`,
        { field: `${field}.scopes[${index}]` },
      )
    }
    return scope
  })
  return { workspaceId, label, state: stateValue, scopes }
}
