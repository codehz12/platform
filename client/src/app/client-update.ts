import {
  resolveNativeUpdateContext,
  type NativeUpdateContext,
} from '../host/files'

export { resolveNativeUpdateContext }
export type { NativeUpdateBridge, NativeUpdateContext } from '../host/files'

/**
 * Wave 15 client update checks (design/client/client-update.md §3).
 *
 * The native Android shell injects the current installed client identity as
 * `window.__platformNativeClientInfo`; TWA/Chrome have no such object and are
 * never checked. For native clients the PWA reads the same-origin
 * `/update.json` once, validates it strictly and, when the installed
 * versionCode is behind, shows a DOM prompt. The prompt invokes the
 * token-protected `PlatformNative.downloadAndInstallUpdate` bridge; it never
 * silently installs and never logs the page token or APK URL.
 */

export const CLIENT_UPDATE_URL = '/update.json'
export const CLIENT_UPDATE_SCHEMA = 1

export const CLIENT_UPDATE_STARTED_MESSAGE = '已开始下载，请按系统提示确认安装'
export const CLIENT_UPDATE_BUSY_MESSAGE = '正在下载/安装，请稍候'
export const CLIENT_UPDATE_UNAVAILABLE_MESSAGE =
  '请安装新版 APK（当前环境不支持自动安装）'
export const CLIENT_UPDATE_FALLBACK_ERROR_MESSAGE = '更新失败，请稍后重试'

const NATIVE_CLIENT_INFO_KEY = '__platformNativeClientInfo'
const MAX_URL_LENGTH = 4096
const MAX_VERSION_NAME_LENGTH = 64
const MAX_PACKAGE_LENGTH = 255
const MAX_NOTES_LENGTH = 4096
// The release script allows serverVersion `[A-Za-z0-9][A-Za-z0-9._+-]*` and
// Android versionName is a free-form token; accept that same bounded alphabet
// while rejecting whitespace, markup and path/control characters.
const VERSION_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._+-]*$/
const PACKAGE_PATTERN = /^[A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)*$/
const SHA256_PATTERN = /^[0-9a-fA-F]{64}$/
const ABSOLUTE_SCHEME_PATTERN = /^[A-Za-z][A-Za-z0-9+.-]*:/
const SAFE_ERROR_CODE_PATTERN = /^[A-Z0-9_]{1,32}$/

/** Subset of `update.json` produced by the release script. */
export interface AndroidNativeUpdateManifest {
  readonly package: string
  readonly latestVersionName: string
  readonly latestVersionCode: number
  readonly minSupportedVersionCode: number
  readonly mandatory?: boolean
  readonly apkUrl: string
  readonly sha256: string
  readonly notes?: string
}

export interface ClientUpdateManifest {
  readonly schema: 1
  readonly serverVersion: string
  readonly androidNative: AndroidNativeUpdateManifest
}

/** Identity injected by the native shell; never contains the page token. */
export interface NativeClientInfo {
  readonly package: string
  readonly versionName: string
  readonly versionCode: number
}

export type ClientUpdateKind = 'mandatory' | 'optional'

export interface ClientUpdate {
  readonly kind: ClientUpdateKind
  readonly manifest: ClientUpdateManifest
  readonly native: NativeClientInfo
}

export interface NativeUpdateInvocation {
  readonly status: 'started' | 'busy' | 'unavailable' | 'error'
  readonly message: string
  readonly code?: string
}

export interface NativeUpdateInvocationOptions {
  /**
   * Page origin used to resolve a relative `apkUrl`. When omitted the current
   * global location is used; it must be HTTPS. Absolute `https://` URLs do not
   * need a page origin.
   */
  readonly origin?: string
  /** Test seam; defaults to the current-frame `PlatformNative` bridge. */
  readonly context?: NativeUpdateContext | null
}

export interface CheckClientUpdateOptions {
  readonly fetch?: typeof fetch
  /** Test seam; defaults to the current-frame native client info. */
  readonly readNativeClientInfo?: () => NativeClientInfo | undefined
}

export interface ClientUpdateMonitorOptions {
  readonly document: Document
  /** Page origin provider for resolving relative APK URLs. */
  readonly origin?: string | (() => string | undefined)
  readonly fetch?: typeof fetch
  readonly readNativeClientInfo?: () => NativeClientInfo | undefined
}

