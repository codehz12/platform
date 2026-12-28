import type { ProtoError } from '../../protocol/types'
import type {
  Renderer,
  RendererContext,
  RendererEndInfo,
  RendererIncomingFrame,
  RendererRequestInit,
  RendererRequestOutcome,
  RendererStreamHandle,
  ViewBinding,
} from '../types'
import {
  createBrowserTerminalSurface,
  type TerminalSize,
  type TerminalSurface,
  type TerminalSurfaceFactory,
} from './surface'
import './terminal.css'

export interface TerminalRendererOptions {
  /** Test seam / later xterm wiring; defaults to the browser leaf. */
  createSurface?: TerminalSurfaceFactory
}

const MIN_DIMENSION = 1
const MAX_DIMENSION = 1000
const FALLBACK_SIZE: TerminalSize = { cols: 80, rows: 24 }
const DEFAULT_TITLE = '终端'
const DEFAULT_MAX_PAYLOAD = 65_536
const RESIZE_DEBOUNCE_MS = 100
const RECOVERING_STATUS = '正在恢复终端'
const textDecoder = new TextDecoder()

interface TerminalDom {
  readonly root: HTMLElement
  readonly status: HTMLElement
  readonly cleanup: () => void
}

interface QueuedInput {
  readonly stream: RendererStreamHandle
  readonly epoch: number
  readonly payload: Uint8Array
}

function clampDimension(value: unknown, fallback: number): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) return fallback
  return Math.min(MAX_DIMENSION, Math.max(MIN_DIMENSION, Math.floor(value)))
}

function isValidSize(size: TerminalSize | null | undefined): size is TerminalSize {
  return (
    size !== null &&
    size !== undefined &&
    Number.isInteger(size.cols) &&
    Number.isInteger(size.rows) &&
    size.cols >= MIN_DIMENSION &&
    size.cols <= MAX_DIMENSION &&
    size.rows >= MIN_DIMENSION &&
    size.rows <= MAX_DIMENSION
  )
}

function sameSize(a: TerminalSize, b: TerminalSize): boolean {
  return a.cols === b.cols && a.rows === b.rows
}

function errorCode(error: unknown): string | undefined {
  if (typeof error !== 'object' || error === null) return undefined
  const code = (error as { code?: unknown }).code
  return typeof code === 'string' && code.length > 0 ? code : undefined
}

function errorMessage(error: unknown): string {
  if (error instanceof Error && error.message.length > 0) return error.message
  if (typeof error === 'string' && error.length > 0) return error
  if (typeof error === 'object' && error !== null) {
    const message = (error as { message?: unknown }).message
    if (typeof message === 'string' && message.length > 0) return message
  }
  return '未知错误'
}

function formatError(error: unknown): string {
  const code = errorCode(error)
  const message = errorMessage(error)
  if (code !== undefined && message.length > 0) return `${code}：${message}`
  return code ?? message
}

function maxPayloadOf(ctx: RendererContext): number {
  const raw = ctx.connection.limits?.maxPayload
  if (typeof raw === 'number' && Number.isFinite(raw) && raw >= 1) {
    return Math.floor(raw)
  }
  return DEFAULT_MAX_PAYLOAD
}

interface PtyExitInfo {
  reason?: string
  exitCode?: number
  signal?: string
}

function parsePtyExit(payload: Uint8Array): PtyExitInfo | undefined {
  let value: unknown
  try {
    value = JSON.parse(textDecoder.decode(payload))
  } catch {
    return undefined
  }
  if (typeof value !== 'object' || value === null) return undefined
  const record = value as Record<string, unknown>
  const info: PtyExitInfo = {}
  if (typeof record.reason === 'string' && record.reason.length > 0) {
    info.reason = record.reason
  }
  if (typeof record.exitCode === 'number' && Number.isFinite(record.exitCode)) {
    info.exitCode = record.exitCode
  }
  if (typeof record.signal === 'string' && record.signal.length > 0) {
    info.signal = record.signal
  }
  return info
}

