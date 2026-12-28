import { hostErrorFrom, hostUnavailable } from './errors'

export interface FilePickerOptions {
  multiple?: boolean
  accept?: string
}

export interface FilesHost {
  pick(opts: FilePickerOptions): Promise<File[]>
  save(file: { name: string; blob: Blob }): Promise<void>
  /**
   * Optional native web-transfer support (design/client/web-transfer-v2.md).
   * Browser/TWA builds do not provide these; feature UIs gate on
   * `nativeTransferAvailable?.() === true`.
   */
  nativeTransferAvailable?(): boolean
  stageForTransfer?(file: { name: string; blob: Blob }): Promise<void>
  openNativeTransferBrowser?(): Promise<void>
}

/** The subset of `URL` used to hand a Blob to the browser download manager. */
export interface BlobUrlApi {
  createObjectURL(blob: Blob): string
  revokeObjectURL(url: string): void
}

/**
 * Synchronous file-save bridge injected by the native Android shell as
 * `window.PlatformNative`. Every call carries the per-page token; the bridge
 * writes to its own app-owned Downloads location and never returns host paths.
 */
export interface NativeSaveBridge {
  beginSave(name: string, mime: string, token: string): string
  appendSave(saveId: string, base64Chunk: string, token: string): string
  finishSave(saveId: string, token: string): string
  cancelSave(saveId: string, token: string): void
}

/**
 * Synchronous native web-transfer bridge injected by the Android shell as
 * `window.PlatformNative` on the main PWA page. Serves the `发送到网页` flow:
 * files are staged into the native shell's private cache and a minimal local
 * WebView is opened to hand them to web file inputs. Like the save bridge it
 * never returns host paths; every call carries the per-page token.
 */
export interface NativeTransferBridge {
  beginTransfer(name: string, mime: string, token: string): string
  appendTransfer(transferId: string, base64Chunk: string, token: string): string
  finishTransfer(transferId: string, token: string): string
  cancelTransfer(transferId: string, token: string): void
  openTransferBrowser(token: string): string
}

/**
 * Synchronous native client-update bridge injected by the Android shell as
 * `window.PlatformNative` on the main PWA page (design/client/client-update.md).
 * The bridge validates the per-page token, downloads the APK to app-private
 * storage, verifies its SHA-256 and asks the system installer to confirm the
 * installation. It returns `"started"` or a bounded `"ERR:<code>"` status.
 */
export interface NativeUpdateBridge {
  downloadAndInstallUpdate(
    apkUrl: string,
    sha256: string,
    versionCode: number,
    token: string,
  ): string
}

/** Resolved current-frame update bridge and its per-page token. */
export interface NativeUpdateContext {
  readonly bridge: NativeUpdateBridge
  readonly token: string
}

/** Raw Blob bytes read per native bridge round trip. */
export const NATIVE_SAVE_CHUNK_SIZE = 64 * 1024
/** Native transfer staging uses the same 64 KiB raw-byte chunk size. */
export const NATIVE_TRANSFER_CHUNK_SIZE = NATIVE_SAVE_CHUNK_SIZE

const NATIVE_SAVE_TOKEN_KEY = '__platformNativeToken'
const NATIVE_SAVE_BRIDGE_KEY = 'PlatformNative'
const DEFAULT_SAVE_MIME = 'application/octet-stream'

export interface BrowserFilesOptions {
  /** Injectable document; when omitted `globalThis.document` is resolved lazily. */
  document?: Document | null
  /** Injectable window for the file-dialog focus fallback; `null` disables it. */
  window?: Window | null
  /**
   * How long the hidden download anchor stays in the DOM. Mobile Chrome/
   * Android needs the anchor to survive the click turn; removing it too early
   * can cancel the download before the browser hands it to DownloadManager.
   */
  anchorRemoveDelayMs?: number
  /**
   * How long the Blob URL stays alive after the download click. Android Chrome
   * resolves `blob:` downloads asynchronously; revoking immediately can leave
   * a zero-byte/broken download or no download at all. Keep it long enough for
   * the download manager to read the blob.
   */
  revokeDelayMs?: number
  /**
   * Injectable Blob URL API; when omitted the injected window's `URL` or
   * `globalThis.URL` is resolved lazily.
   */
  url?: BlobUrlApi | null
  /**
   * Delay between the file dialog closing (window focus) and treating an
   * empty selection as cancel. Defaults to 500 ms.
   */
  focusFallbackMs?: number
}