export interface ClientUpdatePromptOptions {
  readonly document: Document
  readonly update: ClientUpdate
  readonly origin?: string
  /** Called only when an optional prompt is dismissed by the user. */
  readonly onDismiss?: () => void
}

const NATIVE_UPDATE_ERROR_MESSAGES: Readonly<Record<string, string>> = {
  AUTH: '更新请求校验失败，请重新打开应用后再试',
  INVALID: '更新信息无效，无法开始下载',
  NETWORK: '下载更新失败，请检查网络后重试',
  HASH: '安装包校验失败，请稍后重试',
  VERSION: '当前版本无需更新，请刷新页面后重试',
  INSTALL: '无法启动系统安装，请确认已允许安装未知应用',
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isVersionName(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    value.length > 0 &&
    value.length <= MAX_VERSION_NAME_LENGTH &&
    VERSION_NAME_PATTERN.test(value)
  )
}

function isPackageName(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    value.length > 0 &&
    value.length <= MAX_PACKAGE_LENGTH &&
    PACKAGE_PATTERN.test(value)
  )
}

function isNonNegativeInteger(value: unknown): value is number {
  return (
    typeof value === 'number' &&
    Number.isSafeInteger(value) &&
    value >= 0
  )
}

function hasUnsafeUrlText(value: string): boolean {
  if (value.length === 0 || value.length > MAX_URL_LENGTH) return true
  if (value !== value.trim()) return true
  if (value.startsWith('//')) return true
  if (value.includes('\\')) return true
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index)
    if (code <= 0x1f || code === 0x7f) return true
  }
  return false
}

/**
 * Validate an APK URL: an absolute `https://` URL without userinfo, or a
 * relative path that resolves on the page's HTTPS origin. Other schemes,
 * protocol-relative URLs and whitespace/control characters are rejected.
 */
function parseApkUrl(value: unknown): string | undefined {
  if (typeof value !== 'string' || hasUnsafeUrlText(value)) return undefined
  if (ABSOLUTE_SCHEME_PATTERN.test(value)) {
    if (!/^https:\/\//i.test(value)) return undefined
    let parsed: URL
    try {
      parsed = new URL(value)
    } catch {
      return undefined
    }
    if (
      parsed.protocol !== 'https:' ||
      parsed.hostname.length === 0 ||
      parsed.username.length > 0 ||
      parsed.password.length > 0
    ) {
      return undefined
    }
    return value
  }

  let parsed: URL
  try {
    parsed = new URL(value, 'https://update.invalid/')
  } catch {
    return undefined
  }
  if (
    parsed.protocol !== 'https:' ||
    parsed.origin !== 'https://update.invalid' ||
    parsed.username.length > 0 ||
    parsed.password.length > 0
  ) {
    return undefined
  }
  return value
}

function parseAndroidNativeUpdate(
  value: unknown,
): AndroidNativeUpdateManifest | undefined {
  if (!isRecord(value)) return undefined
  const packageName = value.package
  const latestVersionName = value.latestVersionName
  const latestVersionCode = value.latestVersionCode
  const minSupportedVersionCode = value.minSupportedVersionCode
  const apkUrl = parseApkUrl(value.apkUrl)
  const sha256 = value.sha256
  if (
    !isPackageName(packageName) ||
    !isVersionName(latestVersionName) ||
    !isNonNegativeInteger(latestVersionCode) ||
    !isNonNegativeInteger(minSupportedVersionCode) ||
    minSupportedVersionCode > latestVersionCode ||
    apkUrl === undefined ||
    typeof sha256 !== 'string' ||
    !SHA256_PATTERN.test(sha256)
  ) {
    return undefined
  }

  const mandatory = value.mandatory
  if (mandatory !== undefined && typeof mandatory !== 'boolean') return undefined

  const notes = value.notes
  if (
    notes !== undefined &&
    (typeof notes !== 'string' || notes.length > MAX_NOTES_LENGTH)
  ) {
    return undefined
  }

  return {
    package: packageName,
    latestVersionName,
    latestVersionCode,
    minSupportedVersionCode,
    ...(mandatory !== undefined ? { mandatory } : {}),
    apkUrl,
    sha256,
    ...(notes !== undefined ? { notes } : {}),
  }
}

/** Strictly parse the schema-1 update manifest; malformed data is ignored. */
export function parseUpdateManifest(value: unknown): ClientUpdateManifest | undefined {
  if (!isRecord(value)) return undefined
  if (value.schema !== CLIENT_UPDATE_SCHEMA) return undefined
  if (!isVersionName(value.serverVersion)) return undefined
  const androidNative = parseAndroidNativeUpdate(value.androidNative)
  if (androidNative === undefined) return undefined
  return {
    schema: CLIENT_UPDATE_SCHEMA,
    serverVersion: value.serverVersion,
    androidNative,
  }
}

/** Strictly parse the native shell's injected client identity. */
export function parseNativeClientInfo(value: unknown): NativeClientInfo | undefined {
  if (!isRecord(value)) return undefined
  const packageName = value.package
  const versionName = value.versionName
  const versionCode = value.versionCode
  if (
    !isPackageName(packageName) ||
    !isVersionName(versionName) ||
    !isNonNegativeInteger(versionCode)
  ) {
    return undefined
  }
  return { package: packageName, versionName, versionCode }
}

function readGlobalProperty(source: object, key: string): unknown {
  try {
    return (source as Record<string, unknown>)[key]
  } catch {
    return undefined
  }
}

/**
 * Read `window.__platformNativeClientInfo` from the current frame only. TWA
 * and Chrome do not inject it, so `undefined` means "do not check".
 */
export function readNativeClientInfo(): NativeClientInfo | undefined {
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
    const parsed = parseNativeClientInfo(
      readGlobalProperty(source, NATIVE_CLIENT_INFO_KEY),
    )
    if (parsed !== undefined) return parsed
  }
  return undefined
}

