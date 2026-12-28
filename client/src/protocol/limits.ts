import type { Limits } from './types'

/**
 * Protocol defaults from design/protocol/README.md §9. At runtime the values
 * in effect are the ones announced by `welcome.limits`, never hardcoded from
 * here.
 */
export const DEFAULT_LIMITS: Limits = {
  maxHeader: 64 * 1024,
  maxPayload: 64 * 1024,
  streamWindow: 256 * 1024,
  heartbeatIntervalMs: 30_000,
  heartbeatTimeoutMs: 10_000,
}
