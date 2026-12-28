import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { BrowserNotifier } from '../../src/host/notify'
import { ClientError } from '../../src/protocol/errors'
import { rejectionOf } from './support/capabilities'

function namedError(name: string, message = 'notification failure'): Error {
  const error = new Error(message)
  error.name = name
  return error
}

interface RecordedNotification {
  title: string
  options: { body?: string } | undefined
}

class FakeNotification {
  static permission: string | undefined = 'granted'
  static shouldThrow: Error | null = null
  static instances: RecordedNotification[] = []
  static requestPermission = vi.fn(async () => 'granted')

  constructor(title: string, options?: { body?: string }) {
    if (FakeNotification.shouldThrow) throw FakeNotification.shouldThrow
    FakeNotification.instances.push({ title, options })
  }

  static reset(): void {
    FakeNotification.permission = 'granted'
    FakeNotification.shouldThrow = null
    FakeNotification.instances = []
    FakeNotification.requestPermission.mockClear()
  }
}

beforeEach(() => {
  FakeNotification.reset()
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('BrowserNotifier', () => {
  it('constructs Notification(title, { body }) when permission is granted', async () => {
    const notifier = new BrowserNotifier({ notification: FakeNotification })

    await notifier.notify({ title: 'download complete', body: 'saved a.txt' })

    expect(FakeNotification.instances).toEqual([
      { title: 'download complete', options: { body: 'saved a.txt' } },
    ])
    expect(FakeNotification.requestPermission).not.toHaveBeenCalled()
  })

  it('uses an injected permission query and supports notifications without a body', async () => {
    const getPermission = vi.fn(() => 'granted')
    const notifier = new BrowserNotifier({
      notification: FakeNotification,
      getPermission,
    })

    await notifier.notify({ title: 'bell' })
    expect(getPermission).toHaveBeenCalledTimes(1)
    expect(FakeNotification.instances).toEqual([
      { title: 'bell', options: { body: undefined } },
    ])
  })

  it('rejects not-granted and denied permissions without requesting them', async () => {
    const notifier = new BrowserNotifier({ notification: FakeNotification })
    const cases: Array<[string | undefined, string]> = [
      ['default', 'permission_not_granted'],
      ['denied', 'permission_denied'],
      [undefined, 'permission_not_granted'],
    ]

    for (const [permission, reason] of cases) {
      FakeNotification.permission = permission
      FakeNotification.instances = []
      const error = await rejectionOf(() => notifier.notify({ title: 'x' }))
      expect(error).toBeInstanceOf(ClientError)
      expect(error).toMatchObject({
        code: 'host.permission_denied',
        details: { operation: 'notify', reason },
      })
      expect(FakeNotification.instances).toHaveLength(0)
      expect(FakeNotification.requestPermission).not.toHaveBeenCalled()
    }
  })

  it('maps missing Notification API to host.unavailable', async () => {
    const explicit = new BrowserNotifier({ notification: null })
    const explicitError = await rejectionOf(() => explicit.notify({ title: 'x' }))
    expect(explicitError).toBeInstanceOf(ClientError)
    expect(explicitError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'notify', reason: 'notification_unavailable' },
    })

    vi.stubGlobal('Notification', undefined)
    const globalNotifier = new BrowserNotifier()
    const globalError = await rejectionOf(() => globalNotifier.notify({ title: 'x' }))
    expect(globalError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'notify', reason: 'notification_unavailable' },
    })
  })

  it('maps permission-query and constructor failures explicitly', async () => {
    const queryThrows = new BrowserNotifier({
      notification: FakeNotification,
      getPermission: () => {
        throw namedError('SecurityError')
      },
    })
    const queryError = await rejectionOf(() => queryThrows.notify({ title: 'x' }))
    expect(queryError).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'notify.permission', reason: 'permission_denied' },
    })

    FakeNotification.shouldThrow = namedError('NotAllowedError')
    const notifier = new BrowserNotifier({ notification: FakeNotification })
    const deniedError = await rejectionOf(() => notifier.notify({ title: 'x' }))
    expect(deniedError).toMatchObject({
      code: 'host.permission_denied',
      details: { operation: 'notify', reason: 'permission_denied' },
    })

    FakeNotification.shouldThrow = namedError('TypeError')
    const failedError = await rejectionOf(() => notifier.notify({ title: 'x' }))
    expect(failedError).toMatchObject({
      code: 'host.unavailable',
      details: { operation: 'notify', reason: 'browser_error', errorName: 'TypeError' },
    })
  })

  it('rejects invalid payloads without constructing a notification', async () => {
    const notifier = new BrowserNotifier({ notification: FakeNotification })
    const cases: unknown[] = [
      null,
      { title: 1 },
      { title: 'x', body: 1 },
    ]
    for (const payload of cases) {
      const error = await rejectionOf(() =>
        notifier.notify(payload as { title: string; body?: string }),
      )
      expect(error).toMatchObject({
        code: 'host.unavailable',
        details: { operation: 'notify', reason: 'invalid_payload' },
      })
    }
    expect(FakeNotification.instances).toHaveLength(0)
  })

  it('does not log notification content or expose it in a failure', async () => {
    const secret = 'private-notification-body'
    const consoleLog = vi.spyOn(console, 'log').mockImplementation(() => undefined)
    const consoleWarn = vi.spyOn(console, 'warn').mockImplementation(() => undefined)
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    FakeNotification.shouldThrow = namedError('UnknownError')
    const notifier = new BrowserNotifier({ notification: FakeNotification })

    const error = (await rejectionOf(() =>
      notifier.notify({ title: 'secret title', body: secret }),
    )) as ClientError
    expect(error).toBeInstanceOf(ClientError)
    expect(JSON.stringify({ message: error.message, details: error.details })).not.toContain(
      secret,
    )
    expect(consoleLog).not.toHaveBeenCalled()
    expect(consoleWarn).not.toHaveBeenCalled()
    expect(consoleError).not.toHaveBeenCalled()
  })
})