function readLocationCandidate(): unknown {
  try {
    const globalObject = globalThis as unknown as Record<string, unknown>
    const direct = globalObject.location
    if (direct !== undefined) return direct
    const windowCandidate = globalObject.window
    if (typeof windowCandidate === 'object' && windowCandidate !== null) {
      return (windowCandidate as Record<string, unknown>).location
    }
  } catch {
    // Accessing location can fail in sandboxed frames.
  }
  return undefined
}

function readLocationOrigin(): string | undefined {
  const location = readLocationCandidate()
  if (typeof location !== 'object' || location === null) return undefined
  const record = location as Record<string, unknown>
  const directOrigin = record.origin
  if (typeof directOrigin === 'string' && directOrigin.length > 0) return directOrigin
  const protocol = record.protocol
  const host = record.host
  if (protocol === 'https:' && typeof host === 'string' && host.length > 0) {
    return `https://${host}`
  }
  return undefined
}

function resolveSecureOrigin(origin?: string): string | undefined {
  const raw = origin === undefined ? readLocationOrigin() : origin
  if (typeof raw !== 'string' || raw.length === 0) return undefined
  let parsed: URL
  try {
    parsed = new URL(raw)
  } catch {
    return undefined
  }
  if (
    parsed.protocol !== 'https:' ||
    parsed.hostname.length === 0 ||
    parsed.username.length > 0 ||
    parsed.password.length > 0
  ) {
    return undefined
  }
  return parsed.origin
}

/**
 * Resolve a manifest `apkUrl` into the absolute HTTPS URL handed to the native
 * bridge. Absolute HTTPS URLs are kept; relative paths resolve against the
 * page origin and must remain HTTPS.
 */
export function resolveUpdateApkUrl(
  apkUrl: string,
  origin?: string,
): string | undefined {
  const validated = parseApkUrl(apkUrl)
  if (validated === undefined) return undefined
  if (ABSOLUTE_SCHEME_PATTERN.test(validated)) {
    try {
      return new URL(validated).href
    } catch {
      return undefined
    }
  }
  const secureOrigin = resolveSecureOrigin(origin)
  if (secureOrigin === undefined) return undefined
  let resolved: URL
  try {
    resolved = new URL(validated, `${secureOrigin}/`)
  } catch {
    return undefined
  }
  if (
    resolved.protocol !== 'https:' ||
    resolved.hostname.length === 0 ||
    resolved.username.length > 0 ||
    resolved.password.length > 0 ||
    resolved.origin !== secureOrigin
  ) {
    return undefined
  }
  return resolved.href
}

/**
 * Compare the installed native versionCode with the manifest. Package mismatch
 * is ignored. `< minSupportedVersionCode` is mandatory and any other version
 * below `latestVersionCode` is optional; otherwise there is nothing to show.
 */