const DEFAULT_FOCUS_FALLBACK_MS = 500
const DEFAULT_ANCHOR_REMOVE_DELAY_MS = 1_000
const DEFAULT_REVOKE_DELAY_MS = 60_000

/**
 * Browser adapter around `<input type="file">` / File API and Blob download.
 *
 * `pick` appends a hidden input, waits for `change`/`cancel`, and falls back to
 * the window `focus` event (after a short delay) for browsers that do not emit
 * `cancel`. `save` hands a Blob URL to a temporary anchor. Neither path uses
 * `innerHTML`, reads file contents into strings, or touches the network.
 */
export class BrowserFiles implements FilesHost {
  private readonly documentOverride: Document | null | undefined
  private readonly windowOverride: Window | null | undefined
  private readonly urlOverride: BlobUrlApi | null | undefined
  private readonly focusFallbackMs: number
  private readonly anchorRemoveDelayMs: number
  private readonly revokeDelayMs: number

  constructor(options: BrowserFilesOptions = {}) {
    this.documentOverride = options.document
    this.windowOverride = options.window
    this.urlOverride = options.url
    this.focusFallbackMs =
      typeof options.focusFallbackMs === 'number' &&
      Number.isFinite(options.focusFallbackMs) &&
      options.focusFallbackMs >= 0
        ? options.focusFallbackMs
        : DEFAULT_FOCUS_FALLBACK_MS
    this.anchorRemoveDelayMs =
      typeof options.anchorRemoveDelayMs === 'number' &&
      Number.isFinite(options.anchorRemoveDelayMs) &&
      options.anchorRemoveDelayMs >= 0
        ? options.anchorRemoveDelayMs
        : DEFAULT_ANCHOR_REMOVE_DELAY_MS
    this.revokeDelayMs =
      typeof options.revokeDelayMs === 'number' &&
      Number.isFinite(options.revokeDelayMs) &&
      options.revokeDelayMs >= 0
        ? options.revokeDelayMs
        : DEFAULT_REVOKE_DELAY_MS
  }

  async pick(opts: FilePickerOptions = {}): Promise<File[]> {
    const operation = 'files.pick'
    const document = this.resolveDocument(operation)
    const container = this.resolveContainer(document, operation)

    let input: HTMLInputElement
    try {
      input = document.createElement('input')
      input.type = 'file'
      input.multiple = opts.multiple === true
      input.accept = typeof opts.accept === 'string' ? opts.accept : ''
      input.hidden = true
      if (input.style !== undefined) input.style.display = 'none'
      container.appendChild(input)
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }

    const windowLike = this.resolveWindow()
    const focusFallbackMs = this.focusFallbackMs

    return new Promise<File[]>((resolve, reject) => {
      let settled = false
      let fallbackTimer: ReturnType<typeof setTimeout> | undefined

      function cleanup(): void {
        if (fallbackTimer !== undefined) {
          clearTimeout(fallbackTimer)
          fallbackTimer = undefined
        }
        try {
          input.removeEventListener('change', onChange)
        } catch {
          // Cleanup is best effort.
        }
        try {
          input.removeEventListener('cancel', onCancel)
        } catch {
          // Cleanup is best effort.
        }
        if (windowLike !== undefined) {
          try {
            windowLike.removeEventListener('focus', onWindowFocus)
          } catch {
            // Cleanup is best effort.
          }
        }
        try {
          input.value = ''
        } catch {
          // Cleanup is best effort.
        }
        removeNode(input, container)
      }

      function settle(files: File[]): void {
        if (settled) return
        settled = true
        cleanup()
        resolve(files)
      }

      function fail(error: unknown): void {
        if (settled) return
        settled = true
        cleanup()
        reject(hostErrorFrom(error, operation))
      }

      function readFiles(): File[] | undefined {
        try {
          return input.files ? Array.from(input.files) : []
        } catch (error) {
          fail(error)
          return undefined
        }
      }

      function onChange(): void {
        const files = readFiles()
        if (files !== undefined) settle(files)
      }

      function onCancel(): void {
        settle([])
      }

      function onWindowFocus(): void {
        if (settled) return
        if (fallbackTimer !== undefined) {
          clearTimeout(fallbackTimer)
          fallbackTimer = undefined
        }
        fallbackTimer = setTimeout(() => {
          fallbackTimer = undefined
          if (settled) return
          const files = readFiles()
          if (files === undefined) return
          settle(files.length > 0 ? files : [])
        }, focusFallbackMs)
        unrefTimer(fallbackTimer)
      }

      try {
        input.addEventListener('change', onChange)
        input.addEventListener('cancel', onCancel)
        if (windowLike !== undefined) windowLike.addEventListener('focus', onWindowFocus)
        input.click()
      } catch (error) {
        fail(error)
      }
    })
  }

