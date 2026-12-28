import type { Connection } from '../../transport/connection'
import {
  protocolError,
  isRecord,
  requireArray,
  requireBoolean,
  requireNumber,
  requireRecordValue,
  requireResult,
  requireString,
  type JsonObject,
} from '../result'

/** Reserved remote administration capability (design/server/admin.md §7). */
export const ADMIN_CAPABILITY = 'platform.admin.v1' as const

export type AdminWorkspaceState = 'available' | 'missing' | 'inaccessible'

export interface AdminInstanceCounts {
  total: number
  byCapability: Record<string, number>
}

export interface AdminWorkspaceInfo {
  workspaceId: string
  label: string
  state: AdminWorkspaceState
  scopes: string[]
  enabled?: boolean
  default?: boolean
  legacy?: boolean
  /** Local projection only; the remote `platform.admin.v1` projection omits it. */
  hostRoot?: string
  instances?: AdminInstanceCounts
}

export interface AdminInstalledVersion {
  version: string
  sourceRepoId?: string
  sha256?: string
  size?: number
  installedAtMs?: number
  serverApi?: string
  capabilities?: string[]
  hostApi?: string[]
  permissions?: Record<string, unknown>
  clientExtension?: Record<string, unknown>
}

export interface AdminPluginInfo {
  pluginId: string
  builtin?: boolean
  managed?: boolean
  enabled?: boolean
  activeVersion?: string
  previousVersion?: string
  version?: string
  source?: string
  sourceRepoId?: string
  healthy?: boolean
  failed?: boolean
  disabled?: boolean
  restarting?: boolean
  state?: string
  code?: string
  capabilities?: string[]
  hostApi?: string[]
  permissions?: Record<string, unknown>
  clientExtension?: Record<string, unknown>
  versions?: AdminInstalledVersion[]
}

export interface AdminAvailableVersion {
  version: string
  serverApi?: string
  capabilities?: string[]
  hostApi?: string[]
  permissions?: Record<string, unknown>
  sha256?: string
  size?: number
  compatible?: boolean
  clientExtension?: Record<string, unknown>
}

export interface AdminAvailablePlugin {
  repoId: string
  pluginId: string
  name?: string
  summary?: string
  versions: AdminAvailableVersion[]
}

export interface AdminInstanceInfo {
  instanceId: string
  capability: string
  pluginId: string
  workspaceId?: string
  registeredAtMs?: number
}

export interface AdminOperation {
  operationId: string
  op: string
  pluginId?: string
  version?: string
  repoId?: string
  state: 'queued' | 'running' | 'succeeded' | 'failed'
  phase?: string
  errorCode?: string
  errorMessage?: string
  createdAtMs?: number
  startedAtMs?: number
  updatedAtMs?: number
  finishedAtMs?: number
}

export interface AdminPluginOperationResult {
  operationId: string
  operation: AdminOperation
}

export interface AdminOperationResult {
  operation: AdminOperation
  operationId?: string
}

export interface AdminStatusResult {
  ready: boolean
  sessionId?: string
  revision: number
  defaultWorkspaceId?: string
  workspaces: AdminWorkspaceInfo[]
  instances: AdminInstanceCounts
  plugins: AdminPluginInfo[]
  devices: {
    total: number
    admin: number
    revoked: number
    activeConnections?: number
  }
  jobs: { running: number }
}

export interface AdminWorkspacesListResult {
  revision: number
  defaultWorkspaceId: string
  workspaces: AdminWorkspaceInfo[]
}

export interface AdminWorkspaceUpdateParams {
  workspaceId: string
  label?: string
  scopes?: string[]
  enabled?: boolean
  /** Owner/local only; managed remote leaves root unchanged. */
  root?: string
  force?: boolean
}

export interface AdminWorkspaceCreateParams {
  workspaceId: string
  label: string
  root: string
  scopes: string[]
  force?: boolean
}

export interface AdminWorkspaceRefParams {
  workspaceId: string
  force?: boolean
}

export interface AdminPairResult {
  code: string
  url: string
  expiresAtMs: number
  role: string
}

export interface AdminWorkspaceMutationResult {
  revision: number
  workspaceId: string
  stoppedInstances?: number
  reloadedPlugins?: string[]
  warnings?: string[]
  workspace?: AdminWorkspaceInfo
}

export interface AdminInstancesListResult {
  instances: AdminInstanceInfo[]
}

export interface AdminGrantEntry {
  pluginId: string
  workspaceId: string
  scopes: string[]
  effectiveScopes?: string[]
}

export interface AdminPluginGrantsListResult {
  revision: number
  grants: AdminGrantEntry[]
}

export interface AdminPluginGrantsSetParams {
  pluginId: string
  workspaceId: string
  scopes: string[]
  force?: boolean
}

export interface AdminPluginGrantsSetResult extends AdminPluginMutationDetails {
  revision: number
  pluginId: string
  workspaceId: string
  scopes: string[]
  effectiveScopes?: string[]
}

export interface AdminPluginMutationDetails {
  stoppedInstances?: number
  reloadedPlugins?: string[]
  warnings?: string[]
}

export interface AdminPluginsListResult {
  plugins: AdminPluginInfo[]
}

export interface AdminPluginsAvailableResult {
  plugins: AdminAvailablePlugin[]
}

export interface AdminJobsListResult {
  jobs: AdminOperation[]
}

export interface AdminDevicesListResult {
  devices: AdminDeviceInfo[]
}

export interface AdminDeviceInfo {
  deviceId: string
  name?: string
  /** Stored role (operator/admin). */
  role?: string
  /** Effective role: owner in owner mode, otherwise the stored role. */
  effectiveRole?: string
  /** Access policy advertised by the server. */
  accessMode?: string
  /** Whether the device currently has an active server connection (newer servers). */
  online?: boolean
  createdAtMs?: number
  lastSeenMs?: number
  revokedAtMs?: number
}

/**
 * One persisted management audit event as returned by `audit.list`. Target
 * ids are extracted from the original request params; no request bodies,
 * URLs, names, secrets or file contents are represented.
 */