export function evaluateClientUpdate(
  manifest: ClientUpdateManifest,
  native: NativeClientInfo,
): ClientUpdate | undefined {
  const target = manifest.androidNative
  if (target.package !== native.package) return undefined
  if (native.versionCode >= target.latestVersionCode) return undefined
  const kind: ClientUpdateKind =
    native.versionCode < target.minSupportedVersionCode ? 'mandatory' : 'optional'
  return { kind, manifest, native }
}

function resolveFetch(): typeof fetch | undefined {
  try {
    const candidate = (globalThis as { fetch?: unknown }).fetch
    return typeof candidate === 'function' ? (candidate as typeof fetch) : undefined
  } catch {
    return undefined
  }
}

/**
 * Fetch the same-origin `/update.json` (no-store) and evaluate it. Returns
 * `undefined` without fetching when there is no native client identity, and
 * silently returns `undefined` on any network/parse/schema failure.
 */
export async function checkClientUpdate(
  options: CheckClientUpdateOptions = {},
): Promise<ClientUpdate | undefined> {
  const native = (options.readNativeClientInfo ?? readNativeClientInfo)()
  if (native === undefined) return undefined
  const fetchImpl = options.fetch ?? resolveFetch()
  if (fetchImpl === undefined) return undefined
  try {
    const response = await fetchImpl(CLIENT_UPDATE_URL, { cache: 'no-store' })
    if (response === null || typeof response !== 'object' || response.ok !== true) {
      return undefined
    }
    const raw: unknown = await response.json()
    const manifest = parseUpdateManifest(raw)
    if (manifest === undefined) return undefined
    return evaluateClientUpdate(manifest, native)
  } catch {
    return undefined
  }
}

function parseNativeUpdateResult(result: unknown): NativeUpdateInvocation {
  if (result === 'started') {
    return { status: 'started', message: CLIENT_UPDATE_STARTED_MESSAGE }
  }
  if (typeof result === 'string' && result.startsWith('ERR:')) {
    const code = result.slice(4).trim().toUpperCase()
    if (code === 'BUSY') {
      return { status: 'busy', code: 'BUSY', message: CLIENT_UPDATE_BUSY_MESSAGE }
    }
    const mapped = NATIVE_UPDATE_ERROR_MESSAGES[code]
    if (mapped !== undefined) {
      return { status: 'error', code, message: mapped }
    }
    return {
      status: 'error',
      message: CLIENT_UPDATE_FALLBACK_ERROR_MESSAGE,
      ...(SAFE_ERROR_CODE_PATTERN.test(code) ? { code } : {}),
    }
  }
  return { status: 'error', message: CLIENT_UPDATE_FALLBACK_ERROR_MESSAGE }
}

/**
 * Invoke the token-protected native update bridge with the absolute HTTPS APK
 * URL, manifest SHA-256, target versionCode and page token. Never logs any of
 * them. A missing bridge/token or unresolvable URL is "unavailable".
 */
export function invokeNativeUpdate(
  update: ClientUpdate,
  options: NativeUpdateInvocationOptions = {},
): NativeUpdateInvocation {
  const context =
    options.context === undefined ? resolveNativeUpdateContext() : options.context
  if (context === undefined || context === null) {
    return { status: 'unavailable', message: CLIENT_UPDATE_UNAVAILABLE_MESSAGE }
  }
  const apkUrl = resolveUpdateApkUrl(update.manifest.androidNative.apkUrl, options.origin)
  if (apkUrl === undefined) {
    return { status: 'unavailable', message: CLIENT_UPDATE_UNAVAILABLE_MESSAGE }
  }
  let result: unknown
  try {
    result = context.bridge.downloadAndInstallUpdate(
      apkUrl,
      update.manifest.androidNative.sha256,
      update.manifest.androidNative.latestVersionCode,
      context.token,
    )
  } catch {
    return { status: 'error', message: CLIENT_UPDATE_FALLBACK_ERROR_MESSAGE }
  }
  return parseNativeUpdateResult(result)
}

/**
 * DOM prompt for an available client update. All dynamic text (version names,
 * notes, status) is set with textContent. Optional prompts have a "稍后"
 * button; mandatory prompts have no dismiss/later control and `dismiss()`
 * refuses to remove them.
 */
export class ClientUpdatePrompt {
  readonly element: HTMLElement
  readonly update: ClientUpdate

