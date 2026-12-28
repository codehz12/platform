/** Short-lived access token returned by `POST /api/auth/token`. */
export interface AuthToken {
  token: string
  expiresAtMs: number
}

/**
 * In-memory token cache. Tokens must not be written to localStorage,
 * sessionStorage, IndexedDB, URLs or logs (design/security/transport.md).
 * Expiry is intentionally not enforced here; AuthClient decides freshness.
 */
export interface TokenStore {
  get(): AuthToken | undefined
  set(token: AuthToken): void
  clear(): void
}

export class MemoryTokenStore implements TokenStore {
  private token: AuthToken | undefined

  get(): AuthToken | undefined {
    return this.token === undefined ? undefined : { ...this.token }
  }

  set(token: AuthToken): void {
    // Copy so a caller mutating its object cannot silently alter the cache.
    this.token = { token: token.token, expiresAtMs: token.expiresAtMs }
  }

  clear(): void {
    this.token = undefined
  }
}