  async save(file: { name: string; blob: Blob }): Promise<void> {
    const operation = 'files.save'
    if (typeof file !== 'object' || file === null) {
      throw hostUnavailable('files.save requires { name, blob }', {
        operation,
        reason: 'invalid_payload',
      })
    }
    const name = (file as { name?: unknown }).name
    const blob = (file as { blob?: unknown }).blob
    if (typeof name !== 'string') {
      throw hostUnavailable('files.save requires a string file name', {
        operation,
        reason: 'invalid_payload',
      })
    }
    if (typeof blob !== 'object' || blob === null) {
      throw hostUnavailable('files.save requires a Blob', {
        operation,
        reason: 'invalid_payload',
      })
    }

    // Native Android shell: stream through the token-protected save bridge
    // before touching DOM/URL APIs. When the bridge is absent (browser/TWA)
    // or incomplete, fall through to the existing anchor download unchanged.
    const nativeSave = resolveNativeSaveContext()
    if (nativeSave !== undefined) {
      await saveViaNativeBridge(name, blob as Blob, nativeSave)
      return
    }

    const document = this.resolveDocument(operation)
    const container = this.resolveContainer(document, operation)
    const urlApi = this.resolveUrlApi(operation)

    let url: string | undefined
    let anchor: HTMLAnchorElement | undefined
    let clicked = false
    const cleanup = (delayMs: number, fn: () => void): void => {
      if (delayMs <= 0) {
        fn()
        return
      }
      setTimeout(fn, delayMs)
    }
    try {
      url = urlApi.createObjectURL(blob as Blob)
      if (typeof url !== 'string' || url.length === 0) {
        throw hostUnavailable('files.save could not create an object URL', {
          operation,
          reason: 'url_unavailable',
        })
      }
      anchor = document.createElement('a')
      anchor.href = url
      anchor.download = name
      anchor.hidden = true
      if (anchor.style !== undefined) anchor.style.display = 'none'
      container.appendChild(anchor)
      anchor.click()
      clicked = true
    } catch (error) {
      throw hostErrorFrom(error, operation)
    } finally {
      if (clicked) {
        // Do not revoke/remove in the click turn: Android Chrome/TWA hands
        // blob downloads to the system download manager asynchronously.
        const anchorToRemove = anchor
        if (anchorToRemove !== undefined) {
          cleanup(this.anchorRemoveDelayMs, () => removeNode(anchorToRemove, container))
        }
        const urlToRevoke = url
        const urlApiToRevoke = urlApi
        if (urlToRevoke !== undefined) {
          cleanup(this.revokeDelayMs, () => {
            try {
              urlApiToRevoke.revokeObjectURL(urlToRevoke)
            } catch {
              // Cleanup must not affect an already-accepted download.
            }
          })
        }
      } else {
        if (anchor !== undefined) removeNode(anchor, container)
        if (url !== undefined) {
          try {
            urlApi.revokeObjectURL(url)
          } catch {
            // Access/creation failed; cleanup is best effort.
          }
        }
      }
    }
  }

  /**
   * True only when this frame has the native transfer bridge with a non-empty
   * page token and every required transfer function. No top/parent lookup.
   */
  nativeTransferAvailable(): boolean {
    return resolveNativeTransferContext() !== undefined
  }

  /**
   * Stage a Blob in the native shell's private transfer cache. No anchor or
   * Blob-URL fallback: when the bridge is unavailable this rejects with
   * `host.unavailable`, and a failed transfer cancels its partial temp file.
   */
  async stageForTransfer(file: { name: string; blob: Blob }): Promise<void> {
    const operation = 'files.save'
    if (typeof file !== 'object' || file === null) {
      throw hostUnavailable('files.transfer requires { name, blob }', {
        operation,
        reason: 'invalid_payload',
      })
    }
    const name = (file as { name?: unknown }).name
    const blob = (file as { blob?: unknown }).blob
    if (typeof name !== 'string') {
      throw hostUnavailable('files.transfer requires a string file name', {
        operation,
        reason: 'invalid_payload',
      })
    }
    if (typeof blob !== 'object' || blob === null) {
      throw hostUnavailable('files.transfer requires a Blob', {
        operation,
        reason: 'invalid_payload',
      })
    }

    const nativeTransfer = resolveNativeTransferContext()
    if (nativeTransfer === undefined) {
      throw hostUnavailable('native transfer bridge is not available', {
        operation,
        reason: 'native_transfer_unavailable',
      })
    }
    await streamViaNativeBridge(
      name,
      blob as Blob,
      nativeTransfer.token,
      transferOperations(nativeTransfer.bridge),
      'files.transfer failed in the native transfer bridge',
      { operation, reason: 'native_transfer_failed' },
    )
  }

