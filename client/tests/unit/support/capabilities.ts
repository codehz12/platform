import { ClientError } from '../../../src/protocol/errors'
import { DEFAULT_LIMITS } from '../../../src/protocol/limits'
import type { Direction, ProtoError } from '../../../src/protocol/types'
import type {
  Connection,
  ConnectionState,
  RequestInit,
  RequestOutcome,
} from '../../../src/transport/connection'
import type { StreamHandle } from '../../../src/transport/stream'

export interface RecordedCall {
  capability: string
  op: string
  init?: RequestInit
}

type Step =
  | { readonly kind: 'outcome'; readonly outcome: RequestOutcome }
  | { readonly kind: 'error'; readonly error: unknown }

/**
 * Fake Connection that records every request and hands back pre-scripted
 * outcomes or rejections. It is not the real connection; it lets capability
 * tests assert the exact envelope and that each method calls `request` once.
 */
export class ScriptedConnection implements Connection {
  readonly sessionId = 'session-test'
  readonly limits = DEFAULT_LIMITS
  capabilities: readonly string[] = []
  role?: string
  accessMode?: string
  /**
   * When true, an unscripted P1 `platform.v1/workspaces.list` behaves like a
   * P0 server (capability.unsupported) without consuming queued steps or
   * recording a call. Shell tests enable this by default so legacy P0 request
   * assertions stay meaningful; P1 tests turn it off and queue real outcomes.
   */
  p0WorkspaceFallback = false
  /** Same P0 compatibility shim for the optional extensions.list op. */
  p0ExtensionFallback = false
  readonly calls: RecordedCall[] = []
  private state: ConnectionState = 'ready'
  private readonly statusListeners = new Set<
    (state: ConnectionState, error?: ProtoError) => void
  >()
  private readonly steps: Step[] = []

  get status(): ConnectionState {
    return this.state
  }

  /** Number of subscribed status listeners (unsubscribe assertions). */
  get listenerCount(): number {
    return this.statusListeners.size
  }

  /** Test seam: drive connection status transitions like the real layer. */
  emit(state: ConnectionState, error?: ProtoError): void {
    this.state = state
    for (const listener of [...this.statusListeners]) listener(state, error)
  }

  enqueueOutcome(outcome: RequestOutcome): this {
    this.steps.push({ kind: 'outcome', outcome })
    return this
  }

  enqueueError(error: unknown): this {
    this.steps.push({ kind: 'error', error })
    return this
  }

  onStatusChange(
    fn: (s: ConnectionState, err?: ProtoError) => void,
  ): () => void {
    this.statusListeners.add(fn)
    return () => {
      this.statusListeners.delete(fn)
    }
  }

  async request(
    capability: string,
    op: string,
    init?: RequestInit,
  ): Promise<RequestOutcome> {
    if (this.p0WorkspaceFallback && capability === 'platform.v1' && op === 'workspaces.list') {
      throw new ClientError(
        'capability.unsupported',
        'workspaces list is not supported by this P0 server',
        false,
      )
    }
    if (this.p0ExtensionFallback && capability === 'platform.v1' && op === 'extensions.list') {
      throw new ClientError(
        'capability.unsupported',
        'extensions list is not supported by this P0 server',
        false,
      )
    }
    this.calls.push(init === undefined ? { capability, op } : { capability, op, init })
    const step = this.steps.shift()
    if (step === undefined) {
      throw new Error(`unexpected request ${capability}/${op}`)
    }
    if (step.kind === 'error') throw step.error
    return step.outcome
  }
}

/** Minimal structurally valid StreamHandle for capability tests. */
export function createFakeStream(
  id: string,
  direction: Direction,
  content: string,
): StreamHandle {
  return {
    id,
    direction,
    content,
    state: 'open',
    onFrame: () => undefined,
    onEnded: () => undefined,
    onExpired: () => undefined,
    onAck: () => undefined,
    write: async () => undefined,
    end: async () => undefined,
    drain: async () => undefined,
    detach: async () => undefined,
  }
}

/** Capture a promise rejection without relying on error instances. */
export async function rejectionOf(run: () => Promise<unknown>): Promise<unknown> {
  try {
    await run()
  } catch (error) {
    return error
  }
  throw new Error('expected operation to reject')
}