function describeExitPayload(payload: Uint8Array): string {
  const info = parsePtyExit(payload)
  if (info?.reason === undefined) return '终端已结束'
  if (info.reason === 'stopped') return '终端已结束（stopped）'
  if (info.reason !== 'exited') return '终端已结束'
  if (info.exitCode !== undefined && info.signal !== undefined) {
    return `进程已退出（code ${info.exitCode}，signal ${info.signal}）`
  }
  if (info.exitCode !== undefined) return `进程已退出（code ${info.exitCode}）`
  if (info.signal !== undefined) return `进程已退出（signal ${info.signal}）`
  return '进程已退出'
}

function describeHosttermExit(payload: Uint8Array): string {
  let reason: string | undefined
  try {
    const value: unknown = JSON.parse(textDecoder.decode(payload))
    if (typeof value === 'object' && value !== null) {
      const record = value as Record<string, unknown>
      if (typeof record.reason === 'string') reason = record.reason
    }
  } catch {
    // fall through to generic text
  }
  switch (reason) {
    case 'detached':
      return '主机会话已断开（detached）'
    case 'session_ended':
      return '主机会话已结束'
    case 'client_exited':
      return '主机会话客户端已退出'
    default:
      return '主机会话已结束'
  }
}

function describeEnd(end: RendererEndInfo): string {
  if (end.error !== undefined) return `终端结束：${formatError(end.error)}`
  if (end.content === 'pty.exit') return describeExitPayload(end.payload)
  if (end.content === 'hostterm.exit') return describeHosttermExit(end.payload)
  return '终端已结束'
}

function hosttermAttachmentId(result: unknown): string | undefined {
  if (typeof result !== 'object' || result === null) return undefined
  const attachmentId = (result as { attachmentId?: unknown }).attachmentId
  return typeof attachmentId === 'string' && attachmentId.length > 0 ? attachmentId : undefined
}

/**
 * Terminal Renderer (design/client/renderers/terminal.md).
 *
 * mount creates the xterm surface, calls `pty.v1/attach`, registers output
 * and input handlers before any further async work, binds local input/resize
 * and title events and focuses the terminal. Output frames are passed to
 * xterm untouched; the onFrame promise resolves only after the emulator
 * applied the bytes, which is the stream's ack boundary.
 *
 * Stream expiration on either direction rebuilds the whole input/output pair
 * with one `pty.v1/attach` (P0 has no single-direction recovery). The renderer
 * never calls `pty.v1/stop` or `pty.v1/create`; closing a View only detaches
 * its streams and disposes local state.
 */
export class TerminalRenderer implements Renderer {
  readonly id = 'terminal' as const

  private readonly createSurface: TerminalSurfaceFactory
  private readonly encoder = new TextEncoder()
  private ctx?: RendererContext
  private surface?: TerminalSurface
  private output?: RendererStreamHandle
  private input?: RendererStreamHandle
  private dom?: TerminalDom
  private instanceId?: string
  private target?: string
  private capability: 'pty.v1' | 'hostterm.v1' = 'pty.v1'
  private attachmentId?: string

  // Lifecycle state. `ended` means the PTY is gone (pty.exit or a recovery
  // attach returning instance.stopped/not_found); `failed` is a non-terminal
  // recovery error (for example capability.unavailable) that still disables
  // input until the Shell remounts. `expired` records that the current pair
  // was invalidated; `recovering` is the single-flight rebuild guard.
  private mounted = false
  private ready = false
  private ended = false
  private expired = false
  private recovering = false
  private failed = false

  private resizeTimer?: ReturnType<typeof setTimeout>
  private pendingResize?: TerminalSize
  private lastResizeSize?: TerminalSize

  private inputQueue: QueuedInput[] = []
  private inputEpoch = 0
  private inputPumping = false

