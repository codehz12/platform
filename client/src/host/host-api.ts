import { BrowserClipboard, type ClipboardHost } from './clipboard'
import { BrowserFiles, type FilesHost } from './files'
import { BrowserNotifier, type NotifyFn } from './notify'
import { BrowserLocalStore, type LocalStore } from './store'

export type { LocalStore } from './store'

/** Shell-owned per-view title update; never sends a server request. */
export interface ViewHost {
  setTitle(viewId: string, title: string): void
}

/**
 * Host services injected into Renderers (design/client/host-api.md,
 * design/plan/client-implementation.md §3).
 */
export interface HostAPI {
  view: ViewHost
  clipboard: ClipboardHost
  files: FilesHost
  store: LocalStore
  notify?: NotifyFn
}

export interface BrowserHostAPIOptions {
  store?: LocalStore
  clipboard?: ClipboardHost
  files?: FilesHost
  notify?: NotifyFn
  /** Shell callback for title updates; absent means title updates are ignored. */
  onSetTitle?: (viewId: string, title: string) => void
}

/**
 * Composite browser Host API. All browser interactions live behind the
 * injected collaborators; `notify` defaults to the optional (best-effort)
 * Notification adapter and never blocks the main workflow.
 */
export class BrowserHostAPI implements HostAPI {
  readonly view: ViewHost
  readonly clipboard: ClipboardHost
  readonly files: FilesHost
  readonly store: LocalStore
  readonly notify?: NotifyFn

  constructor(options: BrowserHostAPIOptions = {}) {
    this.store = options.store ?? new BrowserLocalStore()
    this.clipboard = options.clipboard ?? new BrowserClipboard()
    this.files = options.files ?? new BrowserFiles()

    const notifier = new BrowserNotifier()
    this.notify = options.notify ?? ((n) => notifier.notify(n))

    const onSetTitle = options.onSetTitle
    this.view = {
      setTitle: (viewId: string, title: string): void => {
        // Title updates are local to the Shell layout; without a sink (for
        // example a standalone Host API in a test) the update is a no-op.
        onSetTitle?.(viewId, title)
      },
    }
  }
}
