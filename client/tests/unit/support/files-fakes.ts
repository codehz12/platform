import { createHash, webcrypto } from 'node:crypto'

import type { HostAPI } from '../../../src/host'
import { DEFAULT_LIMITS } from '../../../src/protocol/limits'
import type { Limits, ProtoError } from '../../../src/protocol/types'
import type {
  RendererConnection,
  RendererConnectionState,
  RendererContext,
  RendererEndInfo,
  RendererIncomingFrame,
  RendererRequestInit,
  RendererRequestOutcome,
  RendererStreamHandle,
  ViewBinding,
  WebTransferShare,
} from '../../../src/renderers'
import { FilesRenderer, type FilesRendererOptions } from '../../../src/renderers/files/renderer'
import type { CryptoLike } from '../../../src/renderers/files/crypto'

export const filesTestCrypto = webcrypto as unknown as CryptoLike

export function sha256(bytes: Uint8Array): string {
  return createHash('sha256').update(bytes).digest('hex')
}

function deferred<T>(): {
  promise: Promise<T>
  resolve: (value: T | PromiseLike<T>) => void
  reject: (reason?: unknown) => void
} {
  let resolve!: (value: T | PromiseLike<T>) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

export type FilesRequestHandler = (
  capability: string,
  op: string,
  init: RendererRequestInit | undefined,
) => RendererRequestOutcome | Promise<RendererRequestOutcome>

export interface FilesRecordedRequest {
  capability: string
  op: string
  init: RendererRequestInit | undefined
}

/** A window stub whose prompt/confirm answers are scripted in order. */
export class FakeFilesWindow {
  readonly promptCalls: Array<{ message: string; defaultValue?: string }> = []
  readonly confirmCalls: string[] = []
  private readonly promptAnswers: Array<string | null | Error> = []
  private readonly confirmAnswers: Array<boolean | Error> = []

  queuePrompt(answer: string | null | Error): this {
    this.promptAnswers.push(answer)
    return this
  }

  queueConfirm(answer: boolean | Error): this {
    this.confirmAnswers.push(answer)
    return this
  }

  prompt(message?: string, defaultValue?: string): string | null {
    this.promptCalls.push({ message: message ?? '', defaultValue })
    const answer = this.promptAnswers.shift()
    if (answer === undefined) return null
    if (answer instanceof Error) throw answer
    return answer
  }

  confirm(message?: string): boolean {
    this.confirmCalls.push(message ?? '')
    const answer = this.confirmAnswers.shift()
    if (answer === undefined) return false
    if (answer instanceof Error) throw answer
    return answer
  }
}

/** Connection stub with controllable status/limits and listener accounting. */
export class FakeFilesConnection implements RendererConnection {
  status: RendererConnectionState
  readonly limits?: Limits
  capabilities?: readonly string[]
  private readonly listeners = new Set<
    (state: RendererConnectionState, error?: ProtoError) => void
  >()

  constructor(
    status: RendererConnectionState = 'ready',
    limits?: Limits,
    capabilities?: readonly string[],
  ) {
    this.status = status
    this.limits = limits
    this.capabilities = capabilities
  }

  onStatusChange(
    fn: (state: RendererConnectionState, error?: ProtoError) => void,
  ): () => void {
    this.listeners.add(fn)
    return () => {
      this.listeners.delete(fn)
    }
  }

  emit(status: RendererConnectionState, error?: ProtoError): void {
    this.status = status
    for (const listener of [...this.listeners]) listener(status, error)
  }

  listenerCount(): number {
    return this.listeners.size
  }
}

export interface FakeWriteCall {
  readonly payload: Uint8Array
  readonly digest?: string
  settled: boolean
  resolve(): void
  reject(error: unknown): void
}

/**
 * Scripted stream handle. `autoWrite=false` holds every `write` promise until
 * the test resolves/rejects it; `autoEnd`/`autoDrain` do the same for the
 * final two steps. Events are appended to the shared `eventLog` when given.
 */
export class FakeRendererStream implements RendererStreamHandle {
  readonly id: string
  readonly direction: RendererStreamHandle['direction']
  readonly content: string
  state: RendererStreamHandle['state'] = 'open'

  writes: FakeWriteCall[] = []
  endCalls = 0
  drainCalls = 0
  detachCalls = 0
  autoWrite: boolean
  autoEnd: boolean
  autoDrain: boolean

  private frameHandler?: (frame: RendererIncomingFrame) => void | Promise<void>
  private endedHandler?: (end: RendererEndInfo) => void
  private expiredHandler?: (error: ProtoError) => void
  private ackHandler?: (ackedSeq: number, confirmedBytes: number) => void
  private endControl?: ReturnType<typeof deferred<void>>
  private drainControl?: ReturnType<typeof deferred<void>>
  private readonly eventLog?: string[]

  constructor(
    id: string,
    direction: RendererStreamHandle['direction'],
    content = 'fs.chunk',
    options: {
      autoWrite?: boolean
      autoEnd?: boolean
      autoDrain?: boolean
      eventLog?: string[]
    } = {},
  ) {
    this.id = id
    this.direction = direction
    this.content = content
    this.autoWrite = options.autoWrite ?? true
    this.autoEnd = options.autoEnd ?? true
    this.autoDrain = options.autoDrain ?? true
    this.eventLog = options.eventLog
  }

  onFrame(fn: (frame: RendererIncomingFrame) => void | Promise<void>): void {
    this.frameHandler = fn
  }

  onEnded(fn: (end: RendererEndInfo) => void): void {
    this.endedHandler = fn
  }

  onExpired(fn: (error: ProtoError) => void): void {
    this.expiredHandler = fn
  }

  onAck(fn: (ackedSeq: number, confirmedBytes: number) => void): void {
    this.ackHandler = fn
  }

  write(payload: Uint8Array, opts?: { digest?: string }): Promise<void> {
    const control = deferred<void>()
    const call: FakeWriteCall = {
      payload: new Uint8Array(payload),
      ...(opts?.digest !== undefined ? { digest: opts.digest } : {}),
      settled: false,
      resolve: () => {
        if (call.settled) return
        call.settled = true
        control.resolve()
      },
      reject: (error: unknown) => {
        if (call.settled) return
        call.settled = true
        control.reject(error)
      },
    }
    this.writes.push(call)
    this.eventLog?.push('write')
    if (this.autoWrite) call.resolve()
    return control.promise
  }

  end(): Promise<void> {
    this.endCalls += 1
    this.eventLog?.push('end')
    if (this.autoEnd) return Promise.resolve()
    if (!this.endControl) this.endControl = deferred<void>()
    return this.endControl.promise
  }

  drain(): Promise<void> {
    this.drainCalls += 1
    this.eventLog?.push('drain')
    if (this.autoDrain) return Promise.resolve()
    if (!this.drainControl) this.drainControl = deferred<void>()
    return this.drainControl.promise
  }

  async detach(): Promise<void> {
    this.detachCalls += 1
    this.eventLog?.push('detach')
    if (this.state === 'open') this.state = 'detached'
  }

  /** Resolve the pending `end()` promise (when autoEnd is false). */
  releaseEnd(): void {
    this.endControl?.resolve()
  }

  /** Resolve the pending `drain()` promise (when autoDrain is false). */
  releaseDrain(): void {
    this.drainControl?.resolve()
  }

  /** Resolve one pending write (default: the first unsettled one). */
  releaseWrite(index = this.writes.findIndex((call) => !call.settled)): void {
    const call = this.writes[index]
    if (call) call.resolve()
  }

  failWrite(index: number, error: unknown): void {
    const call = this.writes[index]
    if (call) call.reject(error)
  }

  releaseAllWrites(): void {
    for (const call of this.writes) call.resolve()
  }

  emitFrame(frame: RendererIncomingFrame): void | Promise<void> {
    if (!this.frameHandler) throw new Error('no frame handler registered')
    return this.frameHandler(frame)
  }

  emitEnded(end: Partial<RendererEndInfo> = {}): void {
    this.state = 'ended'
    const full: RendererEndInfo = {
      seq: end.seq ?? 1,
      content: end.content ?? this.content,
      ...(end.error !== undefined ? { error: end.error } : {}),
      payload: end.payload ?? new Uint8Array(0),
    }
    this.endedHandler?.(full)
  }

  emitExpired(error: ProtoError): void {
    this.state = 'expired'
    this.expiredHandler?.(error)
  }

  emitAck(ackedSeq: number, confirmedBytes: number): void {
    this.ackHandler?.(ackedSeq, confirmedBytes)
  }
}

export function listOutcome(
  path: string,
  entries: unknown[],
  nextCursor: string | null = null,
): RendererRequestOutcome {
  return { result: { path, entries, nextCursor }, streams: {} }
}

export function uploadOutcome(
  uploadId: string,
  offset: number,
  size: number,
  stream: RendererStreamHandle,
  path = '',
): RendererRequestOutcome {
  return {
    result: { uploadId, path, offset, size },
    streams: { data: stream },
  }
}

export function downloadOutcome(
  size: number,
  mtimeMs: number,
  stream: RendererStreamHandle,
  path = '',
): RendererRequestOutcome {
  return {
    result: { path, size, mtimeMs },
    streams: { data: stream },
  }
}

export function makeFile(name: string, bytes: Uint8Array): File {
  const copy = new Uint8Array(bytes.byteLength)
  copy.set(bytes)
  return new File([copy.buffer], name, { type: 'application/octet-stream' })
}

export function bytes(...values: number[]): Uint8Array {
  return new Uint8Array(values)
}

/** Native transfer host double for the Files view (undefined = unsupported). */
export interface FakeNativeTransferOptions {
  /** Defaults to true; a function is re-evaluated on each availability check. */
  available?: boolean | (() => boolean)
  stage?: (file: { name: string; blob: Blob }) => void | Promise<void>
  open?: () => void | Promise<void>
}

export interface FilesHarnessOptions {
  target?: string
  instanceId?: string
  viewId?: string
  limits?: Limits | null
  request?: FilesRequestHandler
  pick?: (opts: { multiple?: boolean; accept?: string }) => Promise<File[]>
  save?: (file: { name: string; blob: Blob }) => Promise<void>
  /** When present, exposes BrowserFiles-style native transfer methods. */
  nativeTransfer?: FakeNativeTransferOptions
  /** Pending share URL source injected as `ctx.webTransferShare`. */
  webTransferShare?: WebTransferShare
  window?: FakeFilesWindow | null
  crypto?: CryptoLike | null
  connectionStatus?: RendererConnectionState
  /** `welcome.capabilities` exposed through the fake RendererConnection. */
  capabilities?: readonly string[]
  /** Workspace bound to the View (needed by `webtask.v1/download`). */
  workspaceId?: string
  /** Shortens the status poll interval in tests (default 500 ms). */
  webtaskPollIntervalMs?: number
  /** Defaults to true; false omits `ctx.setViewTarget` entirely. */
  provideSetViewTarget?: boolean
  setViewTarget?: (target: string) => void
}

/**
 * Wires a FilesRenderer to jsdom, a recording request function, a fake Host
 * API, scripted dialogs and a fake connection.
 */
export class FilesHarness {
  readonly renderer: FilesRenderer
  readonly container: HTMLElement
  readonly window: FakeFilesWindow
  readonly connection: FakeFilesConnection
  readonly ctx: RendererContext & { setViewTarget?: (target: string) => void }
  readonly binding: ViewBinding
  readonly requests: FilesRecordedRequest[] = []
  readonly events: string[] = []
  readonly titles: Array<{ viewId: string; title: string }> = []
  readonly pickCalls: Array<{ multiple?: boolean; accept?: string }> = []
  readonly saved: Array<{ name: string; blob: Blob }> = []
  readonly stagedTransfers: Array<{ name: string; blob: Blob }> = []
  transferBrowserOpens = 0
  readonly viewTargets: string[] = []

  requestHandler: FilesRequestHandler
  pickImpl: (opts: { multiple?: boolean; accept?: string }) => Promise<File[]>
  saveImpl: (file: { name: string; blob: Blob }) => Promise<void>
  stageImpl: (file: { name: string; blob: Blob }) => void | Promise<void>
  openTransferImpl: () => void | Promise<void>

  constructor(options: FilesHarnessOptions = {}) {
    this.window =
      options.window === undefined
        ? new FakeFilesWindow()
        : options.window ?? new FakeFilesWindow()
    this.connection = new FakeFilesConnection(
      options.connectionStatus ?? 'ready',
      options.limits === null ? undefined : options.limits ?? DEFAULT_LIMITS,
      options.capabilities,
    )
    this.requestHandler =
      options.request ??
      ((_capability, op, init) => {
        if (op === 'list') {
          return listOutcome(String(init?.params?.path ?? ''), [], null)
        }
        throw new Error(`unexpected request: ${op}`)
      })
    this.pickImpl = options.pick ?? (async () => [])
    this.saveImpl = options.save ?? (async () => {})
    this.stageImpl = options.nativeTransfer?.stage ?? (async () => {})
    this.openTransferImpl = options.nativeTransfer?.open ?? (async () => {})

    const viewId = options.viewId ?? 'view-files'
    const nativeTransfer = options.nativeTransfer
    const host: HostAPI = {
      view: {
        setTitle: (id, title) => {
          this.titles.push({ viewId: id, title })
        },
      },
      clipboard: {
        readText: async () => '',
        writeText: async () => {},
      },
      files: {
        pick: async (opts) => {
          this.pickCalls.push(opts)
          return this.pickImpl(opts)
        },
        save: async (file) => {
          this.saved.push(file)
          return this.saveImpl(file)
        },
        ...(nativeTransfer !== undefined
          ? {
              nativeTransferAvailable: (): boolean => {
                const available = nativeTransfer.available ?? true
                return typeof available === 'function' ? available() : available
              },
              stageForTransfer: async (file: { name: string; blob: Blob }) => {
                this.stagedTransfers.push(file)
                return this.stageImpl(file)
              },
              openNativeTransferBrowser: async () => {
                this.transferBrowserOpens += 1
                return this.openTransferImpl()
              },
            }
          : {}),
      },
      store: {
        get: async () => undefined,
        set: async () => {},
        remove: async () => {},
      },
    }

    const base: RendererContext = {
      viewId,
      request: async (capability, op, init) => {
        this.requests.push({ capability, op, init })
        this.events.push(`request:${op}`)
        return this.requestHandler(capability, op, init)
      },
      host,
      connection: this.connection,
      lifecycle: {
        onVisibilityChange: () => () => {},
      },
      ...(options.webTransferShare !== undefined
        ? { webTransferShare: options.webTransferShare }
        : {}),
    }
    if (options.provideSetViewTarget === false) {
      this.ctx = base
    } else {
      const withTarget = base as RendererContext & {
        setViewTarget?: (target: string) => void
      }
      withTarget.setViewTarget = (target: string) => {
        this.viewTargets.push(target)
        options.setViewTarget?.(target)
      }
      this.ctx = withTarget
    }

    const binding: ViewBinding = {
      capability: 'fs.v1',
      instanceId: options.instanceId ?? 'fs-1',
      ...(options.target !== undefined ? { target: options.target } : {}),
      ...(options.workspaceId !== undefined
        ? { workspaceId: options.workspaceId }
        : {}),
    }
    this.binding = binding

    this.container = document.createElement('div')
    document.body.append(this.container)

    const rendererOptions: FilesRendererOptions = {
      ...(options.window !== undefined ? { window: options.window } : { window: this.window }),
      ...(options.crypto !== undefined ? { crypto: options.crypto } : { crypto: filesTestCrypto }),
      ...(options.webtaskPollIntervalMs !== undefined
        ? { webtaskPollIntervalMs: options.webtaskPollIntervalMs }
        : {}),
    }
    this.renderer = new FilesRenderer(rendererOptions)
  }

  async mount(): Promise<void> {
    await this.renderer.mount(this.container, this.ctx, this.binding)
  }

  async unmount(): Promise<void> {
    try {
      await this.renderer.unmount()
    } finally {
      this.container.remove()
    }
  }

  button(action: string, entry?: string): HTMLButtonElement | undefined {
    const buttons = Array.from(
      this.container.querySelectorAll<HTMLButtonElement>('button[data-action]'),
    )
    return buttons.find(
      (button) =>
        button.dataset.action === action &&
        (entry === undefined || button.dataset.entry === entry),
    )
  }

  click(action: string, entry?: string): void {
    const button = this.button(action, entry)
    if (!button) {
      throw new Error(
        `files harness: button not found (action=${action}${entry !== undefined ? `, entry=${entry}` : ''})`,
      )
    }
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
  }

  buttonByText(text: string, action?: string): HTMLButtonElement | undefined {
    const buttons = Array.from(
      this.container.querySelectorAll<HTMLButtonElement>('button[data-action]'),
    )
    return buttons.find(
      (button) =>
        button.textContent === text &&
        (action === undefined || button.dataset.action === action),
    )
  }

  clickByText(text: string, action?: string): void {
    const button = this.buttonByText(text, action)
    if (!button) {
      throw new Error(`files harness: button not found (text=${text})`)
    }
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
  }

  entryRow(name: string): HTMLElement | undefined {
    const rows = Array.from(
      this.container.querySelectorAll<HTMLElement>('.files-entry'),
    )
    return rows.find((row) => row.dataset.entry === name)
  }

  entryNames(): string[] {
    return Array.from(
      this.container.querySelectorAll<HTMLElement>('.files-entry'),
    ).map((row) => row.dataset.entry ?? '')
  }

  taskRows(): HTMLElement[] {
    return Array.from(this.container.querySelectorAll<HTMLElement>('.files-task'))
  }

  errorText(): string {
    return this.container.querySelector('.files-error')?.textContent ?? ''
  }

  statusText(): string {
    return this.container.querySelector('.files-status')?.textContent ?? ''
  }

  title(): string | undefined {
    return this.titles[this.titles.length - 1]?.title
  }

  requestsOf(op: string): FilesRecordedRequest[] {
    return this.requests.filter((request) => request.op === op)
  }

  lastRequest(op: string): FilesRecordedRequest | undefined {
    const matches = this.requestsOf(op)
    return matches[matches.length - 1]
  }
}

/** Let pending microtasks and zero-delay timers run. */
export async function flushAsync(ticks = 4): Promise<void> {
  for (let index = 0; index < ticks; index += 1) {
    await new Promise<void>((resolve) => setTimeout(resolve, 0))
  }
}

/** Poll a synchronous condition across macrotasks (fails loudly on timeout). */
export async function waitFor(
  predicate: () => boolean,
  ticks = 50,
  message = 'condition not met',
): Promise<void> {
  for (let index = 0; index < ticks; index += 1) {
    if (predicate()) return
    await new Promise<void>((resolve) => setTimeout(resolve, 0))
  }
  throw new Error(`files harness: ${message}`)
}

export function concatBytes(parts: Uint8Array[]): Uint8Array {
  const total = parts.reduce((sum, part) => sum + part.length, 0)
  const out = new Uint8Array(total)
  let offset = 0
  for (const part of parts) {
    out.set(part, offset)
    offset += part.length
  }
  return out
}
