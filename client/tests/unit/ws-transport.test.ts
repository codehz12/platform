import { afterEach, describe, expect, it, vi } from 'vitest'
import { CLIENT_ERROR_CODES, ClientError } from '../../src/protocol/errors'
import { WebSocketTransport } from '../../src/transport/ws-transport'

type Listener = (event: unknown) => void

class FakeWebSocket {
  static instances: FakeWebSocket[] = []
  readonly url: string
  readyState = 0
  binaryType = 'blob'
  sent: unknown[] = []
  closed: Array<{ code: number; reason: string }> = []
  throwOnSend: Error | undefined
  private readonly listeners = new Map<string, Set<Listener>>()

  constructor(url: string) {
    this.url = url
    FakeWebSocket.instances.push(this)
  }

  addEventListener(type: string, listener: Listener): void {
    const set = this.listeners.get(type) ?? new Set<Listener>()
    set.add(listener)
    this.listeners.set(type, set)
  }

  removeEventListener(type: string, listener: Listener): void {
    this.listeners.get(type)?.delete(listener)
  }

  send(data: unknown): void {
    if (this.throwOnSend !== undefined) throw this.throwOnSend
    this.sent.push(data)
  }

  close(code = 1000, reason = ''): void {
    this.closed.push({ code, reason })
    this.readyState = 3
  }

  emit(type: string, event: unknown): void {
    for (const listener of [...(this.listeners.get(type) ?? [])]) listener(event)
  }

  emitOpen(): void {
    this.readyState = 1
    this.emit('open', {})
  }

  emitMessage(data: unknown): void {
    this.emit('message', { data })
  }

  emitClose(code: number, reason: string): void {
    this.emit('close', { code, reason })
  }

  emitError(error: unknown): void {
    this.emit('error', error)
  }
}

function installFakeWebSocket(): void {
  FakeWebSocket.instances = []
  vi.stubGlobal('WebSocket', FakeWebSocket as unknown as typeof WebSocket)
}

function latestSocket(): FakeWebSocket {
  const socket = FakeWebSocket.instances.at(-1)
  if (socket === undefined) throw new Error('no fake WebSocket was constructed')
  return socket
}

describe('WebSocketTransport', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('opens the browser WebSocket with binaryType=arraybuffer', () => {
    installFakeWebSocket()
    const transport = new WebSocketTransport('wss://example.test/ws')
    const socket = latestSocket()
    expect(transport.url).toBe('wss://example.test/ws')
    expect(socket.url).toBe('wss://example.test/ws')
    expect(socket.binaryType).toBe('arraybuffer')
  })

  it('throws explicitly when WebSocket is unavailable (no plaintext fallback)', () => {
    vi.stubGlobal('WebSocket', undefined)
    expect(() => new WebSocketTransport('wss://example.test/ws')).toThrow(/WebSocket/)
  })

  it('delivers open/message/close/error events and unsubscribes each listener', () => {
    installFakeWebSocket()
    const transport = new WebSocketTransport('wss://example.test/ws')
    const socket = latestSocket()
    const events: unknown[] = []
    const offOpen = transport.onOpen(() => events.push('open'))
    const offMessage = transport.onMessage((data) => events.push(data))
    const offClose = transport.onClose((code, reason) => events.push([code, reason]))
    const offError = transport.onError((error) => events.push(error))

    socket.emitOpen()
    socket.emitMessage('text')
    const arrayBuffer = new Uint8Array([1, 2, 3]).buffer
    socket.emitMessage(arrayBuffer)
    socket.emitMessage(new Uint8Array([9, 8]))
    const closeEvent = { code: 4401, reason: 'auth.failed' }
    socket.emitClose(4401, 'auth.failed')
    const error = new Error('boom')
    socket.emitError(error)

    expect(events[0]).toBe('open')
    expect(events[1]).toBe('text')
    expect(events[2]).toEqual(new Uint8Array([1, 2, 3]))
    expect(events[3]).toEqual(new Uint8Array([9, 8]))
    expect(events[4]).toEqual([4401, 'auth.failed'])
    expect(events[5]).toBe(error)

    events.length = 0
    offOpen()
    offMessage()
    offClose()
    offError()
    socket.emitOpen()
    socket.emitMessage('after-unsubscribe')
    socket.emitClose(1000, '')
    socket.emitError(new Error('after-unsubscribe'))
    expect(events).toEqual([])
    void closeEvent
  })

  it('sends binary frames only while open and propagates send errors', () => {
    installFakeWebSocket()
    const transport = new WebSocketTransport('wss://example.test/ws')
    const socket = latestSocket()
    const frame = new Uint8Array([0, 255])

    expect(() => transport.send(frame)).toThrow(ClientError)
    try {
      transport.send(frame)
    } catch (error) {
      expect((error as ClientError).code).toBe(CLIENT_ERROR_CODES.notConnected)
    }

    socket.emitOpen()
    transport.send(frame)
    expect(socket.sent).toEqual([frame])

    socket.throwOnSend = new Error('send failed')
    expect(() => transport.send(frame)).toThrow('send failed')
  })

  it('maps close code/reason and ignores close calls once closing/closed', () => {
    installFakeWebSocket()
    const transport = new WebSocketTransport('wss://example.test/ws')
    const socket = latestSocket()
    socket.emitOpen()
    transport.close(4400, 'protocol.bad_frame')
    expect(socket.closed).toEqual([{ code: 4400, reason: 'protocol.bad_frame' }])

    transport.close()
    transport.close()
    expect(socket.closed).toHaveLength(1)
  })
})
