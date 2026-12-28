import type { RendererLifecycle, Unsubscribe } from '../renderers'

/**
 * Local visibility bus used as `RendererContext.lifecycle`. It is an
 * injectable event source so the Shell and tests can drive visibility; browser
 * document visibility/focus wiring can be attached by the application later.
 */
export class ViewLifecycleBus implements RendererLifecycle {
  private readonly listeners = new Set<(visible: boolean) => void>()
  private visible = true

  get current(): boolean {
    return this.visible
  }

  onVisibilityChange(fn: (visible: boolean) => void): Unsubscribe {
    this.listeners.add(fn)
    return () => {
      this.listeners.delete(fn)
    }
  }

  setVisible(visible: boolean): void {
    if (this.visible === visible) return
    this.visible = visible
    for (const fn of [...this.listeners]) {
      fn(visible)
    }
  }
}
