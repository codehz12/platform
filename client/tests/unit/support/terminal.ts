import { BrowserHostAPI, type ClipboardHost } from '../../../src/host'
import { DEFAULT_LIMITS } from '../../../src/protocol/limits'
import type { Limits, ProtoError } from '../../../src/protocol/types'
import type {
  RendererConnectionState,
  RendererContext,
  RendererEndInfo,
  RendererIncomingFrame,
  RendererRequestInit,
  RendererRequestOutcome,
  RendererStreamHandle,
  TerminalSize,
  TerminalSurface,
} from '../../../src/renderers'

export interface TerminalRequestCall {
  capability: string
  op: string
  init: RendererRequestInit | undefined
}

export interface TitleCall {
  viewId: string
  title: string
}

export interface Deferred<T> {
  readonly promise: Promise<T>
  resolve(value: T): void
  reject(reason?: unknown): void
}

export function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

/** Lets all pending promise chains / timers for a test settle. */
export function flushTasks(): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, 0)
  })
}

export function protoError(
  code: string,
  message = code,
  retryable = false,
): ProtoError {
  return { code, message, retryable }
}

export interface FakeTerminalStreamOptions {
  writeImpl?: (payload: Uint8Array, opts?: { digest?: string }) => Promise<void>
  detachImpl?: () => Promise<void>
}

/**
 * Controllable owner-facing stream handle. Handlers are stored exactly as the
 * renderer registers them so tests can invoke them in any order/interleaving.
 */
export class FakeTerminalStream implements RendererStreamHandle {
  readonly id: string
  readonly direction: 'server->client' | 'client->server'
  readonly content: string
  state: 'open' | 'ended' | 'expired' | 'detached' = 'open'

  frameHandler?: (frame: RendererIncomingFrame) => void | Promise<void>
  endedHandler?: (end: RendererEndInfo) => void
  expiredHandler?: (error: ProtoError) => void
  ackHandler?: (ackedSeq: number, confirmedBytes: number) => void

  readonly writes: Uint8Array[] = []
  detachCalls = 0
  endCalls = 0
  drainCalls = 0
  onAckCalls = 0

  private readonly writeImpl?: (
    payload: Uint8Array,
    opts?: { digest?: string },
  ) => Promise<void>
  private readonly detachImpl?: () => Promise<void>

  constructor(
    id: string,
    direction: 'server->client' | 'client->server',
    content: string,
    options: FakeTerminalStreamOptions = {},
  ) {
    this.id = id
    this.direction = direction
    this.content = content
    this.writeImpl = options.writeImpl
    this.detachImpl = options.detachImpl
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
    this.onAckCalls += 1
    this.ackHandler = fn
  }

  write(payload: Uint8Array, opts?: { digest?: string }): Promise<void> {
    this.writes.push(payload.slice())
    if (this.writeImpl !== undefined) return this.writeImpl(payload, opts)
    return Promise.resolve()
  }

  async end(): Promise<void> {
    this.endCalls += 1
    this.state = 'ended'
  }

  async drain(): Promise<void> {
    this.drainCalls += 1
  }

  async detach(): Promise<void> {
    this.detachCalls += 1
    this.state = 'detached'
    if (this.detachImpl !== undefined) return this.detachImpl()
  }

  emitFrame(frame: RendererIncomingFrame): void | Promise<void> {
    return this.frameHandler?.(frame)
  }

  emitEnded(end: RendererEndInfo): void {
    this.endedHandler?.(end)
  }

  emitExpired(error: ProtoError): void {
    this.expiredHandler?.(error)
  }
}

export interface FakeTerminalSurfaceOptions {
  cols?: number
  rows?: number
  writeImpl?: (data: Uint8Array) => void | Promise<void>
  clearImpl?: () => void | Promise<void>
  selection?: string
  pasteTriggersInput?: boolean
}

/** Controllable TerminalSurface double including the optional copy/paste API. */
export class FakeTerminalSurface implements TerminalSurface {
  cols: number
  rows: number
  disposed = false
  focusCalls = 0
  clearCalls = 0
  readonly writes: Uint8Array[] = []
  readonly pasteCalls: string[] = []
  selection = ''
  inputHandler?: (data: string) => void
  resizeHandler?: (size: TerminalSize) => void
  titleHandler?: (title: string) => void
  writeImpl?: (data: Uint8Array) => void | Promise<void>
  clearImpl?: () => void | Promise<void>
  pasteTriggersInput = false