  private readonly document: Document
  private readonly origin: string | undefined
  private readonly onDismiss: (() => void) | undefined
  private readonly updateButton: HTMLButtonElement
  private readonly status: HTMLElement
  private mounted = false

  constructor(options: ClientUpdatePromptOptions) {
    const document = options.document
    const update = options.update
    const target = update.manifest.androidNative
    this.document = document
    this.update = update
    this.origin = options.origin
    this.onDismiss = options.onDismiss

    const element = document.createElement('div')
    element.className = 'client-update'
    element.setAttribute('data-role', 'client-update')
    element.setAttribute('data-update-kind', update.kind)
    element.setAttribute('role', update.kind === 'mandatory' ? 'alertdialog' : 'dialog')
    element.setAttribute('aria-modal', 'true')
    element.setAttribute('aria-label', '发现新版本')

    const title = document.createElement('h2')
    title.className = 'client-update-title'
    title.textContent = '发现新版本'

    const message = document.createElement('p')
    message.className = 'client-update-message'
    message.setAttribute('data-role', 'client-update-message')
    message.textContent =
      update.kind === 'mandatory'
        ? '当前版本低于服务器要求，请更新'
        : `当前版本 ${update.native.versionName}，最新版本 ${target.latestVersionName}`

    const notesText = target.notes
    const notes =
      typeof notesText === 'string' && notesText.length > 0
        ? document.createElement('p')
        : undefined
    if (notes !== undefined) {
      notes.className = 'client-update-notes'
      notes.setAttribute('data-role', 'client-update-notes')
      notes.textContent = notesText ?? ''
    }

    const status = document.createElement('p')
    status.className = 'client-update-status'
    status.setAttribute('data-role', 'client-update-status')
    status.setAttribute('role', 'status')
    status.hidden = true
    this.status = status

    const actions = document.createElement('div')
    actions.className = 'client-update-actions'

    const updateButton = document.createElement('button')
    updateButton.type = 'button'
    updateButton.className = 'primary'
    updateButton.setAttribute('data-action', 'update-client')
    updateButton.textContent = `更新到 ${target.latestVersionName}`
    updateButton.addEventListener('click', () => {
      this.handleUpdate()
    })
    this.updateButton = updateButton
    actions.append(updateButton)

    if (update.kind === 'optional') {
      const later = document.createElement('button')
      later.type = 'button'
      later.className = 'secondary'
      later.setAttribute('data-action', 'update-later')
      later.textContent = '稍后'
      later.addEventListener('click', () => {
        this.dismiss()
      })
      actions.append(later)
    }

    element.append(title, message)
    if (notes !== undefined) element.append(notes)
    element.append(status, actions)
    this.element = element

    const available =
      resolveNativeUpdateContext() !== undefined &&
      resolveUpdateApkUrl(target.apkUrl, this.origin) !== undefined
    if (!available) {
      updateButton.disabled = true
      this.setStatus(CLIENT_UPDATE_UNAVAILABLE_MESSAGE)
    }
  }

  mount(): void {
    if (this.mounted) return
    const parent = this.document.body ?? this.document.documentElement
    if (parent === null || parent === undefined) return
    parent.append(this.element)
    this.mounted = true
  }

  /**
   * Dismiss an optional prompt. Mandatory prompts ignore this and stay
   * visible until the app itself is torn down.
   */
  dismiss(): boolean {
    if (this.update.kind !== 'optional') return false
    const removed = this.detach()
    if (removed) this.onDismiss?.()
    return removed
  }

  /** Teardown used by app/shell disposal, including mandatory prompts. */
  dispose(): void {
    this.detach()
  }

  private detach(): boolean {
    if (!this.mounted && this.element.parentNode === null) return false
    if (typeof this.element.remove === 'function') {
      this.element.remove()
    } else if (this.element.parentNode !== null) {
      this.element.parentNode.removeChild(this.element)
    }
    this.mounted = false
    return true
  }

  private handleUpdate(): void {
    if (this.updateButton.disabled) return
    const invocation = invokeNativeUpdate(this.update, {
      ...(this.origin !== undefined ? { origin: this.origin } : {}),
    })
    this.setStatus(invocation.message)
  }

  private setStatus(message: string | undefined): void {
    if (message === undefined || message.length === 0) {
      this.status.textContent = ''
      this.status.hidden = true
      return
    }
    this.status.textContent = message
    this.status.hidden = false
  }
}

