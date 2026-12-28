import type {
  RendererConnection,
  RendererConnectionState,
  Unsubscribe,
} from '../../renderers'

/** User-visible labels for the connection states (design/client/shell.md). */
export function connectionStatusText(state: RendererConnectionState): string {
  switch (state) {
    case 'disconnected':
      return '已断开'
    case 'connecting':
      return '连接中'
    case 'authenticating':
      return '认证中'
    case 'ready':
      return '已连接'
    case 'reconnecting':
      return '重连中'
    case 'blocked':
      return '连接被阻止'
  }
}

/**
 * Connection status bar. It subscribes to the real connection status events
 * on mount and unsubscribes on unmount, so reconnects update the label and
 * tests can assert no listener is left behind.
 */
export class StatusBar {
  private readonly connection: RendererConnection
  private label?: HTMLElement
  private unsubscribe?: Unsubscribe

  constructor(connection: RendererConnection) {
    this.connection = connection
  }

  get state(): RendererConnectionState {
    return this.connection.status
  }

  mount(container: HTMLElement): void {
    const label = container.ownerDocument.createElement('span')
    label.className = 'connection-status'
    label.setAttribute('role', 'status')
    this.label = label
    this.render()
    container.replaceChildren(label)
    this.unsubscribe?.()
    this.unsubscribe = this.connection.onStatusChange(() => {
      this.render()
    })
  }

  refresh(): void {
    this.render()
  }

  private render(): void {
    if (!this.label) return
    const state = this.connection.status
    this.label.textContent = connectionStatusText(state)
    this.label.setAttribute('data-connection-state', state)
  }

  unmount(): void {
    this.unsubscribe?.()
    this.unsubscribe = undefined
    this.label?.remove()
    this.label = undefined
  }
}
