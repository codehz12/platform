import type { AuthClient, AuthState } from '../../../src/auth'
import { BrowserHostAPI, type HostAPI } from '../../../src/host'
import { DEFAULT_LIMITS } from '../../../src/protocol/limits'
import type { ProtoError } from '../../../src/protocol/types'
import type { Renderer, RendererContext, ViewBinding } from '../../../src/renderers'
import type {
  Connection,
  ConnectionState,
  RequestInit,
  RequestOutcome,
} from '../../../src/transport'

export interface RecordedRequest {
  capability: string
  op: string
  init: RequestInit | undefined
}

/**
 * Test double for Connection: records requests and returns an empty outcome.
 * It is not the real connection (round 1's createConnection is not started).
 */
export function createRecordingConnection(): {
  connection: Connection
  requests: RecordedRequest[]
} {
  const requests: RecordedRequest[] = []
  const connection: Connection = {
    status: 'ready',
    sessionId: 'session-test',
    limits: DEFAULT_LIMITS,
    onStatusChange: () => () => {},
    request: async (capability, op, init) => {
      requests.push({ capability, op, init })
      return { result: { ok: true }, streams: {} }
    },
  }
  return { connection, requests }
}

export function createTestHost(): HostAPI {
  return new BrowserHostAPI({ onSetTitle: () => {} })
}

export interface RecordingRendererMount {
  container: HTMLElement
  ctx: RendererContext
  binding: ViewBinding
}

export class RecordingRenderer implements Renderer {
  readonly id = 'terminal' as const
  mountArgs?: RecordingRendererMount
  unmountCalls = 0

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    binding: ViewBinding,
  ): Promise<void> {
    this.mountArgs = { container, ctx, binding }
  }

  async unmount(): Promise<void> {
    this.unmountCalls += 1
  }
}


/** Minimal auth double: records calls and lets tests drive state/failures. */
export class FakeAuthClient implements AuthClient {
  stateValue: AuthState = 'unpaired'
  deviceId: string | undefined
  initializeCalls = 0
  pairCalls = 0
  pairArgs: Array<[string, string]> = []
  invalidateCalls = 0
  ensureTokenCalls = 0
  onInitialize?: () => void | Promise<void>
  onPair?: (code: string, deviceName: string) => void | Promise<void>

  readDeviceId(): string | undefined {
    return this.deviceId
  }

  async initialize(): Promise<void> {
    this.initializeCalls += 1
    await this.onInitialize?.()
  }

  async pair(code: string, deviceName: string): Promise<void> {
    this.pairCalls += 1
    this.pairArgs.push([code, deviceName])
    if (this.onPair) {
      await this.onPair(code, deviceName)
    } else {
      this.stateValue = 'ready'
    }
  }

  async ensureToken(): Promise<{ token: string; expiresAtMs: number }> {
    this.ensureTokenCalls += 1
    return { token: 'test-token', expiresAtMs: Number.MAX_SAFE_INTEGER }
  }

  invalidateToken(): void {
    this.invalidateCalls += 1
  }

  state(): AuthState {
    return this.stateValue
  }

  setState(state: AuthState): void {
    this.stateValue = state
  }
}

/**
 * Connection double for Shell/UI/startup tests. Tests drive the status state
 * with emit(); connect/close are counted and listeners can be inspected for
 * unsubscribe assertions.
 */
export class FakeConnection implements Connection {
  status: ConnectionState = 'disconnected'
  role?: string
  accessMode?: string
  sessionId = 'session-test'
  limits = DEFAULT_LIMITS
  connectCalls = 0
  closeCalls = 0
  private readonly statusListeners = new Set<
    (state: ConnectionState, error?: ProtoError) => void
  >()

  get listenerCount(): number {
    return this.statusListeners.size
  }

  onStatusChange(
    fn: (state: ConnectionState, error?: ProtoError) => void,
  ): () => void {
    this.statusListeners.add(fn)
    return () => {
      this.statusListeners.delete(fn)
    }
  }

  connect(): void {
    this.connectCalls += 1
  }

  close(): void {
    this.closeCalls += 1
    this.emit('disconnected')
  }

  emit(state: ConnectionState, error?: ProtoError): void {
    this.status = state
    for (const fn of [...this.statusListeners]) fn(state, error)
  }

  async request(
    capability: string,
    op: string,
    _init?: RequestInit,
  ): Promise<RequestOutcome> {
    throw new Error(`FakeConnection.request is not scripted: ${capability}/${op}`)
  }
}
