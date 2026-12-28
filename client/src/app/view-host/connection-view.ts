import type { Limits, ProtoError } from '../../protocol/types'
import type {
  RendererConnection,
  RendererConnectionState,
  Unsubscribe,
} from '../../renderers'
import type { Connection } from '../../transport/connection'

/**
 * Narrows a Connection to the read-only surface allowed in RendererContext.
 * request/sessionId (and therefore the socket/token) stay in the Shell.
 */
export class ConnectionView implements RendererConnection {
  private readonly connection: Connection

  constructor(connection: Connection) {
    this.connection = connection
  }

  get status(): RendererConnectionState {
    return this.connection.status
  }

  get limits(): Limits | undefined {
    return this.connection.limits
  }

  get capabilities(): readonly string[] | undefined {
    return this.connection.capabilities
  }

  onStatusChange(
    fn: (state: RendererConnectionState, error?: ProtoError) => void,
  ): Unsubscribe {
    return this.connection.onStatusChange((state, error) => fn(state, error))
  }
}
