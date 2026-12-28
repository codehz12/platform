/**
 * Text-only descriptions of local/server errors for UI surfaces. Callers must
 * render the result with textContent; tokens, pairing codes and private keys
 * are never part of these objects and must never be added here.
 */
export function clientErrorMessage(error: unknown): string {
  if (error && typeof error === 'object') {
    const candidate = error as { code?: unknown; message?: unknown }
    if (typeof candidate.code === 'string' && candidate.code.length > 0) {
      if (typeof candidate.message === 'string' && candidate.message.length > 0) {
        return `${candidate.code}: ${candidate.message}`
      }
      return candidate.code
    }
    if (typeof candidate.message === 'string' && candidate.message.length > 0) {
      return candidate.message
    }
  }
  if (typeof error === 'string') return error
  if (error === undefined || error === null) return '未知错误'
  return String(error)
}

/** Returns the stable error code of a ProtoError/ClientError-like value. */
export function clientErrorCode(error: unknown): string | undefined {
  if (error && typeof error === 'object') {
    const code = (error as { code?: unknown }).code
    if (typeof code === 'string' && code.length > 0) return code
  }
  return undefined
}
