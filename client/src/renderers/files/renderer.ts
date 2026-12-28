import type {
  Renderer,
  RendererConnectionState,
  RendererContext,
  RendererEndInfo,
  RendererRequestInit,
  RendererRequestOutcome,
  RendererStreamHandle,
  ViewBinding,
} from '../types'
import {
  WebtaskClient,
  WEBTASK_CAPABILITY,
  describeWebtaskError,
  describeWebtaskFailure,
  formatWebtaskReason,
  isWebtaskActiveState,
  isWebtaskHttpUrl,
  type WebtaskProbeResult,
  type WebtaskStatusResult,
} from '../../capabilities/webtask'
import { readBlobBytes } from './blob'
import { sha256Hex, type CryptoLike } from './crypto'
import {
  describeFsError,
  errorCodeOf,
  formatBytes,
  formatEntryKind,
  formatLocalTime,
  isAbortError,
  isErrorCode,
} from './format'
import {
  parseDownloadResult,
  parseListResult,
  parseUploadResult,
  type FsDownloadResultInfo,
  type FsEntry,
  type FsUploadResultInfo,
} from './parse'
import {
  baseName,
  canonicalViewPath,
  isSafeRelativePath,
  isValidSegment,
  joinPath,
  parentPath,
  splitPath,
} from './paths'

/** Fallback when the connection has not announced `limits.maxPayload`. */
const DEFAULT_CHUNK_SIZE = 64 * 1024
/**
 * Safety bound for transparent recovery (stream expiry / write failure /
 * download offset resume). A server that keeps expiring immediately must not
 * spin forever; the user can start the transfer again.
 */
const MAX_RECOVERY_ATTEMPTS = 10

/** Window bits the Renderer uses for local dialogs (injectable in tests). */
export interface FilesDialogWindow {
  prompt?(message?: string, defaultValue?: string): string | null
  confirm?(message?: string): boolean
}

export interface FilesRendererOptions {
  /**
   * Injectable window used for `prompt`/`confirm`. Defaults to
   * `globalThis.window`; `null` disables dialogs (destructive actions are
   * treated as cancelled, never auto-confirmed).
   */
  window?: FilesDialogWindow | null
  /** Injectable WebCrypto implementation for chunk digests (tests). */
  crypto?: CryptoLike | null
  /**
   * Poll interval for `webtask.v1/status` while a web download job is active.
   * Defaults to 500 ms; tests may shorten it instead of using fake timers.
   */
  webtaskPollIntervalMs?: number
}

/** Default `webtask.v1/status` poll interval (design/client/web-download.md). */
const WEBTASK_POLL_INTERVAL_MS = 500

/**
 * Validate a user-entered web-download filename. It must be one ordinary
 * segment: no separators, no absolute/drive paths, no `.`/`..`, no NUL.
 */
function webtaskFilenameError(raw: string): string | undefined {
  const name = raw.trim()
  if (name.length === 0) return '请输入文件名'
  if (name.includes('/') || name.includes('\\')) {
    return '文件名不能包含路径分隔符'
  }
  if (name === '.' || name === '..') return '文件名不能是 "." 或 ".."'
  if (/^[A-Za-z]:/.test(name)) return '文件名不能是绝对路径'
  if (name.includes('\0')) return '文件名包含非法字符'
  return undefined
}