export interface AdminAuditEvent {
  id: number
  tsMs: number
  op: string
  source: string
  deviceId: string
  ok: boolean
  code: string
  accessMode?: string
  effectiveRole?: string
  targetDeviceId?: string
  targetWorkspaceId?: string
  targetPluginId?: string
  targetJobId?: string
}

export interface AdminAuditListResult {
  events: AdminAuditEvent[]
}

/** Sources accepted by `hostterm.sources` (server validates the same subset). */
export const ADMIN_HOSTTERM_SOURCES = ['tmux', 'screen'] as const

export interface AdminHosttermSettings {
  enabled: boolean
  sources: string[]
}

export interface AdminCodeServerSettings {
  workspace: string
  syncProfile: boolean
  syncExtensions: boolean
  profileSource: string
  extensionsSource: string
}

/**
 * Editable, non-secret plugin settings (design/server/plugin-settings.md §1).
 * Paths are returned only to owner/local management clients.
 */
export interface AdminPluginSettings {
  hostterm: AdminHosttermSettings
  codeServer: AdminCodeServerSettings
}

export interface AdminPluginSettingsResult {
  settings: AdminPluginSettings
  restartRequired: boolean
}

/** Full whitelist object accepted by `pluginSettings.update` (sent as `settings`). */
export type AdminPluginSettingsUpdateParams = AdminPluginSettings

/** Bounds accepted by `audit.list`; the management timeline asks for 50. */
export const ADMIN_AUDIT_MIN_LIMIT = 1
export const ADMIN_AUDIT_MAX_LIMIT = 200

export interface AdminFilter {
  pluginId?: string
  workspaceId?: string
}

export interface AdminInstancesFilter {
  workspaceId?: string
}

export interface AdminPluginsInstallParams {
  repoId: string
  pluginId: string
  version: string
  enable?: boolean
}

export interface AdminPluginsUpdateParams {
  pluginId: string
  version?: string
  repoId?: string
}

export interface AdminPluginsEnableParams {
  pluginId: string
  version?: string
}

export interface AdminPluginsDisableParams {
  pluginId: string
}

export interface AdminPluginsRemoveParams {
  pluginId: string
}

export interface AdminPluginsRollbackParams {
  pluginId: string
  version?: string
}

function isWorkspaceState(value: string): value is AdminWorkspaceState {
  return value === 'available' || value === 'missing' || value === 'inaccessible'
}

function optionalString(record: JsonObject, key: string, operation: string, field: string): string | undefined {
  const value = record[key]
  if (value === undefined) return undefined
  if (typeof value !== 'string') {
    protocolError(operation, `result field "${field}" must be a string`, { field })
  }
  return value
}

function optionalBoolean(record: JsonObject, key: string, operation: string, field: string): boolean | undefined {
  const value = record[key]
  if (value === undefined) return undefined
  if (typeof value !== 'boolean') {
    protocolError(operation, `result field "${field}" must be a boolean`, { field })
  }
  return value
}

function optionalNumber(record: JsonObject, key: string, operation: string, field: string): number | undefined {
  const value = record[key]
  if (value === undefined) return undefined
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    protocolError(operation, `result field "${field}" must be a finite number`, { field })
  }
  return value
}

function stringArray(record: JsonObject, key: string, operation: string, field: string): string[] {
  const raw = requireArray(record, key, operation, field)
  return raw.map((value, index) => {
    const itemField = `${field}[${index}]`
    if (typeof value !== 'string') {
      protocolError(operation, `result field "${itemField}" must be a string`, { field: itemField })
    }
    return value
  })
}

function optionalStringArray(record: JsonObject, key: string, operation: string, field: string): string[] | undefined {
  if (record[key] === undefined) return undefined
  return stringArray(record, key, operation, field)
}

function optionalPermissions(record: JsonObject, key: string, operation: string, field: string): Record<string, unknown> | undefined {
  const value = record[key]
  if (value === undefined || value === null) return undefined
  if (!isRecord(value)) {
    protocolError(operation, `result field "${field}" must be an object`, { field })
  }
  return value
}

function optionalExtension(record: JsonObject, key: string, operation: string, field: string): Record<string, unknown> | undefined {
  return optionalPermissions(record, key, operation, field)
}

function countRecord(record: JsonObject, key: string, operation: string, field: string): Record<string, number> {
  const raw = requireRecordValue(record[key], operation, field)
  const out: Record<string, number> = {}
  for (const [name, value] of Object.entries(raw)) {
    if (typeof value !== 'number' || !Number.isFinite(value)) {
      protocolError(operation, `result field "${field}.${name}" must be a finite number`, { field: `${field}.${name}` })
    }
    out[name] = value
  }
  return out
}

function mapWorkspace(value: unknown, operation: string, field: string): AdminWorkspaceInfo {
  const item = requireRecordValue(value, operation, field)
  const workspaceId = requireString(item, 'workspaceId', operation, { field: `${field}.workspaceId`, nonEmpty: true })
  const label = requireString(item, 'label', operation, { field: `${field}.label` })
  const stateValue = requireString(item, 'state', operation, { field: `${field}.state` })
  if (!isWorkspaceState(stateValue)) {
    protocolError(operation, `result field "${field}.state" must be available, missing or inaccessible`, { field: `${field}.state` })
  }
  const scopes = stringArray(item, 'scopes', operation, `${field}.scopes`)
  const workspace: AdminWorkspaceInfo = { workspaceId, label, state: stateValue, scopes }
  const enabled = optionalBoolean(item, 'enabled', operation, `${field}.enabled`)
  if (enabled !== undefined) workspace.enabled = enabled
  const isDefault = optionalBoolean(item, 'default', operation, `${field}.default`)
  if (isDefault !== undefined) workspace.default = isDefault
  const legacy = optionalBoolean(item, 'legacy', operation, `${field}.legacy`)
  if (legacy !== undefined) workspace.legacy = legacy
  const hostRoot = optionalString(item, 'hostRoot', operation, `${field}.hostRoot`)
  if (hostRoot !== undefined) workspace.hostRoot = hostRoot
  if (item.instances !== undefined) {
    const instances = requireRecordValue(item.instances, operation, `${field}.instances`)
    workspace.instances = {
      total: requireNumber(instances, 'total', operation, `${field}.instances.total`),
      byCapability: countRecord(instances, 'byCapability', operation, `${field}.instances.byCapability`),
    }
  }
  return workspace
}

