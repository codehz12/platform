export type LocalIdKind = 'view' | 'tab'

/**
 * Client-local ids for Views and Tabs. They are never sent to the server as
 * authority (viewId is only an opaque label); tests can inject deterministic
 * generators through Shell/LocalLayoutStore options instead.
 */
export function createLocalId(kind: LocalIdKind): string {
  const cryptoApi = globalThis.crypto
  if (cryptoApi && typeof cryptoApi.randomUUID === 'function') {
    return `${kind}-${cryptoApi.randomUUID()}`
  }
  return `${kind}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`
}