  /**
   * Open (or focus) the native shell's minimal local transfer browser. The
   * bridge validates the page token; failures surface as `host.unavailable`.
   */
  async openNativeTransferBrowser(): Promise<void> {
    const operation = 'files.transfer.open'
    const nativeTransfer = resolveNativeTransferContext()
    if (nativeTransfer === undefined) {
      throw hostUnavailable('native transfer bridge is not available', {
        operation,
        reason: 'native_transfer_unavailable',
      })
    }
    try {
      const result = nativeTransfer.bridge.openTransferBrowser(nativeTransfer.token)
      if (result !== 'ok') {
        throw new Error('native transfer bridge rejected openTransferBrowser')
      }
    } catch {
      // Never leak the token or bridge internals through the error.
      throw hostUnavailable('openTransferBrowser failed in the native shell', {
        operation,
        reason: 'native_transfer_open_failed',
      })
    }
  }

  private resolveDocument(operation: string): Document {
    if (this.documentOverride !== undefined) {
      if (!isDocumentLike(this.documentOverride)) {
        throw hostUnavailable('document is not available', {
          operation,
          reason: 'dom_unavailable',
        })
      }
      return this.documentOverride
    }

    let candidate: unknown
    try {
      candidate = (globalThis as { document?: unknown }).document
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }
    if (!isDocumentLike(candidate)) {
      throw hostUnavailable('document is not available', {
        operation,
        reason: 'dom_unavailable',
      })
    }
    return candidate
  }

  private resolveContainer(document: Document, operation: string): HTMLElement {
    let container: HTMLElement | null | undefined
    try {
      container = document.body ?? document.documentElement
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }
    if (
      container === undefined ||
      container === null ||
      typeof container.appendChild !== 'function' ||
      typeof container.removeChild !== 'function'
    ) {
      throw hostUnavailable('document body is not available', {
        operation,
        reason: 'dom_unavailable',
      })
    }
    return container
  }

  private resolveWindow(): Window | undefined {
    if (this.windowOverride !== undefined) {
      return isWindowLike(this.windowOverride) ? this.windowOverride : undefined
    }
    try {
      const candidate = (globalThis as { window?: unknown }).window
      return isWindowLike(candidate) ? candidate : undefined
    } catch {
      return undefined
    }
  }

  private resolveUrlApi(operation: string): BlobUrlApi {
    if (this.urlOverride !== undefined) {
      if (!isBlobUrlApi(this.urlOverride)) {
        throw hostUnavailable('Blob URL API is not available', {
          operation,
          reason: 'url_unavailable',
        })
      }
      return this.urlOverride
    }

    if (this.windowOverride !== undefined && this.windowOverride !== null) {
      try {
        const fromWindow = (this.windowOverride as unknown as { URL?: unknown }).URL
        if (isBlobUrlApi(fromWindow)) return fromWindow
      } catch (error) {
        throw hostErrorFrom(error, operation)
      }
    }

    let candidate: unknown
    try {
      candidate = (globalThis as { URL?: unknown }).URL
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }
    if (!isBlobUrlApi(candidate)) {
      throw hostUnavailable('Blob URL API is not available', {
        operation,
        reason: 'url_unavailable',
      })
    }
    return candidate
  }
}

interface NativeSaveContext {
  readonly bridge: NativeSaveBridge
  readonly token: string
}

interface NativeTransferContext {
  readonly bridge: NativeTransferBridge
  readonly token: string
}

/**
 * Resolve a native bridge from the current frame only. In the main PWA page
 * `globalThis` is `window`; a separate injectable `window` is consulted only
 * when it exposes its own bridge/token pair. Never reads `top`/`parent`, so a
 * sub-frame cannot borrow the main page's token.
 */
