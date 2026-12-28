import type { HostAPI } from '../../host'
import type { ViewDefinition } from '../../persistence'
import type {
  Renderer,
  RendererConnection,
  RendererContext,
  RendererLifecycle,
  RendererRegistry,
  ViewBinding,
  WebTransferShare,
} from '../../renderers'
import type { Connection } from '../../transport/connection'
import { ConnectionView } from './connection-view'

/** Lifecycle state of a View owned by the ViewHost. */
export type HostedViewState = 'mounting' | 'mounted' | 'error'

export interface ViewHostOptions {
  registry: RendererRegistry
  host: HostAPI
  connection: Connection
  lifecycle: RendererLifecycle
  /**
   * Shell hook used by RendererContext.setViewTarget. Optional so existing
   * Hosts/tests keep the previous shape.
   */
  onSetViewTarget?: (viewId: string, target: string) => void
  /** Optional pending share-URL source exposed to Renderers that consume it. */
  webTransferShare?: WebTransferShare
}

interface HostedView {
  readonly renderer: Renderer
  state: HostedViewState
}

/**
 * Owns local View lifecycle. It creates one Renderer instance per View via the
 * registry, builds the per-View RendererContext (with viewId injected into
 * every request) and calls Renderer.mount/unmount. It never sends a frame or a
 * layout operation itself; all requests go through the injected Connection.
 */
export class ViewHost {
  /** Read-only connection surface shared with Renderers and the status bar. */
  readonly connectionStatus: RendererConnection

  private readonly registry: RendererRegistry
  private readonly host: HostAPI
  private readonly connection: Connection
  private readonly lifecycle: RendererLifecycle
  private readonly onSetViewTarget?: (viewId: string, target: string) => void
  private readonly webTransferShare?: WebTransferShare
  private readonly views = new Map<string, HostedView>()

  constructor(options: ViewHostOptions) {
    this.registry = options.registry
    this.host = options.host
    this.connection = options.connection
    this.lifecycle = options.lifecycle
    this.onSetViewTarget = options.onSetViewTarget
    this.webTransferShare = options.webTransferShare
    this.connectionStatus = new ConnectionView(options.connection)
  }

  /** Builds the RendererContext for one View; viewId is always Shell-assigned. */
  createContext(viewId: string): RendererContext {
    const connection = this.connection
    return {
      viewId,
      request: (capability, op, init) =>
        connection.request(capability, op, { ...init, viewId }),
      host: this.host,
      connection: this.connectionStatus,
      lifecycle: this.lifecycle,
      setViewTarget: (target: string) => {
        this.onSetViewTarget?.(viewId, target)
      },
      ...(this.webTransferShare !== undefined
        ? { webTransferShare: this.webTransferShare }
        : {}),
    }
  }

  /**
   * Creates the renderer, keeps a record even if mount fails (so the Shell can
   * close/unmount the failed view) and marks the state accordingly.
   */
  async mount(view: ViewDefinition, container: HTMLElement): Promise<void> {
    if (this.views.has(view.viewId)) {
      throw new Error(`view already mounted: ${view.viewId}`)
    }

    const renderer = this.registry.create(view.renderer)
    const record: HostedView = { renderer, state: 'mounting' }
    this.views.set(view.viewId, record)

    const binding: ViewBinding = {
      capability: view.binding.capability,
      instanceId: view.binding.instanceId,
      ...(view.binding.target !== undefined ? { target: view.binding.target } : {}),
      ...(view.binding.workspaceId !== undefined
        ? { workspaceId: view.binding.workspaceId }
        : {}),
    }

    try {
      await renderer.mount(container, this.createContext(view.viewId), binding)
      record.state = 'mounted'
    } catch (error) {
      record.state = 'error'
      throw error
    }
  }

  /**
   * Calls Renderer.unmount and drops local bookkeeping even if unmount throws.
   * It never stops a server-side instance (design/client/shell.md).
   */
  async unmount(viewId: string): Promise<void> {
    const record = this.views.get(viewId)
    if (!record) return
    try {
      await record.renderer.unmount()
    } finally {
      this.views.delete(viewId)
    }
  }

  viewState(viewId: string): HostedViewState | undefined {
    return this.views.get(viewId)?.state
  }

  has(viewId: string): boolean {
    return this.views.has(viewId)
  }

  viewIds(): string[] {
    return [...this.views.keys()]
  }

  async unmountAll(): Promise<void> {
    const ids = [...this.views.keys()]
    const results = await Promise.allSettled(ids.map((viewId) => this.unmount(viewId)))
    const failed = results.find(
      (result): result is PromiseRejectedResult => result.status === 'rejected',
    )
    if (failed) throw failed.reason
  }
}
