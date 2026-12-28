import type { Unsubscribe } from '../../renderers'

/**
 * Focus state for the Shell's local view world. Focus is owned entirely by
 * the client and is not persisted or sent to the server.
 */
export class FocusModel {
  private viewId?: string
  private readonly listeners = new Set<(viewId: string | undefined) => void>()

  constructor(initialViewId?: string) {
    this.viewId = initialViewId
  }

  get current(): string | undefined {
    return this.viewId
  }

  focus(viewId: string): void {
    if (this.viewId === viewId) return
    this.viewId = viewId
    this.emit()
  }

  clear(): void {
    if (this.viewId === undefined) return
    this.viewId = undefined
    this.emit()
  }

  onChange(fn: (viewId: string | undefined) => void): Unsubscribe {
    this.listeners.add(fn)
    return () => {
      this.listeners.delete(fn)
    }
  }

  private emit(): void {
    const current = this.viewId
    for (const fn of [...this.listeners]) {
      fn(current)
    }
  }
}
