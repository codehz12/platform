import type { ClientError } from '../protocol/errors'
import { hostErrorFrom, hostUnavailable } from './errors'

export interface ClipboardHost {
  readText(): Promise<string>
  writeText(text: string): Promise<void>
}

/** The subset of the Async Clipboard API the Host API uses. */
export interface ClipboardLike {
  readText?(): Promise<string> | string
  writeText?(text: string): Promise<void> | void
}

/** Minimal navigator shape; the real `Navigator` is structurally compatible. */
export interface NavigatorLike {
  readonly clipboard?: ClipboardLike | null
}

export interface BrowserClipboardOptions {
  /** Injectable navigator; when omitted `globalThis.navigator` is resolved lazily. */
  navigator?: NavigatorLike | null
  /** Injectable clipboard; takes precedence over `navigator.clipboard`. */
  clipboard?: ClipboardLike | null
}

/**
 * Browser adapter around `navigator.clipboard`.
 *
 * Clipboard access usually requires a secure context and a user gesture. A
 * missing API maps to `host.unavailable`; a browser refusal (for example
 * `NotAllowedError`/`SecurityError`) maps to `host.permission_denied`. The
 * copied text is never logged or included in an error.
 */
export class BrowserClipboard implements ClipboardHost {
  private readonly navigatorOverride: NavigatorLike | null | undefined
  private readonly clipboardOverride: ClipboardLike | null | undefined

  constructor(options: BrowserClipboardOptions = {}) {
    this.navigatorOverride = options.navigator
    this.clipboardOverride = options.clipboard
  }

  async readText(): Promise<string> {
    const operation = 'clipboard.readText'
    const clipboard = this.resolveClipboard(operation)
    const readText = clipboard.readText
    if (typeof readText !== 'function') {
      throw clipboardUnavailable(operation, 'clipboard.readText is not available')
    }

    let value: unknown
    try {
      value = await readText.call(clipboard)
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }
    if (typeof value !== 'string') {
      throw hostUnavailable('clipboard.readText returned a non-string value', {
        operation,
        reason: 'invalid_result',
      })
    }
    return value
  }

  async writeText(text: string): Promise<void> {
    const operation = 'clipboard.writeText'
    if (typeof text !== 'string') {
      throw hostUnavailable('clipboard.writeText requires a string', {
        operation,
        reason: 'invalid_text',
      })
    }
    const clipboard = this.resolveClipboard(operation)
    const writeText = clipboard.writeText
    if (typeof writeText !== 'function') {
      throw clipboardUnavailable(operation, 'clipboard.writeText is not available')
    }
    try {
      await writeText.call(clipboard, text)
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }
  }

  private resolveClipboard(operation: string): ClipboardLike {
    let candidate: unknown
    if (this.clipboardOverride !== undefined) {
      candidate = this.clipboardOverride
    } else {
      let navigator: unknown
      if (this.navigatorOverride !== undefined) {
        navigator = this.navigatorOverride
      } else {
        try {
          navigator = (globalThis as { navigator?: unknown }).navigator
        } catch (error) {
          throw hostErrorFrom(error, operation)
        }
      }
      if (typeof navigator !== 'object' || navigator === null) {
        throw clipboardUnavailable(operation, 'navigator is not available')
      }
      try {
        candidate = (navigator as { clipboard?: unknown }).clipboard
      } catch (error) {
        throw hostErrorFrom(error, operation)
      }
    }

    if (typeof candidate !== 'object' || candidate === null) {
      throw clipboardUnavailable(operation, 'navigator.clipboard is not available')
    }
    return candidate as ClipboardLike
  }
}

function clipboardUnavailable(operation: string, message: string): ClientError {
  return hostUnavailable(
    `${message}; a secure context and clipboard permission may be required`,
    { operation, reason: 'clipboard_unavailable' },
  )
}
