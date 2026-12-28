import './xterm-runtime'
import { FitAddon } from '@xterm/addon-fit'
import { Terminal } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'

/** Terminal geometry in character cells (PTY range 1..1000). */
export interface TerminalSize {
  cols: number
  rows: number
}

/**
 * Terminal emulation surface. In the browser this wraps xterm.js and the
 * container/fit logic; tests drive TerminalRenderer with a fake surface.
 */
export interface TerminalSurface {
  readonly cols: number
  readonly rows: number
  /**
   * Applies PTY output bytes. The returned promise must only resolve after the
   * emulator has applied the bytes (xterm.js write callback) — that is the
   * acknowledgement boundary for the output stream.
   */
  write(data: Uint8Array): void | Promise<void>
  /** Clears the screen/scrollback; the surface stays usable for new output. */
  clear(): void | Promise<void>
  /** Destroys the emulator and removes its DOM/listeners. */
  dispose(): void
  onInput(handler: (data: string) => void): void
  onResize(handler: (size: TerminalSize) => void): void
  onTitle(handler: (title: string) => void): void
  focus(): void
  /**
   * Optional copy/paste fallbacks. They are optional so existing fakes and
   * future native surfaces do not have to implement them.
   */
  getSelection?(): string
  paste?(text: string): void
}

export type TerminalSurfaceFactory = (container: HTMLElement) => TerminalSurface

const MIN_DIMENSION = 1
const MAX_DIMENSION = 1000
const FALLBACK_COLS = 80
const FALLBACK_ROWS = 24

function clampDimension(value: number, fallback: number): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) return fallback
  return Math.min(MAX_DIMENSION, Math.max(MIN_DIMENSION, Math.floor(value)))
}

function normalizeSize(cols: number, rows: number): TerminalSize {
  return {
    cols: clampDimension(cols, FALLBACK_COLS),
    rows: clampDimension(rows, FALLBACK_ROWS),
  }
}

function sameSize(a: TerminalSize, b: TerminalSize): boolean {
  return a.cols === b.cols && a.rows === b.rows
}

/**
 * FitAddon proposes 2x1 for a zero-sized container instead of failing. Treat
 * an unlaid-out/hidden container (and the jsdom test environment, where all
 * measurements are zero) as unavailable so the xterm defaults (80x24) remain
 * the safe fallback.
 */
function hasUsableSize(container: HTMLElement): boolean {
  try {
    const rect = container.getBoundingClientRect?.()
    if (rect !== undefined && rect.width > 0 && rect.height > 0) return true
  } catch {
    // fall through to the client-* checks
  }
  try {
    const width = container.clientWidth
    const height = container.clientHeight
    return (
      typeof width === 'number' &&
      typeof height === 'number' &&
      width > 0 &&
      height > 0
    )
  } catch {
    return false
  }
}

/**
 * Real browser surface: xterm.js + FitAddon, with a ResizeObserver (or a
 * window-resize fallback) that re-fits when the container changes. Initial
 * dimensions are fit if the container has a real size; it otherwise keeps
 * xterm's 80x24 defaults and sends them through attach.
 */
