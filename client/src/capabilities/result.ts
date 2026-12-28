import { CLIENT_ERROR_CODES, ClientError } from '../protocol/errors'
import type { Direction } from '../protocol/types'
import type { StreamHandle } from '../transport/stream'

/**
 * Result validation shared by the typed capability clients. Every validation
 * failure becomes a local `client.protocol_error` whose details identify the
 * operation and field; no server-provided value (paths, names, payloads) is
 * copied into the error.
 */
export type JsonObject = Record<string, unknown>

export function isRecord(value: unknown): value is JsonObject {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function protocolError(
  operation: string,
  message: string,
  details?: Record<string, unknown>,
): never {
  throw new ClientError(
    CLIENT_ERROR_CODES.protocolError,
    `${operation}: ${message}`,
    false,
    { ...details, operation },
  )
}

/** `outcome` must exist and `outcome.result` must be a plain JSON object. */
export function requireResult(outcome: unknown, operation: string): JsonObject {
  if (!isRecord(outcome)) {
    protocolError(operation, 'request outcome must be an object')
  }
  if (!isRecord(outcome.result)) {
    protocolError(operation, 'result must be an object', { field: 'result' })
  }
  return outcome.result
}

export function requireRecordValue(
  value: unknown,
  operation: string,
  field: string,
): JsonObject {
  if (!isRecord(value)) {
    protocolError(operation, `result field "${field}" must be an object`, { field })
  }
  return value
}

export interface StringRequirement {
  /** Field path used in the message/details; defaults to the record key. */
  field?: string
  nonEmpty?: boolean
}

export function requireString(
  record: JsonObject,
  key: string,
  operation: string,
  requirement: StringRequirement = {},
): string {
  const field = requirement.field ?? key
  const value = record[key]
  if (typeof value !== 'string') {
    protocolError(operation, `result field "${field}" must be a string`, { field })
  }
  if (requirement.nonEmpty === true && value.length === 0) {
    protocolError(operation, `result field "${field}" must be a non-empty string`, { field })
  }
  return value
}

export function requireStringOrNull(
  record: JsonObject,
  key: string,
  operation: string,
  field: string = key,
): string | null {
  const value = record[key]
  if (value !== null && typeof value !== 'string') {
    protocolError(operation, `result field "${field}" must be a string or null`, { field })
  }
  return value
}

export function requireNumber(
  record: JsonObject,
  key: string,
  operation: string,
  field: string = key,
): number {
  const value = record[key]
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    protocolError(operation, `result field "${field}" must be a finite number`, { field })
  }
  return value
}

export function requireBoolean(
  record: JsonObject,
  key: string,
  operation: string,
  field: string = key,
): boolean {
  const value = record[key]
  if (typeof value !== 'boolean') {
    protocolError(operation, `result field "${field}" must be a boolean`, { field })
  }
  return value
}

export function requireArray(
  record: JsonObject,
  key: string,
  operation: string,
  field: string = key,
): unknown[] {
  const value = record[key]
  if (!Array.isArray(value)) {
    protocolError(operation, `result field "${field}" must be an array`, { field })
  }
  return value
}

/**
 * Streams registered by the connection layer from `result.streams`. The
 * capability client only checks presence, direction and content; it never
 * calls `stream.attach` for newly returned streams.
 */
export function streamHandleFromOutcome(
  outcome: unknown,
  key: string,
  operation: string,
  expected: { direction: Direction; content: string },
): StreamHandle {
  if (!isRecord(outcome)) {
    protocolError(operation, 'request outcome must be an object')
  }
  if (!isRecord(outcome.streams)) {
    protocolError(operation, 'result streams must be an object', { field: 'streams' })
  }
  const raw = outcome.streams[key]
  const field = `streams.${key}`
  if (!isRecord(raw)) {
    protocolError(operation, `stream "${key}" is missing or not an object`, { field })
  }
  if (raw.direction !== expected.direction) {
    protocolError(
      operation,
      `stream "${key}" must have direction ${expected.direction}`,
      { field: `${field}.direction` },
    )
  }
  if (raw.content !== expected.content) {
    protocolError(
      operation,
      `stream "${key}" must have content ${expected.content}`,
      { field: `${field}.content` },
    )
  }
  return raw as unknown as StreamHandle
}

/**
 * Read payloads are raw bytes; a missing payload is the empty byte sequence.
 * They are never decoded as text.
 */
export function outcomePayload(outcome: unknown, operation: string): Uint8Array {
  if (!isRecord(outcome)) {
    protocolError(operation, 'request outcome must be an object')
  }
  const payload = outcome.payload ?? new Uint8Array(0)
  if (!(payload instanceof Uint8Array)) {
    protocolError(operation, 'payload must be a Uint8Array', { field: 'payload' })
  }
  return payload
}
