import { hostErrorFrom, hostPermissionDenied, hostUnavailable } from './errors'

export interface NotificationPayload {
  title: string
  body?: string
}

export type NotifyFn = (n: NotificationPayload) => Promise<void>

export interface Notifier {
  notify(n: NotificationPayload): Promise<void>
}

export interface NotificationInstanceLike {
  close?(): void
}

/**
 * The subset of the browser `Notification` constructor used by the Host API.
 * `permission` may be absent on injected test doubles; the permission query
 * can also be supplied through `BrowserNotifierOptions.getPermission`.
 */
export interface NotificationClassLike {
  new (title: string, options?: { body?: string }): NotificationInstanceLike
  readonly permission?: string
  requestPermission?(): Promise<string>
}

export interface BrowserNotifierOptions {
  /** Injectable Notification constructor; `null` forces the unavailable path. */
  notification?: NotificationClassLike | null
  /** Injectable permission query, used instead of `Notification.permission`. */
  getPermission?: () => string | undefined
}

/**
 * Optional browser Notification adapter (design/client/host-api.md).
 *
 * Notifications are best effort: a missing API maps to `host.unavailable`;
 * missing/denied permission maps to `host.permission_denied`. `notify` never
 * calls `requestPermission()` because that prompt requires a user gesture and
 * can stay pending indefinitely; callers that need a prompt must obtain it
 * through the browser UI first. A permission failure never blocks the
 * Renderer's main workflow.
 */
export class BrowserNotifier implements Notifier {
  private readonly notificationOverride: NotificationClassLike | null | undefined
  private readonly getPermission: (() => string | undefined) | undefined

  constructor(options: BrowserNotifierOptions = {}) {
    this.notificationOverride = options.notification
    this.getPermission = options.getPermission
  }

  async notify(n: NotificationPayload): Promise<void> {
    const operation = 'notify'
    if (typeof n !== 'object' || n === null || typeof n.title !== 'string') {
      throw hostUnavailable('notify requires an object with a string title', {
        operation,
        reason: 'invalid_payload',
      })
    }
    if (n.body !== undefined && typeof n.body !== 'string') {
      throw hostUnavailable('notify body must be a string when provided', {
        operation,
        reason: 'invalid_payload',
      })
    }

    const NotificationClass = this.resolveNotification()
    const permission = this.readPermission(NotificationClass)
    if (permission !== 'granted') {
      if (permission === 'denied') {
        throw hostPermissionDenied('notification permission was denied', {
          operation,
          reason: 'permission_denied',
        })
      }
      throw hostPermissionDenied('notification permission has not been granted', {
        operation,
        reason: 'permission_not_granted',
      })
    }

    try {
      // Constructing Notification displays it; the instance does not need to
      // be retained and no content is logged.
      new NotificationClass(n.title, { body: n.body })
    } catch (error) {
      throw hostErrorFrom(error, operation)
    }
  }

  private resolveNotification(): NotificationClassLike {
    if (this.notificationOverride !== undefined) {
      if (
        this.notificationOverride === null ||
        typeof this.notificationOverride !== 'function'
      ) {
        throw hostUnavailable('Notification API is not available', {
          operation: 'notify',
          reason: 'notification_unavailable',
        })
      }
      return this.notificationOverride
    }

    let candidate: unknown
    try {
      candidate = (globalThis as { Notification?: unknown }).Notification
    } catch (error) {
      throw hostErrorFrom(error, 'notify')
    }
    if (typeof candidate !== 'function') {
      throw hostUnavailable('Notification API is not available', {
        operation: 'notify',
        reason: 'notification_unavailable',
      })
    }
    return candidate as NotificationClassLike
  }

  private readPermission(NotificationClass: NotificationClassLike): string | undefined {
    if (this.getPermission !== undefined) {
      try {
        const permission = this.getPermission()
        return typeof permission === 'string' ? permission : undefined
      } catch (error) {
        throw hostErrorFrom(error, 'notify.permission')
      }
    }

    try {
      const permission = NotificationClass.permission
      return typeof permission === 'string' ? permission : undefined
    } catch (error) {
      throw hostErrorFrom(error, 'notify.permission')
    }
  }
}
