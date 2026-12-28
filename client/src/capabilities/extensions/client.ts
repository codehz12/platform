import type { Connection } from '../../transport/connection'
import {
  protocolError,
  requireArray,
  requireRecordValue,
  requireResult,
  requireString,
} from '../result'

/** P1 extension discovery operation is part of the platform.v1 namespace. */
const EXTENSIONS_OPERATION = 'platform.v1/extensions.list'

/** Modes implemented by the P1 client host; webview/native are P2 and rejected. */
export type ExtensionMode = 'declarative' | 'web'

/** One enabled, installed extension descriptor exposed by the platform. */
export interface ExtensionInfo {
  extensionId: string
  pluginId: string
  name: string
  version: string
  mode: ExtensionMode
  /** Package-relative manifest entry (for example client/extension.json). */
  entry: string
  /** Immutable resource version/hash supplied by the platform. */
  resourceVersion: string
  /** Same-origin absolute platform resource path for the extension entry. */
  resourcePath: string
  /** Optional client API compatibility range. */
  clientApi?: string
  /** Explicit client Host API allowlist (for example clipboard.write). */
  clientHostApi: string[]
  /** Server capability ids whose data this extension may render/use. */
  capabilities: string[]
}

export interface ExtensionsListResult {
  extensions: ExtensionInfo[]
}

/**
 * Typed wrapper for `platform.v1/extensions.list`.
 *
 * The server returns only installed, enabled extensions. Every field is
 * validated before it reaches the Shell/Renderer: malformed replies become a
 * local `client.protocol_error` and no arbitrary resource URL is accepted.
 * The list preserves server order (active extension discovery order).
 */
export class ExtensionsClient {
  protected readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  async list(): Promise<ExtensionsListResult> {
    const outcome = await this.connection.request('platform.v1', 'extensions.list')
    const result = requireResult(outcome, EXTENSIONS_OPERATION)
    const rawExtensions = requireArray(result, 'extensions', EXTENSIONS_OPERATION)
    const extensions = rawExtensions.map((value, index) =>
      mapExtension(value, `${EXTENSIONS_OPERATION}`, `extensions[${index}]`),
    )
    return { extensions }
  }
}

function mapExtension(value: unknown, operation: string, field: string): ExtensionInfo {
  const item = requireRecordValue(value, operation, field)
  const extensionId = requireString(item, 'extensionId', operation, {
    field: `${field}.extensionId`,
    nonEmpty: true,
  })
  const pluginId = requireString(item, 'pluginId', operation, {
    field: `${field}.pluginId`,
    nonEmpty: true,
  })
  const version = requireString(item, 'version', operation, {
    field: `${field}.version`,
    nonEmpty: true,
  })

  let name: string
  if (item.name === undefined) {
    name = extensionId
  } else if (typeof item.name !== 'string') {
    protocolError(operation, `result field "${field}.name" must be a string`, {
      field: `${field}.name`,
    })
  } else {
    name = item.name.length > 0 ? item.name : extensionId
  }

  const mode = requireString(item, 'mode', operation, {
    field: `${field}.mode`,
  })
  if (mode !== 'declarative' && mode !== 'web') {
    protocolError(operation, `result field "${field}.mode" must be declarative or web`, {
      field: `${field}.mode`,
    })
  }

  const entry = requireString(item, 'entry', operation, { field: `${field}.entry` })
  const resourceVersion = requireString(item, 'resourceVersion', operation, {
    field: `${field}.resourceVersion`,
  })
  const resourcePath = requireString(item, 'resourcePath', operation, {
    field: `${field}.resourcePath`,
  })
  if (!isSafeExtensionResourcePath(resourcePath)) {
    protocolError(
      operation,
      `result field "${field}.resourcePath" must be a same-origin /extensions/ path`,
      { field: `${field}.resourcePath` },
    )
  }

  let clientApi: string | undefined
  if (item.clientApi !== undefined) {
    if (typeof item.clientApi !== 'string') {
      protocolError(operation, `result field "${field}.clientApi" must be a string`, {
        field: `${field}.clientApi`,
      })
    }
    clientApi = item.clientApi
  }

  const clientHostApi = mapStringArray(item, 'clientHostApi', operation, field)
  const capabilities = mapStringArray(item, 'capabilities', operation, field)

  return {
    extensionId,
    pluginId,
    name,
    version,
    mode: mode as ExtensionMode,
    entry,
    resourceVersion,
    resourcePath,
    ...(clientApi !== undefined ? { clientApi } : {}),
    clientHostApi,
    capabilities,
  }
}

function mapStringArray(
  item: Record<string, unknown>,
  key: string,
  operation: string,
  field: string,
): string[] {
  const raw = requireArray(item, key, operation, `${field}.${key}`)
  return raw.map((value, index) => {
    if (typeof value !== 'string') {
      protocolError(
        operation,
        `result field "${field}.${key}[${index}]" must be a string`,
        { field: `${field}.${key}[${index}]` },
      )
    }
    return value
  })
}

/**
 * Platform extension resources are absolute same-origin paths under
 * /extensions/. Reject schemes, protocol-relative URLs, backslashes and C0/C1
 * control characters so a descriptor can never smuggle a remote URL into an
 * iframe/fetch.
 */
export function isSafeExtensionResourcePath(value: string): boolean {
  if (!value.startsWith('/extensions/')) return false
  if (value.includes('//') || value.includes('\\')) return false
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) return false
  }
  return true
}