function resolveNativeContext<T>(
  isBridge: (value: unknown) => value is T,
): { bridge: T; token: string } | undefined {
  let globalObject: object
  try {
    globalObject = globalThis as unknown as object
  } catch {
    return undefined
  }

  const sources: object[] = [globalObject]
  const windowCandidate = readGlobalProperty(globalObject, 'window')
  if (
    (typeof windowCandidate === 'object' || typeof windowCandidate === 'function') &&
    windowCandidate !== null &&
    windowCandidate !== globalObject
  ) {
    sources.push(windowCandidate)
  }
  for (const source of sources) {
    const token = readGlobalProperty(source, NATIVE_SAVE_TOKEN_KEY)
    if (typeof token !== 'string' || token.length === 0) continue
    const bridge = readGlobalProperty(source, NATIVE_SAVE_BRIDGE_KEY)
    if (!isBridge(bridge)) continue
    return { bridge, token }
  }
  return undefined
}

function resolveNativeSaveContext(): NativeSaveContext | undefined {
  return resolveNativeContext(isNativeSaveBridge)
}

function resolveNativeTransferContext(): NativeTransferContext | undefined {
  return resolveNativeContext(isNativeTransferBridge)
}

/**
 * Resolve the native update bridge from the current frame only, with the same
 * token protection and top/parent isolation as the save/transfer bridges.
 */
export function resolveNativeUpdateContext(): NativeUpdateContext | undefined {
  return resolveNativeContext(isNativeUpdateBridge)
}

function isNativeSaveBridge(value: unknown): value is NativeSaveBridge {
  if (typeof value !== 'object' && typeof value !== 'function') return false
  if (value === null) return false
  try {
    const bridge = value as Record<string, unknown>
    return (
      typeof bridge.beginSave === 'function' &&
      typeof bridge.appendSave === 'function' &&
      typeof bridge.finishSave === 'function' &&
      typeof bridge.cancelSave === 'function'
    )
  } catch {
    return false
  }
}

function isNativeUpdateBridge(value: unknown): value is NativeUpdateBridge {
  if (typeof value !== 'object' && typeof value !== 'function') return false
  if (value === null) return false
  try {
    return typeof (value as Record<string, unknown>).downloadAndInstallUpdate === 'function'
  } catch {
    return false
  }
}

function isNativeTransferBridge(value: unknown): value is NativeTransferBridge {
  if (typeof value !== 'object' && typeof value !== 'function') return false
  if (value === null) return false
  try {
    const bridge = value as Record<string, unknown>
    return (
      typeof bridge.beginTransfer === 'function' &&
      typeof bridge.appendTransfer === 'function' &&
      typeof bridge.finishTransfer === 'function' &&
      typeof bridge.cancelTransfer === 'function' &&
      typeof bridge.openTransferBrowser === 'function'
    )
  } catch {
    return false
  }
}

function readGlobalProperty(source: object, key: string): unknown {
  try {
    return (source as Record<string, unknown>)[key]
  } catch {
    return undefined
  }
}

/** Bridge method names differ between save and transfer; chunking does not. */
interface NativeStreamOperations {
  begin(name: string, mime: string, token: string): string
  append(id: string, base64Chunk: string, token: string): string
  finish(id: string, token: string): string
  cancel(id: string, token: string): void
}

function saveOperations(bridge: NativeSaveBridge): NativeStreamOperations {
  return {
    begin: (name, mime, token) => bridge.beginSave(name, mime, token),
    append: (id, chunk, token) => bridge.appendSave(id, chunk, token),
    finish: (id, token) => bridge.finishSave(id, token),
    cancel: (id, token) => bridge.cancelSave(id, token),
  }
}

function transferOperations(bridge: NativeTransferBridge): NativeStreamOperations {
  return {
    begin: (name, mime, token) => bridge.beginTransfer(name, mime, token),
    append: (id, chunk, token) => bridge.appendTransfer(id, chunk, token),
    finish: (id, token) => bridge.finishTransfer(id, token),
    cancel: (id, token) => bridge.cancelTransfer(id, token),
  }
}

async function saveViaNativeBridge(
  name: string,
  blob: Blob,
  context: NativeSaveContext,
): Promise<void> {
  await streamViaNativeBridge(
    name,
    blob,
    context.token,
    saveOperations(context.bridge),
    'files.save failed in the native save bridge',
    { operation: 'files.save', reason: 'native_bridge_failed' },
  )
}

/**
 * Stream one Blob through a native bridge in 64 KiB raw-byte chunks rendered
 * as standard padded Base64. On any failure the partial identifier (if one
 * was issued) is canceled best-effort, and a bounded `host.unavailable` error
 * is thrown without exposing the page token or bridge internals.
 */
