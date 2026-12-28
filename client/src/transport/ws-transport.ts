import { CLIENT_ERROR_CODES, ClientError } from '../protocol/errors'

/**
 * Transport boundary around the single browser WebSocket. Only
 * transport/connection.ts is allowed to hold an instance.
 *
 * Text messages are surfaced as strings so the connection layer can reject
 * them as protocol errors (protocol only uses binary frames).
 */
export interface Transport {
  send(data: Uint8Array): void
  close(code?: number, reason?: string): void
  onOpen(fn: () => void): () => void
  onMessage(fn: (data: Uint8Array | string) => void): () => void
  onClose(fn: (code: number, reason: string) => void): () => void
  onError(fn: (error: unknown) => void): () => void
}

export type TransportFactory = (url: string) => Transport

const SOCKET_OPEN = 1
const SOCKET_CLOSING = 2
const SOCKET_CLOSED = 3

/**
 * Real browser WebSocket transport. It opens `new WebSocket(url)` in the
 * constructor, uses binary messages (Uint8Array in / ArrayBuffer out) and
 * never degrades to plaintext or another transport when WebSocket is not
 * available: constructing it throws an explicit error instead.
 */
export class WebSocketTransport implements Transport {
  readonly url: string
  private readonly socket: WebSocket
  private readonly openListeners = new Set<() => void>()
  private readonly messageListeners = new Set<(data: Uint8Array | string) => void>()
  private readonly closeListeners = new Set<(code: number, reason: string) => void>()
  private readonly errorListeners = new Set<(error: unknown) => void>()

  constructor(url: string) {
    const Ctor = (globalThis as { WebSocket?: typeof WebSocket }).WebSocket
    if (typeof Ctor !== 'function') {
      throw new Error(
        'WebSocket is not available in this environment; refusing to fall back to plaintext',
      )
    }
    this.url = url
    this.socket = new Ctor(url)
    // Binary protocol frames must arrive as ArrayBuffer, never Blob.
    this.socket.binaryType = 'arraybuffer'
    this.socket.addEventListener('open', () => {
      this.emitOpen()
    })
    this.socket.addEventListener('message', (event: MessageEvent<unknown>) => {
      this.handleMessage(event.data)
    })
    this.socket.addEventListener('close', (event: CloseEvent) => {
      this.emitClose(event.code, event.reason)
    })
    this.socket.addEventListener('error', (event: Event) => {
      this.emitError(event)
    })
  }

  send(data: Uint8Array): void {
    if (this.socket.readyState !== SOCKET_OPEN) {
      throw new ClientError(
        CLIENT_ERROR_CODES.notConnected,
        'WebSocket is not open; frame was not sent',
        true,
        { reason: 'socket_not_open', readyState: this.socket.readyState },
      )
    }
    // Let send failures propagate to the connection layer (never swallowed).
    this.socket.send(data)
  }

  close(code = 1000, reason = ''): void {
    if (
      this.socket.readyState === SOCKET_CLOSING ||
      this.socket.readyState === SOCKET_CLOSED
    ) {
      return
    }
    this.socket.close(code, reason)
  }

  onOpen(fn: () => void): () => void {
    this.openListeners.add(fn)
    return () => {
      this.openListeners.delete(fn)
    }
  }

  onMessage(fn: (data: Uint8Array | string) => void): () => void {
    this.messageListeners.add(fn)
    return () => {
      this.messageListeners.delete(fn)
    }
  }

  onClose(fn: (code: number, reason: string) => void): () => void {
    this.closeListeners.add(fn)
    return () => {
      this.closeListeners.delete(fn)
    }
  }

  onError(fn: (error: unknown) => void): () => void {
    this.errorListeners.add(fn)
    return () => {
      this.errorListeners.delete(fn)
    }
  }

  private handleMessage(data: unknown): void {
    if (typeof data === 'string') {
      this.emitMessage(data)
      return
    }
    if (data instanceof ArrayBuffer) {
      this.emitMessage(new Uint8Array(data))
      return
    }
    if (ArrayBuffer.isView(data)) {
      const view = data as ArrayBufferView
      this.emitMessage(new Uint8Array(view.buffer, view.byteOffset, view.byteLength))
      return
    }
    if (typeof Blob !== 'undefined' && data instanceof Blob) {
      // `binaryType = 'arraybuffer'` should prevent this, but handle it
      // rather than dropping a frame if a runtime still delivers a Blob.
      void data.arrayBuffer().then(
        (buffer) => {
          this.emitMessage(new Uint8Array(buffer))
        },
        (error: unknown) => {
          this.emitError(error)
        },
      )
      return
    }
    this.emitError(new Error('WebSocket message has an unsupported data type'))
  }

  private emitOpen(): void {
    for (const fn of [...this.openListeners]) fn()
  }

  private emitMessage(data: Uint8Array | string): void {
    for (const fn of [...this.messageListeners]) fn(data)
  }

  private emitClose(code: number, reason: string): void {
    for (const fn of [...this.closeListeners]) fn(code, reason)
  }

  private emitError(error: unknown): void {
    for (const fn of [...this.errorListeners]) fn(error)
  }
}

export const createWebSocketTransport: TransportFactory = (url) => new WebSocketTransport(url)
