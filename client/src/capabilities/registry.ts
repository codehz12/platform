import type { Connection } from '../transport/connection'
import { AdminClient } from './admin/client'
import { BrowserClient } from './browser/client'
import { DshRemoteClient } from './dshremote/client'
import { ExtensionsClient } from './extensions/client'
import { FS_CAPABILITY, FsClient } from './fs/client'
import { HOSTTERM_CAPABILITY, HosttermClient } from './hostterm/client'
import { PTY_CAPABILITY, PtyClient } from './pty/client'
import { WebappClient } from './webapp/client'
import { WebtaskClient } from './webtask/client'
import { WorkspacesClient } from './workspaces/client'

/** Capability ids the client announces in `hello.capabilities`. */
export const SUPPORTED_CAPABILITIES = [PTY_CAPABILITY, FS_CAPABILITY, HOSTTERM_CAPABILITY] as const

export type SupportedCapability = (typeof SUPPORTED_CAPABILITIES)[number]

export interface CapabilityClients {
  readonly pty: PtyClient
  readonly fs: FsClient
  readonly hostterm: HosttermClient
  readonly workspaces: WorkspacesClient
  readonly admin: AdminClient
  readonly extensions: ExtensionsClient
  readonly webapp: WebappClient
  readonly dshremote: DshRemoteClient
  readonly browser: BrowserClient
  readonly webtask: WebtaskClient
}

/**
 * Constructs the per-connection typed capability clients. Each method forwards
 * through the injected Connection and validates/maps the reply itself; the
 * clients hold no DOM or renderer state.
 */
export function createCapabilityClients(connection: Connection): CapabilityClients {
  return {
    pty: new PtyClient(connection),
    fs: new FsClient(connection),
    hostterm: new HosttermClient(connection),
    workspaces: new WorkspacesClient(connection),
    admin: new AdminClient(connection),
    extensions: new ExtensionsClient(connection),
    webapp: new WebappClient(connection),
    dshremote: new DshRemoteClient(connection),
    browser: new BrowserClient(connection),
    webtask: new WebtaskClient(connection),
  }
}
