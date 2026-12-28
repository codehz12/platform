/**
 * Pairing-code URL fragment helpers (design/security/pairing.md).
 *
 * The CLI entry URL has the shape `https://<node>/#pair=<code>`. The code is
 * only ever read from the fragment — never from the query string — and is
 * removed from the address bar/history with history.replaceState before the
 * device is registered. Nothing here logs or persists the code.
 */

export const PAIRING_FRAGMENT_PARAM = 'pair'

export interface LocationLike {
  pathname: string
  search: string
  hash: string
}

export interface HistoryLike {
  state?: unknown
  replaceState(data: unknown, unused: string, url?: string | URL | null): void
}

export interface PairingFragmentTarget {
  location: LocationLike
  history: HistoryLike
}

/** Accepts either a raw `#...` hash or a location-like object. */
export type PairingFragmentSource = string | { hash: string }

/**
 * Extracts `<code>` from `#pair=<code>`. Only the fragment is inspected; the
 * query string is never consulted. Returns undefined for missing/empty codes,
 * other fragment members or malformed input.
 */
export function readPairingFragment(source: PairingFragmentSource): string | undefined {
  const hash = typeof source === 'string' ? source : source?.hash
  if (typeof hash !== 'string' || !hash.startsWith('#')) return undefined
  const fragment = hash.slice(1)
  if (fragment.length === 0) return undefined

  for (const part of fragment.split('&')) {
    const separator = part.indexOf('=')
    if (separator <= 0) continue
    let key: string
    try {
      key = decodeURIComponent(part.slice(0, separator))
    } catch {
      continue
    }
    if (key !== PAIRING_FRAGMENT_PARAM) continue
    const rawValue = part.slice(separator + 1)
    let value: string
    try {
      value = decodeURIComponent(rawValue)
    } catch {
      return undefined
    }
    if (value.length > 0) return value
  }
  return undefined
}

/** Alias with an explicit intent-revealing name. */
export function readPairingCode(source: PairingFragmentSource): string | undefined {
  return readPairingFragment(source)
}

/**
 * Removes the whole fragment via history.replaceState while preserving the
 * path and query string. The replacement URL never contains the pairing code.
 */
export function clearPairingFragment(
  history: Pick<History, 'replaceState'>,
  location: Pick<Location, 'pathname' | 'search'>,
  state?: unknown,
): void {
  history.replaceState(state, '', `${location.pathname}${location.search}`)
}

/**
 * Reads `#pair=...` from a window-like object and, when present, clears the
 * fragment immediately. Call this once at startup before any logging or
 * navigation, then pass the returned code to AuthClient.pair().
 */
export function takePairingFragment(target: PairingFragmentTarget): string | undefined {
  const code = readPairingFragment(target.location.hash)
  if (code === undefined) return undefined
  clearPairingFragment(target.history, target.location, target.history.state)
  return code
}