  constructor(options: FakeTerminalSurfaceOptions = {}) {
    this.cols = options.cols ?? 100
    this.rows = options.rows ?? 30
    this.writeImpl = options.writeImpl
    this.clearImpl = options.clearImpl
    this.selection = options.selection ?? ''
    this.pasteTriggersInput = options.pasteTriggersInput ?? false
  }

  write(data: Uint8Array): void | Promise<void> {
    this.writes.push(data.slice())
    return this.writeImpl?.(data)
  }

  clear(): void | Promise<void> {
    this.clearCalls += 1
    return this.clearImpl?.()
  }

  dispose(): void {
    this.disposed = true
  }

  onInput(handler: (data: string) => void): void {
    this.inputHandler = handler
  }

  onResize(handler: (size: TerminalSize) => void): void {
    this.resizeHandler = handler
  }

  onTitle(handler: (title: string) => void): void {
    this.titleHandler = handler
  }

  focus(): void {
    this.focusCalls += 1
  }

  getSelection(): string {
    return this.selection
  }

  paste(text: string): void {
    this.pasteCalls.push(text)
    if (this.pasteTriggersInput) this.inputHandler?.(text)
  }
}

export interface CreateTerminalContextOptions {
  viewId?: string
  status?: RendererConnectionState
  /** `null` explicitly models a connection that has not announced limits. */
  limits?: Limits | null
  clipboard?: ClipboardHost
  onTitle?: (viewId: string, title: string) => void
  request?: (
    call: TerminalRequestCall,
    index: number,
  ) => RendererRequestOutcome | Promise<RendererRequestOutcome>
}

export interface TerminalContextFixture {
  readonly ctx: RendererContext
  readonly requests: TerminalRequestCall[]
  readonly titles: TitleCall[]
  setStatus(status: RendererConnectionState): void
}

export function createTerminalContext(
  options: CreateTerminalContextOptions = {},
): TerminalContextFixture {
  const requests: TerminalRequestCall[] = []
  const titles: TitleCall[] = []
  let status: RendererConnectionState = options.status ?? 'ready'
  let callIndex = 0

  const clipboard: ClipboardHost = options.clipboard ?? {
    readText: async () => '',
    writeText: async () => undefined,
  }

  const host = new BrowserHostAPI({
    clipboard,
    onSetTitle: (viewId, title) => {
      titles.push({ viewId, title })
      options.onTitle?.(viewId, title)
    },
  })

  const ctx: RendererContext = {
    viewId: options.viewId ?? 'view-1',
    request: async (capability, op, init) => {
      const call: TerminalRequestCall = { capability, op, init }
      requests.push(call)
      const index = callIndex
      callIndex += 1
      if (options.request !== undefined) {
        return options.request(call, index)
      }
      return { result: {}, streams: {} }
    },
    host,
    connection: {
      get status() {
        return status
      },
      limits:
        options.limits === undefined
          ? DEFAULT_LIMITS
          : options.limits === null
            ? undefined
            : options.limits,
      onStatusChange: () => () => undefined,
    },
    lifecycle: {
      onVisibilityChange: () => () => undefined,
    },
  }

  return {
    ctx,
    requests,
    titles,
    setStatus(next: RendererConnectionState): void {
      status = next
    },
  }
}

export function utf8(text: string): Uint8Array {
  return new TextEncoder().encode(text)
}

export function bytesEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.byteLength !== b.byteLength) return false
  for (let i = 0; i < a.byteLength; i += 1) {
    if (a[i] !== b[i]) return false
  }
  return true
}

export function frameOf(
  mode: RendererIncomingFrame['mode'],
  payload: Uint8Array = new Uint8Array(0),
  content = 'pty.output',
): RendererIncomingFrame {
  return { seq: 1, mode, content, payload }
}

export function endOf(
  payload: Uint8Array = new Uint8Array(0),
  content = 'pty.exit',
  error?: ProtoError,
): RendererEndInfo {
  return {
    seq: 9,
    content,
    payload,
    ...(error !== undefined ? { error } : {}),
  }
}
