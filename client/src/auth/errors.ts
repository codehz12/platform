/**
 * Locally generated auth errors use the reserved `client.` prefix (see
 * design/client/connection.md “本地错误”). Server errors keep their original
 * `auth.*` / `unavailable` codes.
 */
export const AUTH_ERROR_CODES = {
  /** No usable device binding (no deviceId/keypair) was found. */
  notPaired: 'client.not_paired',
  /** The pairing code argument was empty; no request was sent. */
  invalidPairingCode: 'client.invalid_pairing_code',
  /** fetch itself rejected (DNS, TLS, offline). */
  network: 'client.auth_network',
  /** A 2xx response was not valid JSON or missed required fields. */
  badResponse: 'client.auth_bad_response',
  /** A non-2xx response did not carry the frozen `{error:{...}}` envelope. */
  httpError: 'client.auth_http_error',
  /** The device private key could not sign the challenge. */
  signingFailed: 'client.auth_signing_failed',
  /** Unexpected local failure while handling auth. */
  unexpected: 'client.auth_error',
  /** WebCrypto is unavailable (not an HTTPS secure context, old browser). */
  cryptoUnavailable: 'client.crypto_unavailable',
  /** WebCrypto failed to generate/export/sign with the device key. */
  cryptoFailed: 'client.crypto_error',
  /** The IndexedDB record holding the device key is not a usable keypair. */
  deviceKeyCorrupt: 'client.device_key_corrupt',
} as const

export type AuthErrorCode = (typeof AUTH_ERROR_CODES)[keyof typeof AUTH_ERROR_CODES]
