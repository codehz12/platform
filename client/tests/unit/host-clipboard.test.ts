import { afterEach, describe, expect, it, vi } from 'vitest'
import { BrowserClipboard } from '../../src/host/clipboard'
import { ClientError } from '../../src/protocol/errors'
import { rejectionOf } from './support/capabilities'

function namedError(name: string, message = 'clipboard failure'): Error {
  const error = new Error(message)
  error.name = name
  return error
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('BrowserClipboard', () => {
  it('reads and writes through the injected navigator.clipboard', async () => {
    const writes: string[] = []
    const clipboard = {
      readText: vi.fn(async () => 'copied'),
      writeText: vi.fn(async (text: string) => {
        writes.push(text)
      }),
    }
    const host = new BrowserClipboard({ navigator: { clipboard } })

    await expect(host.readText()).resolves.toBe('copied')
    await host.writeText('hello')
    expect(clipboard.readText).toHaveBeenCalledTimes(1)
    expect(clipboard.writeText).toHaveBeenCalledWith('hello')
    expect(writes).toEqual(['hello'])
  })

  it('accepts a direct clipboard injection and resolves global navigator lazily', async () => {
    const direct = new BrowserClipboard({
      clipboard: {
        readText: () => 'direct',
        writeText: () => undefined,
      },
    })
    await expect(direct.readText()).resolves.toBe('direct')

    vi.stubGlobal('navigator', {
      clipboard: {
        readText: async () => 'global',
        writeText: async () => undefined,
      },
    })
    const globalHost = new BrowserClipboard()
    await expect(globalHost.readText()).resolves.toBe('global')
  })

  it('reports a missing API or missing method as host.unavailable', async () => {
    const hosts = [
      new BrowserClipboard({ navigator: {} }),
      new BrowserClipboard({ navigator: null }),
      new BrowserClipboard({ clipboard: null }),
      new BrowserClipboard({ clipboard: {} }),
    ]
    for (const host of hosts) {
      const readError = await rejectionOf(() => host.readText())
      expect(readError).toBeInstanceOf(ClientError)
      expect(readError).toMatchObject({
        code: 'host.unavailable',
        details: { operation: 'clipboard.readText', reason: 'clipboard_unavailable' },
      })

      const writeError = await rejectionOf(() => host.writeText('text'))
      expect(writeError).toBeInstanceOf(ClientError)
      expect(writeError).toMatchObject({
        code: 'host.unavailable',
        details: { operation: 'clipboard.writeText', reason: 'clipboard_unavailable' },
      })
    }
  })

  it('maps browser permission refusals to host.permission_denied', async () => {
    const host = new BrowserClipboard({
      clipboard: {
        readText: async () => {
          throw namedError('NotAllowedError')
        },
        writeText: async () => {
          throw namedError('SecurityError')
        },
      },
    })

    const readError = await rejectionOf(() => host.readText())
    expect(readError).toBeInstanceOf(ClientError)
    expect(readError).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'clipboard.readText', reason: 'permission_denied' },
    })

    const writeError = await rejectionOf(() => host.writeText('hello'))
    expect(writeError).toBeInstanceOf(ClientError)
    expect(writeError).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'clipboard.writeText', reason: 'permission_denied' },
    })
  })

  it('maps other browser failures and non-string results explicitly', async () => {
    const failing = new BrowserClipboard({
      clipboard: {
        readText: async () => {
          throw namedError('TypeError', 'unexpected browser failure')
        },
        writeText: async () => {
          throw namedError('UnknownError', 'write failure')
        },
      },
    })

    const readError = await rejectionOf(() => failing.readText())
    expect(readError).toMatchObject({
      code: 'host.unavailable',
      details: {
        operation: 'clipboard.readText',
        reason: 'browser_error',
        errorName: 'TypeError',
      },
    })

    const writeError = await rejectionOf(() => failing.writeText('text'))
    expect(writeError).toMatchObject({
      code: 'host.unavailable',
      details: {
        operation: 'clipboard.writeText',
        reason: 'browser_error',
        errorName: 'UnknownError',
      },
    })

    const nonString = new BrowserClipboard({
      clipboard: { readText: async () => 42 as unknown as string },
    })
    const nonStringError = await rejectionOf(() => nonString.readText())
    expect(nonStringError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'clipboard.readText', reason: 'invalid_result' },
    })

    const writeText = vi.fn(async () => undefined)
    const invalidWrite = new BrowserClipboard({ clipboard: { writeText } })
    const invalidWriteError = await rejectionOf(() =>
      invalidWrite.writeText(42 as unknown as string),
    )
    expect(invalidWriteError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'clipboard.writeText', reason: 'invalid_text' },
    })
    expect(writeText).not.toHaveBeenCalled()
  })

  it('never logs clipboard text or exposes it in an error', async () => {
    const secret = 'super-secret-clipboard-text'
    const consoleLog = vi.spyOn(console, 'log').mockImplementation(() => undefined)
    const consoleWarn = vi.spyOn(console, 'warn').mockImplementation(() => undefined)
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    const host = new BrowserClipboard({
      clipboard: {
        readText: async () => {
          throw namedError('NotAllowedError')
        },
        writeText: async () => {
          throw namedError('NotAllowedError')
        },
      },
    })

    const readError = (await rejectionOf(() => host.readText())) as ClientError
    const writeError = (await rejectionOf(() => host.writeText(secret))) as ClientError
    for (const error of [readError, writeError]) {
      expect(error).toBeInstanceOf(ClientError)
      expect(JSON.stringify({ message: error.message, details: error.details })).not.toContain(
        secret,
      )
    }
    expect(consoleLog).not.toHaveBeenCalled()
    expect(consoleWarn).not.toHaveBeenCalled()
    expect(consoleError).not.toHaveBeenCalled()
  })
})
