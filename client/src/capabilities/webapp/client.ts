import type { Connection } from '../../transport/connection'
import {
  protocolError,
  requireArray,
  requireNumber,
  requireRecordValue,
  requireResult,
  requireString,
} from '../result'

export const WEBAPP_CAPABILITY = 'webapp.v1' as const

export type WebappState = 'ready' | 'unavailable'

export interface WebappInfo {
  appId: string
  name: string
  pluginId: string
  state: WebappState
  workspaceId?: string
}

export interface WebappListResult {
  apps: WebappInfo[]
}

export interface WebappOpenResult {
  viewId: string
  appId: string
  origin: string
  bootstrapPath: string
  appPath: string
  audience: string
  token: string
  expiresAtMs: number
}

export interface WebappCloseResult {
  closed: boolean
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isWebappState(value: string): value is WebappState {
  return value === 'ready' || value === 'unavailable'
}

/** A canonical https origin: no userinfo, path, query, fragment or trailing slash. */
export function isCanonicalHttpsOrigin(value: string): boolean {
  let url: URL
  try {
    url = new URL(value)
  } catch {
    return false
  }
  if (url.protocol !== 'https:' || url.hostname === '') return false
  if (url.username !== '' || url.password !== '') return false
  if (url.pathname !== '/' || url.search !== '' || url.hash !== '') return false
  return value === url.origin
}

/** A same-origin absolute path without traversal/control/query/fragment syntax. */
export function isSafeWebappPath(value: string): boolean {
  if (!value.startsWith('/') || value.startsWith('//')) return false
  if (value.includes('\\') || value.includes('?') || value.includes('#')) return false
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) return false
  }
  return true
}

function parseOrigin(value: unknown, operation: string, field: string): string {
  if (typeof value !== 'string' || value.length === 0 || !isCanonicalHttpsOrigin(value)) {
    protocolError(operation, `result field "${field}" must be a canonical https origin`, {
      field,
    })
  }
  return value
}

function parsePath(value: unknown, operation: string, field: string): string {
  if (typeof value !== 'string' || value.length === 0 || !isSafeWebappPath(value)) {
    protocolError(operation, `result field "${field}" must be a safe absolute path`, {
      field,
    })
  }
  return value
}

function mapWebappInfo(value: unknown, operation: string, field: string): WebappInfo {
  const item = requireRecordValue(value, operation, field)
  const appId = requireString(item, 'appId', operation, {
    field: `${field}.appId`,
    nonEmpty: true,
  })
  const name = requireString(item, 'name', operation, { field: `${field}.name` })
  const pluginId = requireString(item, 'pluginId', operation, {
    field: `${field}.pluginId`,
    nonEmpty: true,
  })
  const state = requireString(item, 'state', operation, { field: `${field}.state` })
  if (!isWebappState(state)) {
    protocolError(operation, `result field "${field}.state" must be ready or unavailable`, {
      field: `${field}.state`,
    })
  }
  const out: WebappInfo = { appId, name, pluginId, state }
  if (item.workspaceId !== undefined) {
    out.workspaceId = requireString(item, 'workspaceId', operation, {
      field: `${field}.workspaceId`,
    })
  }
  return out
}

function parseOpenResult(
  result: unknown,
  operation: string,
  expected: { appId?: string; viewId?: string },
): WebappOpenResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  const viewId = requireString(result, 'viewId', operation, {
    field: 'viewId',
    nonEmpty: true,
  })
  const appId = requireString(result, 'appId', operation, {
    field: 'appId',
    nonEmpty: true,
  })
  const origin = parseOrigin(result.origin, operation, 'origin')
  const audience = parseOrigin(result.audience, operation, 'audience')
  if (audience !== origin) {
    protocolError(operation, 'result field "audience" must equal origin', {
      field: 'audience',
    })
  }
  const bootstrapPath = parsePath(result.bootstrapPath, operation, 'bootstrapPath')
  const appPath = parsePath(result.appPath, operation, 'appPath')
  const token = requireString(result, 'token', operation, {
    field: 'token',
    nonEmpty: true,
  })
  const expiresAtMs = requireNumber(result, 'expiresAtMs', operation, 'expiresAtMs')
  if (!Number.isFinite(expiresAtMs)) {
    protocolError(operation, 'result field "expiresAtMs" must be finite', {
      field: 'expiresAtMs',
    })
  }
  if (expected.appId !== undefined && appId !== expected.appId) {
    protocolError(operation, 'result appId does not match the requested app', {
      field: 'appId',
    })
  }
  if (expected.viewId !== undefined && viewId !== expected.viewId) {
    protocolError(operation, 'result viewId does not match the requested view', {
      field: 'viewId',
    })
  }
  return {
    viewId,
    appId,
    origin,
    bootstrapPath,
    appPath,
    audience,
    token,
    expiresAtMs,
  }
}

/**
 * Typed client for the platform-reserved `webapp.v1` capability. The bootstrap
 * token is returned only to the caller and is never stored/logged here.
 */
export class WebappClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  async list(): Promise<WebappListResult> {
    const operation = 'webapp.v1/list'
    const outcome = await this.connection.request(WEBAPP_CAPABILITY, 'list')
    const result = requireResult(outcome, operation)
    const raw = requireArray(result, 'apps', operation)
    return {
      apps: raw.map((value, index) => mapWebappInfo(value, operation, `apps[${index}]`)),
    }
  }

  async open(appId: string): Promise<WebappOpenResult> {
    const operation = 'webapp.v1/open'
    if (typeof appId !== 'string' || appId.length === 0) {
      protocolError(operation, 'appId must be a non-empty string', { field: 'appId' })
    }
    const outcome = await this.connection.request(WEBAPP_CAPABILITY, 'open', {
      params: { appId },
    })
    const result = requireResult(outcome, operation)
    return parseOpenResult(result, operation, { appId })
  }

  async renew(viewId: string): Promise<WebappOpenResult> {
    const operation = 'webapp.v1/renew'
    if (typeof viewId !== 'string' || viewId.length === 0) {
      protocolError(operation, 'viewId must be a non-empty string', { field: 'viewId' })
    }
    const outcome = await this.connection.request(WEBAPP_CAPABILITY, 'renew', {
      params: { viewId },
    })
    const result = requireResult(outcome, operation)
    return parseOpenResult(result, operation, { viewId })
  }

  async close(viewId: string): Promise<WebappCloseResult> {
    const operation = 'webapp.v1/close'
    if (typeof viewId !== 'string' || viewId.length === 0) {
      protocolError(operation, 'viewId must be a non-empty string', { field: 'viewId' })
    }
    const outcome = await this.connection.request(WEBAPP_CAPABILITY, 'close', {
      params: { viewId },
    })
    const result = requireResult(outcome, operation)
    if (typeof result.closed !== 'boolean') {
      protocolError(operation, 'result field "closed" must be a boolean', {
        field: 'closed',
      })
    }
    return { closed: result.closed }
  }
}