export function createBrowserTerminalSurface(
  container: HTMLElement,
): TerminalSurface {
  const terminal = new Terminal()
  const fitAddon = new FitAddon()
  let disposed = false
  let inputHandler: ((data: string) => void) | undefined
  let resizeHandler: ((size: TerminalSize) => void) | undefined
  let titleHandler: ((title: string) => void) | undefined
  let lastEmittedSize: TerminalSize | undefined
  let initialResizeDelivered = false

  // Pending writes are settled only by xterm's write callback. Rejecting them
  // on dispose prevents a disposed emulator from looking like it applied data
  // (and avoids leaving an onFrame promise hanging forever).
  const pendingWrites = new Set<{
    resolve: () => void
    reject: (error: Error) => void
  }>()

  const emitResize = (rawCols: number, rawRows: number): void => {
    const size = normalizeSize(rawCols, rawRows)
    if (lastEmittedSize !== undefined && sameSize(lastEmittedSize, size)) {
      return
    }
    lastEmittedSize = size
    try {
      resizeHandler?.(size)
    } catch {
      // Surface listeners are renderer callbacks; a renderer bug must not
      // break xterm's own resize dispatch.
    }
  }

  const terminalDisposables: Array<{ dispose(): void }> = []
  terminalDisposables.push(
    terminal.onData((data) => {
      try {
        inputHandler?.(data)
      } catch {
        // Do not let a renderer callback break xterm's key/IME handling.
      }
    }),
  )
  terminalDisposables.push(
    terminal.onResize(({ cols, rows }) => {
      // xterm itself enforces its own minimum (2 cols / 1 row); clamp values
      // arriving from the emulator to the PTY contract range 1..1000.
      emitResize(cols, rows)
    }),
  )
  terminalDisposables.push(
    terminal.onTitleChange((title) => {
      try {
        titleHandler?.(title)
      } catch {
        // See above: renderer callback failures must not escape into xterm.
      }
    }),
  )

  const applyFit = (): void => {
    if (disposed) return
    if (!hasUsableSize(container)) return
    try {
      fitAddon.fit()
    } catch {
      // A container without measurable cell metrics (for example jsdom) is
      // allowed to keep the current xterm dimensions.
    }
    const fitted = normalizeSize(terminal.cols, terminal.rows)
    if (fitted.cols !== terminal.cols || fitted.rows !== terminal.rows) {
      try {
        terminal.resize(fitted.cols, fitted.rows)
      } catch {
        // keep the emitter's dimensions if xterm rejects the resize
      }
    }
  }

  const resizeObserverCtor =
    (container.ownerDocument?.defaultView as unknown as {
      ResizeObserver?: typeof ResizeObserver
    } | null)?.ResizeObserver ??
    (globalThis as unknown as { ResizeObserver?: typeof ResizeObserver })
      .ResizeObserver

  let resizeObserver: ResizeObserver | undefined
  const onWindowResize = (): void => {
    applyFit()
  }
  let windowResizeListenerAttached = false

  const removeWindowResizeListener = (): void => {
    if (!windowResizeListenerAttached) return
    windowResizeListenerAttached = false
    try {
      container.ownerDocument?.defaultView?.removeEventListener(
        'resize',
        onWindowResize,
      )
    } catch {
      // no-op: the window may already be gone
    }
  }

  try {
    // xterm requires its CSS to render the helper textarea and rows. The
    // import above lets Vite emit it with the application stylesheet.
    terminal.open(container)
    terminal.loadAddon(fitAddon)
    applyFit()

    if (typeof resizeObserverCtor === 'function') {
      try {
        resizeObserver = new resizeObserverCtor(() => {
          applyFit()
        })
        resizeObserver.observe(container)
      } catch {
        try {
          resizeObserver?.disconnect()
        } catch {
          // ignore a partially constructed observer
        }
        resizeObserver = undefined
      }
    }
    if (resizeObserver === undefined) {
      // Safe degradation when ResizeObserver is unavailable: listen to the
      // window resize event when a window exists. No observer and no window
      // simply means resize is driven by the caller's own fit logic.
      const view = container.ownerDocument?.defaultView
      if (view !== null && view !== undefined) {
        try {
          view.addEventListener('resize', onWindowResize)
          windowResizeListenerAttached = true
        } catch {
          // no-op: no usable event target
        }
      }
    }
  } catch (error) {
    // Opening failed after some xterm state was created: clean up so the
    // caller can fail the mount without leaking DOM/listeners.
    for (const disposable of terminalDisposables) {
      try {
        disposable.dispose()
      } catch {
        // no-op
      }
    }
    try {
      fitAddon.dispose()
    } catch {
      // no-op
    }
    const element = terminal.element
    try {
      terminal.dispose()
    } catch {
      // no-op
    }
    try {
      element?.remove()
    } catch {
      // no-op
    }
    removeWindowResizeListener()
    throw error
  }

  return {
    get cols(): number {
      return terminal.cols
    },
    get rows(): number {
      return terminal.rows
    },
    write(data: Uint8Array): Promise<void> {
      if (disposed) {
        return Promise.reject(new Error('terminal surface is disposed'))
      }
      return new Promise<void>((resolve, reject) => {
        const entry = { resolve, reject }
        pendingWrites.add(entry)
        try {
          terminal.write(data, () => {
            pendingWrites.delete(entry)
            resolve()
          })
        } catch (error) {
          pendingWrites.delete(entry)
          reject(error instanceof Error ? error : new Error(String(error)))
        }
      })
    },
    clear(): void {
      if (disposed) return
      // xterm's reset() performs a full RIS-equivalent reset (buffer,
      // scrollback, modes, cursor) and leaves the terminal writable.
      terminal.reset()
    },
    dispose(): void {
      if (disposed) return
      disposed = true
      inputHandler = undefined
      resizeHandler = undefined
      titleHandler = undefined
      for (const entry of pendingWrites) {
        entry.reject(new Error('terminal surface is disposed'))
      }
      pendingWrites.clear()
      for (const disposable of terminalDisposables) {
        try {
          disposable.dispose()
        } catch {
          // no-op
        }
      }
      terminalDisposables.length = 0
      try {
        resizeObserver?.disconnect()
      } catch {
        // no-op
      }
      resizeObserver = undefined
      removeWindowResizeListener()
      try {
        fitAddon.dispose()
      } catch {
        // no-op
      }
      const element = terminal.element
      try {
        terminal.dispose()
      } catch {
        // no-op
      }
      try {
        element?.remove()
      } catch {
        // no-op
      }
    },
    onInput(handler: (data: string) => void): void {
      if (disposed) return
      inputHandler = handler
    },
    onResize(handler: (size: TerminalSize) => void): void {
      if (disposed) return
      resizeHandler = handler
      if (!initialResizeDelivered) {
        // The renderer subscribes after mount's attach request. Deliver the
        // initial post-fit geometry once so callers can reconcile a changed
        // container without forcing FitAddon to emit a no-op resize.
        initialResizeDelivered = true
        const size = normalizeSize(terminal.cols, terminal.rows)
        lastEmittedSize = size
        try {
          handler(size)
        } catch {
          // see emitResize
        }
      }
    },
    onTitle(handler: (title: string) => void): void {
      if (disposed) return
      titleHandler = handler
    },
    focus(): void {
      if (disposed) return
      try {
        terminal.focus()
      } catch {
        // Focusing can fail if the element was detached by a parent; the
        // renderer remains usable.
      }
    },
    getSelection(): string {
      if (disposed) return ''
      try {
        return terminal.getSelection()
      } catch {
        return ''
      }
    },
    paste(text: string): void {
      if (disposed) return
      terminal.paste(text)
    },
  }
}
