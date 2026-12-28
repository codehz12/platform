import { ClientError } from '../protocol/errors'

/**
 * Local error codes for the browser Host API adapters
 * (design/client/host-api.md). Browser permission/policy failures are
 * reported explicitly; Renderers must show the failure rather than pretend the
 * operation succeeded.
 */
export const HOST_ERROR_CODES = {
  /** The browser API is missing, blocked by the environment, or failed. */
  unavailable: 'host.unavailable',
  /** The browser rejected the operation because permission was not granted. */
  permissionDenied: 'host.permission_denied',
} as const

export type HostErrorCode = (typeof HOST_ERROR_CODES)[keyof typeof HOST_ERROR_CODES]

const PERMISSION_ERROR_NAMES = new Set([
  'NotAllowedError',
  'SecurityError',
  'PermissionDeniedError',
])

/** Returns an error's `name` without depending on it being an `Error` instance. */
export function errorNameOf(error: unknown): string | undefined {
  if (error instanceof Error && error.name.length > 0) return error.name
  if (typeof error === 'object' && error !== null) {
    const name = (error as { name?: unknown }).name
    if (typeof name === 'string' && name.length > 0) return name
  }
  return undefined
}

/** True for DOM exceptions that represent a denied browser capability. */
export function isHostPermissionError(error: unknown): boolean {
  const name = errorNameOf(error)
  if (name !== undefined && PERMISSION_ERROR_NAMES.has(name)) return true
  if (error instanceof Error && /permission|denied|not allowed/i.test(error.message)) {
    return true
  }
  return false
}

/** True when localStorage refused a write because the origin quota is full. */
export function isHostQuotaError(error: unknown): boolean {
  const name = errorNameOf(error)
  return name === 'QuotaExceededError' || name === 'NS_ERROR_DOM_QUOTA_REACHED'
}

/** Attach the original thrown value as `cause` without leaking it in the message. */
function withCause(error: ClientError, cause: unknown): ClientError {
  if (cause !== undefined) {
    try {
      ;(error as Error & { cause?: unknown }).cause = cause
    } catch {
      // A frozen error would only lose the diagnostic cause, not the failure.
    }
  }
  return error
}

/** Build a `host.unavailable` error. Never put user content in `details`. */
export function hostUnavailable(
  message: string,
  details?: Record<string, unknown>,
  cause?: unknown,
): ClientError {
  return withCause(
    new ClientError(HOST_ERROR_CODES.unavailable, message, false, details),
    cause,
  )
}

/** Build a `host.permission_denied` error. */
export function hostPermissionDenied(
  message: string,
  details?: Record<string, unknown>,
  cause?: unknown,
): ClientError {
  return withCause(
    new ClientError(HOST_ERROR_CODES.permissionDenied, message, false, details),
    cause,
  )
}

/**
 * Map an unknown browser API failure to an explicit Host API ClientError.
 * Only the operation name and the error's `name` are exposed; the original
 * message is kept only as `cause` because DOM errors may echo user data.
 */
export function hostErrorFrom(error: unknown, operation: string): ClientError {
  if (error instanceof ClientError) return error
  const name = errorNameOf(error)
  const details: Record<string, unknown> = {
    operation,
    reason: isHostPermissionError(error) ? 'permission_denied' : 'browser_error',
  }
  if (name !== undefined) details.errorName = name
  if (isHostPermissionError(error)) {
    return hostPermissionDenied(`${operation} was denied by the browser`, details, error)
  }
  return hostUnavailable(
    `${operation} failed because the browser API reported an error${name ? ` (${name})` : ''}`,
    details,
    error,
  )
}