/** True when a job status error refers to `webtask.exists`. */
function isWebtaskExistsFailure(error: string): boolean {
  return /(^|[\s:(])webtask\.exists(\b|$)/.test(error)
}

type TaskKind = 'upload' | 'download'
type TaskStatus = 'running' | 'error'

interface TaskBase {
  id: string
  kind: TaskKind
  name: string
  active: boolean
  status: TaskStatus
  message?: string
  /** Known total bytes (file size / download result size); 0 while unknown. */
  totalBytes: number
  confirmedBytes: number
  done: Promise<void>
  resolveDone: () => void
  cancelController: AbortController
}

interface UploadAttempt {
  controller: AbortController
  stream: RendererStreamHandle
  offset: number
  finished: boolean
}

interface UploadTask extends TaskBase {
  kind: 'upload'
  file: File
  targetPath: string
  sentBytes: number
  uploadId?: string
  stream?: RendererStreamHandle
  attempt?: UploadAttempt
  recoveryAttempts: number
  /** Last recoverable commit error, surfaced if recovery later fails. */
  recoveryCause?: string
  /**
   * Captured at enqueue time so a late `upload` response can still release
   * server-side temp state (via uploadCancel) after the View unmounted.
   */
  requestContext: RendererContext
  requestBinding: ViewBinding
  /** False when the user declined the unmount confirmation. */
  serverCancelAllowed: boolean
}

type DownloadAttemptOutcome =
  | { kind: 'ended'; end: RendererEndInfo }
  | { kind: 'expired'; error: unknown }
  | { kind: 'failed'; error: unknown }
  | { kind: 'cancelled' }

interface DownloadAttempt {
  stream: RendererStreamHandle
  offset: number
  finished: boolean
  bytesThisAttempt: number
  deferred: Deferred<DownloadAttemptOutcome>
}

interface DownloadTask extends TaskBase {
  kind: 'download'
  /**
   * What happens once the bytes are at hand: `save` hands a Blob to the Host
   * file-save path (browser anchor or native save bridge); `transfer` stages
   * it for the native web-transfer bridge and opens the local transfer page.
   * Both share the same stream/digest/resume/progress/cancel pipeline.
   */
  mode: 'save' | 'transfer'
  path: string
  receivedBytes: number
  chunks: Uint8Array[]
  expectedSize?: number
  expectedMtimeMs?: number
  stream?: RendererStreamHandle
  attempt?: DownloadAttempt
  recoveryAttempts: number
}

interface Deferred<T> {
  promise: Promise<T>
  resolve: (value: T | PromiseLike<T>) => void
  reject: (reason?: unknown) => void
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T | PromiseLike<T>) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

class TransferAborted extends Error {
  constructor() {
    super('transfer aborted')
    this.name = 'TransferAborted'
  }
}

const ABORT_ERROR = new TransferAborted()

/** A stream operation failed; the upload should be resumed from an offset. */
class UploadStreamFailure extends Error {
  readonly original: unknown
  constructor(original: unknown) {
    super('upload stream failed')
    this.name = 'UploadStreamFailure'
    this.original = original
  }
}

/** Local file-read/crypto failure; resuming cannot help. */
class UploadLocalFailure extends Error {
  readonly original: unknown
  constructor(original: unknown) {
    super('upload local read failed')
    this.name = 'UploadLocalFailure'
    this.original = original
  }
}

/**
 * Connection/request-layer failure whose outcome may be unknown. Upload resume
 * (`uploadId` known) and idempotent commit may be retried safely; local fs
 * errors and protocol mismatches are not transient.
 */
function isTransientTransferError(error: unknown): boolean {
  const code = errorCodeOf(error)
  return (
    code === 'client.connection_lost' ||
    code === 'client.timeout' ||
    code === 'client.not_connected' ||
    code === 'unavailable'
  )
}

/** Race a promise against an AbortSignal; reject with ABORT_ERROR on abort. */
function raceAbort<T>(promise: Promise<T>, signal: AbortSignal): Promise<T> {
  if (signal.aborted) {
    promise.catch(() => undefined)
    return Promise.reject(ABORT_ERROR)
  }
  return new Promise<T>((resolve, reject) => {
    const onAbort = (): void => {
      reject(ABORT_ERROR)
    }
    signal.addEventListener('abort', onAbort, { once: true })
    promise.then(
      (value) => {
        signal.removeEventListener('abort', onAbort)
        resolve(value)
      },
      (error: unknown) => {
        signal.removeEventListener('abort', onAbort)
        reject(error)
      },
    )
  })
}

const CONNECTION_LABELS: Record<RendererConnectionState, string> = {
  disconnected: '未连接',
  connecting: '连接中',
  authenticating: '认证中',
  ready: '已连接',
  reconnecting: '重连中',
  blocked: '已阻止',
}

/**
 * Files Renderer (design/client/renderers/files.md).
 *
 * State is View-local: the current workspace-relative path, the loaded page,
 * the selected/rendered entries and in-memory upload/download tasks. Nothing
 * is persisted here; the Shell may save the path through the optional
 * `RendererContext.setViewTarget` callback and reload it as `binding.target`.
 *
 * All server interaction goes through `RendererContext.request`; streams are
 * owned handles returned in outcomes. The Renderer never imports transport,
 * auth or another renderer, never uses `innerHTML`, and never calls a
 * server-side stop/delete operation on unmount (only pending uploads after
 * explicit confirmation are cancelled).
 */
export class FilesRenderer implements Renderer {
  readonly id = 'files' as const

  private readonly options: FilesRendererOptions

  private ctx?: RendererContext
  private binding?: ViewBinding
  private container?: HTMLElement
  private doc?: Document
  private rootEl?: HTMLElement
  private upButton?: HTMLButtonElement
  private connectionEl?: HTMLElement
  private breadcrumbEl?: HTMLElement
  private errorEl?: HTMLElement
  private statusEl?: HTMLElement
  private listEl?: HTMLElement
  private footerEl?: HTMLElement
  private tasksEl?: HTMLElement

  // Webtask (web download) UI. State is View-local and never persisted.
  private webDownloadButton?: HTMLButtonElement
  /** Native web-transfer entry ("打开取送网页"); only shown when supported. */
  private openTransferButton?: HTMLButtonElement
  private webtaskPanelEl?: HTMLElement
  private webtaskUrlInput?: HTMLInputElement
  private webtaskNameInput?: HTMLInputElement
  private webtaskProbeButton?: HTMLButtonElement
  private webtaskDownloadButton?: HTMLButtonElement
  private webtaskCancelButton?: HTMLButtonElement
  private webtaskStatusEl?: HTMLElement
  private webtaskResultEl?: HTMLElement
  private webtaskHintEl?: HTMLElement
  private webtaskProgressEl?: HTMLElement
  private webtaskErrorEl?: HTMLElement
  private webtaskClient?: WebtaskClient
  private webtaskOpen = false
  private webtaskPanelGeneration = 0
  private webtaskProbeSeq = 0
  private webtaskProbe?: WebtaskProbeResult
  private webtaskProbedUrl?: string
  private webtaskProbeInFlight = false
  private webtaskJobId?: string
  private webtaskJobActive = false
  private webtaskStarting = false
  private webtaskCancelling = false
  private webtaskTargetPath?: string
  private webtaskPollTimer?: ReturnType<typeof setTimeout>
  private webtaskPollFailures = 0

  private path = ''
  private entries: FsEntry[] = []
  private nextCursor: string | null = null
  private statusMessage = ''

  private errorMessage?: string
  private errorFromList = false

  private listGeneration = 0
  private listLoading = false
  private loadingMore = false

  private connectionStatus: RendererConnectionState = 'disconnected'
  private connectionReady = false
  private unsubscribeConnection?: () => void

  private mounted = false
  private unmounting = false
  private mountController?: AbortController

  private readonly tasks = new Map<string, UploadTask | DownloadTask>()
  private readonly activeStreams = new Set<RendererStreamHandle>()
  private taskCounter = 0

  constructor(options: FilesRendererOptions = {}) {
    this.options = options
  }

  // ---------------------------------------------------------------------
  // Public surface (Renderer + small wiring helpers used by tests/Shell)
  // ---------------------------------------------------------------------

  /** Current workspace-relative path (`''` is the root). */
  getCurrentPath(): string {
    return this.path
  }

  /** True while at least one upload is still running. */
  hasActiveUploads(): boolean {
    for (const task of this.tasks.values()) {
      if (task.kind === 'upload' && task.active) return true
    }
    return false
  }

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    binding: ViewBinding,
  ): Promise<void> {
    if (this.mounted) throw new Error('FilesRenderer is already mounted')
    const doc = container?.ownerDocument ?? (globalThis as { document?: Document }).document
    if (!doc) throw new Error('FilesRenderer requires a DOM container')

    this.unmounting = false
    this.mounted = true
    this.container = container
    this.doc = doc
    this.ctx = ctx
    this.binding = binding
    this.path = canonicalViewPath(binding.target ?? '')
    this.entries = []
    this.nextCursor = null
    this.statusMessage = '加载中…'
    this.errorMessage = undefined
    this.errorFromList = false
    // `listGeneration` intentionally keeps counting across mount/unmount so a
    // late response from a previous mount can never match a new request.
    this.listLoading = false
    this.loadingMore = false
    this.connectionStatus = ctx.connection.status
    this.connectionReady = this.connectionStatus === 'ready'
    this.tasks.clear()
    this.activeStreams.clear()
    this.resetWebtaskState()
    this.webtaskClient = new WebtaskClient(ctx)

    this.mountController = new AbortController()
    container.addEventListener('click', this.handleClick, {
      signal: this.mountController.signal,
    })
    container.addEventListener('input', this.handleWebtaskInput, {
      signal: this.mountController.signal,
    })

    try {
      this.unsubscribeConnection = ctx.connection.onStatusChange((status) => {
        if (!this.mounted) return
        this.connectionStatus = status
        this.connectionReady = status === 'ready'
        this.updateConnectionUi()
      })
    } catch {
      this.unsubscribeConnection = undefined
    }

    try {
      this.buildDom()
      this.updateConnectionUi()
      this.renderBreadcrumb()
      this.renderError()
      this.renderEntries()
      this.renderTasks()
      this.renderStatus()
      this.updateTitle()
      // Persist the initial path even when it is the root ('').
      this.notifyViewTarget()
      await this.loadFirstPage({ keepEntries: false })
      // Consume only after the initial listing resolved, so a failed mount
      // never drops a pending share URL.
      if (this.mounted) this.openPendingSharedWebDownload()
    } catch (error) {
      try {
        await this.unmount()
      } catch {
        // Preserve the original mount failure.
      }
      throw error
    }
  }

  async unmount(): Promise<void> {
    if (this.unmounting) return
    if (this.ctx === undefined && this.container === undefined) {
      this.tasks.clear()
      return
    }
    this.unmounting = true
    this.mounted = false
    this.listGeneration += 1

    const tasks = [...this.tasks.values()]
    const activeUploads = tasks.filter(
      (task): task is UploadTask => task.kind === 'upload' && task.active,
    )

    // Closing a View cancels only unfinished uploads. The user confirms once;
    // declining still stops local work but leaves server temp files to expire
    // by retention (no uploadCancel is sent).
    let notifyServer = false
    if (activeUploads.length > 0) {
      const answer = this.askConfirm(
        `当前有 ${activeUploads.length} 个上传尚未完成。关闭视图将取消这些上传；已上传完成的文件不受影响。是否继续？`,
      )
      notifyServer = answer === true
    }

    this.mountController?.abort()
    this.mountController = undefined
    if (this.unsubscribeConnection !== undefined) {
      try {
        this.unsubscribeConnection()
      } catch {
        // A failing unsubscribe must not block local cleanup.
      }
      this.unsubscribeConnection = undefined
    }

    // Stop webtask polling. An active server download is intentionally left
    // running: it continues in management → tasks and is canceled explicitly.
    this.closeWebtaskPanel()

    const uploadTasks = tasks.filter((task): task is UploadTask => task.kind === 'upload')
    const downloadTasks = tasks.filter((task): task is DownloadTask => task.kind === 'download')
    await Promise.allSettled(
      uploadTasks.map((task) =>
        this.cancelUploadTask(task, { notifyServer, silent: true }),
      ),
    )
    await Promise.allSettled(downloadTasks.map((task) => this.cancelDownloadTask(task, true)))

    const leftover = [...this.activeStreams]
    this.activeStreams.clear()
    await Promise.allSettled(leftover.map((stream) => stream.detach()))

    try {
      this.container?.replaceChildren()
    } catch {
      // Container may already have been removed by the Shell.
    }

    this.tasks.clear()
    this.entries = []
    this.nextCursor = null
    this.errorMessage = undefined
    this.errorFromList = false
    this.statusMessage = ''
    this.path = ''
    this.container = undefined
    this.doc = undefined
    this.ctx = undefined
    this.binding = undefined
    this.rootEl = undefined
    this.upButton = undefined
    this.connectionEl = undefined
    this.breadcrumbEl = undefined
    this.errorEl = undefined
    this.statusEl = undefined
    this.listEl = undefined
    this.footerEl = undefined
    this.tasksEl = undefined
    this.resetWebtaskState()
    this.clearWebtaskDomRefs()
    this.webtaskClient = undefined
  }

  /** Reloads the current directory from page one, discarding the old cursor. */
  async refresh(): Promise<void> {
    await this.loadFirstPage({ keepEntries: true })
  }

  /** Navigates to a workspace-relative directory and loads its first page. */
  async navigateTo(path: string): Promise<void> {
    if (!this.mounted || !this.ctx) return
    const normalized = canonicalViewPath(path)
    if (!isSafeRelativePath(normalized)) {
      this.showOperationError(new Error('路径不合法：不能包含 "."、".." 或 NUL'))
      return
    }
    const changed = normalized !== this.path
    this.path = normalized
    this.entries = []
    this.nextCursor = null
    this.listLoading = false
    this.loadingMore = false
    this.errorMessage = undefined
    this.errorFromList = false
    this.updateTitle()
    this.renderBreadcrumb()
    this.renderError()
    this.renderEntries()
    this.updateConnectionUi()
    if (changed) this.notifyViewTarget()
    await this.loadFirstPage({ keepEntries: false })
  }

  /** Loads the next page and appends it in server order. */
  async loadMore(): Promise<void> {
    if (!this.mounted || !this.ctx) return
    if (this.listLoading || this.loadingMore || this.nextCursor === null) return
    const generation = this.listGeneration
    const requestedPath = this.path
    const cursor = this.nextCursor
    this.loadingMore = true
    this.renderFooter()

    let outcome: RendererRequestOutcome
    try {
      outcome = await this.requestFs('list', { path: requestedPath, cursor })
    } catch (error) {
      if (!this.isCurrentListRequest(generation, requestedPath)) return
      this.loadingMore = false
      this.errorMessage = describeFsError(error)
      this.errorFromList = true
      this.renderError()
      this.renderFooter()
      // Pagination is not a snapshot: recover from the first page.
      void this.loadFirstPage({ keepEntries: true })
      return
    }

    if (!this.isCurrentListRequest(generation, requestedPath)) return
    this.loadingMore = false
    let parsed
    try {
      parsed = parseListResult(outcome.result)
    } catch (error) {
      this.errorMessage = describeFsError(error)
      this.errorFromList = true
      this.renderError()
      this.renderFooter()
      void this.loadFirstPage({ keepEntries: true })
      return
    }

    if (parsed.path !== this.path) {
      // The directory changed under us; restart from page one.
      this.renderFooter()
      void this.loadFirstPage({ keepEntries: true })
      return
    }

    this.entries = this.entries.concat(parsed.entries)
    this.nextCursor = parsed.nextCursor
    this.errorMessage = undefined
    this.errorFromList = false
    this.statusMessage = this.entries.length === 0 ? '目录为空' : `共 ${this.entries.length} 项`
    this.renderError()
    this.renderEntries()
    this.renderStatus()
  }

  // ---------------------------------------------------------------------
  // DOM construction
  // ---------------------------------------------------------------------

  private createEl<K extends keyof HTMLElementTagNameMap>(
    tag: K,
    className?: string,
    text?: string,
  ): HTMLElementTagNameMap[K] {
    const node = this.doc!.createElement(tag)
    if (className !== undefined) node.className = className
    if (text !== undefined) node.textContent = text
    return node
  }

  private makeButton(
    label: string,
    options: {
      action: string
      className?: string
      requiresConnection?: boolean
      entry?: string
      path?: string
      taskId?: string
    },
  ): HTMLButtonElement {
    const button = this.createEl('button', options.className)
    button.type = 'button'
    button.textContent = label
    button.dataset.action = options.action
    if (options.requiresConnection === true) {
      button.dataset.requiresConnection = 'true'
      button.disabled = !this.connectionReady
    }
    if (options.entry !== undefined) button.dataset.entry = options.entry
    if (options.path !== undefined) button.dataset.path = options.path
    if (options.taskId !== undefined) button.dataset.taskId = options.taskId
    return button
  }

  private buildDom(): void {
    const root = this.createEl('div', 'files-renderer')
    root.dataset.renderer = 'files'

    const toolbar = this.createEl('div', 'files-toolbar')
    const refresh = this.makeButton('刷新', {
      action: 'refresh',
      className: 'files-toolbar-button',
      requiresConnection: true,
    })
    const up = this.makeButton('上一级', {
      action: 'up',
      className: 'files-toolbar-button',
      requiresConnection: true,
    })
    const mkdir = this.makeButton('新建文件夹', {
      action: 'mkdir',
      className: 'files-toolbar-button',
      requiresConnection: true,
    })
    const upload = this.makeButton('上传', {
      action: 'upload',
      className: 'files-toolbar-button',
      requiresConnection: true,
    })
    const webDownload = this.makeButton('从网页取回', {
      action: 'web-download',
      className: 'files-toolbar-button',
      requiresConnection: true,
    })
    webDownload.hidden = !this.supportsWebtask()
    const openTransfer = this.makeButton('打开取送网页', {
      action: 'open-transfer-browser',
      className: 'files-toolbar-button',
    })
    openTransfer.hidden = !this.supportsNativeTransfer()
    const connection = this.createEl('span', 'files-connection')
    connection.dataset.role = 'connection'
    toolbar.append(
      refresh,
      up,
      mkdir,
      upload,
      webDownload,
      openTransfer,
      connection,
    )
    this.upButton = up
    this.webDownloadButton = webDownload
    this.openTransferButton = openTransfer
    this.connectionEl = connection

    const webPanel = this.buildWebtaskPanel()

    const breadcrumb = this.createEl('nav', 'files-breadcrumb')
    breadcrumb.setAttribute('aria-label', '当前路径')
    const error = this.createEl('div', 'files-error')
    error.setAttribute('role', 'alert')
    error.hidden = true
    const status = this.createEl('div', 'files-status')
    status.setAttribute('role', 'status')
    const list = this.createEl('ul', 'files-list')
    const footer = this.createEl('div', 'files-footer')
    const tasks = this.createEl('div', 'files-tasks')

    root.append(toolbar, webPanel, breadcrumb, error, status, list, footer, tasks)

    this.rootEl = root
    this.breadcrumbEl = breadcrumb
    this.errorEl = error
    this.statusEl = status
    this.listEl = list
    this.footerEl = footer
    this.tasksEl = tasks
    this.container?.replaceChildren(root)
  }

  private supportsWebtask(): boolean {
    return (
      this.ctx?.connection.capabilities?.includes(WEBTASK_CAPABILITY) === true
    )
  }

  /**
   * Native web-transfer (stage a workspace file for a local WebView page) is
   * window-specific: the Host reports it only when this frame has the full
   * token-protected bridge. Browser/TWA sessions keep it hidden.
   */
  private supportsNativeTransfer(): boolean {
    const files = this.ctx?.host.files
    if (!files || typeof files.nativeTransferAvailable !== 'function') return false
    try {
      return files.nativeTransferAvailable() === true
    } catch {
      return false
    }
  }

  /** Inline panel rendered inside the files View (never a separate View). */
  private buildWebtaskPanel(): HTMLElement {
    const panel = this.createEl('section', 'webtask-panel')
    panel.dataset.role = 'webtask-panel'
    panel.setAttribute('aria-label', '从网页取回')
    panel.hidden = true

    const header = this.createEl('div', 'webtask-header')
    const title = this.createEl('span', 'webtask-title', '从网页取回')
    const close = this.makeButton('关闭', {
      action: 'webtask-close',
      className: 'webtask-close',
    })
    header.append(title, close)

    const urlField = this.createEl('label', 'webtask-field')
    urlField.append(this.createEl('span', 'webtask-label', 'URL'))
    const urlInput = this.createEl('input', 'webtask-input')
    urlInput.type = 'url'
    urlInput.dataset.role = 'webtask-url'
    urlInput.placeholder = 'https://example.com/file.zip'
    urlInput.autocomplete = 'off'
    urlInput.spellcheck = false
    urlInput.setAttribute('aria-label', '取回地址（http/https）')
    urlField.append(urlInput)

    const nameField = this.createEl('label', 'webtask-field')
    nameField.append(this.createEl('span', 'webtask-label', '文件名'))
    const nameInput = this.createEl('input', 'webtask-input')
    nameInput.type = 'text'
    nameInput.dataset.role = 'webtask-name'
    nameInput.placeholder = '留空则由服务器建议'
    nameInput.autocomplete = 'off'
    nameInput.spellcheck = false
    nameInput.setAttribute('aria-label', '保存到当前目录的文件名')
    nameField.append(nameInput)

    const actions = this.createEl('div', 'webtask-actions')
    const probe = this.makeButton('检测', {
      action: 'webtask-probe',
      className: 'webtask-button',
    })
    const download = this.makeButton('取回', {
      action: 'webtask-download',
      className: 'webtask-button webtask-download',
    })
    download.disabled = true
    const cancel = this.makeButton('取消取回', {
      action: 'webtask-cancel',
      className: 'webtask-button webtask-cancel',
    })
    cancel.hidden = true
    cancel.disabled = true
    actions.append(probe, download, cancel)

    const status = this.createEl('div', 'webtask-status', '输入 URL 后点击“检测”。')
    status.setAttribute('role', 'status')
    const result = this.createEl('div', 'webtask-result')
    result.setAttribute('aria-live', 'polite')
    const hint = this.createEl('div', 'webtask-hint')
    hint.hidden = true
    const progress = this.createEl('div', 'webtask-progress')
    const error = this.createEl('div', 'webtask-error')
    error.setAttribute('role', 'alert')
    error.hidden = true

    panel.append(
      header,
      urlField,
      nameField,
      actions,
      status,
      result,
      hint,
      progress,
      error,
    )

    this.webtaskPanelEl = panel
    this.webtaskUrlInput = urlInput
    this.webtaskNameInput = nameInput
    this.webtaskProbeButton = probe
    this.webtaskDownloadButton = download
    this.webtaskCancelButton = cancel
    this.webtaskStatusEl = status
    this.webtaskResultEl = result
    this.webtaskHintEl = hint
    this.webtaskProgressEl = progress
    this.webtaskErrorEl = error
    return panel
  }

  private buildEntryRow(entry: FsEntry): HTMLLIElement {
    const row = this.createEl('li', 'files-entry')
    row.dataset.kind = entry.kind
    row.dataset.entry = entry.name

    let nameNode: HTMLElement
    if (entry.kind === 'dir' || entry.kind === 'symlink') {
      nameNode = this.makeButton(entry.name, {
        action: 'open',
        className: 'files-entry-name',
        requiresConnection: true,
        entry: entry.name,
      })
    } else {
      nameNode = this.createEl('span', 'files-entry-name', entry.name)
    }
    const kindNode = this.createEl(
      'span',
      'files-entry-kind',
      `${formatEntryKind(entry.kind)} (${entry.kind})`,
    )
    const parts: HTMLElement[] = [nameNode, kindNode]

    if (entry.kind === 'file') {
      const sizeText = entry.size === undefined ? '—' : formatBytes(entry.size)
      parts.push(this.createEl('span', 'files-entry-size', sizeText))
    }
    const mtimeText = entry.mtimeMs === undefined ? '—' : formatLocalTime(entry.mtimeMs)
    parts.push(this.createEl('span', 'files-entry-mtime', mtimeText))

    const actions = this.createEl('span', 'files-entry-actions')
    if (entry.kind === 'file' || entry.kind === 'symlink') {
      actions.append(
        this.makeButton('下载', {
          action: 'download',
          className: 'files-entry-action',
          requiresConnection: true,
          entry: entry.name,
        }),
      )
      if (this.supportsNativeTransfer()) {
        actions.append(
          this.makeButton('发送到网页', {
            action: 'send-to-web',
            className: 'files-entry-action',
            requiresConnection: true,
            entry: entry.name,
            path: joinPath(this.path, entry.name),
          }),
        )
      }
    }
    actions.append(
      this.makeButton('重命名', {
        action: 'rename',
        className: 'files-entry-action',
        requiresConnection: true,
        entry: entry.name,
      }),
      this.makeButton('删除', {
        action: 'delete',
        className: 'files-entry-action',
        requiresConnection: true,
        entry: entry.name,
      }),
    )
    parts.push(actions)
    row.append(...parts)
    return row
  }

  private renderEntries(): void {
    const list = this.listEl
    if (!list) return
    const rows = this.entries.map((entry) => this.buildEntryRow(entry))
    list.replaceChildren(...rows)
    this.renderFooter()
  }

  private renderFooter(): void {
    const footer = this.footerEl
    if (!footer) return
    footer.replaceChildren()
    if (this.nextCursor === null) return
    const button = this.makeButton(this.loadingMore ? '加载中…' : '加载更多', {
      action: 'load-more',
      className: 'files-load-more',
      requiresConnection: true,
    })
    button.disabled =
      !this.connectionReady || this.listLoading || this.loadingMore
    footer.append(button)
  }

  private renderBreadcrumb(): void {
    const breadcrumb = this.breadcrumbEl
    if (!breadcrumb) return
    const parts: HTMLElement[] = []
    parts.push(
      this.makeButton('/', {
        action: 'navigate',
        className: 'files-crumb',
        requiresConnection: true,
        path: '',
      }),
    )
    let prefix = ''
    for (const segment of splitPath(this.path)) {
      if (prefix !== '') parts.push(this.createEl('span', 'files-crumb-sep', '/'))
      prefix = joinPath(prefix, segment)
      const crumb = this.makeButton(segment, {
        action: 'navigate',
        className: 'files-crumb',
        requiresConnection: true,
        path: prefix,
      })
      crumb.dataset.current = prefix === this.path ? 'true' : 'false'
      parts.push(crumb)
    }
    breadcrumb.replaceChildren(...parts)
  }

  private renderError(): void {
    const el = this.errorEl
    if (!el) return
    el.replaceChildren()
    if (this.errorMessage === undefined) {
      el.hidden = true
      return
    }
    el.hidden = false
    el.append(this.createEl('span', 'files-error-text', this.errorMessage))
    if (this.errorFromList) {
      const parent = parentPath(this.path)
      if (parent !== null) {
        el.append(
          this.makeButton('返回上级', {
            action: 'go-up',
            className: 'files-error-action',
            requiresConnection: true,
          }),
        )
      }
      if (this.path !== '') {
        el.append(
          this.makeButton('回到根目录', {
            action: 'go-root',
            className: 'files-error-action',
            requiresConnection: true,
          }),
        )
      }
    }
  }

  private renderStatus(): void {
    if (this.statusEl) this.statusEl.textContent = this.statusMessage
  }

  private renderTaskRow(task: UploadTask | DownloadTask): HTMLElement {
    const row = this.createEl('div', 'files-task')
    row.dataset.taskId = task.id
    row.dataset.taskKind = task.kind
    row.dataset.taskStatus = task.status
    row.dataset.confirmed = String(task.confirmedBytes)

    let label: string
    let progress: string
    if (task.kind === 'upload') {
      row.dataset.sent = String(task.sentBytes)
      label = task.status === 'error' ? '上传失败' : '上传中'
      progress = `已发送 ${task.sentBytes}/${task.totalBytes} 字节，已确认 ${task.confirmedBytes} 字节`
    } else {
      row.dataset.received = String(task.receivedBytes)
      row.dataset.taskMode = task.mode
      if (task.mode === 'transfer') {
        label = task.status === 'error' ? '发送到网页失败' : '发送到网页中'
      } else {
        label = task.status === 'error' ? '下载失败' : '下载中'
      }
      progress = `已接收 ${task.receivedBytes}/${task.totalBytes} 字节，已确认 ${task.confirmedBytes} 字节`
    }
    row.append(
      this.createEl('span', 'files-task-text', `${label} ${task.name}：${progress}`),
    )
    if (task.status === 'error' && task.message !== undefined) {
      row.append(this.createEl('span', 'files-task-error', `失败：${task.message}`))
    }

    const actions = this.createEl('span', 'files-task-actions')
    if (task.active) {
      actions.append(
        this.makeButton('取消', {
          action: 'cancel-task',
          className: 'files-task-action',
          taskId: task.id,
        }),
      )
    } else {
      actions.append(
        this.makeButton('移除', {
          action: 'dismiss-task',
          className: 'files-task-action',
          taskId: task.id,
        }),
      )
    }
    row.append(actions)
    return row
  }

  private renderTasks(): void {
    const container = this.tasksEl
    if (!container) return
    const rows: HTMLElement[] = []
    for (const task of this.tasks.values()) rows.push(this.renderTaskRow(task))
    container.replaceChildren(...rows)
  }

  private updateConnectionUi(): void {
    if (this.connectionEl) {
      this.connectionEl.textContent = `连接：${CONNECTION_LABELS[this.connectionStatus]}`
      this.connectionEl.dataset.status = this.connectionStatus
    }
    if (this.webDownloadButton) {
      // The capability list is a welcome-time snapshot: hide the entry unless
      // the server announced `webtask.v1` (absent/unknown means unsupported).
      this.webDownloadButton.hidden = !this.supportsWebtask()
    }
    if (this.openTransferButton) {
      this.openTransferButton.hidden = !this.supportsNativeTransfer()
    }
    if (!this.rootEl) return
    const buttons = this.rootEl.querySelectorAll('button[data-requires-connection]')
    for (const button of Array.from(buttons)) {
      ;(button as HTMLButtonElement).disabled = !this.connectionReady
    }
    if (this.upButton) {
      this.upButton.disabled = this.path === '' || !this.connectionReady
    }
    this.renderFooter()
    this.renderError()
  }

  private updateTitle(): void {
    const ctx = this.ctx
    if (!ctx) return
    ctx.host.view.setTitle(ctx.viewId, this.path === '' ? '/' : this.path)
  }

  /**
   * Optional Shell integration: persist the current path into the local View
   * definition. Older contexts do not provide it, so it is accessed
   * structurally and is safely a no-op when absent.
   */
  private notifyViewTarget(): void {
    const ctx = this.ctx
    if (!ctx) return
    try {
      ctx.setViewTarget?.(this.path)
    } catch {
      // Persistence is best-effort; it must not break navigation.
    }
  }

  private showOperationError(error: unknown): void {
    this.errorMessage = describeFsError(error)
    this.errorFromList = false
    this.renderError()
  }

  private clearError(): void {
    this.errorMessage = undefined
    this.errorFromList = false
    this.renderError()
  }

  // ---------------------------------------------------------------------
  // Listing / navigation
  // ---------------------------------------------------------------------

  private isCurrentListRequest(generation: number, requestedPath: string): boolean {
    return (
      this.mounted &&
      generation === this.listGeneration &&
      requestedPath === this.path
    )
  }

  private async requestFs(
    op: string,
    params: Record<string, unknown>,
  ): Promise<RendererRequestOutcome> {
    const ctx = this.ctx
    const binding = this.binding
    if (!ctx || !binding) throw new Error('文件视图尚未挂载')
    return this.requestFsWith(ctx, binding, op, params)
  }

  private requestFsWith(
    ctx: RendererContext,
    binding: ViewBinding,
    op: string,
    params: Record<string, unknown>,
  ): Promise<RendererRequestOutcome> {
    const init: RendererRequestInit = { instanceId: binding.instanceId, params }
    if (binding.target !== undefined) init.target = binding.target
    return ctx.request('fs.v1', op, init)
  }

  private async loadFirstPage(options: { keepEntries: boolean }): Promise<boolean> {
    if (!this.mounted || !this.ctx) return false
    const generation = ++this.listGeneration
    const requestedPath = this.path
    this.listLoading = true
    this.loadingMore = false
    if (!options.keepEntries) {
      this.entries = []
      this.nextCursor = null
    }
    this.errorMessage = undefined
    this.errorFromList = false
    this.statusMessage = '加载中…'
    this.renderError()
    this.renderEntries()
    this.renderStatus()
    this.updateConnectionUi()

    let outcome: RendererRequestOutcome
    try {
      outcome = await this.requestFs('list', { path: requestedPath })
    } catch (error) {
      if (!this.isCurrentListRequest(generation, requestedPath)) return false
      this.listLoading = false
      this.statusMessage = '加载失败'
      this.errorMessage = describeFsError(error)
      this.errorFromList = true
      this.renderStatus()
      this.renderError()
      this.renderFooter()
      return false
    }

    if (!this.isCurrentListRequest(generation, requestedPath)) return false

    let parsed
    try {
      parsed = parseListResult(outcome.result)
    } catch (error) {
      this.listLoading = false
      this.statusMessage = '加载失败'
      this.errorMessage = describeFsError(error)
      this.errorFromList = true
      this.renderStatus()
      this.renderError()
      this.renderFooter()
      return false
    }

    // The server returns the canonical workspace-relative path; trust it only
    // after validation (parseListResult rejects absolute/unsafe paths).
    if (parsed.path !== this.path) {
      this.path = parsed.path
      this.updateTitle()
      this.renderBreadcrumb()
      this.updateConnectionUi()
      this.notifyViewTarget()
    }

    this.listLoading = false
    this.entries = parsed.entries
    this.nextCursor = parsed.nextCursor
    this.statusMessage = this.entries.length === 0 ? '目录为空' : `共 ${this.entries.length} 项`
    this.errorMessage = undefined
    this.errorFromList = false
    this.renderError()
    this.renderEntries()
    this.renderStatus()
    this.updateConnectionUi()
    return true
  }

  // ---------------------------------------------------------------------
  // Local operations
  // ---------------------------------------------------------------------

  private resolveDialogWindow(): FilesDialogWindow | undefined {
    if (this.options.window !== undefined) {
      return this.options.window === null ? undefined : this.options.window
    }
    return (globalThis as { window?: FilesDialogWindow }).window
  }

  /**
   * Returns a string, `null` when the user cancelled, or `undefined` when no
   * dialog is available / the dialog threw.
   */
  private askPrompt(message: string, defaultValue = ''): string | null | undefined {
    const win = this.resolveDialogWindow()
    if (!win || typeof win.prompt !== 'function') return undefined
    try {
      const value = win.prompt(message, defaultValue)
      if (value === null) return null
      return typeof value === 'string' ? value : undefined
    } catch {
      return undefined
    }
  }

  /** Returns true/false, or `undefined` when no dialog is available. */
  private askConfirm(message: string): boolean | undefined {
    const win = this.resolveDialogWindow()
    if (!win || typeof win.confirm !== 'function') return undefined
    try {
      return win.confirm(message) === true
    } catch {
      return undefined
    }
  }

  private invalidNameMessage(): string {
    return '名称无效：必须是单个名称，不能包含 "/"，且不能是 "." 或 ".."'
  }

  private async createFolder(): Promise<void> {
    if (!this.mounted || !this.ctx) return
    this.clearError()
    const answer = this.askPrompt('新建文件夹名称', '')
    if (answer === undefined) {
      this.showOperationError(new Error('当前环境不支持输入对话框，操作已取消'))
      return
    }
    if (answer === null) return
    if (!isValidSegment(answer)) {
      this.showOperationError(new Error(this.invalidNameMessage()))
      return
    }
    const path = joinPath(this.path, answer)
    try {
      await this.requestFs('mkdir', { path })
    } catch (error) {
      if (!this.mounted) return
      this.showOperationError(error)
      return
    }
    if (!this.mounted) return
    await this.loadFirstPage({ keepEntries: true })
  }

  private async renameEntry(entry: FsEntry): Promise<void> {
    if (!this.mounted || !this.ctx) return
    this.clearError()
    const answer = this.askPrompt(`重命名“${entry.name}”为：`, entry.name)
    if (answer === undefined) {
      this.showOperationError(new Error('当前环境不支持输入对话框，操作已取消'))
      return
    }
    if (answer === null) return
    if (!isValidSegment(answer)) {
      this.showOperationError(new Error(this.invalidNameMessage()))
      return
    }
    if (answer === entry.name) return

    const from = joinPath(this.path, entry.name)
    const to = joinPath(this.path, answer)
    try {
      await this.requestFs('rename', { from, to, overwrite: false })
    } catch (error) {
      if (!this.mounted) return
      if (isErrorCode(error, 'fs.exists')) {
        if (entry.kind !== 'file') {
          // Directories/symlinks/special files are never overwritten.
          this.showOperationError(error)
          return
        }
        const overwrite = this.askConfirm(
          `目标已存在：${to}。是否覆盖该文件？此操作不可撤销。`,
        )
        if (overwrite === undefined) {
          this.showOperationError(new Error('无法显示确认对话框，未覆盖目标文件'))
          return
        }
        if (!overwrite) return
        try {
          await this.requestFs('rename', { from, to, overwrite: true })
        } catch (retryError) {
          if (!this.mounted) return
          this.showOperationError(retryError)
          return
        }
      } else {
        this.showOperationError(error)
        return
      }
    }
    if (!this.mounted) return
    await this.loadFirstPage({ keepEntries: true })
  }

  private async removeEntry(entry: FsEntry): Promise<void> {
    if (!this.mounted || !this.ctx) return
    this.clearError()
    const path = joinPath(this.path, entry.name)
    const answer = this.askConfirm(`确定删除${formatEntryKind(entry.kind)}“${path}”吗？`)
    if (answer === undefined) {
      this.showOperationError(new Error('无法显示确认对话框，操作未执行'))
      return
    }
    if (!answer) return

    try {
      await this.requestFs('remove', { path })
    } catch (error) {
      if (!this.mounted) return
      if (isErrorCode(error, 'fs.not_empty')) {
        this.showOperationError(error)
        const recursive = this.askConfirm(
          `目录“${path}”非空。递归删除将删除该目录及其中的全部文件和子目录，且无法恢复。是否继续？`,
        )
        if (recursive === undefined) {
          this.showOperationError(new Error('无法显示确认对话框，未执行递归删除'))
          return
        }
        if (!recursive) return
        try {
          await this.requestFs('remove', { path, recursive: true })
        } catch (retryError) {
          if (!this.mounted) return
          this.showOperationError(retryError)
          return
        }
      } else {
        this.showOperationError(error)
        return
      }
    }
    if (!this.mounted) return
    await this.loadFirstPage({ keepEntries: true })
  }

  private async handleUploadButton(): Promise<void> {
    if (!this.mounted || !this.ctx) return
    this.clearError()
    let files: File[]
    try {
      files = await this.ctx.host.files.pick({ multiple: true })
    } catch (error) {
      if (!this.mounted) return
      this.showOperationError(error)
      return
    }
    if (!this.mounted) return
    if (!Array.isArray(files)) {
      this.showOperationError(new Error('文件选择返回了无效结果'))
      return
    }
    if (files.length === 0) return
    await this.uploadFiles(files)
  }

  // ---------------------------------------------------------------------
  // Uploads
  // ---------------------------------------------------------------------

  /** Starts uploads for all selected files and resolves when each task ends. */
  async uploadFiles(files: readonly File[]): Promise<void> {
    const ctx = this.ctx
    const binding = this.binding
    if (!this.mounted || !ctx || !binding) return
    const tasks = files.map((file) => this.enqueueUpload(file, ctx, binding))
    await Promise.all(tasks.map((task) => task.done))
  }

  private enqueueUpload(
    file: File,
    requestContext: RendererContext,
    requestBinding: ViewBinding,
  ): UploadTask {
    const rawName = (file as { name?: unknown } | null)?.name
    const name =
      typeof rawName === 'string' && rawName.length > 0 ? rawName : '(未命名文件)'
    const rawSize = (file as { size?: unknown } | null)?.size
    const totalBytes =
      typeof rawSize === 'number' && Number.isFinite(rawSize) && rawSize >= 0
        ? rawSize
        : 0
    const targetPath =
      typeof rawName === 'string' && rawName.length > 0 ? joinPath(this.path, rawName) : ''
    const deferred = createDeferred<void>()
    const task: UploadTask = {
      id: this.nextTaskId('upload'),
      kind: 'upload',
      name,
      active: true,
      status: 'running',
      totalBytes,
      confirmedBytes: 0,
      done: deferred.promise,
      resolveDone: () => deferred.resolve(),
      cancelController: new AbortController(),
      file,
      targetPath,
      sentBytes: 0,
      recoveryAttempts: 0,
      requestContext,
      requestBinding,
      serverCancelAllowed: true,
    }

    const invalid =
      typeof rawName !== 'string' ||
      !isValidSegment(rawName) ||
      typeof file?.size !== 'number' ||
      !Number.isSafeInteger(file.size) ||
      file.size < 0 ||
      typeof file?.slice !== 'function'
    if (invalid) {
      task.active = false
      task.status = 'error'
      task.message = '文件名或文件数据无效，无法上传'
      this.tasks.set(task.id, task)
      this.renderTasks()
      task.resolveDone()
      return task
    }

    this.tasks.set(task.id, task)
    this.renderTasks()
    void this.runUpload(task)
      .catch((error) => {
        if (this.isTaskActive(task)) this.failTask(task, error)
      })
      .finally(() => {
        task.active = false
        task.resolveDone()
      })
    return task
  }

  private nextTaskId(prefix: string): string {
    this.taskCounter += 1
    return `${prefix}-${this.taskCounter}`
  }

  private isTaskActive(task: TaskBase): boolean {
    return this.mounted && task.active && task.status === 'running'
  }

  private uploadChunkSize(): number {
    const maxPayload = this.ctx?.connection.limits?.maxPayload
    if (typeof maxPayload === 'number' && Number.isFinite(maxPayload) && maxPayload >= 1) {
      return Math.floor(maxPayload)
    }
    return DEFAULT_CHUNK_SIZE
  }

  private cryptoImpl(): CryptoLike | null | undefined {
    if (this.options.crypto !== undefined) return this.options.crypto
    return (globalThis as { crypto?: CryptoLike }).crypto
  }

  private async runUpload(task: UploadTask): Promise<void> {
    let uploadId: string | undefined
    let overwrite = false
    // A native file chooser (SAF/DocumentsUI) backgrounds the WebView; the WSS
    // may be reconnecting when the picker returns and the File object arrives.
    // Wait for ready before sending the first upload request instead of
    // failing immediately with client.not_connected.
    let needReadyWait = !this.connectionReady

    uploadLoop: for (;;) {
      if (!this.isTaskActive(task)) return
      if (needReadyWait) {
        try {
          await this.waitForConnectionReady(task)
        } catch (error) {
          if (!this.isTaskActive(task)) return
          this.failTask(task, error)
          return
        }
        if (!this.isTaskActive(task)) return
      }

      const params: Record<string, unknown> = {
        path: task.targetPath,
        size: task.file.size,
        overwrite,
      }
      if (uploadId !== undefined) params.uploadId = uploadId

      let outcome: RendererRequestOutcome
      try {
        outcome = await this.requestFs('upload', params)
      } catch (error) {
        if (!this.isTaskActive(task)) return
        if (
          isErrorCode(error, 'fs.exists') &&
          uploadId === undefined &&
          !overwrite
        ) {
          const answer = this.askConfirm(
            `目标文件已存在：${task.targetPath}。是否覆盖并继续上传？`,
          )
          if (!this.isTaskActive(task)) return
          if (answer === undefined) {
            this.failTask(task, new Error('无法显示确认对话框，已取消覆盖'))
            return
          }
          if (answer) {
            overwrite = true
            needReadyWait = false
            continue
          }
          this.dropUploadTask(task, '已取消上传（未覆盖已有文件）')
          return
        }
        // Resuming with an existing uploadId is safe after a lost connection
        // or a timed-out request: the server answers with its authoritative
        // offset and a fresh stream. A first start (no uploadId) is not
        // retried here because an unknown-outcome start could leave a second
        // server-side temp file behind.
        if (uploadId !== undefined && isTransientTransferError(error)) {
          task.recoveryAttempts += 1
          if (task.recoveryAttempts > MAX_RECOVERY_ATTEMPTS) {
            this.failTask(task, new Error('上传恢复失败次数过多，请重新上传'))
            return
          }
          needReadyWait = true
          continue
        }
        this.failTask(task, error)
        return
      }

      if (!this.isTaskActive(task)) {
        await this.cleanupOrphanUpload(task, outcome)
        return
      }

      const stream = outcome.streams?.data
      let parsed: FsUploadResultInfo
      try {
        parsed = parseUploadResult(outcome.result)
      } catch (error) {
        if (stream) await this.detachOrphanStream(stream)
        this.failTask(task, error)
        return
      }
      if (parsed.size !== task.file.size || parsed.offset > task.file.size) {
        if (stream) await this.detachOrphanStream(stream)
        this.failTask(
          task,
          new Error(
            `upload 返回的大小不一致（服务端 ${parsed.size}，本地 ${task.file.size}）`,
          ),
        )
        return
      }
      if (!stream || stream.direction !== 'client->server') {
        if (stream) await this.detachOrphanStream(stream)
        this.failTask(task, new Error('fs.v1/upload 未返回可用的 data 流'))
        return
      }

      uploadId = parsed.uploadId
      task.uploadId = uploadId
      const attempt = this.bindUploadAttempt(task, stream, parsed.offset)
      task.sentBytes = parsed.offset
      task.confirmedBytes = parsed.offset
      this.renderTasks()

      let streamFailed = false
      let localFailure: unknown
      try {
        await this.sendUpload(task, attempt, parsed.offset, task.file.size)
      } catch (error) {
        if (!this.isTaskActive(task)) {
          await this.releaseUploadAttempt(task, attempt, true)
          return
        }
        if (error instanceof UploadLocalFailure) {
          localFailure = error.original
        } else if (isAbortError(error) || error instanceof UploadStreamFailure) {
          streamFailed = true
        } else {
          localFailure = error
        }
      }

      if (!this.isTaskActive(task)) {
        await this.releaseUploadAttempt(task, attempt, true)
        return
      }
      if (localFailure !== undefined) {
        await this.releaseUploadAttempt(task, attempt, true)
        this.failTask(task, localFailure)
        return
      }
      if (streamFailed) {
        await this.releaseUploadAttempt(task, attempt, true)
        task.recoveryAttempts += 1
        if (task.recoveryAttempts > MAX_RECOVERY_ATTEMPTS) {
          this.failTask(task, new Error('上传恢复失败次数过多，请重新上传'))
          return
        }
        needReadyWait = true
        continue
      }

      // All chunks were written, `end()` was sent and `drain()` confirmed
      // everything (including end) — only now may we commit.
      for (;;) {
        try {
          await this.requestFs('uploadCommit', { uploadId })
          break
        } catch (error) {
          if (!this.isTaskActive(task)) {
            await this.releaseUploadAttempt(task, attempt, false)
            return
          }
          const code = errorCodeOf(error)
          if (code === 'fs.size_mismatch') {
            // The server stored fewer bytes than declared: resume from its
            // authoritative offset and try the commit again.
            task.recoveryCause = 'fs.size_mismatch'
            await this.releaseUploadAttempt(task, attempt, true)
            task.recoveryAttempts += 1
            if (task.recoveryAttempts > MAX_RECOVERY_ATTEMPTS) {
              this.failTask(task, new Error('上传恢复失败次数过多，请重新上传'))
              return
            }
            needReadyWait = true
            continue uploadLoop
          }
          if (isTransientTransferError(error)) {
            // Commit is idempotent server-side (committed tombstone): retry
            // the same uploadId directly instead of restarting the data
            // stream or re-uploading the file.
            task.recoveryAttempts += 1
            if (task.recoveryAttempts > MAX_RECOVERY_ATTEMPTS) {
              await this.releaseUploadAttempt(task, attempt, true)
              this.failTask(task, new Error('上传提交重试次数过多，请重新上传'))
              return
            }
            try {
              await this.waitForConnectionReady(task)
            } catch (waitError) {
              if (!this.isTaskActive(task)) {
                await this.releaseUploadAttempt(task, attempt, true)
                return
              }
              await this.releaseUploadAttempt(task, attempt, true)
              this.failTask(task, waitError)
              return
            }
            if (!this.isTaskActive(task)) {
              await this.releaseUploadAttempt(task, attempt, true)
              return
            }
            continue
          }
          await this.releaseUploadAttempt(task, attempt, true)
          this.failTask(task, error)
          return
        }
      }

      if (!this.isTaskActive(task)) {
        await this.releaseUploadAttempt(task, attempt, false)
        return
      }
      this.finishUploadSuccess(task, attempt)
      const uploadDir = parentPath(task.targetPath) ?? ''
      if (this.mounted && this.path === uploadDir) {
        await this.loadFirstPage({ keepEntries: true })
      }
      if (this.mounted) {
        this.statusMessage = `已上传：${task.name}`
        this.renderStatus()
      }
      return
    }
  }

  private bindUploadAttempt(
    task: UploadTask,
    stream: RendererStreamHandle,
    offset: number,
  ): UploadAttempt {
    const attempt: UploadAttempt = {
      controller: new AbortController(),
      stream,
      offset,
      finished: false,
    }
    task.stream = stream
    task.attempt = attempt
    this.activeStreams.add(stream)

    stream.onAck((_ackedSeq, confirmedBytes) => {
      if (!this.isTaskActive(task) || task.attempt !== attempt || attempt.finished) return
      const confirmed =
        attempt.offset +
        (typeof confirmedBytes === 'number' && Number.isFinite(confirmedBytes)
          ? Math.max(0, confirmedBytes)
          : 0)
      task.confirmedBytes = Math.min(task.totalBytes, Math.max(0, confirmed))
      this.renderTasks()
    })
    stream.onExpired(() => {
      if (attempt.finished) return
      attempt.finished = true
      attempt.controller.abort()
      void this.detachStream(stream)
    })
    return attempt
  }

  private async sendUpload(
    task: UploadTask,
    attempt: UploadAttempt,
    offset: number,
    size: number,
  ): Promise<void> {
    let position = offset
    while (position < size) {
      if (!this.isTaskActive(task) || attempt.finished) throw ABORT_ERROR
      const end = Math.min(position + this.uploadChunkSize(), size)
      let bytes: Uint8Array
      try {
        bytes = await readBlobBytes(task.file.slice(position, end))
        if (bytes.length !== end - position) {
          throw new Error('读取文件块长度不一致')
        }
      } catch (error) {
        throw new UploadLocalFailure(error)
      }
      if (!this.isTaskActive(task) || attempt.finished) throw ABORT_ERROR

      let digest: string
      try {
        digest = await sha256Hex(bytes, this.cryptoImpl())
      } catch (error) {
        throw new UploadLocalFailure(error)
      }
      if (!this.isTaskActive(task) || attempt.finished) throw ABORT_ERROR

      try {
        await raceAbort(attempt.stream.write(bytes, { digest }), attempt.controller.signal)
      } catch (error) {
        if (isAbortError(error) || attempt.finished) throw ABORT_ERROR
        throw new UploadStreamFailure(error)
      }
      position = end
      task.sentBytes = position
      this.renderTasks()
    }

    if (!this.isTaskActive(task) || attempt.finished) throw ABORT_ERROR
    try {
      await raceAbort(attempt.stream.end(), attempt.controller.signal)
    } catch (error) {
      if (isAbortError(error) || attempt.finished) throw ABORT_ERROR
      throw new UploadStreamFailure(error)
    }
    if (!this.isTaskActive(task) || attempt.finished) throw ABORT_ERROR
    try {
      await raceAbort(attempt.stream.drain(), attempt.controller.signal)
    } catch (error) {
      if (isAbortError(error) || attempt.finished) throw ABORT_ERROR
      throw new UploadStreamFailure(error)
    }
  }

  private async releaseUploadAttempt(
    task: UploadTask,
    attempt: UploadAttempt,
    detach: boolean,
  ): Promise<void> {
    attempt.finished = true
    if (task.attempt === attempt) task.attempt = undefined
    if (task.stream === attempt.stream) task.stream = undefined
    if (detach) {
      await this.detachStream(attempt.stream)
    } else {
      this.activeStreams.delete(attempt.stream)
    }
  }

  private finishUploadSuccess(task: UploadTask, attempt: UploadAttempt): void {
    attempt.finished = true
    if (task.attempt === attempt) task.attempt = undefined
    if (task.stream === attempt.stream) task.stream = undefined
    this.activeStreams.delete(attempt.stream)
    task.active = false
    task.uploadId = undefined
    this.tasks.delete(task.id)
    if (this.mounted) this.renderTasks()
  }

  private dropUploadTask(task: UploadTask, message: string): void {
    task.active = false
    task.cancelController.abort()
    this.tasks.delete(task.id)
    this.statusMessage = message
    if (this.mounted) {
      this.renderTasks()
      this.renderStatus()
    }
    task.resolveDone()
  }

  private async cleanupOrphanUpload(
    task: UploadTask,
    outcome: RendererRequestOutcome,
  ): Promise<void> {
    const stream = outcome.streams?.data
    if (stream) await this.detachOrphanStream(stream)
    let uploadId: string | undefined
    try {
      uploadId = parseUploadResult(outcome.result).uploadId
    } catch {
      uploadId = undefined
    }
    if (uploadId !== undefined && task.serverCancelAllowed) {
      await this.cancelServerUpload(
        uploadId,
        task.requestContext,
        task.requestBinding,
      )
    }
  }

  private async cancelUploadTask(
    task: UploadTask,
    options: { notifyServer: boolean; silent?: boolean },
  ): Promise<void> {
    if (!task.active) return
    task.active = false
    if (!options.notifyServer) task.serverCancelAllowed = false
    task.cancelController.abort()

    const attempt = task.attempt
    if (attempt) {
      attempt.finished = true
      attempt.controller.abort()
      task.attempt = undefined
    }
    const stream = task.stream
    task.stream = undefined
    if (stream) await this.detachStream(stream)

    const uploadId = task.uploadId
    task.uploadId = undefined
    let serverNotified = false
    let serverError: unknown
    if (options.notifyServer && uploadId !== undefined) {
      const ctx = this.ctx
      if (ctx && ctx.connection.status === 'ready') {
        try {
          await this.requestFs('uploadCancel', { uploadId })
          serverNotified = true
        } catch (error) {
          if (!isErrorCode(error, 'fs.upload_not_found')) serverError = error
        }
      }
    }

    this.tasks.delete(task.id)
    if (this.mounted) {
      if (!options.silent) {
        if (serverError !== undefined) {
          this.showOperationError(serverError)
        }
        this.statusMessage =
          options.notifyServer && uploadId !== undefined && !serverNotified
            ? '已取消本地上传（服务端临时文件将按保留期清理）'
            : '已取消上传'
        this.renderStatus()
      }
      this.renderTasks()
    }
    task.resolveDone()
  }

  private async cancelServerUpload(
    uploadId: string,
    ctx: RendererContext,
    binding: ViewBinding,
    silent = false,
  ): Promise<void> {
    if (ctx.connection.status !== 'ready') return
    try {
      await this.requestFsWith(ctx, binding, 'uploadCancel', { uploadId })
    } catch (error) {
      if (isErrorCode(error, 'fs.upload_not_found')) return
      if (!silent && this.mounted) this.showOperationError(error)
    }
  }

  // ---------------------------------------------------------------------
  // Downloads
  // ---------------------------------------------------------------------

  /** Downloads one file entry and resolves when it is saved or has failed. */
  async downloadEntry(entry: FsEntry): Promise<void> {
    await this.downloadEntryWithMode(entry, 'save')
  }

  /**
   * Streams one file entry into a Blob and stages it for the native web
   * transfer bridge, then opens the local transfer page (never a browser
   * save/anchor fallback). Uses the same fs download pipeline for progress,
   * digest checks, resume and cancellation.
   */
  async sendEntryToWeb(entry: FsEntry): Promise<void> {
    await this.downloadEntryWithMode(entry, 'transfer')
  }

  private async downloadEntryWithMode(
    entry: FsEntry,
    mode: DownloadTask['mode'],
  ): Promise<void> {
    if (!this.mounted || !this.ctx) return
    const transfer = mode === 'transfer'
    if (transfer && !this.supportsNativeTransfer()) {
      this.showOperationError(new Error('当前环境不支持发送到网页'))
      return
    }
    if (entry.kind !== 'file' && entry.kind !== 'symlink') {
      this.showOperationError(
        new Error(transfer ? '该条目不可发送到网页' : '该条目不可下载'),
      )
      return
    }
    if (!isValidSegment(entry.name)) {
      this.showOperationError(
        new Error(transfer ? '文件名无效，无法发送到网页' : '文件名无效，无法下载'),
      )
      return
    }
    this.clearError()
    const path = joinPath(this.path, entry.name)
    const totalBytes =
      entry.kind === 'file' && entry.size !== undefined ? entry.size : 0
    const deferred = createDeferred<void>()
    const task: DownloadTask = {
      id: this.nextTaskId('download'),
      kind: 'download',
      mode,
      name: baseName(path),
      active: true,
      status: 'running',
      totalBytes,
      confirmedBytes: 0,
      done: deferred.promise,
      resolveDone: () => deferred.resolve(),
      cancelController: new AbortController(),
      path,
      receivedBytes: 0,
      chunks: [],
      recoveryAttempts: 0,
    }
    this.tasks.set(task.id, task)
    this.renderTasks()
    void this.runDownload(task)
      .catch((error) => {
        if (this.isTaskActive(task)) this.failDownloadTask(task, error)
      })
      .finally(() => {
        task.active = false
        task.resolveDone()
      })
    await task.done
  }

  /** Opens the native local transfer page without staging any file. */
  private async openTransferBrowser(): Promise<void> {
    if (!this.mounted || !this.ctx) return
    if (!this.supportsNativeTransfer()) {
      this.showOperationError(new Error('当前环境不支持取送网页'))
      return
    }
    const files = this.ctx.host.files
    if (typeof files.openNativeTransferBrowser !== 'function') {
      this.showOperationError(new Error('当前环境不支持取送网页'))
      return
    }
    this.clearError()
    try {
      await files.openNativeTransferBrowser()
    } catch (error) {
      if (this.mounted) this.showOperationError(error)
      return
    }
    if (!this.mounted) return
    this.statusMessage = '已打开取送网页'
    this.renderStatus()
  }

  private async runDownload(task: DownloadTask): Promise<void> {
    let offset = 0
    let needReadyWait = false

    for (;;) {
      if (!this.isTaskActive(task)) return
      if (needReadyWait) {
        try {
          await this.waitForConnectionReady(task)
        } catch (error) {
          if (!this.isTaskActive(task)) return
          this.failDownloadTask(task, error)
          return
        }
        if (!this.isTaskActive(task)) return
      }
      needReadyWait = false

      let outcome: RendererRequestOutcome
      try {
        outcome = await this.requestFs('download', { path: task.path, offset })
      } catch (error) {
        if (!this.isTaskActive(task)) return
        this.failDownloadTask(task, error)
        return
      }
      const stream = outcome.streams?.data
      if (!this.isTaskActive(task)) {
        if (stream) await this.detachOrphanStream(stream)
        return
      }

      let parsed: FsDownloadResultInfo
      try {
        parsed = parseDownloadResult(outcome.result)
      } catch (error) {
        if (stream) await this.detachOrphanStream(stream)
        this.failDownloadTask(task, error)
        return
      }

      if (!stream || stream.direction !== 'server->client') {
        if (stream) await this.detachOrphanStream(stream)
        this.failDownloadTask(task, new Error('fs.v1/download 未返回可用的 data 流'))
        return
      }

      if (task.expectedSize === undefined) {
        task.expectedSize = parsed.size
        task.expectedMtimeMs = parsed.mtimeMs
        task.totalBytes = parsed.size
        this.renderTasks()
      } else if (
        parsed.size !== task.expectedSize ||
        parsed.mtimeMs !== task.expectedMtimeMs
      ) {
        // The file changed while we were resuming. Never splice bytes from
        // different versions into one Blob.
        await this.detachOrphanStream(stream)
        if (!this.isTaskActive(task)) return
        const answer = this.askConfirm(
          `文件已发生变化（大小或修改时间改变）：${task.path}\n是否丢弃已下载的数据并重新下载？`,
        )
        if (!this.isTaskActive(task)) return
        if (answer === undefined) {
          this.failDownloadTask(task, new Error('文件已发生变化，且无法确认是否重新下载'))
          return
        }
        if (!answer) {
          this.failDownloadTask(task, new Error('文件已发生变化，已停止下载'))
          return
        }
        this.discardDownloadBuffer(task)
        task.expectedSize = undefined
        task.expectedMtimeMs = undefined
        task.totalBytes = 0
        offset = 0
        continue
      }

      const expectedSize = task.expectedSize
      if (expectedSize === undefined || parsed.size < offset) {
        await this.detachOrphanStream(stream)
        this.failDownloadTask(task, new Error('下载偏移超出文件大小'))
        return
      }

      const attempt = this.bindDownloadAttempt(task, stream, offset, expectedSize)
      const result = await attempt.deferred.promise
      if (!this.isTaskActive(task)) {
        await this.clearDownloadAttempt(task, attempt, true)
        return
      }

      if (result.kind === 'expired') {
        await this.clearDownloadAttempt(task, attempt, true)
        offset = task.receivedBytes
        task.recoveryAttempts += 1
        if (task.recoveryAttempts > MAX_RECOVERY_ATTEMPTS) {
          this.failDownloadTask(task, new Error('下载续传失败次数过多，请重新下载'))
          return
        }
        needReadyWait = true
        continue
      }
      if (result.kind === 'failed') {
        await this.clearDownloadAttempt(task, attempt, true)
        this.failDownloadTask(task, result.error)
        return
      }
      if (result.kind === 'cancelled') {
        await this.clearDownloadAttempt(task, attempt, false)
        return
      }

      // Normal end: `end` was delivered and acked by the connection layer.
      await this.clearDownloadAttempt(task, attempt, false)
      if (result.end.error !== undefined) {
        this.failDownloadTask(task, result.end.error)
        return
      }

      const expectedThisAttempt = expectedSize - offset
      if (
        attempt.bytesThisAttempt !== expectedThisAttempt ||
        task.receivedBytes !== expectedSize
      ) {
        const received = task.receivedBytes
        this.failDownloadTask(
          task,
          new Error(`下载大小不一致：已接收 ${received} 字节，应为 ${expectedSize} 字节`),
        )
        return
      }

      const ctx = this.ctx
      if (!ctx) {
        this.failDownloadTask(task, new Error('文件视图已关闭'))
        return
      }
      let blob: Blob
      try {
        // Copy each chunk into an ArrayBuffer-backed view so the Blob parts
        // are plain ArrayBuffers (and the buffered bytes never alias a
        // connection decode buffer).
        const parts: BlobPart[] = task.chunks.map((chunk) => {
          const copy = new Uint8Array(chunk.byteLength)
          copy.set(chunk)
          return copy.buffer
        })
        blob = new Blob(parts, { type: 'application/octet-stream' })
      } catch (error) {
        if (!this.isTaskActive(task)) return
        this.failDownloadTask(task, error)
        return
      }
      if (!this.isTaskActive(task)) return

      if (task.mode === 'transfer') {
        try {
          const files = ctx.host.files
          if (!this.supportsNativeTransfer()) {
            throw new Error('当前环境不支持发送到网页')
          }
          if (typeof files.stageForTransfer !== 'function') {
            throw new Error('当前环境不支持发送到网页')
          }
          // The Blob now owns the bytes; drop the duplicate chunk list before
          // awaiting the native bridge so large transfers do not hold both.
          task.chunks = []
          await files.stageForTransfer({ name: task.name, blob })
          if (!this.isTaskActive(task)) return
          if (!this.supportsNativeTransfer()) {
            throw new Error('当前环境不支持打开取送网页')
          }
          if (typeof files.openNativeTransferBrowser !== 'function') {
            throw new Error('当前环境不支持打开取送网页')
          }
          await files.openNativeTransferBrowser()
          if (!this.isTaskActive(task)) return
          this.finishTransferSuccess(task)
          return
        } catch (error) {
          if (!this.isTaskActive(task)) return
          this.failDownloadTask(task, error)
          return
        }
      }

      try {
        await ctx.host.files.save({ name: task.name, blob })
      } catch (error) {
        if (!this.isTaskActive(task)) return
        this.failDownloadTask(task, error)
        return
      }
      if (!this.isTaskActive(task)) return
      this.finishDownloadSuccess(task)
      return
    }
  }

  private bindDownloadAttempt(
    task: DownloadTask,
    stream: RendererStreamHandle,
    offset: number,
    expectedSize: number,
  ): DownloadAttempt {
    const deferred = createDeferred<DownloadAttemptOutcome>()
    const attempt: DownloadAttempt = {
      stream,
      offset,
      finished: false,
      bytesThisAttempt: 0,
      deferred,
    }
    task.stream = stream
    task.attempt = attempt
    this.activeStreams.add(stream)

    const failAttempt = (error: unknown): void => {
      if (attempt.finished) return
      attempt.finished = true
      attempt.deferred.resolve({ kind: 'failed', error })
    }

    stream.onFrame(async (frame) => {
      if (
        attempt.finished ||
        task.attempt !== attempt ||
        !this.isTaskActive(task)
      ) {
        throw ABORT_ERROR
      }
      if (frame.error !== undefined) {
        failAttempt(frame.error)
        throw frame.error
      }
      const payload = frame.payload
      const remaining = expectedSize - offset - attempt.bytesThisAttempt
      if (payload.length > remaining) {
        const error = new Error('下载数据超出声明的文件大小')
        failAttempt(error)
        throw error
      }

      // Verify before appending. A mismatch rejects the handler so the
      // connection layer does not ack the frame.
      if (frame.digest !== undefined) {
        let digest: string
        try {
          digest = await sha256Hex(payload, this.cryptoImpl())
        } catch (error) {
          failAttempt(error)
          throw error
        }
        if (
          attempt.finished ||
          task.attempt !== attempt ||
          !this.isTaskActive(task)
        ) {
          throw ABORT_ERROR
        }
        if (digest !== frame.digest.toLowerCase()) {
          const error = new Error('下载数据块校验失败（SHA-256 不匹配）')
          failAttempt(error)
          throw error
        }
      }

      if (!this.isTaskActive(task) || attempt.finished) throw ABORT_ERROR
      // Copy: the connection layer may reuse its decode buffer.
      const copy = new Uint8Array(payload)
      task.chunks.push(copy)
      task.receivedBytes += copy.length
      attempt.bytesThisAttempt += copy.length
      this.renderTasks()
    })
    stream.onEnded((end) => {
      if (attempt.finished) return
      attempt.finished = true
      attempt.deferred.resolve({ kind: 'ended', end })
    })
    stream.onExpired((error) => {
      if (attempt.finished) return
      attempt.finished = true
      void this.detachStream(stream)
      attempt.deferred.resolve({ kind: 'expired', error })
    })
    stream.onAck((_ackedSeq, confirmedBytes) => {
      if (
        !this.isTaskActive(task) ||
        task.attempt !== attempt ||
        attempt.finished
      ) {
        return
      }
      const confirmed =
        attempt.offset +
        (typeof confirmedBytes === 'number' && Number.isFinite(confirmedBytes)
          ? Math.max(0, confirmedBytes)
          : 0)
      task.confirmedBytes = Math.min(task.totalBytes, Math.max(0, confirmed))
      this.renderTasks()
    })
    return attempt
  }

  private async clearDownloadAttempt(
    task: DownloadTask,
    attempt: DownloadAttempt,
    detach: boolean,
  ): Promise<void> {
    attempt.finished = true
    if (task.attempt === attempt) task.attempt = undefined
    if (task.stream === attempt.stream) task.stream = undefined
    if (detach) {
      await this.detachStream(attempt.stream)
    } else {
      this.activeStreams.delete(attempt.stream)
    }
  }

  private discardDownloadBuffer(task: DownloadTask): void {
    task.chunks = []
    task.receivedBytes = 0
    task.confirmedBytes = 0
  }

  private failDownloadTask(task: DownloadTask, error: unknown): void {
    if (!task.active) return
    this.discardDownloadBuffer(task)
    this.failTask(task, error)
  }

  private finishDownloadSuccess(task: DownloadTask): void {
    task.active = false
    task.chunks = []
    task.attempt = undefined
    if (task.stream) {
      this.activeStreams.delete(task.stream)
      task.stream = undefined
    }
    this.tasks.delete(task.id)
    this.statusMessage = `已保存：${task.name}`
    if (this.mounted) {
      this.renderTasks()
      this.renderStatus()
    }
  }

  private finishTransferSuccess(task: DownloadTask): void {
    task.active = false
    task.chunks = []
    task.attempt = undefined
    if (task.stream) {
      this.activeStreams.delete(task.stream)
      task.stream = undefined
    }
    this.tasks.delete(task.id)
    this.statusMessage = `已发送到网页：${task.name}`
    if (this.mounted) {
      this.renderTasks()
      this.renderStatus()
    }
  }

  private async cancelDownloadTask(
    task: DownloadTask,
    silent = false,
  ): Promise<void> {
    if (!task.active) return
    task.active = false
    task.cancelController.abort()
    this.discardDownloadBuffer(task)

    const attempt = task.attempt
    if (attempt) {
      attempt.finished = true
      attempt.deferred.resolve({ kind: 'cancelled' })
      task.attempt = undefined
    }
    const stream = task.stream
    task.stream = undefined
    if (stream) await this.detachStream(stream)

    this.tasks.delete(task.id)
    if (!silent) {
      this.statusMessage =
        task.mode === 'transfer' ? '已取消发送到网页' : '已取消下载'
    }
    if (this.mounted) {
      this.renderTasks()
      if (!silent) this.renderStatus()
    }
    task.resolveDone()
  }

  // ---------------------------------------------------------------------
  // Shared task helpers
  // ---------------------------------------------------------------------

  private failTask(task: UploadTask | DownloadTask, error: unknown): void {
    if (!task.active) return
    task.active = false
    task.status = 'error'
    let message = describeFsError(error)
    if (task.kind === 'upload' && task.recoveryCause !== undefined) {
      // Keep the original recoverable error visible when a later recovery
      // attempt fails for a different reason.
      message = `上传恢复失败（此前遇到 ${task.recoveryCause}）：${message}`
    }
    task.message = message
    task.cancelController.abort()

    if (task.kind === 'download') {
      const attempt = task.attempt
      if (attempt) {
        attempt.finished = true
        attempt.deferred.resolve({ kind: 'cancelled' })
        task.attempt = undefined
      }
      const stream = task.stream
      if (stream) {
        task.stream = undefined
        void this.detachStream(stream)
      }
    } else {
      const attempt = task.attempt
      if (attempt) {
        attempt.finished = true
        attempt.controller.abort()
        task.attempt = undefined
      }
      const stream = task.stream
      if (stream) {
        task.stream = undefined
        void this.detachStream(stream)
      }
      // A terminal failure must not leave the server-side upload state and
      // temp file behind for the full idle TTL when the server is reachable.
      // Cancel is best-effort and silent (the task row already reports the
      // real failure); an unknown/committed uploadId answers upload_not_found.
      const uploadId = task.uploadId
      task.uploadId = undefined
      if (uploadId !== undefined && task.serverCancelAllowed) {
        void this.cancelServerUpload(
          uploadId,
          task.requestContext,
          task.requestBinding,
          true,
        )
      }
    }
    if (this.mounted) this.renderTasks()
  }

  private async detachStream(stream: RendererStreamHandle): Promise<void> {
    const tracked = this.activeStreams.delete(stream)
    if (!tracked) return
    try {
      await stream.detach()
    } catch {
      // The stream may already be expired/detached; local cleanup continues.
    }
  }

  private async detachOrphanStream(stream: RendererStreamHandle): Promise<void> {
    try {
      await stream.detach()
    } catch {
      // Best effort: the local task is already failing/cancelled.
    }
  }

  private cancelTask(taskId: string): Promise<void> {
    const task = this.tasks.get(taskId)
    if (!task) return Promise.resolve()
    if (task.kind === 'upload') {
      return this.cancelUploadTask(task, { notifyServer: true })
    }
    return this.cancelDownloadTask(task, false)
  }

  private dismissTask(taskId: string): void {
    const task = this.tasks.get(taskId)
    if (!task) return
    if (task.active) {
      void this.cancelTask(taskId)
      return
    }
    this.tasks.delete(taskId)
    this.renderTasks()
  }

  private async waitForConnectionReady(task: TaskBase): Promise<void> {
    const connection = this.ctx?.connection
    if (!connection) throw new Error('文件视图已关闭')
    if (connection.status === 'ready') return
    if (connection.status === 'blocked') {
      throw new Error('连接处于 blocked 状态，无法继续传输')
    }
    if (task.cancelController.signal.aborted) throw ABORT_ERROR

    await new Promise<void>((resolve, reject) => {
      let settled = false
      let unsubscribe: (() => void) | undefined
      const cleanup = (): void => {
        if (settled) return
        settled = true
        task.cancelController.signal.removeEventListener('abort', onAbort)
        if (unsubscribe !== undefined) {
          try {
            unsubscribe()
          } catch {
            // ignore
          }
          unsubscribe = undefined
        }
      }
      const onAbort = (): void => {
        cleanup()
        reject(ABORT_ERROR)
      }
      const onStatus = (status: RendererConnectionState): void => {
        if (status === 'ready') {
          cleanup()
          resolve()
        } else if (status === 'blocked') {
          cleanup()
          reject(new Error('连接处于 blocked 状态，无法继续传输'))
        }
      }
      task.cancelController.signal.addEventListener('abort', onAbort, { once: true })
      try {
        const unsubscribeResult = connection.onStatusChange(onStatus)
        unsubscribe = unsubscribeResult
        // A source that invokes the listener synchronously may already have
        // settled us (or be aborted already); drop the late subscription.
        if (settled) {
          try {
            unsubscribeResult()
          } catch {
            // ignore
          }
          unsubscribe = undefined
          return
        }
      } catch (error) {
        cleanup()
        reject(error)
        return
      }
      if (task.cancelController.signal.aborted) {
        cleanup()
        reject(ABORT_ERROR)
        return
      }
      // Close the race where status changed between the initial read and the
      // subscription.
      if (connection.status === 'ready') {
        cleanup()
        resolve()
      } else if (connection.status === 'blocked') {
        cleanup()
        reject(new Error('连接处于 blocked 状态，无法继续传输'))
      }
    })
  }

  // ---------------------------------------------------------------------
  // Web download panel (webtask.v1)
  // ---------------------------------------------------------------------

  private resetWebtaskState(): void {
    this.stopWebtaskPolling()
    this.webtaskPanelGeneration += 1
    this.webtaskProbeSeq += 1
    this.webtaskOpen = false
    this.webtaskProbe = undefined
    this.webtaskProbedUrl = undefined
    this.webtaskProbeInFlight = false
    this.webtaskJobId = undefined
    this.webtaskJobActive = false
    this.webtaskStarting = false
    this.webtaskCancelling = false
    this.webtaskTargetPath = undefined
    this.updateWebtaskCancelButton()
  }

  private updateWebtaskCancelButton(): void {
    const button = this.webtaskCancelButton
    if (button === undefined) return
    const active =
      this.mounted &&
      this.webtaskOpen &&
      this.webtaskJobActive &&
      this.webtaskJobId !== undefined
    button.hidden = !active
    button.disabled = !active || this.webtaskCancelling
  }

  private clearWebtaskDomRefs(): void {
    this.webDownloadButton = undefined
    this.openTransferButton = undefined
    this.webtaskPanelEl = undefined
    this.webtaskUrlInput = undefined
    this.webtaskNameInput = undefined
    this.webtaskProbeButton = undefined
    this.webtaskDownloadButton = undefined
    this.webtaskCancelButton = undefined
    this.webtaskStatusEl = undefined
    this.webtaskResultEl = undefined
    this.webtaskHintEl = undefined
    this.webtaskProgressEl = undefined
    this.webtaskErrorEl = undefined
  }

  private stopWebtaskPolling(): void {
    if (this.webtaskPollTimer !== undefined) {
      clearTimeout(this.webtaskPollTimer)
      this.webtaskPollTimer = undefined
    }
    this.webtaskPollFailures = 0
  }

  private webtaskPollDelay(): number {
    const configured = this.options.webtaskPollIntervalMs
    if (
      typeof configured === 'number' &&
      Number.isFinite(configured) &&
      configured >= 0
    ) {
      return configured
    }
    return WEBTASK_POLL_INTERVAL_MS
  }

  private setWebtaskStatus(text: string): void {
    if (this.webtaskStatusEl) this.webtaskStatusEl.textContent = text
  }

  private setWebtaskError(text: string): void {
    const el = this.webtaskErrorEl
    if (!el) return
    el.textContent = text
    el.hidden = false
  }

  private clearWebtaskError(): void {
    const el = this.webtaskErrorEl
    if (!el) return
    el.textContent = ''
    el.hidden = true
  }

  private clearWebtaskHint(): void {
    const el = this.webtaskHintEl
    if (!el) return
    el.textContent = ''
    el.hidden = true
  }

  private clearWebtaskProgress(): void {
    const el = this.webtaskProgressEl
    if (!el) return
    el.textContent = ''
    delete el.dataset.bytes
    delete el.dataset.total
  }

  private setWebtaskInputsDisabled(disabled: boolean): void {
    if (this.webtaskUrlInput) this.webtaskUrlInput.disabled = disabled
    if (this.webtaskNameInput) this.webtaskNameInput.disabled = disabled
  }

  /**
   * Return the panel to its idle controls after a terminal job state. A
   * successful fetch keeps "取回" disabled until the user probes again so
   * the same target is not immediately requested a second time.
   */
  private setWebtaskIdleControls(allowDownload: boolean): void {
    this.setWebtaskInputsDisabled(false)
    if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = false
    const download = this.webtaskDownloadButton
    if (download) {
      const url = this.webtaskUrlInput?.value.trim() ?? ''
      download.disabled =
        !allowDownload ||
        this.webtaskProbe === undefined ||
        !this.webtaskProbe.direct ||
        this.webtaskProbedUrl !== url
    }
  }

  private openWebtaskPanel(prefillUrl?: string): void {
    if (!this.mounted || this.ctx === undefined) return
    if (!this.supportsWebtask()) return
    if (this.webtaskOpen && prefillUrl === undefined) {
      this.webtaskUrlInput?.focus()
      return
    }
    const panel = this.webtaskPanelEl
    const urlInput = this.webtaskUrlInput
    const nameInput = this.webtaskNameInput
    if (!panel || !urlInput || !nameInput) return

    this.resetWebtaskState()
    // resetWebtaskState increments the generation; the open panel uses the
    // new one for every in-flight probe/download response.
    this.webtaskOpen = true
    panel.hidden = false
    urlInput.value = prefillUrl ?? ''
    nameInput.value = ''
    this.setWebtaskInputsDisabled(false)
    if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = false
    if (this.webtaskDownloadButton) this.webtaskDownloadButton.disabled = true
    this.setWebtaskStatus(
      prefillUrl !== undefined
        ? '已填入分享的 URL，请点击“检测”。'
        : '输入 URL 后点击“检测”。',
    )
    if (this.webtaskResultEl) this.webtaskResultEl.textContent = ''
    this.clearWebtaskHint()
    this.clearWebtaskProgress()
    this.clearWebtaskError()
    try {
      urlInput.focus()
    } catch {
      // Focus is best-effort (e.g. an inert test document).
    }
  }

  /**
   * Consume a pending share-target URL (from the Shell/main in-memory store)
   * and open the "从网页取回" panel prefilled with it. The URL is never
   * auto-probed or sent over the network here; the user must press 检测.
   * When the server has no webtask capability the pending URL is left intact.
   */
  private openPendingSharedWebDownload(): void {
    if (!this.mounted || !this.supportsWebtask()) return
    const share = this.ctx?.webTransferShare
    if (share === undefined || share.peekWebDownload() === undefined) return
    const url = share.takeWebDownload()
    if (url === undefined) return
    this.openWebtaskPanel(url)
  }

  private readonly handleWebtaskInput = (event: Event): void => {
    if (!this.webtaskOpen) return
    const target = event.target as { dataset?: DOMStringMap } | null
    if (target === null || target.dataset === undefined) return
    if (target.dataset.role !== 'webtask-url') return
    // Inputs are disabled while a job/start is in flight; ignore synthetic
    // events that would desynchronize the probed URL from the request.
    if (this.webtaskStarting || this.webtaskJobActive) return

    // A changed URL invalidates the previous probe (and any probe in flight).
    this.webtaskProbeSeq += 1
    this.webtaskProbe = undefined
    this.webtaskProbedUrl = undefined
    if (this.webtaskProbeInFlight) {
      this.webtaskProbeInFlight = false
      if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = false
    }
    if (this.webtaskDownloadButton) this.webtaskDownloadButton.disabled = true
    if (this.webtaskResultEl) this.webtaskResultEl.textContent = ''
    this.clearWebtaskHint()
    this.clearWebtaskProgress()
    this.clearWebtaskError()
    this.setWebtaskStatus('URL 已修改，请重新检测。')
  }

  private isCurrentWebtaskProbe(seq: number, generation: number): boolean {
    return (
      this.mounted &&
      this.webtaskOpen &&
      this.webtaskPanelGeneration === generation &&
      this.webtaskProbeSeq === seq
    )
  }

  private isCurrentWebtaskJob(jobId: string, generation: number): boolean {
    return (
      this.mounted &&
      this.webtaskOpen &&
      this.webtaskJobActive &&
      this.webtaskJobId === jobId &&
      this.webtaskPanelGeneration === generation
    )
  }

  private async probeWebtask(): Promise<void> {
    if (!this.mounted || !this.webtaskOpen || !this.ctx || !this.webtaskClient) {
      return
    }
    if (
      this.webtaskStarting ||
      this.webtaskJobActive ||
      this.webtaskProbeInFlight
    ) {
      return
    }
    const url = this.webtaskUrlInput?.value.trim() ?? ''
    this.clearWebtaskError()
    this.clearWebtaskHint()
    this.clearWebtaskProgress()
    if (this.webtaskResultEl) this.webtaskResultEl.textContent = ''
    this.webtaskProbe = undefined
    this.webtaskProbedUrl = undefined
    if (this.webtaskDownloadButton) this.webtaskDownloadButton.disabled = true

    if (!isWebtaskHttpUrl(url)) {
      this.setWebtaskStatus('检测失败')
      this.setWebtaskError('请输入有效的 http/https URL（仅支持 http/https）。')
      return
    }

    const seq = ++this.webtaskProbeSeq
    const generation = this.webtaskPanelGeneration
    this.webtaskProbeInFlight = true
    if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = true
    this.setWebtaskStatus('正在检测…')

    let result: WebtaskProbeResult
    try {
      result = await this.webtaskClient.probe(url)
    } catch (error) {
      if (!this.isCurrentWebtaskProbe(seq, generation)) return
      this.webtaskProbeInFlight = false
      if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = false
      this.setWebtaskStatus('检测失败')
      this.setWebtaskError(describeWebtaskError(error))
      return
    }
    if (!this.isCurrentWebtaskProbe(seq, generation)) return

    this.webtaskProbeInFlight = false
    if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = false
    this.webtaskProbe = result
    this.webtaskProbedUrl = url
    this.renderWebtaskProbe(result)
  }

  private renderWebtaskProbe(result: WebtaskProbeResult): void {
    const resultEl = this.webtaskResultEl
    if (resultEl) {
      const parts = [
        `可直接取回：${result.direct ? '是' : '否'}`,
        `原因：${formatWebtaskReason(result.reason)}`,
        `状态码：${String(result.status)}`,
        `内容类型：${result.contentType.length > 0 ? result.contentType : '未知'}`,
        `建议文件名：${result.filename.length > 0 ? result.filename : '（无）'}`,
      ]
      if (result.size > 0) parts.push(`大小：${formatBytes(result.size)}`)
      resultEl.textContent = parts.join('；')
    }

    if (result.direct) {
      // Only prefill an empty name; never overwrite what the user typed.
      if (
        this.webtaskNameInput !== undefined &&
        this.webtaskNameInput.value.trim().length === 0 &&
        result.filename.length > 0
      ) {
        this.webtaskNameInput.value = result.filename
      }
      this.clearWebtaskHint()
      if (this.webtaskDownloadButton) this.webtaskDownloadButton.disabled = false
      this.setWebtaskStatus('检测完成：服务器可直接取回。')
    } else {
      if (this.webtaskDownloadButton) this.webtaskDownloadButton.disabled = true
      const hint = this.webtaskHintEl
      if (hint) {
        hint.textContent =
          '服务器无法直接取回，请用客户端浏览器打开并下载后上传到工作区。'
        hint.hidden = false
      }
      this.setWebtaskStatus('检测完成：服务器无法直接取回。')
    }
  }

  private async downloadWebtask(): Promise<void> {
    if (!this.mounted || !this.webtaskOpen || !this.ctx || !this.webtaskClient) {
      return
    }
    if (this.webtaskStarting || this.webtaskJobActive) return
    const url = this.webtaskUrlInput?.value.trim() ?? ''
    if (!isWebtaskHttpUrl(url)) {
      this.setWebtaskError('请输入有效的 http/https URL（仅支持 http/https）。')
      return
    }
    const probe = this.webtaskProbe
    if (probe === undefined || !probe.direct || this.webtaskProbedUrl !== url) {
      this.setWebtaskError('请先点击“检测”，确认服务器可直接取回后再点击“取回”。')
      return
    }

    const rawName = this.webtaskNameInput?.value ?? ''
    const nameError = webtaskFilenameError(rawName)
    if (nameError !== undefined) {
      this.setWebtaskError(nameError)
      this.webtaskNameInput?.focus()
      return
    }
    const filename = rawName.trim()
    const workspaceId = this.binding?.workspaceId
    if (typeof workspaceId !== 'string' || workspaceId.length === 0) {
      this.setWebtaskError('当前文件视图未绑定工作区，无法取回。')
      return
    }
    const targetPath = joinPath(this.path, filename)
    if (!isValidSegment(filename) || !isSafeRelativePath(targetPath)) {
      this.setWebtaskError('文件名无效，请修改后重试。')
      return
    }

    this.clearWebtaskError()
    this.clearWebtaskHint()
    this.clearWebtaskProgress()
    this.webtaskTargetPath = targetPath
    this.webtaskStarting = true
    this.setWebtaskInputsDisabled(true)
    if (this.webtaskProbeButton) this.webtaskProbeButton.disabled = true
    if (this.webtaskDownloadButton) this.webtaskDownloadButton.disabled = true
    this.setWebtaskStatus('正在创建取回任务…')

    const generation = this.webtaskPanelGeneration
    const client = this.webtaskClient
    let result: { jobId: string }
    try {
      result = await client.download(url, workspaceId, targetPath)
    } catch (error) {
      if (
        !this.mounted ||
        !this.webtaskOpen ||
        this.webtaskPanelGeneration !== generation
      ) {
        return
      }
      this.webtaskStarting = false
      this.setWebtaskIdleControls(true)
      this.setWebtaskStatus('取回创建失败')
      if (errorCodeOf(error) === 'webtask.exists') {
        this.setWebtaskError('目标文件已存在，请修改文件名后重试。')
        this.webtaskNameInput?.focus()
      } else {
        this.setWebtaskError(describeWebtaskError(error))
      }
      return
    }

    // Panel closed/unmounted while download was being created: leave the job
    // running server-side (no automatic cancel). It is listed/cancelable in
    // management → tasks; this panel no longer polls it.
    if (
      !this.mounted ||
      !this.webtaskOpen ||
      this.webtaskPanelGeneration !== generation
    ) {
      return
    }

    this.webtaskStarting = false
    this.webtaskCancelling = false
    this.webtaskJobId = result.jobId
    this.webtaskJobActive = true
    this.webtaskPollFailures = 0
    this.setWebtaskStatus('已创建取回任务，等待执行…')
    this.renderWebtaskProgress(0, 0)
    this.updateWebtaskCancelButton()
    this.scheduleWebtaskPoll(result.jobId, generation)
  }

  private scheduleWebtaskPoll(jobId: string, generation: number): void {
    if (!this.isCurrentWebtaskJob(jobId, generation)) return
    if (this.webtaskPollTimer !== undefined) {
      clearTimeout(this.webtaskPollTimer)
      this.webtaskPollTimer = undefined
    }
    this.webtaskPollTimer = setTimeout(() => {
      this.webtaskPollTimer = undefined
      void this.pollWebtaskStatus(jobId, generation)
    }, this.webtaskPollDelay())
  }

  private async pollWebtaskStatus(
    jobId: string,
    generation: number,
  ): Promise<void> {
    if (!this.isCurrentWebtaskJob(jobId, generation)) return
    if (this.webtaskClient === undefined) return

    let status: WebtaskStatusResult
    try {
      status = await this.webtaskClient.status(jobId)
    } catch (error) {
      if (!this.isCurrentWebtaskJob(jobId, generation)) return
      this.webtaskPollFailures += 1
      // Transient status failures are retried a few times; after that the
      // panel stays open so closing it can still cancel the server job.
      if (this.webtaskPollFailures < 3) {
        this.scheduleWebtaskPoll(jobId, generation)
        return
      }
      this.setWebtaskStatus('状态查询失败')
      this.setWebtaskError(
        `${describeWebtaskError(error)}。可关闭面板取消任务。`,
      )
      return
    }
    if (!this.isCurrentWebtaskJob(jobId, generation)) return
    this.webtaskPollFailures = 0
    this.renderWebtaskProgress(status.bytes, status.total)

    if (isWebtaskActiveState(status.state)) {
      this.setWebtaskStatus(status.state === 'queued' ? '排队中…' : '取回中…')
      this.scheduleWebtaskPoll(jobId, generation)
      return
    }

    // Terminal state: stop polling before touching UI/listing.
    this.webtaskJobActive = false
    this.webtaskJobId = undefined
    this.webtaskCancelling = false
    this.stopWebtaskPolling()
    this.updateWebtaskCancelButton()
    if (
      !this.mounted ||
      !this.webtaskOpen ||
      this.webtaskPanelGeneration !== generation
    ) {
      return
    }

    if (status.state === 'succeeded') {
      await this.finishWebtaskSuccess(status, generation)
    } else if (status.state === 'canceled') {
      this.finishWebtaskCanceled(status, generation)
    } else {
      this.finishWebtaskFailed(status, generation)
    }
  }

  private renderWebtaskProgress(bytes: number, total: number): void {
    const el = this.webtaskProgressEl
    if (!el) return
    el.dataset.bytes = String(bytes)
    el.dataset.total = String(total)
    if (total > 0) {
      const percent = Math.min(100, Math.floor((bytes / total) * 100))
      el.textContent = `进度：${formatBytes(bytes)} / ${formatBytes(total)}（${percent}%）`
    } else {
      el.textContent = `已取回 ${formatBytes(bytes)}（总大小未知）`
    }
  }

  private async finishWebtaskSuccess(
    status: WebtaskStatusResult,
    generation: number,
  ): Promise<void> {
    if (
      !this.mounted ||
      !this.webtaskOpen ||
      this.webtaskPanelGeneration !== generation
    ) {
      return
    }
    this.setWebtaskStatus('取回完成')
    this.clearWebtaskError()
    this.clearWebtaskHint()
    const target = this.webtaskTargetPath ?? ''
    if (this.webtaskResultEl) {
      this.webtaskResultEl.textContent =
        target.length > 0
          ? `已取回到工作区：${target}`
          : '已取回到工作区。'
    }
    if (this.webtaskProgressEl) {
      this.webtaskProgressEl.textContent = `已取回 ${formatBytes(status.bytes)}`
    }
    // Require a fresh probe before another download of the same target.
    this.setWebtaskIdleControls(false)

    if (!this.mounted || !this.ctx) return
    // Refresh the current directory listing/status so the new file appears.
    await this.refresh()
  }

  private finishWebtaskFailed(
    status: WebtaskStatusResult,
    generation: number,
  ): void {
    if (
      !this.mounted ||
      !this.webtaskOpen ||
      this.webtaskPanelGeneration !== generation
    ) {
      return
    }
    this.setWebtaskStatus('取回失败')
    if (isWebtaskExistsFailure(status.error)) {
      this.setWebtaskError('目标文件已存在，请修改文件名后重试。')
      this.setWebtaskIdleControls(true)
      this.webtaskNameInput?.focus()
      return
    }
    this.setWebtaskError(describeWebtaskFailure(status.error))
    this.setWebtaskIdleControls(true)
  }

  private finishWebtaskCanceled(
    status: WebtaskStatusResult,
    generation: number,
  ): void {
    if (
      !this.mounted ||
      !this.webtaskOpen ||
      this.webtaskPanelGeneration !== generation
    ) {
      return
    }
    this.setWebtaskStatus('取回已取消')
    this.setWebtaskError(describeWebtaskFailure(status.error || 'webtask.canceled'))
    this.setWebtaskIdleControls(true)
  }

  /**
   * Explicit user cancel for the active job. Polling stops only after the
   * server confirms a terminal state; a failed cancel leaves the job active
   * and retryable in the panel.
   */
  private async cancelWebtaskJob(): Promise<void> {
    if (!this.mounted || !this.webtaskOpen) return
    const client = this.webtaskClient
    const jobId = this.webtaskJobId
    const generation = this.webtaskPanelGeneration
    if (!this.webtaskJobActive || jobId === undefined || client === undefined) return
    if (this.webtaskCancelling) return
    this.webtaskCancelling = true
    this.updateWebtaskCancelButton()
    this.clearWebtaskError()
    this.setWebtaskStatus('正在取消取回…')

    let result: { jobId: string; state: WebtaskStatusResult['state'] }
    try {
      result = await client.cancel(jobId)
    } catch (error) {
      if (!this.isCurrentWebtaskJob(jobId, generation)) return
      this.webtaskCancelling = false
      this.updateWebtaskCancelButton()
      this.setWebtaskStatus('取消取回失败')
      this.setWebtaskError(describeWebtaskError(error))
      return
    }
    if (!this.isCurrentWebtaskJob(jobId, generation)) return

    if (isWebtaskActiveState(result.state)) {
      // The cancel request was accepted but the job is still finishing; keep
      // the existing poll (if any) and allow another explicit cancel.
      this.webtaskCancelling = false
      this.updateWebtaskCancelButton()
      return
    }

    this.webtaskJobActive = false
    this.webtaskJobId = undefined
    this.webtaskCancelling = false
    this.stopWebtaskPolling()
    this.updateWebtaskCancelButton()
    if (result.state === 'canceled') {
      this.setWebtaskStatus('取回已取消')
      this.setWebtaskError(describeWebtaskFailure('webtask.canceled'))
    } else if (result.state === 'succeeded') {
      this.setWebtaskStatus('取回完成')
      this.clearWebtaskError()
    } else {
      this.setWebtaskStatus('取回失败')
      this.setWebtaskError(describeWebtaskFailure(''))
    }
    this.setWebtaskIdleControls(true)
  }

  /**
   * Close the panel: stop polling and invalidate in-flight probe/download
   * responses. An active server job is deliberately NOT canceled here; it
   * continues in management → tasks, where it can be inspected or canceled.
   * Called from the close button and on View unmount.
   */
  private closeWebtaskPanel(): void {
    this.stopWebtaskPolling()
    this.webtaskPanelGeneration += 1
    this.webtaskProbeSeq += 1
    this.webtaskOpen = false
    this.webtaskProbe = undefined
    this.webtaskProbedUrl = undefined
    this.webtaskProbeInFlight = false
    this.webtaskStarting = false
    this.webtaskCancelling = false
    this.webtaskJobId = undefined
    this.webtaskJobActive = false
    this.webtaskTargetPath = undefined
    if (this.webtaskPanelEl) this.webtaskPanelEl.hidden = true
    this.updateWebtaskCancelButton()
  }

  // ---------------------------------------------------------------------
  // Event handling
  // ---------------------------------------------------------------------

  private readonly handleClick = (event: Event): void => {
    const target = event.target as Element | null
    const button =
      target !== null && typeof target.closest === 'function'
        ? target.closest('button[data-action]')
        : null
    if (button === null || (button as HTMLButtonElement).disabled) return
    const action = (button as HTMLElement).dataset.action
    if (action === undefined) return
    const entryName = (button as HTMLElement).dataset.entry
    const findEntry = (): FsEntry | undefined =>
      entryName === undefined
        ? undefined
        : this.entries.find((entry) => entry.name === entryName)

    switch (action) {
      case 'refresh':
        this.runAction(this.refresh())
        break
      case 'up':
        this.runAction(this.goUp())
        break
      case 'mkdir':
        this.runAction(this.createFolder())
        break
      case 'upload':
        this.runAction(this.handleUploadButton())
        break
      case 'web-download':
        this.openWebtaskPanel()
        break
      case 'open-transfer-browser':
        this.runAction(this.openTransferBrowser())
        break
      case 'webtask-close':
        this.closeWebtaskPanel()
        break
      case 'webtask-probe':
        this.runAction(this.probeWebtask())
        break
      case 'webtask-download':
        this.runAction(this.downloadWebtask())
        break
      case 'webtask-cancel':
        this.runAction(this.cancelWebtaskJob())
        break
      case 'navigate': {
        const path = (button as HTMLElement).dataset.path ?? ''
        this.runAction(this.navigateTo(path))
        break
      }
      case 'go-root':
        this.runAction(this.navigateTo(''))
        break
      case 'go-up':
        this.runAction(this.goUp())
        break
      case 'load-more':
        this.runAction(this.loadMore())
        break
      case 'open': {
        const entry = findEntry()
        if (entry === undefined) break
        if (entry.kind !== 'dir' && entry.kind !== 'symlink') break
        this.runAction(this.navigateTo(joinPath(this.path, entry.name)))
        break
      }
      case 'download': {
        const entry = findEntry()
        if (entry === undefined) break
        this.runAction(this.downloadEntry(entry))
        break
      }
      case 'send-to-web': {
        const entry = findEntry()
        if (entry === undefined) break
        this.runAction(this.sendEntryToWeb(entry))
        break
      }
      case 'rename': {
        const entry = findEntry()
        if (entry === undefined) break
        this.runAction(this.renameEntry(entry))
        break
      }
      case 'delete': {
        const entry = findEntry()
        if (entry === undefined) break
        this.runAction(this.removeEntry(entry))
        break
      }
      case 'cancel-task': {
        const taskId = (button as HTMLElement).dataset.taskId
        if (taskId !== undefined) this.runAction(this.cancelTask(taskId))
        break
      }
      case 'dismiss-task': {
        const taskId = (button as HTMLElement).dataset.taskId
        if (taskId !== undefined) this.dismissTask(taskId)
        break
      }
      default:
        break
    }
  }

  private runAction(action: Promise<void>): void {
    void action.catch((error) => {
      if (this.mounted) this.showOperationError(error)
    })
  }

  private async goUp(): Promise<void> {
    if (!this.mounted) return
    const parent = parentPath(this.path)
    if (parent === null) return
    await this.navigateTo(parent)
  }
}
