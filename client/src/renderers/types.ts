import type { HostAPI } from '../host'
import type { Direction, Limits, Mode, ProtoError } from '../protocol/types'

/**
 * Round-1 Renderer contract (design/client/renderers/README.md and
 * design/plan/client-implementation.md §3).
 *
 * Renderers may import the Host API, protocol types and this layer only. The
 * stream/request shapes below intentionally mirror transport's
 * StreamHandle/RequestOutcome structurally so renderers/ stays free of
 * transport imports while the Shell can adapt a real Connection without
 * translating frames (see tests/unit/renderers.test.ts for the type check).
 */

/** Built-in Renderer ids (P0 terminal/files + P1g extension + Wave 3 webapp + Wave 7 browser). */
export type RendererId = 'terminal' | 'files' | 'extension' | 'webapp' | 'dshremote' | 'browser'

/** Capability each Renderer binds to (extension.v1 uses stable extensionId). */
export type RendererCapability = 'pty.v1' | 'hostterm.v1' | 'fs.v1' | 'extension.v1' | 'webapp.v1' | 'dshremote.v1' | 'browser.v1'

export type Unsubscribe = () => void

/** Mirrors transport.ConnectionState; kept local to avoid renderers→transport. */
export type RendererConnectionState =
  | 'disconnected'
  | 'connecting'
  | 'authenticating'
  | 'ready'
  | 'reconnecting'
  | 'blocked'

/** Frame delivered to a Renderer; `mode`/`content` are interpreted by capabilities. */
export interface RendererIncomingFrame {
  seq: number
  mode: Mode
  content: string
  payload: Uint8Array
  digest?: string
  error?: ProtoError
}

/** Final frame information passed to `onEnded` after the `end` frame is acked. */
export interface RendererEndInfo {
  seq: number
  content: string
  error?: ProtoError
  payload: Uint8Array
}

/** Owner-facing stream handle injected through RendererContext.request results. */
export interface RendererStreamHandle {
  readonly id: string
  readonly direction: Direction
  readonly content: string
  readonly state: 'open' | 'ended' | 'expired' | 'detached'

  /** The connection layer acks only after the returned promise/apply succeeds. */
  onFrame(fn: (frame: RendererIncomingFrame) => void | Promise<void>): void
  onEnded(fn: (end: RendererEndInfo) => void): void
  onExpired(fn: (error: ProtoError) => void): void
  onAck(fn: (ackedSeq: number, confirmedBytes: number) => void): void

  write(payload: Uint8Array, opts?: { digest?: string }): Promise<void>
  end(): Promise<void>
  drain(): Promise<void>
  detach(): Promise<void>
}

/**
 * Request options Renderers pass through RendererContext.request. `viewId` is
 * injected by the Shell and therefore not part of this shape.
 */
export interface RendererRequestInit {
  instanceId?: string
  target?: string
  params?: Record<string, unknown>
  payload?: Uint8Array
  idempotencyKey?: string
  timeoutMs?: number
}

export interface RendererRequestOutcome {
  result: unknown
  payload?: Uint8Array
  /** Stream handles by capability-defined keys (e.g. `output`/`input`, `data`). */
  streams: Record<string, RendererStreamHandle>
}

/** Read-only connection surface injected into Renderers (no request/socket/token). */
export interface RendererConnection {
  readonly status: RendererConnectionState
  readonly limits?: Limits
  /**
   * Capabilities advertised by the server in `welcome`. Optional so older
   * test doubles keep working; Renderers gating optional UI on a capability
   * treat an absent list as "not supported".
   */
  readonly capabilities?: readonly string[]
  onStatusChange(
    fn: (state: RendererConnectionState, error?: ProtoError) => void,
  ): Unsubscribe
}

/** Visibility/lifecycle notifications owned by the Shell. */
export interface RendererLifecycle {
  onVisibilityChange(fn: (visible: boolean) => void): Unsubscribe
}

/** Binding owned by a View, as persisted in its ViewDefinition. */
export interface ViewBinding {
  capability: RendererCapability
  /**
   * Capability instance id, or for `extension.v1` the stable extensionId
   * (extensionId === pluginId in P1), or for `webapp.v1` the stable appId.
   * For `browser.v1` it is the fixed `browser` instance key. Extension/Webapp
   * Views never create capability instances.
   */
  instanceId: string
  target?: string
  /** P1 workspace binding (files Views); absent in P0 layouts. */
  workspaceId?: string
}

/**
 * Shell-owned hand-off for a pending "send to web" share URL
 * (design/client/web-transfer-v2.md §2/§3). The URL stays in memory only;
 * reading it consumes the pending value so exactly one File View opens the
 * "从网页取回" panel.
 */
export interface WebTransferShare {
  peekWebDownload(): string | undefined
  takeWebDownload(): string | undefined
}

/** Everything the Shell injects into one mounted Renderer instance. */
export interface RendererContext {
  readonly viewId: string
  request(
    capability: string,
    op: string,
    init?: RendererRequestInit,
  ): Promise<RendererRequestOutcome>
  readonly host: HostAPI
  readonly connection: RendererConnection
  readonly lifecycle: RendererLifecycle
  /**
   * Optional Shell-owned hook for Renderers that persist a navigable target
   * (the files Renderer's current path). Updates ViewBinding.target in the
   * local layout; never sends a request. Older test doubles may omit it.
   */
  setViewTarget?: (target: string) => void
  /**
   * Optional pending share URL source (files Renderer). Consumed once on
   * mount after the initial listing succeeds; older test doubles omit it.
   */
  readonly webTransferShare?: WebTransferShare
}

export interface Renderer {
  readonly id: RendererId
  mount(container: HTMLElement, ctx: RendererContext, binding: ViewBinding): Promise<void>
  unmount(): Promise<void>
}

/**
 * Factories are registered rather than singleton Renderers: the Shell creates
 * one Renderer instance per View (design/client/shell.md).
 */
export interface RendererFactory {
  readonly id: RendererId
  create(): Renderer
}

export interface RendererRegistry {
  register(factory: RendererFactory): void
  unregister(id: RendererId): boolean
  has(id: RendererId): boolean
  get(id: RendererId): RendererFactory | undefined
  create(id: RendererId): Renderer
  ids(): readonly RendererId[]
}
