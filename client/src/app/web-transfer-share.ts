import type { WebTransferShare } from '../renderers/types'

/**
 * Share-target URL handling for the PWA (design/client/web-transfer-v2.md §2).
 *
 * The native Android shell loads `https://<origin>/#web-download=<encoded-url>`
 * for an `ACTION_SEND` text intent. The fragment is never sent to the server,
 * so the URL is read only from `location.hash`, removed with
 * `history.replaceState` before any UI work, and kept in memory until a File
 * View is ready to prefill the `从网页取回` panel. Nothing here logs or
 * persists the URL, and other fragment members (notably `#pair=`) are kept
 * intact so the pairing flow keeps working.
 */

export const WEB_DOWNLOAD_FRAGMENT_PARAM = 'web-download'

export interface WebTransferFragmentLocation {
  pathname: string
  search: string
  hash: string
}

export interface WebTransferFragmentHistory {
  state?: unknown
  replaceState(data: unknown, unused: string, url?: string | URL | null): void
}

export interface WebTransferFragmentTarget {
  location: WebTransferFragmentLocation
  history: WebTransferFragmentHistory
}

export interface WebDownloadFragment {
  /** A valid http/https URL from the fragment, when present. */
  readonly url?: string
  /** The fragment after removing every `web-download` member. */
  readonly hash: string
  /** True when the input fragment contained a `web-download` member. */
  readonly changed: boolean
}

/** Accept only absolute http/https URLs; returns the trimmed original text. */
export function parseWebTransferUrl(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined
  const trimmed = value.trim()
  if (trimmed.length === 0) return undefined
  let parsed: URL
  try {
    parsed = new URL(trimmed)
  } catch {
    return undefined
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return undefined
  if (parsed.hostname.length === 0) return undefined
  return trimmed
}

function decodeFragmentPart(raw: string): string | undefined {
  try {
    return decodeURIComponent(raw)
  } catch {
    return undefined
  }
}

/**
 * Parse and strip `web-download` from a fragment. Both the URL and the
 * remaining fragment are returned so the caller can clear precisely the share
 * member without disturbing `#pair=...` or other members.
 */
export function extractWebDownloadFragment(hash: string): WebDownloadFragment {
  if (typeof hash !== 'string' || !hash.startsWith('#')) {
    return { hash: typeof hash === 'string' ? hash : '', changed: false }
  }
  const body = hash.slice(1)
  if (body.length === 0) return { hash, changed: false }

  const remaining: string[] = []
  let url: string | undefined
  let changed = false
  for (const part of body.split('&')) {
    const separator = part.indexOf('=')
    if (part === WEB_DOWNLOAD_FRAGMENT_PARAM) {
      // A malformed member is still cleared; it can never become a pending URL.
      changed = true
      continue
    }
    let key: string | undefined
    if (separator > 0) key = decodeFragmentPart(part.slice(0, separator))
    if (key !== WEB_DOWNLOAD_FRAGMENT_PARAM) {
      remaining.push(part)
      continue
    }
    changed = true
    if (url !== undefined || separator < 0) continue
    const decoded =
      separator >= 0 ? decodeFragmentPart(part.slice(separator + 1)) : undefined
    if (decoded !== undefined) url = parseWebTransferUrl(decoded)
  }
  if (!changed) return { hash, changed: false }
  return {
    ...(url !== undefined ? { url } : {}),
    hash: remaining.length > 0 ? `#${remaining.join('&')}` : '',
    changed: true,
  }
}

/** Read a valid URL from a raw hash or location-like object without clearing. */
export function readWebDownloadFragment(
  source: string | { hash: string },
): string | undefined {
  const hash = typeof source === 'string' ? source : source?.hash
  return extractWebDownloadFragment(hash).url
}

/**
 * Read and clear the share URL from a window-like target. `replaceState` runs
 * whenever the share member was present, even for an invalid/non-http URL, so
 * it never lingers in the address bar/history. Returns undefined when there is
 * nothing valid to open.
 */
export function takeWebDownloadFragment(
  target: WebTransferFragmentTarget,
): string | undefined {
  const extracted = extractWebDownloadFragment(target.location.hash)
  if (!extracted.changed) return undefined
  try {
    target.history.replaceState(
      target.history.state,
      '',
      `${target.location.pathname}${target.location.search}${extracted.hash}`,
    )
  } catch {
    // Clearing the fragment is best-effort; the URL is still never logged.
  }
  return extracted.url
}

/**
 * In-memory pending share URL shared by startup/main and the File View, via
 * the Shell-created RendererContext. Implements the read-only surface exposed
 * to Renderers; main writes to it.
 */
export class WebTransferShareStore implements WebTransferShare {
  private pending: string | undefined

  /** Store a valid http/https URL; invalid values are ignored. */
  setPendingWebDownload(url: string): void {
    const valid = parseWebTransferUrl(url)
    if (valid === undefined) return
    this.pending = valid
  }

  peekWebDownload(): string | undefined {
    return this.pending
  }

  takeWebDownload(): string | undefined {
    const url = this.pending
    this.pending = undefined
    return url
  }

  clear(): void {
    this.pending = undefined
  }
}