function mapInstalledVersion(value: unknown, operation: string, field: string): AdminInstalledVersion {
  const item = requireRecordValue(value, operation, field)
  const version = requireString(item, 'version', operation, { field: `${field}.version`, nonEmpty: true })
  const out: AdminInstalledVersion = { version }
  const sourceRepoId = optionalString(item, 'sourceRepoId', operation, `${field}.sourceRepoId`)
  if (sourceRepoId !== undefined) out.sourceRepoId = sourceRepoId
  const sha256 = optionalString(item, 'sha256', operation, `${field}.sha256`)
  if (sha256 !== undefined) out.sha256 = sha256
  const size = optionalNumber(item, 'size', operation, `${field}.size`)
  if (size !== undefined) out.size = size
  const installedAtMs = optionalNumber(item, 'installedAtMs', operation, `${field}.installedAtMs`)
  if (installedAtMs !== undefined) out.installedAtMs = installedAtMs
  const serverApi = optionalString(item, 'serverApi', operation, `${field}.serverApi`)
  if (serverApi !== undefined) out.serverApi = serverApi
  const capabilities = optionalStringArray(item, 'capabilities', operation, `${field}.capabilities`)
  if (capabilities !== undefined) out.capabilities = capabilities
  const hostApi = optionalStringArray(item, 'hostApi', operation, `${field}.hostApi`)
  if (hostApi !== undefined) out.hostApi = hostApi
  const permissions = optionalPermissions(item, 'permissions', operation, `${field}.permissions`)
  if (permissions !== undefined) out.permissions = permissions
  const ext = optionalExtension(item, 'clientExtension', operation, `${field}.clientExtension`)
  if (ext !== undefined) out.clientExtension = ext
  return out
}

function mapPluginInfo(value: unknown, operation: string, field: string): AdminPluginInfo {
  const item = requireRecordValue(value, operation, field)
  const pluginId = requireString(item, 'pluginId', operation, { field: `${field}.pluginId`, nonEmpty: true })
  const out: AdminPluginInfo = { pluginId }
  const builtin = optionalBoolean(item, 'builtin', operation, `${field}.builtin`)
  if (builtin !== undefined) out.builtin = builtin
  const managed = optionalBoolean(item, 'managed', operation, `${field}.managed`)
  if (managed !== undefined) out.managed = managed
  const enabled = optionalBoolean(item, 'enabled', operation, `${field}.enabled`)
  if (enabled !== undefined) out.enabled = enabled
  for (const [key, target] of [
    ['activeVersion', 'activeVersion'],
    ['previousVersion', 'previousVersion'],
    ['version', 'version'],
    ['source', 'source'],
    ['sourceRepoId', 'sourceRepoId'],
    ['state', 'state'],
    ['code', 'code'],
  ] as const) {
    const value = optionalString(item, key, operation, `${field}.${key}`)
    if (value !== undefined) out[target] = value
  }
  for (const [key, target] of [
    ['healthy', 'healthy'],
    ['failed', 'failed'],
    ['disabled', 'disabled'],
    ['restarting', 'restarting'],
  ] as const) {
    const value = optionalBoolean(item, key, operation, `${field}.${key}`)
    if (value !== undefined) out[target] = value
  }
  const capabilities = optionalStringArray(item, 'capabilities', operation, `${field}.capabilities`)
  if (capabilities !== undefined) out.capabilities = capabilities
  const hostApi = optionalStringArray(item, 'hostApi', operation, `${field}.hostApi`)
  if (hostApi !== undefined) out.hostApi = hostApi
  const permissions = optionalPermissions(item, 'permissions', operation, `${field}.permissions`)
  if (permissions !== undefined) out.permissions = permissions
  const ext = optionalExtension(item, 'clientExtension', operation, `${field}.clientExtension`)
  if (ext !== undefined) out.clientExtension = ext
  if (item.versions !== undefined) {
    const raw = requireArray(item, 'versions', operation, `${field}.versions`)
    out.versions = raw.map((entry, index) => mapInstalledVersion(entry, operation, `${field}.versions[${index}]`))
  }
  return out
}

function mapAvailableVersion(value: unknown, operation: string, field: string): AdminAvailableVersion {
  const item = requireRecordValue(value, operation, field)
  const version = requireString(item, 'version', operation, { field: `${field}.version`, nonEmpty: true })
  const out: AdminAvailableVersion = { version }
  const serverApi = optionalString(item, 'serverApi', operation, `${field}.serverApi`)
  if (serverApi !== undefined) out.serverApi = serverApi
  const capabilities = optionalStringArray(item, 'capabilities', operation, `${field}.capabilities`)
  if (capabilities !== undefined) out.capabilities = capabilities
  const hostApi = optionalStringArray(item, 'hostApi', operation, `${field}.hostApi`)
  if (hostApi !== undefined) out.hostApi = hostApi
  const permissions = optionalPermissions(item, 'permissions', operation, `${field}.permissions`)
  if (permissions !== undefined) out.permissions = permissions
  const sha256 = optionalString(item, 'sha256', operation, `${field}.sha256`)
  if (sha256 !== undefined) out.sha256 = sha256
  const size = optionalNumber(item, 'size', operation, `${field}.size`)
  if (size !== undefined) out.size = size
  const compatible = optionalBoolean(item, 'compatible', operation, `${field}.compatible`)
  if (compatible !== undefined) out.compatible = compatible
  const ext = optionalExtension(item, 'clientExtension', operation, `${field}.clientExtension`)
  if (ext !== undefined) out.clientExtension = ext
  return out
}