/** Convenience: build and mount a prompt in the document body. */
export function showClientUpdatePrompt(
  document: Document,
  update: ClientUpdate,
  options: Omit<ClientUpdatePromptOptions, 'document' | 'update'> = {},
): ClientUpdatePrompt {
  const prompt = new ClientUpdatePrompt({
    document,
    update,
    ...(options.origin !== undefined ? { origin: options.origin } : {}),
    ...(options.onDismiss !== undefined ? { onDismiss: options.onDismiss } : {}),
  })
  prompt.mount()
  return prompt
}

/**
 * One-per-page update monitor. The first trigger (startup, connection ready or
 * visibility) fetches `/update.json` at most once. Without native client info
 * it never fetches. A dismissed optional prompt is remembered only in memory.
 */
export class ClientUpdateMonitor {
  private readonly document: Document
  private readonly origin: string | (() => string | undefined) | undefined
  private readonly fetchImpl: typeof fetch | undefined
  private readonly readNativeInfo:
    | (() => NativeClientInfo | undefined)
    | undefined

  private visibilityHandler: (() => void) | undefined
  private checked = false
  private loading: Promise<void> | undefined
  private prompt: ClientUpdatePrompt | undefined
  private dismissed = false
  private disposed = false

  constructor(options: ClientUpdateMonitorOptions) {
    this.document = options.document
    this.origin = options.origin
    this.fetchImpl = options.fetch
    this.readNativeInfo = options.readNativeClientInfo
  }

  /** Attach the visibility trigger and run the one-time check. */
  async start(): Promise<void> {
    this.attach()
    await this.check()
  }

  /** Listen for the page becoming visible; does not fetch by itself. */
  attach(): void {
    if (this.disposed || this.visibilityHandler !== undefined) return
    if (typeof this.document.addEventListener !== 'function') return
    const handler = (): void => {
      // jsdom reports "prerender" until a test overrides it; only a hidden
      // page is skipped, so ordinary "visible" triggers and unknown test
      // states both reach the one-time check.
      if (this.document.visibilityState !== 'hidden') {
        void this.check()
      }
    }
    this.visibilityHandler = handler
    this.document.addEventListener('visibilitychange', handler)
  }

  /**
   * Fetch/evaluate once when native info exists. Failures are swallowed; the
   * returned promise never rejects.
   */
  async check(): Promise<void> {
    if (this.disposed || this.checked) return
    if (this.loading !== undefined) {
      await this.loading
      return
    }
    const info = (this.readNativeInfo ?? readNativeClientInfo)()
    if (info === undefined) return

    this.checked = true
    const task = this.runCheck(info)
    this.loading = task
    try {
      await task
    } catch {
      // Update checks must never break startup, the Shell or reconnect.
    } finally {
      if (this.loading === task) this.loading = undefined
    }
  }

  dispose(): void {
    if (this.disposed) return
    this.disposed = true
    const handler = this.visibilityHandler
    this.visibilityHandler = undefined
    if (handler !== undefined) {
      try {
        this.document.removeEventListener('visibilitychange', handler)
      } catch {
        // Best-effort teardown.
      }
    }
    this.prompt?.dispose()
    this.prompt = undefined
  }

  private async runCheck(info: NativeClientInfo): Promise<void> {
    const update = await checkClientUpdate({
      ...(this.fetchImpl !== undefined ? { fetch: this.fetchImpl } : {}),
      readNativeClientInfo: () => info,
    })
    if (update === undefined || this.disposed || this.dismissed) return
    if (this.prompt !== undefined) return
    this.showPrompt(update)
  }

  private showPrompt(update: ClientUpdate): void {
    const origin = this.resolveOrigin()
    try {
      const prompt: ClientUpdatePrompt = new ClientUpdatePrompt({
        document: this.document,
        update,
        ...(origin !== undefined ? { origin } : {}),
        onDismiss: () => {
          if (this.prompt === prompt) {
            this.prompt = undefined
            this.dismissed = true
          }
        },
      })
      this.prompt = prompt
      prompt.mount()
      if (prompt.element.parentNode === null) {
        // No mount container (unusual documents): do not keep a stale prompt.
        this.prompt = undefined
      }
    } catch {
      this.prompt = undefined
    }
  }

  private resolveOrigin(): string | undefined {
    try {
      return typeof this.origin === 'function' ? this.origin() : this.origin
    } catch {
      return undefined
    }
  }
}