  constructor(options: TerminalRendererOptions = {}) {
    this.createSurface = options.createSurface ?? createBrowserTerminalSurface
  }

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    binding: ViewBinding,
  ): Promise<void> {
    if (this.mounted) {
      throw new Error('terminal renderer is already mounted')
    }

    this.mounted = true
    this.ctx = ctx
    this.instanceId = binding.instanceId
    this.target = binding.target
    this.capability = binding.capability === 'hostterm.v1' ? 'hostterm.v1' : 'pty.v1'
    this.attachmentId = undefined
    this.ready = false
    this.ended = false
    this.expired = false
    this.recovering = false
    this.failed = false
    this.lastResizeSize = undefined
    this.cancelResizeTimer()
    this.invalidateInputQueue()

    let surface: TerminalSurface | undefined
    try {
      // The wrapper gives xterm a dedicated, sized host and keeps the
      // copy/paste toolbar and status line out of FitAddon's measurements.
      const surfaceTarget = this.buildDom(container)
      surface = this.createSurface(surfaceTarget)
      this.surface = surface
      const initialSize = this.currentSize()
      const outcome = await ctx.request(
        this.capability,
        'attach',
        this.attachInit(initialSize),
      )

      if (!this.isCurrentMount(ctx, surface)) {
        // The View was closed while attach was in flight. Cleanup already
        // ran; release any streams returned by the late result.
        await this.detachOutcome(outcome)
        return
      }

      const output = outcome?.streams?.output
      const input = outcome?.streams?.input
      if (output !== undefined) this.output = output
      if (input !== undefined) this.input = input
      if (output === undefined || input === undefined) {
        throw new Error('terminal attach did not return output/input streams')
      }
      if (this.capability === 'hostterm.v1') {
        const attachmentId = hosttermAttachmentId(outcome?.result)
        if (attachmentId === undefined) {
          throw new Error('hostterm.v1/attach did not return attachmentId')
        }
        this.attachmentId = attachmentId
      }

      this.lastResizeSize = initialSize

      // Register owner callbacks before any other async work so frames queued
      // by the connection layer between result and this point are not lost.
      this.bindStreams(output, input)
      this.bindSurface(surface)

      if (this.ended || this.failed || this.recovering) {
        // A queued end/expiry was delivered while binding; that handler owns
        // the state transition and this mount must not mark the pair ready.
        return
      }
      if (!this.isCurrentMount(ctx, surface)) return

      this.ready = true
      surface.focus()
      this.reconcileSizeAfterAttach(initialSize)
    } catch (error) {
      if (!this.mounted || this.ctx !== ctx) {
        // Unmounted while mounting; local cleanup already happened. Do not
        // resurrect the view with a late error.
        return
      }
      try {
        await this.cleanup()
      } catch {
        // Preserve the original mount failure.
      }
      throw error
    }
  }

  async unmount(): Promise<void> {
    await this.cleanup()
  }

  private isCurrentMount(
    ctx: RendererContext,
    surface: TerminalSurface,
  ): boolean {
    return this.mounted && this.ctx === ctx && this.surface === surface
  }

  private buildDom(container: HTMLElement): HTMLElement {
    const doc = (container as Partial<HTMLElement>).ownerDocument
    if (
      doc === null ||
      doc === undefined ||
      typeof doc.createElement !== 'function' ||
      typeof container.appendChild !== 'function'
    ) {
      return container
    }

    let root: HTMLElement | undefined
    try {
      root = doc.createElement('div')
      root.className = 'terminal-view'

      const toolbar = doc.createElement('div')
      toolbar.className = 'terminal-toolbar'
      toolbar.setAttribute('role', 'toolbar')
      toolbar.setAttribute('aria-label', '终端操作')

      const copyButton = doc.createElement('button')
      copyButton.type = 'button'
      copyButton.className = 'terminal-copy'
      copyButton.textContent = '复制'

      const pasteButton = doc.createElement('button')
      pasteButton.type = 'button'
      pasteButton.className = 'terminal-paste'
      pasteButton.textContent = '粘贴'

      const surfaceHost = doc.createElement('div')
      surfaceHost.className = 'terminal-surface'

      const status = doc.createElement('div')
      status.className = 'terminal-status'
      status.setAttribute('role', 'status')
      status.setAttribute('aria-live', 'polite')

      const onCopy = (): void => {
        void this.copySelection()
      }
      const onPaste = (): void => {
        void this.pasteClipboard()
      }
      copyButton.addEventListener('click', onCopy)
      pasteButton.addEventListener('click', onPaste)

      toolbar.append(copyButton, pasteButton)
      root.append(toolbar, surfaceHost, status)
      container.appendChild(root)

      this.dom = {
        root,
        status,
        cleanup: (): void => {
          copyButton.removeEventListener('click', onCopy)
          pasteButton.removeEventListener('click', onPaste)
          if (root?.parentNode !== null && root?.parentNode !== undefined) {
            root.parentNode.removeChild(root)
          }
        },
      }
      return surfaceHost
    } catch {
      // A restricted/mock DOM must not prevent the terminal itself from
      // working: fall back to opening xterm directly in the supplied container.
      try {
        if (root?.parentNode !== null && root?.parentNode !== undefined) {
          root.parentNode.removeChild(root)
        }
      } catch {
        // ignore cleanup failure from a partial DOM
      }
      this.dom = undefined
      return container
    }
  }

  private bindSurface(surface: TerminalSurface): void {
    surface.onInput((data) => this.handleInput(data))
    surface.onResize((size) => this.handleResize(size))
    surface.onTitle((title) => this.handleTitle(title))
  }

  private bindStreams(
    output: RendererStreamHandle,
    input: RendererStreamHandle,
  ): void {
    output.onFrame((frame) => this.applyOutputFrame(frame, output))
    output.onEnded((end) => this.handleOutputEnded(end, output))
    output.onExpired((error) => this.handleExpired(error, output))
    input.onExpired((error) => this.handleExpired(error, input))
    input.onEnded((end) => this.handleInputEnded(end, input))
  }

  private attachInit(size: TerminalSize): RendererRequestInit {
    return {
      instanceId: this.instanceId ?? '',
      ...(this.target !== undefined ? { target: this.target } : {}),
      // Managed PTYs ask for a P1 visible-screen snapshot; mux attachments
      // always get a reset + mux redraw. Older servers ignore the optional
      // parameter and still send reset.
      params:
        this.capability === 'hostterm.v1'
          ? { cols: size.cols, rows: size.rows }
          : { cols: size.cols, rows: size.rows, restore: 'snapshot' },
    }
  }

  private resizeInit(size: TerminalSize): RendererRequestInit {
    return {
      instanceId: this.instanceId ?? '',
      ...(this.target !== undefined ? { target: this.target } : {}),
      params:
        this.capability === 'hostterm.v1'
          ? {
              attachmentId: this.attachmentId ?? '',
              cols: size.cols,
              rows: size.rows,
            }
          : { cols: size.cols, rows: size.rows },
    }
  }

  private currentSize(): TerminalSize {
    const surface = this.surface
    if (surface === undefined) return { ...FALLBACK_SIZE }
    if (
      typeof surface.cols !== 'number' ||
      typeof surface.rows !== 'number' ||
      !Number.isFinite(surface.cols) ||
      !Number.isFinite(surface.rows) ||
      surface.cols < MIN_DIMENSION ||
      surface.rows < MIN_DIMENSION
    ) {
      // Surface not initialized (for example a zero-sized container in a
      // test or before layout): use the PTY default rather than 1x1.
      return { ...FALLBACK_SIZE }
    }
    const candidate: TerminalSize = {
      cols: clampDimension(surface.cols, FALLBACK_SIZE.cols),
      rows: clampDimension(surface.rows, FALLBACK_SIZE.rows),
    }
    return isValidSize(candidate) ? candidate : { ...FALLBACK_SIZE }
  }

  private reconcileSizeAfterAttach(sent: TerminalSize): void {
    const latest = this.currentSize()
    if (!sameSize(latest, sent)) {
      // A resize arrived while attach was in flight (and was correctly
      // ignored because the pair was not ready). Schedule the debounced
      // resize once the pair is usable so the PTY ends up at the latest size.
      this.handleResize(latest)
    }
  }

  // --- Output ---------------------------------------------------------------

  private applyOutputFrame(
    frame: RendererIncomingFrame,
    output: RendererStreamHandle,
  ): void | Promise<void> {
    if (
      this.output !== output ||
      this.surface === undefined ||
      this.ended ||
      this.failed
    ) {
      // A detached/stale stream may still have an in-flight callback; detach
      // happens synchronously before a replacement pair is bound, so this is
      // only a safety net. Do not acknowledge anything for a stale stream or
      // write after the terminal ended.
      return
    }
    const surface = this.surface
    switch (frame.mode) {
      case 'reset':
      case 'snapshot':
        // snapshot is accepted only as a full replacement after clearing the
        // local surface; the server falls back to reset when unavailable.
        return (async () => {
          await surface.clear()
          if (frame.payload.byteLength > 0) {
            await surface.write(frame.payload)
          }
        })()
      case 'delta':
        return surface.write(frame.payload)
      case 'end':
        // The pty.exit JSON is metadata, not terminal output. Resolve so the
        // connection can acknowledge the end frame; onEnded runs afterwards.
        return
      default:
        throw new Error(`unsupported output frame mode ${String(frame.mode)}`)
    }
  }

  private handleOutputEnded(
    end: RendererEndInfo,
    output: RendererStreamHandle,
  ): void {
    if (this.output !== output) return
    if (this.ended) return
    this.ended = true
    this.ready = false
    this.recovering = false
    this.failed = false
    this.cancelResizeTimer()
    this.invalidateInputQueue()

    const input = this.input
    this.input = undefined
    if (input !== undefined) {
      // Stop accepting input for a finished instance. The output stream has
      // already ended server-side; its cleanup happens at unmount.
      void Promise.allSettled(this.beginDetach(input))
    }

    this.setStatus(describeEnd(end))
  }

  private handleInputEnded(
    _end: RendererEndInfo,
    input: RendererStreamHandle,
  ): void {
    if (this.input !== input) return
    this.input = undefined
    this.invalidateInputQueue()
    if (!this.ended && !this.failed && !this.recovering && this.ready) {
      this.setStatus('终端输入已关闭')
    }
  }

  // --- Expiry / recovery ----------------------------------------------------

  private handleExpired(
    _error: ProtoError,
    stream: RendererStreamHandle,
  ): void {
    if (!this.mounted) return
    const ctx = this.ctx
    const surface = this.surface
    if (ctx === undefined || surface === undefined) return
    if (this.ended || this.failed) return
    if (stream !== this.output && stream !== this.input) return

    if (this.capability === 'hostterm.v1') {
      // A host mux attachment is not recreated automatically: the host session
      // may still exist, but the contract requires the user to choose it again
      // from the instance/session panel.
      this.expired = true
      this.ready = false
      this.failed = true
      this.recovering = false
      this.cancelResizeTimer()
      this.invalidateInputQueue()
      const oldOutput = this.output
      const oldInput = this.input
      this.output = undefined
      this.input = undefined
      void Promise.allSettled(this.beginDetach(oldOutput, oldInput))
      this.setStatus('主机会话附着已断开，请关闭视图后从实例面板重新打开')
      return
    }

    // P0 has one input/output pair. The first expired callback invalidates
    // both streams immediately (synchronously detaching the sibling before
    // the second possible callback arrives), so exactly one new attach runs.
    this.expired = true
    this.recovering = true
    this.ready = false
    this.cancelResizeTimer()
    this.invalidateInputQueue()
    this.setStatus(RECOVERING_STATUS)

    const oldOutput = this.output
    const oldInput = this.input
    this.output = undefined
    this.input = undefined
    // Detach calls update the connection's local stream state synchronously.
    // Their network round-trip must not delay the replacement attach, and a
    // slow/failed detach must not prevent recovery.
    void Promise.allSettled(this.beginDetach(oldOutput, oldInput))

    void this.recoverPair(ctx, surface)
  }

  private async recoverPair(
    ctx: RendererContext,
    surface: TerminalSurface,
  ): Promise<void> {
    try {
      if (!this.isCurrentMount(ctx, surface) || this.ended || this.failed) return

      const size = this.currentSize()
      let outcome: RendererRequestOutcome
      try {
        outcome = await ctx.request(
          this.capability,
          'attach',
          this.attachInit(size),
        )
      } catch (error) {
        if (!this.isCurrentMount(ctx, surface) || this.ended || this.failed) {
          return
        }
        this.handleRecoveryFailure(error)
        return
      }

      if (!this.isCurrentMount(ctx, surface) || this.ended || this.failed) {
        // Closed or ended while the replacement attach was in flight.
        await this.detachOutcome(outcome)
        return
      }

      const output = outcome?.streams?.output
      const input = outcome?.streams?.input
      if (output === undefined || input === undefined) {
        await this.detachOutcome(outcome)
        if (this.isCurrentMount(ctx, surface) && !this.ended && !this.failed) {
          this.handleRecoveryFailure(
            new Error('pty.v1/attach did not return output/input streams'),
          )
        }
        return
      }

      this.output = output
      this.input = input
      this.lastResizeSize = size

      // Clear the single-flight flag just before binding so an immediate
      // expiry of the replacement pair can start the next recovery instead
      // of being swallowed. `ready` stays false until binding completes.
      this.recovering = false
      this.bindStreams(output, input)

      if (
        this.ended ||
        this.failed ||
        this.recovering ||
        this.output !== output ||
        this.input !== input ||
        !this.isCurrentMount(ctx, surface)
      ) {
        return
      }

      this.expired = false
      this.ready = true
      this.setStatus('')
      this.reconcileSizeAfterAttach(size)
    } catch {
      // Recovery must never leak an unhandled rejection into the connection
      // callbacks. Any reported failure path above already set a state.
      if (this.isCurrentMount(ctx, surface) && !this.ended && !this.failed) {
        this.handleRecoveryFailure(new Error('terminal recovery failed'))
      }
    }
  }

  private handleRecoveryFailure(error: unknown): void {
    this.ready = false
    this.recovering = false
    this.expired = true
    this.cancelResizeTimer()
    this.invalidateInputQueue()
    const code = errorCode(error)
    if (code === 'instance.stopped') {
      this.ended = true
      this.failed = false
      this.setStatus(`终端已结束（${formatError(error)}）`)
      return
    }
    if (code === 'instance.not_found') {
      this.ended = true
      this.failed = false
      this.setStatus(`终端已失效（${formatError(error)}）`)
      return
    }
    this.ended = false
    this.failed = true
    if (code === 'capability.unavailable') {
      this.setStatus(`终端能力暂不可用（${formatError(error)}）`)
      return
    }
    this.setStatus(`终端恢复失败：${formatError(error)}`)
  }

  // --- Input ----------------------------------------------------------------

  private canSendInput(): boolean {
    return (
      this.mounted &&
      this.ctx !== undefined &&
      this.input !== undefined &&
      this.ready &&
      !this.expired &&
      !this.ended &&
      !this.failed &&
      !this.recovering &&
      this.ctx.connection.status === 'ready'
    )
  }

  private handleInput(data: string): void {
    if (typeof data !== 'string' || data.length === 0) return
    const ctx = this.ctx
    const stream = this.input
    if (ctx === undefined || stream === undefined || !this.canSendInput()) {
      return
    }

    const bytes = this.encoder.encode(data)
    if (bytes.length === 0) return
    const maxPayload = maxPayloadOf(ctx)
    const epoch = this.inputEpoch
    for (
      let offset = 0;
      offset < bytes.length;
      offset += maxPayload
    ) {
      const end = Math.min(bytes.length, offset + maxPayload)
      this.inputQueue.push({
        stream,
        epoch,
        // Copy each chunk: xterm/connection may reuse the source buffer.
        payload: bytes.slice(offset, end),
      })
    }
    this.ensureInputPump()
  }

  private ensureInputPump(): void {
    if (this.inputPumping) return
    this.inputPumping = true
    const epoch = this.inputEpoch
    const run = this.pumpInput(epoch)
    const finish = (): void => {
      if (this.inputEpoch !== epoch) return
      this.inputPumping = false
      if (this.inputQueue.length > 0) this.ensureInputPump()
    }
    void run.then(finish, finish)
  }

  private async pumpInput(epoch: number): Promise<void> {
    while (this.inputEpoch === epoch) {
      const item = this.inputQueue.shift()
      if (item === undefined) return
      if (item.epoch !== epoch) continue
      if (!this.isSendableInput(item.stream)) continue
      try {
        await item.stream.write(item.payload)
      } catch (error) {
        if (this.canReportInputError(item.stream)) {
          this.setStatus(`输入发送失败：${formatError(error)}`)
        }
        // Do not keep retrying frames that belonged to this stream; an old
        // stream's unconfirmed input must never reach a replacement stream.
        this.inputQueue = this.inputQueue.filter(
          (queued) => queued.stream !== item.stream,
        )
      }
    }
  }

  private isSendableInput(stream: RendererStreamHandle): boolean {
    return (
      this.ctx !== undefined &&
      this.input === stream &&
      this.ready &&
      !this.expired &&
      !this.ended &&
      !this.failed &&
      !this.recovering &&
      this.ctx.connection.status === 'ready'
    )
  }

  private canReportInputError(stream: RendererStreamHandle): boolean {
    return (
      this.mounted &&
      this.input === stream &&
      !this.ended &&
      !this.failed &&
      !this.recovering
    )
  }

  private invalidateInputQueue(): void {
    this.inputQueue = []
    this.inputEpoch += 1
    this.inputPumping = false
  }

  // --- Resize ---------------------------------------------------------------

  private handleResize(size: TerminalSize): void {
    if (
      this.ctx === undefined ||
      this.surface === undefined ||
      !this.ready ||
      this.ended ||
      this.failed ||
      this.recovering ||
      this.ctx.connection.status !== 'ready'
    ) {
      return
    }
    if (!isValidSize(size)) return
    const next: TerminalSize = { cols: size.cols, rows: size.rows }
    if (
      this.lastResizeSize !== undefined &&
      sameSize(this.lastResizeSize, next)
    ) {
      // The latest local size already matches what attach/resize sent. Cancel
      // a pending debounce for an intermediate size.
      this.cancelResizeTimer()
      return
    }
    this.pendingResize = next
    if (this.resizeTimer !== undefined) clearTimeout(this.resizeTimer)
    this.resizeTimer = setTimeout(() => {
      this.resizeTimer = undefined
      const pending = this.pendingResize
      this.pendingResize = undefined
      if (pending === undefined) return
      void this.sendResize(pending)
    }, RESIZE_DEBOUNCE_MS)
  }

  private async sendResize(size: TerminalSize): Promise<void> {
    const ctx = this.ctx
    if (
      ctx === undefined ||
      !this.mounted ||
      !this.ready ||
      this.ended ||
      this.failed ||
      this.recovering ||
      ctx.connection.status !== 'ready'
    ) {
      return
    }
    if (!isValidSize(size)) return
    if (
      this.lastResizeSize !== undefined &&
      sameSize(this.lastResizeSize, size)
    ) {
      return
    }
    this.lastResizeSize = { cols: size.cols, rows: size.rows }
    try {
      await ctx.request(this.capability, 'resize', this.resizeInit(size))
    } catch (error) {
      if (
        !this.mounted ||
        this.ctx !== ctx ||
        this.ended ||
        this.failed ||
        this.recovering
      ) {
        return
      }
      this.setStatus(`终端尺寸调整失败：${formatError(error)}`)
    }
  }

  private cancelResizeTimer(): void {
    if (this.resizeTimer !== undefined) {
      clearTimeout(this.resizeTimer)
      this.resizeTimer = undefined
    }
    this.pendingResize = undefined
  }

  // --- Title / copy & paste -------------------------------------------------

  private handleTitle(title: string): void {
    const ctx = this.ctx
    if (ctx === undefined || !this.mounted) return
    const value =
      typeof title === 'string' && title.length > 0 ? title : DEFAULT_TITLE
    try {
      ctx.host.view.setTitle(ctx.viewId, value)
    } catch (error) {
      this.setStatus(`标题更新失败：${formatError(error)}`)
    }
  }

  private async copySelection(): Promise<void> {
    const surface = this.surface
    if (surface === undefined) return
    try {
      const selection = surface.getSelection?.() ?? ''
      if (selection.length === 0) {
        this.setStatus('没有可复制的文本')
        return
      }
      const ctx = this.ctx
      if (ctx === undefined) return
      await ctx.host.clipboard.writeText(selection)
      if (this.ctx !== undefined) this.setStatus('已复制')
    } catch (error) {
      this.setStatus(`复制失败：${formatError(error)}`)
    }
  }

  private async pasteClipboard(): Promise<void> {
    const ctx = this.ctx
    const surface = this.surface
    if (ctx === undefined || surface === undefined) return
    if (!this.canSendInput()) {
      if (this.recovering) this.setStatus(RECOVERING_STATUS)
      else if (this.ended) this.setStatus('终端已结束，无法粘贴')
      else if (this.failed) this.setStatus('终端不可用，无法粘贴')
      else if (ctx.connection.status !== 'ready') {
        this.setStatus('连接未就绪，无法粘贴')
      }
      return
    }
    try {
      const text = await ctx.host.clipboard.readText()
      if (text.length === 0) return
      // State may have changed while the browser permission prompt was open.
      if (this.ctx !== ctx || this.surface !== surface) return
      if (!this.canSendInput()) return
      if (typeof surface.paste === 'function') {
        surface.paste(text)
      } else {
        // Surfaces without xterm-style paste still go through the normal
        // input encoding/chunking path.
        this.handleInput(text)
      }
    } catch (error) {
      this.setStatus(`粘贴失败：${formatError(error)}`)
    }
  }

  // --- Local UI state -------------------------------------------------------

  private setStatus(text: string): void {
    if (this.dom !== undefined) {
      // Server text is only ever assigned as text, never interpreted as HTML.
      this.dom.status.textContent = text
    }
  }

  // --- Cleanup --------------------------------------------------------------

  private beginDetach(
    ...handles: Array<RendererStreamHandle | undefined>
  ): Promise<void>[] {
    const seen = new Set<RendererStreamHandle>()
    const pending: Promise<void>[] = []
    for (const handle of handles) {
      if (handle === undefined || seen.has(handle)) continue
      seen.add(handle)
      try {
        pending.push(Promise.resolve(handle.detach()))
      } catch (error) {
        pending.push(Promise.reject(error))
      }
    }
    return pending
  }

  private async detachOutcome(
    outcome: RendererRequestOutcome | undefined,
  ): Promise<void> {
    await Promise.allSettled(
      this.beginDetach(outcome?.streams?.output, outcome?.streams?.input),
    )
  }

  private async cleanup(): Promise<void> {
    const surface = this.surface
    const output = this.output
    const input = this.input
    const dom = this.dom
    const ctx = this.ctx
    const instanceId = this.instanceId
    const attachmentId = this.attachmentId
    const capability = this.capability

    this.mounted = false
    this.ctx = undefined
    this.surface = undefined
    this.output = undefined
    this.input = undefined
    this.dom = undefined
    this.instanceId = undefined
    this.target = undefined
    this.attachmentId = undefined
    this.ready = false
    this.ended = false
    this.expired = false
    this.recovering = false
    this.failed = false
    this.cancelResizeTimer()
    this.invalidateInputQueue()

    const detaches = this.beginDetach(output, input)
    // Host mux attachments must be released on the server; best-effort and
    // bounded so a disconnected client can still unmount.
    const releaseAttachment =
      capability === 'hostterm.v1' &&
      ctx !== undefined &&
      instanceId !== undefined &&
      instanceId !== '' &&
      attachmentId !== undefined
        ? Promise.resolve()
            .then(() =>
              ctx.request('hostterm.v1', 'detach', {
                instanceId,
                params: { attachmentId },
                timeoutMs: 2000,
              }),
            )
            .then(() => undefined)
            .catch(() => undefined)
        : Promise.resolve()
    try {
      await Promise.all([...detaches, releaseAttachment])
    } finally {
      if (surface !== undefined) {
        try {
          surface.dispose()
        } catch {
          // Best-effort: cleanup must remain idempotent.
        }
      }
      try {
        dom?.cleanup()
      } catch {
        // Best-effort DOM cleanup.
      }
    }
  }
}