function mapAvailablePlugin(value: unknown, operation: string, field: string): AdminAvailablePlugin {
  const item = requireRecordValue(value, operation, field)
  const repoId = requireString(item, 'repoId', operation, { field: `${field}.repoId`, nonEmpty: true })
  const pluginId = requireString(item, 'pluginId', operation, { field: `${field}.pluginId`, nonEmpty: true })
  const rawVersions = requireArray(item, 'versions', operation, `${field}.versions`)
  const out: AdminAvailablePlugin = {
    repoId,
    pluginId,
    versions: rawVersions.map((entry, index) => mapAvailableVersion(entry, operation, `${field}.versions[${index}]`)),
  }
  const name = optionalString(item, 'name', operation, `${field}.name`)
  if (name !== undefined) out.name = name
  const summary = optionalString(item, 'summary', operation, `${field}.summary`)
  if (summary !== undefined) out.summary = summary
  return out
}

function mapOperation(value: unknown, operation: string, field: string): AdminOperation {
  const item = requireRecordValue(value, operation, field)
  const operationId = requireString(item, 'operationId', operation, { field: `${field}.operationId`, nonEmpty: true })
  const op = requireString(item, 'op', operation, { field: `${field}.op` })
  const stateValue = requireString(item, 'state', operation, { field: `${field}.state` })
  if (stateValue !== 'queued' && stateValue !== 'running' && stateValue !== 'succeeded' && stateValue !== 'failed') {
    protocolError(operation, `result field "${field}.state" is not a valid operation state`, { field: `${field}.state` })
  }
  const out: AdminOperation = { operationId, op, state: stateValue }
  for (const key of ['pluginId', 'version', 'repoId', 'phase', 'errorCode', 'errorMessage'] as const) {
    const value = optionalString(item, key, operation, `${field}.${key}`)
    if (value !== undefined) out[key] = value
  }
  for (const key of ['createdAtMs', 'startedAtMs', 'updatedAtMs', 'finishedAtMs'] as const) {
    const value = optionalNumber(item, key, operation, `${field}.${key}`)
    if (value !== undefined) out[key] = value
  }
  return out
}

function mapOperationResult(result: JsonObject, operation: string): AdminPluginOperationResult {
  const operationId = requireString(result, 'operationId', operation, { field: 'operationId', nonEmpty: true })
  const mapped = mapOperation(result.operation, operation, 'operation')
  return { operationId, operation: mapped }
}

function mapSingleOperation(result: JsonObject, operation: string): AdminOperationResult {
  const op = mapOperation(result.operation, operation, 'operation')
  const out: AdminOperationResult = { operation: op }
  const operationId = optionalString(result, 'operationId', operation, 'operationId')
  if (operationId !== undefined) out.operationId = operationId
  return out
}

function mapMutationDetails(result: JsonObject, operation: string): AdminPluginMutationDetails {
  const details: AdminPluginMutationDetails = {}
  const stopped = optionalNumber(result, 'stoppedInstances', operation, 'stoppedInstances')
  if (stopped !== undefined) details.stoppedInstances = stopped
  const reloaded = optionalStringArray(result, 'reloadedPlugins', operation, 'reloadedPlugins')
  if (reloaded !== undefined) details.reloadedPlugins = reloaded
  const warnings = optionalStringArray(result, 'warnings', operation, 'warnings')
  if (warnings !== undefined) details.warnings = warnings
  return details
}

const ADMIN_AUDIT_EVENT_KEYS = [
  'id',
  'tsMs',
  'op',
  'source',
  'deviceId',
  'ok',
  'code',
  'accessMode',
  'effectiveRole',
  'targetDeviceId',
  'targetWorkspaceId',
  'targetPluginId',
  'targetJobId',
] as const

const ADMIN_AUDIT_TARGET_KEYS = [
  'accessMode',
  'effectiveRole',
  'targetDeviceId',
  'targetWorkspaceId',
  'targetPluginId',
  'targetJobId',
] as const

function assertKnownKeys(
  record: JsonObject,
  allowed: readonly string[],
  operation: string,
  field: string,
): void {
  const known = new Set(allowed)
  for (const key of Object.keys(record)) {
    if (!known.has(key)) {
      protocolError(operation, `result field "${field}.${key}" is not recognized`, {
        field: `${field}.${key}`,
      })
    }
  }
}

function requireNonNegativeInteger(
  record: JsonObject,
  key: string,
  operation: string,
  field: string = key,
): number {
  const value = record[key]
  if (typeof value !== 'number' || !Number.isInteger(value) || value < 0) {
    protocolError(operation, `result field "${field}" must be a non-negative integer`, {
      field,
    })
  }
  return value
}

function mapAuditEvent(value: unknown, operation: string, field: string): AdminAuditEvent {
  const item = requireRecordValue(value, operation, field)
  assertKnownKeys(item, ADMIN_AUDIT_EVENT_KEYS, operation, field)
  const event: AdminAuditEvent = {
    id: requireNonNegativeInteger(item, 'id', operation, `${field}.id`),
    tsMs: requireNonNegativeInteger(item, 'tsMs', operation, `${field}.tsMs`),
    op: requireString(item, 'op', operation, { field: `${field}.op` }),
    source: requireString(item, 'source', operation, { field: `${field}.source` }),
    deviceId: requireString(item, 'deviceId', operation, { field: `${field}.deviceId` }),
    ok: requireBoolean(item, 'ok', operation, `${field}.ok`),
    code: requireString(item, 'code', operation, { field: `${field}.code` }),
  }
  for (const key of ADMIN_AUDIT_TARGET_KEYS) {
    const target = optionalString(item, key, operation, `${field}.${key}`)
    if (target !== undefined) event[key] = target
  }
  return event
}

/**
 * Strict parser for `audit.list`. Every event requires id/tsMs as non-negative
 * integers, op/source/deviceId/code as strings, ok as a boolean and only the
 * documented target/mode/role keys; unknown keys or malformed values become
 * local `client.protocol_error` failures.
 */