async function streamViaNativeBridge(
  name: string,
  blob: Blob,
  token: string,
  operations: NativeStreamOperations,
  failureMessage: string,
  failureDetails: { operation: string; reason: string },
): Promise<void> {
  let streamId: string | undefined
  try {
    const blobType = (blob as { type?: unknown }).type
    const mime =
      typeof blobType === 'string' && blobType.length > 0 ? blobType : DEFAULT_SAVE_MIME
    const started = operations.begin(name, mime, token)
    if (
      typeof started !== 'string' ||
      started.length === 0 ||
      started.startsWith('ERR')
    ) {
      throw new Error('native bridge rejected begin')
    }
    streamId = started

    const size = (blob as { size?: unknown }).size
    if (typeof size !== 'number' || !Number.isFinite(size) || size < 0) {
      throw new Error('native bridge requires a sized Blob')
    }

    for (let offset = 0; offset < size; offset += NATIVE_SAVE_CHUNK_SIZE) {
      const end = Math.min(offset + NATIVE_SAVE_CHUNK_SIZE, size)
      const chunk = blob.slice(offset, end)
      const buffer = await chunk.arrayBuffer()
      const bytes = new Uint8Array(buffer)
      if (bytes.byteLength === 0) continue
      const appended = operations.append(streamId, encodeBase64(bytes), token)
      if (appended !== 'ok') {
        throw new Error('native bridge rejected append')
      }
    }

    const finished = operations.finish(streamId, token)
    if (finished !== 'ok') {
      throw new Error('native bridge rejected finish')
    }
    // Completed: do not cancel a committed transfer/save.
    streamId = undefined
  } catch {
    if (streamId !== undefined) {
      try {
        operations.cancel(streamId, token)
      } catch {
        // Cancellation is best effort and must not mask the original failure.
      }
    }
    throw hostUnavailable(failureMessage, failureDetails)
  }
}

const BASE64_ALPHABET =
  'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/'

/** Standard padded Base64 without spreading a whole chunk into `btoa`. */
function encodeBase64(bytes: Uint8Array): string {
  const parts: string[] = []
  const length = bytes.length
  let index = 0
  for (; index + 2 < length; index += 3) {
    const value =
      (bytes[index] << 16) | (bytes[index + 1] << 8) | bytes[index + 2]
    parts.push(
      BASE64_ALPHABET[(value >> 18) & 0x3f],
      BASE64_ALPHABET[(value >> 12) & 0x3f],
      BASE64_ALPHABET[(value >> 6) & 0x3f],
      BASE64_ALPHABET[value & 0x3f],
    )
  }
  const remaining = length - index
  if (remaining === 1) {
    const value = bytes[index] << 16
    parts.push(
      BASE64_ALPHABET[(value >> 18) & 0x3f],
      BASE64_ALPHABET[(value >> 12) & 0x3f],
      '==',
    )
  } else if (remaining === 2) {
    const value = (bytes[index] << 16) | (bytes[index + 1] << 8)
    parts.push(
      BASE64_ALPHABET[(value >> 18) & 0x3f],
      BASE64_ALPHABET[(value >> 12) & 0x3f],
      BASE64_ALPHABET[(value >> 6) & 0x3f],
      '=',
    )
  }
  return parts.join('')
}

function isDocumentLike(value: unknown): value is Document {
  return (
    typeof value === 'object' &&
    value !== null &&
    typeof (value as { createElement?: unknown }).createElement === 'function'
  )
}

function isWindowLike(value: unknown): value is Window {
  return (
    typeof value === 'object' &&
    value !== null &&
    typeof (value as { addEventListener?: unknown }).addEventListener === 'function' &&
    typeof (value as { removeEventListener?: unknown }).removeEventListener === 'function'
  )
}

function isBlobUrlApi(value: unknown): value is BlobUrlApi {
  return (
    (typeof value === 'object' || typeof value === 'function') &&
    value !== null &&
    typeof (value as { createObjectURL?: unknown }).createObjectURL === 'function' &&
    typeof (value as { revokeObjectURL?: unknown }).revokeObjectURL === 'function'
  )
}

function removeNode(node: Element, container: HTMLElement): void {
  try {
    if (typeof node.remove === 'function') {
      node.remove()
    } else if (node.parentNode === container) {
      container.removeChild(node)
    }
  } catch {
    // The node may already be detached; there is nothing else to clean up.
  }
}

/** Node timers keep the process alive; browsers have no `unref`. */
function unrefTimer(timer: ReturnType<typeof setTimeout>): void {
  const maybe = timer as unknown as { unref?: () => void }
  maybe.unref?.()
}