export function parseAdminAuditListResult(
  result: unknown,
  operation: string = `${ADMIN_CAPABILITY}/audit.list`,
): AdminAuditListResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownKeys(result, ['events'], operation, 'result')
  const rawEvents = requireArray(result, 'events', operation)
  return {
    events: rawEvents.map((value, index) =>
      mapAuditEvent(value, operation, `events[${index}]`),
    ),
  }
}

function pluginSettingsRecord(value: unknown, operation: string, field: string): JsonObject {
  if (!isRecord(value)) {
    protocolError(operation, `field "${field}" must be an object`, { field })
  }
  return value
}

function assertKnownPluginSettingsKeys(
  record: JsonObject,
  allowed: readonly string[],
  operation: string,
  field: string,
): void {
  const known = new Set(allowed)
  for (const key of Object.keys(record)) {
    if (!known.has(key)) {
      protocolError(operation, `field "${field}.${key}" is not recognized`, {
        field: `${field}.${key}`,
      })
    }
  }
}

function mapHosttermSettings(
  value: unknown,
  operation: string,
  field: string,
): AdminHosttermSettings {
  const item = pluginSettingsRecord(value, operation, field)
  assertKnownPluginSettingsKeys(item, ['enabled', 'sources'], operation, field)
  const enabled = item.enabled
  if (typeof enabled !== 'boolean') {
    protocolError(operation, `field "${field}.enabled" must be a boolean`, {
      field: `${field}.enabled`,
    })
  }
  const rawSources = item.sources
  if (!Array.isArray(rawSources)) {
    protocolError(operation, `field "${field}.sources" must be an array`, {
      field: `${field}.sources`,
    })
  }
  if (rawSources.length === 0) {
    protocolError(operation, `field "${field}.sources" must contain at least one of tmux, screen`, {
      field: `${field}.sources`,
    })
  }
  const sources = rawSources.map((source, index) => {
    const itemField = `${field}.sources[${index}]`
    if (typeof source !== 'string') {
      protocolError(operation, `field "${itemField}" must be a string`, { field: itemField })
    }
    if (!(ADMIN_HOSTTERM_SOURCES as readonly string[]).includes(source)) {
      protocolError(operation, `field "${itemField}" must be tmux or screen`, { field: itemField })
    }
    return source
  })
  return { enabled, sources }
}

function mapCodeServerSettings(
  value: unknown,
  operation: string,
  field: string,
): AdminCodeServerSettings {
  const item = pluginSettingsRecord(value, operation, field)
  assertKnownPluginSettingsKeys(
    item,
    ['workspace', 'syncProfile', 'syncExtensions', 'profileSource', 'extensionsSource'],
    operation,
    field,
  )
  const readString = (key: 'workspace' | 'profileSource' | 'extensionsSource'): string => {
    const raw = item[key]
    if (typeof raw !== 'string') {
      protocolError(operation, `field "${field}.${key}" must be a string`, {
        field: `${field}.${key}`,
      })
    }
    return raw
  }
  const readBoolean = (key: 'syncProfile' | 'syncExtensions'): boolean => {
    const raw = item[key]
    if (typeof raw !== 'boolean') {
      protocolError(operation, `field "${field}.${key}" must be a boolean`, {
        field: `${field}.${key}`,
      })
    }
    return raw
  }
  return {
    workspace: readString('workspace'),
    syncProfile: readBoolean('syncProfile'),
    syncExtensions: readBoolean('syncExtensions'),
    profileSource: readString('profileSource'),
    extensionsSource: readString('extensionsSource'),
  }
}

function mapPluginSettings(value: unknown, operation: string, field: string): AdminPluginSettings {
  const item = pluginSettingsRecord(value, operation, field)
  assertKnownPluginSettingsKeys(item, ['hostterm', 'codeServer'], operation, field)
  return {
    hostterm: mapHosttermSettings(item.hostterm, operation, `${field}.hostterm`),
    codeServer: mapCodeServerSettings(item.codeServer, operation, `${field}.codeServer`),
  }
}

/**
 * Strict parser for `pluginSettings.get/update/reset` results: exactly
 * `{settings, restartRequired}` with only the documented, non-secret settings
 * fields. Unknown keys, wrong types and sources outside tmux/screen become
 * local `client.protocol_error` failures.
 */
export function parseAdminPluginSettingsResult(
  result: unknown,
  operation: string = `${ADMIN_CAPABILITY}/pluginSettings.get`,
): AdminPluginSettingsResult {
  if (!isRecord(result)) {
    protocolError(operation, 'result must be an object')
  }
  assertKnownPluginSettingsKeys(result, ['settings', 'restartRequired'], operation, 'result')
  const settings = mapPluginSettings(result.settings, operation, 'settings')
  const restartRequired = result.restartRequired
  if (typeof restartRequired !== 'boolean') {
    protocolError(operation, 'result field "restartRequired" must be a boolean', {
      field: 'restartRequired',
    })
  }
  return { settings, restartRequired }
}

/** Validate the full whitelist object sent as the update `settings` param. */
function validatePluginSettingsUpdate(
  value: unknown,
  operation: string,
): AdminPluginSettings {
  return mapPluginSettings(value, operation, 'settings')
}

/**
 * Typed remote `platform.admin.v1` client. All operations go through the
 * reserved remote capability; the server's AdminCall remains authoritative for
 * managed vs owner policy (owner mode permits pair/revoke and workspace
 * root/create/remove/default). It never sends credentials or raw host paths
 * except the explicit workspace root for owner/local operations.
 */
export class AdminClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  private async call(op: string, params: Record<string, unknown>): Promise<JsonObject> {
    const operation = `${ADMIN_CAPABILITY}/${op}`
    const outcome = await this.connection.request(ADMIN_CAPABILITY, op, { params })
    return requireResult(outcome, operation)
  }

  async statusGet(): Promise<AdminStatusResult> {
    const operation = `${ADMIN_CAPABILITY}/status.get`
    const result = await this.call('status.get', {})
    const ready = requireBoolean(result, 'ready', operation)
    const revision = requireNumber(result, 'revision', operation)
    const rawWorkspaces = requireArray(result, 'workspaces', operation)
    const workspaces = rawWorkspaces.map((entry, index) => mapWorkspace(entry, operation, `workspaces[${index}]`))
    const rawPlugins = requireArray(result, 'plugins', operation)
    const plugins = rawPlugins.map((entry, index) => mapPluginInfo(entry, operation, `plugins[${index}]`))
    const rawInstances = requireRecordValue(result.instances, operation, 'instances')
    const counts: AdminInstanceCounts = {
      total: requireNumber(rawInstances, 'total', operation, 'instances.total'),
      byCapability: countRecord(rawInstances, 'byCapability', operation, 'instances.byCapability'),
    }
    const rawDevices = requireRecordValue(result.devices, operation, 'devices')
    const devices: AdminStatusResult['devices'] = {
      total: requireNumber(rawDevices, 'total', operation, 'devices.total'),
      admin: requireNumber(rawDevices, 'admin', operation, 'devices.admin'),
      revoked: requireNumber(rawDevices, 'revoked', operation, 'devices.revoked'),
    }
    const active = optionalNumber(rawDevices, 'activeConnections', operation, 'devices.activeConnections')
    if (active !== undefined) devices.activeConnections = active
    const rawJobs = requireRecordValue(result.jobs, operation, 'jobs')
    const jobs = { running: requireNumber(rawJobs, 'running', operation, 'jobs.running') }
    const out: AdminStatusResult = {
      ready,
      revision,
      workspaces,
      instances: counts,
      plugins,
      devices,
      jobs,
    }
    const sessionId = optionalString(result, 'sessionId', operation, 'sessionId')
    if (sessionId !== undefined) out.sessionId = sessionId
    const defaultWorkspaceId = optionalString(result, 'defaultWorkspaceId', operation, 'defaultWorkspaceId')
    if (defaultWorkspaceId !== undefined) out.defaultWorkspaceId = defaultWorkspaceId
    return out
  }

  async instancesList(filter: AdminInstancesFilter = {}): Promise<AdminInstancesListResult> {
    const operation = `${ADMIN_CAPABILITY}/instances.list`
    const params: Record<string, unknown> = {}
    if (filter.workspaceId !== undefined) params.workspaceId = filter.workspaceId
    const result = await this.call('instances.list', params)
    const raw = requireArray(result, 'instances', operation)
    const instances = raw.map((value, index): AdminInstanceInfo => {
      const field = `instances[${index}]`
      const item = requireRecordValue(value, operation, field)
      const out: AdminInstanceInfo = {
        instanceId: requireString(item, 'instanceId', operation, { field: `${field}.instanceId`, nonEmpty: true }),
        capability: requireString(item, 'capability', operation, { field: `${field}.capability`, nonEmpty: true }),
        pluginId: requireString(item, 'pluginId', operation, { field: `${field}.pluginId`, nonEmpty: true }),
      }
      const workspaceId = optionalString(item, 'workspaceId', operation, `${field}.workspaceId`)
      if (workspaceId !== undefined) out.workspaceId = workspaceId
      const registeredAtMs = optionalNumber(item, 'registeredAtMs', operation, `${field}.registeredAtMs`)
      if (registeredAtMs !== undefined) out.registeredAtMs = registeredAtMs
      return out
    })
    return { instances }
  }

  async workspacesList(): Promise<AdminWorkspacesListResult> {
    const operation = `${ADMIN_CAPABILITY}/workspaces.list`
    const result = await this.call('workspaces.list', {})
    const revision = requireNumber(result, 'revision', operation)
    const defaultWorkspaceId = requireString(result, 'defaultWorkspaceId', operation, { field: 'defaultWorkspaceId' })
    const raw = requireArray(result, 'workspaces', operation)
    const workspaces = raw.map((value, index) => mapWorkspace(value, operation, `workspaces[${index}]`))
    return { revision, defaultWorkspaceId, workspaces }
  }

  async workspacesUpdate(params: AdminWorkspaceUpdateParams): Promise<AdminWorkspaceMutationResult> {
    const operation = `${ADMIN_CAPABILITY}/workspaces.update`
    const requestParams: Record<string, unknown> = { workspaceId: params.workspaceId }
    if (params.label !== undefined) requestParams.label = params.label
    if (params.scopes !== undefined) requestParams.scopes = [...params.scopes]
    if (params.enabled !== undefined) requestParams.enabled = params.enabled
    if (params.root !== undefined) requestParams.root = params.root
    if (params.force !== undefined) requestParams.force = params.force
    const result = await this.call('workspaces.update', requestParams)
    const revision = requireNumber(result, 'revision', operation)
    const workspaceId = requireString(result, 'workspaceId', operation, { field: 'workspaceId', nonEmpty: true })
    const out: AdminWorkspaceMutationResult = { revision, workspaceId, ...mapMutationDetails(result, operation) }
    if (result.workspace !== undefined) {
      out.workspace = mapWorkspace(result.workspace, operation, 'workspace')
    }
    return out
  }

  /** Owner/local operation: creates a workspace with an explicit host root. */
  async workspacesCreate(params: AdminWorkspaceCreateParams): Promise<AdminWorkspaceMutationResult> {
    const operation = `${ADMIN_CAPABILITY}/workspaces.create`
    const requestParams: Record<string, unknown> = {
      workspaceId: params.workspaceId,
      label: params.label,
      root: params.root,
      scopes: [...params.scopes],
    }
    if (params.force !== undefined) requestParams.force = params.force
    const result = await this.call('workspaces.create', requestParams)
    const revision = requireNumber(result, 'revision', operation)
    const workspaceId = requireString(result, 'workspaceId', operation, { field: 'workspaceId', nonEmpty: true })
    const out: AdminWorkspaceMutationResult = { revision, workspaceId, ...mapMutationDetails(result, operation) }
    if (result.workspace !== undefined) out.workspace = mapWorkspace(result.workspace, operation, 'workspace')
    return out
  }

  /** Owner/local operation: removes a workspace registry entry (files are kept). */
  async workspacesRemove(params: AdminWorkspaceRefParams): Promise<AdminWorkspaceMutationResult> {
    const operation = `${ADMIN_CAPABILITY}/workspaces.remove`
    const requestParams: Record<string, unknown> = { workspaceId: params.workspaceId }
    if (params.force !== undefined) requestParams.force = params.force
    const result = await this.call('workspaces.remove', requestParams)
    const revision = requireNumber(result, 'revision', operation)
    const workspaceId = requireString(result, 'workspaceId', operation, { field: 'workspaceId', nonEmpty: true })
    return { revision, workspaceId, ...mapMutationDetails(result, operation) }
  }

  /** Owner/local operation: marks an existing workspace as the default. */
  async workspacesSetDefault(params: AdminWorkspaceRefParams): Promise<AdminWorkspaceMutationResult> {
    const operation = `${ADMIN_CAPABILITY}/workspaces.setDefault`
    const requestParams: Record<string, unknown> = { workspaceId: params.workspaceId }
    if (params.force !== undefined) requestParams.force = params.force
    const result = await this.call('workspaces.setDefault', requestParams)
    const revision = requireNumber(result, 'revision', operation)
    const workspaceId = requireString(result, 'workspaceId', operation, { field: 'workspaceId', nonEmpty: true })
    return { revision, workspaceId, ...mapMutationDetails(result, operation) }
  }

  /** Owner operation: generates a pairing code/link on the server. */
  async pair(role?: string): Promise<AdminPairResult> {
    const operation = `${ADMIN_CAPABILITY}/pair`
    const params: Record<string, unknown> = {}
    if (role !== undefined) params.role = role
    const result = await this.call('pair', params)
    const code = requireString(result, 'code', operation, { field: 'code', nonEmpty: true })
    const url = requireString(result, 'url', operation, { field: 'url', nonEmpty: true })
    const expiresAtMs = requireNumber(result, 'expiresAtMs', operation, 'expiresAtMs')
    const resultRole = optionalString(result, 'role', operation, 'role')
    return { code, url, expiresAtMs, role: resultRole ?? 'operator' }
  }

  async pluginGrantsList(filter: AdminFilter = {}): Promise<AdminPluginGrantsListResult> {
    const operation = `${ADMIN_CAPABILITY}/pluginGrants.list`
    const params: Record<string, unknown> = {}
    if (filter.pluginId !== undefined) params.pluginId = filter.pluginId
    if (filter.workspaceId !== undefined) params.workspaceId = filter.workspaceId
    const result = await this.call('pluginGrants.list', params)
    const revision = requireNumber(result, 'revision', operation)
    const raw = requireArray(result, 'grants', operation)
    const grants = raw.map((value, index): AdminGrantEntry => {
      const field = `grants[${index}]`
      const item = requireRecordValue(value, operation, field)
      const entry: AdminGrantEntry = {
        pluginId: requireString(item, 'pluginId', operation, { field: `${field}.pluginId`, nonEmpty: true }),
        workspaceId: requireString(item, 'workspaceId', operation, { field: `${field}.workspaceId`, nonEmpty: true }),
        scopes: stringArray(item, 'scopes', operation, `${field}.scopes`),
      }
      const effective = optionalStringArray(item, 'effectiveScopes', operation, `${field}.effectiveScopes`)
      if (effective !== undefined) entry.effectiveScopes = effective
      return entry
    })
    return { revision, grants }
  }

  async pluginGrantsSet(params: AdminPluginGrantsSetParams): Promise<AdminPluginGrantsSetResult> {
    const operation = `${ADMIN_CAPABILITY}/pluginGrants.set`
    const requestParams: Record<string, unknown> = {
      pluginId: params.pluginId,
      workspaceId: params.workspaceId,
      scopes: [...params.scopes],
    }
    if (params.force !== undefined) requestParams.force = params.force
    const result = await this.call('pluginGrants.set', requestParams)
    const revision = requireNumber(result, 'revision', operation)
    const pluginId = requireString(result, 'pluginId', operation, { field: 'pluginId', nonEmpty: true })
    const workspaceId = requireString(result, 'workspaceId', operation, { field: 'workspaceId', nonEmpty: true })
    const scopes = stringArray(result, 'scopes', operation, 'scopes')
    const out: AdminPluginGrantsSetResult = {
      revision,
      pluginId,
      workspaceId,
      scopes,
      ...mapMutationDetails(result, operation),
    }
    const effective = optionalStringArray(result, 'effectiveScopes', operation, 'effectiveScopes')
    if (effective !== undefined) out.effectiveScopes = effective
    return out
  }

  async pluginsList(): Promise<AdminPluginsListResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.list`
    const result = await this.call('plugins.list', {})
    const raw = requireArray(result, 'plugins', operation)
    return { plugins: raw.map((value, index) => mapPluginInfo(value, operation, `plugins[${index}]`)) }
  }

  async pluginsAvailable(repoId?: string): Promise<AdminPluginsAvailableResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.available`
    const params: Record<string, unknown> = {}
    if (repoId !== undefined) params.repoId = repoId
    const result = await this.call('plugins.available', params)
    const raw = requireArray(result, 'plugins', operation)
    return {
      plugins: raw.map((value, index) => mapAvailablePlugin(value, operation, `plugins[${index}]`)),
    }
  }

  async pluginsInstall(params: AdminPluginsInstallParams): Promise<AdminPluginOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.install`
    const requestParams: Record<string, unknown> = {
      repoId: params.repoId,
      pluginId: params.pluginId,
      version: params.version,
    }
    if (params.enable !== undefined) requestParams.enable = params.enable
    return mapOperationResult(await this.call('plugins.install', requestParams), operation)
  }

  async pluginsUpdate(params: AdminPluginsUpdateParams): Promise<AdminPluginOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.update`
    const requestParams: Record<string, unknown> = { pluginId: params.pluginId }
    if (params.version !== undefined) requestParams.version = params.version
    if (params.repoId !== undefined) requestParams.repoId = params.repoId
    return mapOperationResult(await this.call('plugins.update', requestParams), operation)
  }

  async pluginsEnable(params: AdminPluginsEnableParams): Promise<AdminPluginOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.enable`
    const requestParams: Record<string, unknown> = { pluginId: params.pluginId }
    if (params.version !== undefined) requestParams.version = params.version
    return mapOperationResult(await this.call('plugins.enable', requestParams), operation)
  }

  async pluginsDisable(params: AdminPluginsDisableParams): Promise<AdminPluginOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.disable`
    return mapOperationResult(
      await this.call('plugins.disable', { pluginId: params.pluginId }),
      operation,
    )
  }

  async pluginsRemove(params: AdminPluginsRemoveParams): Promise<AdminPluginOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.remove`
    return mapOperationResult(
      await this.call('plugins.remove', { pluginId: params.pluginId }),
      operation,
    )
  }

  async pluginsRollback(params: AdminPluginsRollbackParams): Promise<AdminPluginOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.rollback`
    const requestParams: Record<string, unknown> = { pluginId: params.pluginId }
    if (params.version !== undefined) requestParams.version = params.version
    return mapOperationResult(await this.call('plugins.rollback', requestParams), operation)
  }

  async pluginsOperation(operationId: string): Promise<AdminOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/plugins.operation`
    return mapSingleOperation(await this.call('plugins.operation', { operationId }), operation)
  }

  async jobsGet(id: string): Promise<AdminOperationResult> {
    const operation = `${ADMIN_CAPABILITY}/jobs.get`
    return mapSingleOperation(await this.call('jobs.get', { jobId: id }), operation)
  }

  async jobsList(): Promise<AdminJobsListResult> {
    const operation = `${ADMIN_CAPABILITY}/jobs.list`
    const result = await this.call('jobs.list', {})
    const raw = requireArray(result, 'jobs', operation)
    return { jobs: raw.map((value, index) => mapOperation(value, operation, `jobs[${index}]`)) }
  }

  async devicesList(includeRevoked?: boolean): Promise<AdminDevicesListResult> {
    const operation = `${ADMIN_CAPABILITY}/devices.list`
    const params: Record<string, unknown> = {}
    if (includeRevoked !== undefined) params.includeRevoked = includeRevoked
    const result = await this.call('devices.list', params)
    const raw = requireArray(result, 'devices', operation)
    const devices = raw.map((value, index): AdminDeviceInfo => {
      const field = `devices[${index}]`
      const item = requireRecordValue(value, operation, field)
      const out: AdminDeviceInfo = {
        deviceId: requireString(item, 'deviceId', operation, { field: `${field}.deviceId`, nonEmpty: true }),
      }
      for (const key of ['name', 'role'] as const) {
        const v = optionalString(item, key, operation, `${field}.${key}`)
        if (v !== undefined) out[key] = v
      }
      for (const key of ['effectiveRole', 'accessMode'] as const) {
        const v = optionalString(item, key, operation, `${field}.${key}`)
        if (v !== undefined) out[key] = v
      }
      const online = optionalBoolean(item, 'online', operation, `${field}.online`)
      if (online !== undefined) out.online = online
      for (const key of ['createdAtMs', 'lastSeenMs', 'revokedAtMs'] as const) {
        const v = optionalNumber(item, key, operation, `${field}.${key}`)
        if (v !== undefined) out[key] = v
      }
      return out
    })
    return { devices }
  }

  /** Owner operation: revokes a paired device immediately. */
  async devicesRevoke(deviceId: string): Promise<void> {
    await this.call('devices.revoke', { deviceId })
  }

  /**
   * Renames a paired device (managed admin+remote and owner; empty name clears
   * the display name). Role/token/lastSeen/revocation state are unaffected.
   */
  async devicesRename(deviceId: string, name: string): Promise<void> {
    await this.call('devices.rename', { deviceId, name })
  }

  /**
   * Read-only list of recent mutating management operations, newest first as
   * returned by the server. `limit` defaults to 50 and must be an integer in
   * 1..200; invalid limits fail locally without sending a request.
   */
  async auditList(limit: number = 50): Promise<AdminAuditListResult> {
    const operation = `${ADMIN_CAPABILITY}/audit.list`
    if (
      typeof limit !== 'number' ||
      !Number.isInteger(limit) ||
      limit < ADMIN_AUDIT_MIN_LIMIT ||
      limit > ADMIN_AUDIT_MAX_LIMIT
    ) {
      protocolError(
        operation,
        `limit must be an integer between ${ADMIN_AUDIT_MIN_LIMIT} and ${ADMIN_AUDIT_MAX_LIMIT}`,
        { field: 'limit' },
      )
    }
    const result = await this.call('audit.list', { limit })
    return parseAdminAuditListResult(result, operation)
  }

  /** Read the effective non-secret plugin settings plus restart state. */
  async pluginSettingsGet(): Promise<AdminPluginSettingsResult> {
    const operation = `${ADMIN_CAPABILITY}/pluginSettings.get`
    const result = await this.call('pluginSettings.get', {})
    return parseAdminPluginSettingsResult(result, operation)
  }

  /**
   * Replace the plugin settings overlay with the complete whitelist object.
   * The server rejects malformed paths/conditions; this client only validates
   * the known fields, types and hostterm source names before sending
   * `{settings}` (the update requires all whitelist fields).
   */
  async pluginSettingsUpdate(settings: AdminPluginSettings): Promise<AdminPluginSettingsResult> {
    const operation = `${ADMIN_CAPABILITY}/pluginSettings.update`
    const payload = validatePluginSettingsUpdate(settings, operation)
    const result = await this.call('pluginSettings.update', { settings: payload })
    return parseAdminPluginSettingsResult(result, operation)
  }

  /** Delete the overlay and return the restored config.toml settings. */
  async pluginSettingsReset(): Promise<AdminPluginSettingsResult> {
    const operation = `${ADMIN_CAPABILITY}/pluginSettings.reset`
    const result = await this.call('pluginSettings.reset', {})
    return parseAdminPluginSettingsResult(result, operation)
  }
}
