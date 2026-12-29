// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ConnectionOptions } from '../../src/transport'
import { ClientError } from '../../src/protocol/errors'
import { LAYOUT_STORAGE_KEY } from '../../src/persistence'
import { Shell } from '../../src/app/shell'
import {
  createClientApplication,
  resolveConnectionUrl,
  startApplication,
  type ClientApplication,
  type ClientWindowLike,
} from '../../src/main'
import { FakeAuthClient, FakeConnection } from './support/fakes'
import { ScriptedConnection } from './support/capabilities'

interface TestWindowLocation {
  protocol: string
  host: string
  pathname: string
  search: string
  hash: string
}

interface TestWindow {
  window: ClientWindowLike
  location: TestWindowLocation
  history: { state: unknown; replaceState: (...args: never[]) => void }
  replaceStateCalls: number
  listenerCount(type: string): number
  dispatch(type: string): void
}

function createTestWindow(
  hash = '',
  search = '',
  pathname = '/',
  protocol = 'https:',
  host = 'example.test',
): TestWindow {
  const location: TestWindowLocation = { protocol, host, pathname, search, hash }
  let replaceStateCalls = 0
  const history = {
    state: undefined as unknown,
    replaceState(data: unknown, _unused: string, url?: string | URL | null): void {
      replaceStateCalls += 1
      history.state = data
      if (url === undefined || url === null) return
      const target = new URL(String(url), `${location.protocol}//${location.host}`)
      location.pathname = target.pathname
      location.search = target.search
      location.hash = target.hash
    },
  }
  const listeners = new Map<string, Set<() => void>>()
  const windowLike: ClientWindowLike = {
    location,
    history,
    addEventListener(type: string, listener: () => void): void {
      const set = listeners.get(type) ?? new Set<() => void>()
      set.add(listener)
      listeners.set(type, set)
    },
    removeEventListener(type: string, listener: () => void): void {
      listeners.get(type)?.delete(listener)
    },
  }
  return {
    window: windowLike,
    location,
    history,
    get replaceStateCalls(): number {
      return replaceStateCalls
    },
    listenerCount(type: string): number {
      return listeners.get(type)?.size ?? 0
    },
    dispatch(type: string): void {
      for (const listener of [...(listeners.get(type) ?? [])]) listener()
    },
  }
}

async function flush(rounds = 25): Promise<void> {
  for (let i = 0; i < rounds; i += 1) {
    await Promise.resolve()
  }
}

const trackedApps: ClientApplication[] = []

function track(app: ClientApplication | undefined): ClientApplication {
  if (!app) throw new Error('expected startApplication to return an application')
  trackedApps.push(app)
  return app
}

function createRoot(): HTMLElement {
  const root = document.createElement('div')
  root.id = 'test-root'
  document.body.append(root)
  return root
}

function storageContains(needle: string): boolean {
  for (let i = 0; i < localStorage.length; i += 1) {
    const key = localStorage.key(i)
    if (key === null) continue
    const value = localStorage.getItem(key) ?? ''
    if (key.includes(needle) || value.includes(needle)) return true
  }
  return false
}

interface StartOptions {
  auth?: FakeAuthClient
  connection?: FakeConnection
  window?: TestWindow
  authState?: 'ready' | 'unpaired' | 'revoked' | 'error'
}

async function start(
  options: StartOptions = {},
): Promise<{
  app: ClientApplication
  auth: FakeAuthClient
  connection: FakeConnection
  windowLike: TestWindow
  root: HTMLElement
}> {
  const auth = options.auth ?? new FakeAuthClient()
  auth.stateValue = options.authState ?? 'ready'
  const connection = options.connection ?? new FakeConnection()
  const windowLike = options.window ?? createTestWindow()
  const root = createRoot()
  const app = track(
    await startApplication(root, {
      connectionUrl: 'wss://example.test/ws',
      authClient: auth,
      connection,
      window: windowLike.window,
    }),
  )
  return { app, auth, connection, windowLike, root }
}

afterEach(async () => {
  for (const app of trackedApps.splice(0)) {
    try {
      await app.close()
    } catch {
      // Best-effort test cleanup.
    }
  }
  document.body.replaceChildren()
  localStorage.clear()
  vi.restoreAllMocks()
})

describe('client composition root', () => {
  it('wires the application without starting transport and passes autoConnect false', async () => {
    let received: ConnectionOptions | undefined
    const fake = new FakeConnection()
    const auth = new FakeAuthClient()
    const app = createClientApplication({
      connectionUrl: 'wss://example.test/ws',
      authClient: auth,
      connectionFactory: (options) => {
        received = options
        return fake
      },
    })
    trackedApps.push(app)

    expect(received?.url).toBe('wss://example.test/ws')
    expect(received?.auth).toBe(auth)
    expect(received?.autoConnect).toBe(false)
    expect(app.connection).toBe(fake)
    expect(app.connection.status).toBe('disconnected')
    expect(fake.connectCalls).toBe(0)
    expect(app.host.view).toBeDefined()
    expect(app.renderers.ids()).toEqual(['terminal', 'files', 'extension', 'webapp', 'dshremote', 'browser'])
    expect(app.layout).toBe(app.shell.layout)
    expect(app.shell).toBeInstanceOf(Shell)
  })

  it('routes host view.setTitle through the shell into local layout', async () => {
    const app = createClientApplication({
      connectionUrl: 'wss://example.test/ws',
      authClient: new FakeAuthClient(),
      connection: new FakeConnection(),
    })
    trackedApps.push(app)
    const view = app.shell.createViewDefinition('files', 'fs-1', {
      viewId: 'view-1',
      target: 'docs',
      title: '文件',
    })
    app.layout.openTab(view)

    app.host.view.setTitle('view-1', 'docs')

    expect(app.layout.getView('view-1')?.title).toBe('docs')
  })

  it('persists layout through BrowserLayoutStore by default once the Shell is mounted', async () => {
    const { app, connection, root } = await start()
    connection.emit('ready')
    await flush()

    // First run with no stored layout is quiet: no reset notice and no write.
    expect(app.shell.layoutReset).toBe(false)
    expect(localStorage.getItem(LAYOUT_STORAGE_KEY)).toBeNull()
    expect(root.querySelector<HTMLElement>('.shell-notice')?.hidden).toBe(true)

    const view = app.shell.createViewDefinition('terminal', 'pty-1', {
      viewId: 'view-persist',
    })
    app.layout.openTab(view)
    await flush()

    const raw = localStorage.getItem(LAYOUT_STORAGE_KEY)
    expect(raw).not.toBeNull()
    expect(raw).toContain('view-persist')
    expect(raw).not.toContain('test-token')
  })

  it('derives same-origin WSS only from HTTPS origins', () => {
    expect(
      resolveConnectionUrl({ protocol: 'https:', host: 'example.ts.net' }),
    ).toBe('wss://example.ts.net/ws')
    expect(() =>
      resolveConnectionUrl({ protocol: 'http:', host: 'example.ts.net' }),
    ).toThrow('HTTPS')
    expect(() => resolveConnectionUrl(undefined)).toThrow('browser location')
  })
})

describe('startApplication pairing and lifecycle', () => {
  it('initializes auth, connects once and mounts the Shell exactly once on ready', async () => {
    const { app, auth, connection, root } = await start()

    expect(auth.initializeCalls).toBe(1)
    expect(connection.connectCalls).toBe(1)
    expect(root.textContent).toContain('连接中')
    expect(root.querySelector('.shell')).toBeNull()

    const mountSpy = vi.spyOn(app.shell, 'mount')
    connection.emit('connecting')
    await flush()
    expect(root.textContent).toContain('连接中')

    connection.emit('authenticating')
    await flush()
    expect(root.textContent).toContain('认证中')

    connection.emit('ready')
    await flush()
    expect(mountSpy).toHaveBeenCalledTimes(1)
    expect(root.querySelector('.shell')).not.toBeNull()
    expect(root.querySelector('[data-role="pairing-form"]')).toBeNull()

    // A duplicate ready must not remount/reload the Shell.
    connection.emit('ready')
    await flush()
    expect(mountSpy).toHaveBeenCalledTimes(1)
    expect(root.querySelectorAll('.shell')).toHaveLength(1)
    expect(app.shell.isMounted).toBe(true)
  })

  it('retries immediately when the page becomes visible or the native shell reports foreground', async () => {
    const { connection, windowLike } = await start()
    expect(connection.connectCalls).toBe(1)

    connection.emit('reconnecting')
    await flush()
    const visibility = new Event('visibilitychange')
    document.dispatchEvent(visibility)
    await flush()
    expect(connection.connectCalls).toBe(2)

    windowLike.dispatch('pageshow')
    await flush()
    expect(connection.connectCalls).toBe(3)

    connection.emit('reconnecting')
    const hook = (windowLike.window as ClientWindowLike & {
      __platformOnForeground?: () => void
    }).__platformOnForeground
    expect(hook).toBeTypeOf('function')
    hook?.()
    await flush()
    expect(connection.connectCalls).toBe(4)

    connection.emit('ready')
    await flush()
    windowLike.dispatch('focus')
    document.dispatchEvent(new Event('visibilitychange'))
    await flush()
    expect(connection.connectCalls).toBe(4)
  })

  it('shows reconnecting/blocked states and offers a manual connect retry', async () => {
    const { connection, root } = await start()

    connection.emit('reconnecting')
    await flush()
    expect(root.textContent).toContain('重连中')

    connection.emit(
      'blocked',
      new ClientError('client.tls', 'certificate is not trusted', false),
    )
    await flush()
    expect(root.textContent).toContain('client.tls')
    expect(root.textContent).toContain('certificate is not trusted')
    expect(root.textContent).toContain('重试连接')
    expect(connection.connectCalls).toBe(1)

    const retry = root.querySelector<HTMLButtonElement>(
      '[data-action="retry-connection"]',
    )
    expect(retry).not.toBeNull()
    retry?.click()
    await flush()
    // Only the explicit user action calls connect again.
    expect(connection.connectCalls).toBe(2)
  })

  it('keeps the Shell on reconnect and shows a blocked overlay with the error code', async () => {
    const { connection, root } = await start()
    connection.emit('ready')
    await flush()
    expect(root.querySelector('.shell')).not.toBeNull()

    connection.emit('reconnecting')
    await flush()
    expect(root.querySelector('.shell')).not.toBeNull()
    expect(root.querySelector('.bootstrap-overlay')).toBeNull()

    connection.emit('blocked', new ClientError('permission.denied', 'access denied', false))
    await flush()
    expect(root.querySelector('.shell')).not.toBeNull()
    const overlay = root.querySelector('.bootstrap-overlay')
    expect(overlay).not.toBeNull()
    expect(overlay?.textContent).toContain('permission.denied')
    expect(overlay?.textContent).toContain('access denied')
  })

  it('returns to the pairing form on blocked client.not_paired and reconnects after pair', async () => {
    const { auth, connection, root } = await start()
    connection.emit(
      'blocked',
      new ClientError('client.not_paired', 'device is not paired', false),
    )
    await flush()

    const form = root.querySelector<HTMLFormElement>('form[data-role="pairing-form"]')
    expect(form).not.toBeNull()
    expect(root.textContent).toContain('需要配对')
    expect(root.textContent).toContain('client.not_paired')

    const codeInput = root.querySelector<HTMLInputElement>('input[name="pairingCode"]')
    const nameInput = root.querySelector<HTMLInputElement>('input[name="deviceName"]')
    expect(codeInput?.type).toBe('password')
    if (codeInput) codeInput.value = 'PAIR-1'
    if (nameInput) nameInput.value = 'My tablet'
    form?.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flush()

    expect(auth.pairCalls).toBe(1)
    expect(auth.pairArgs[0]).toEqual(['PAIR-1', 'My tablet'])
    expect(auth.invalidateCalls).toBe(1)
    expect(connection.connectCalls).toBe(2)
    expect(root.querySelector('form[data-role="pairing-form"]')).toBeNull()
    expect(root.textContent).not.toContain('PAIR-1')
    expect(document.title).not.toContain('PAIR-1')
    expect(storageContains('PAIR-1')).toBe(false)
  })

  it('shows a revoked/repair form when blocked with auth.revoked', async () => {
    const { connection, root } = await start()
    connection.emit('ready')
    await flush()
    connection.emit('blocked', new ClientError('auth.revoked', 'device was revoked', false))
    await flush()

    expect(root.querySelector('.shell')).not.toBeNull()
    expect(root.textContent).toContain('设备已被撤销')
    expect(root.querySelector('form[data-role="pairing-form"]')).not.toBeNull()
    expect(root.textContent).toContain('auth.revoked')
  })

  it('reads and clears the #pair fragment, auto-pairs with the default device name and clears the token', async () => {
    const auth = new FakeAuthClient()
    let releasePair!: () => void
    const gate = new Promise<void>((resolve) => {
      releasePair = resolve
    })
    auth.onPair = async () => {
      auth.stateValue = 'ready'
      await gate
    }
    const windowLike = createTestWindow('#pair=ONE-TIME', '?pair=QUERY')
    const connection = new FakeConnection()
    const root = createRoot()
    const app = track(
      await startApplication(root, {
        connectionUrl: 'wss://example.test/ws',
        authClient: auth,
        connection,
        window: windowLike.window,
      }),
    )
    void app

    // Only the fragment is read; the query string is untouched and the
    // fragment is removed from the address bar before pairing finishes.
    expect(windowLike.location.hash).toBe('')
    expect(windowLike.location.search).toBe('?pair=QUERY')
    expect(windowLike.replaceStateCalls).toBe(1)
    expect(auth.pairCalls).toBe(1)
    expect(auth.pairArgs[0]).toEqual(['ONE-TIME', 'Android tablet'])

    const form = root.querySelector<HTMLFormElement>('form[data-role="pairing-form"]')
    const codeInput = root.querySelector<HTMLInputElement>('input[name="pairingCode"]')
    const nameInput = root.querySelector<HTMLInputElement>('input[name="deviceName"]')
    const submit = root.querySelector<HTMLButtonElement>('button[type="submit"]')
    expect(form).not.toBeNull()
    expect(codeInput?.value).toBe('ONE-TIME')
    expect(codeInput?.type).toBe('password')
    expect(nameInput?.value).toBe('Android tablet')
    expect(submit?.disabled).toBe(true)

    // A second submit while the auto-pair request is in flight is ignored.
    form?.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flush()
    expect(auth.pairCalls).toBe(1)

    releasePair()
    await flush()
    expect(auth.invalidateCalls).toBe(1)
    expect(connection.connectCalls).toBe(1)
    expect(root.querySelector('form[data-role="pairing-form"]')).toBeNull()
    expect(root.textContent).not.toContain('ONE-TIME')
    expect(document.body.innerHTML).not.toContain('ONE-TIME')
    expect(storageContains('ONE-TIME')).toBe(false)
  })

  it('keeps the pairing form retryable after an auto-pair failure', async () => {
    const auth = new FakeAuthClient()
    auth.onPair = async () => {
      throw new ClientError('auth.failed', 'pairing code rejected', false)
    }
    const windowLike = createTestWindow('#pair=BAD-CODE')
    const connection = new FakeConnection()
    const root = createRoot()
    track(
      await startApplication(root, {
        connectionUrl: 'wss://example.test/ws',
        authClient: auth,
        connection,
        window: windowLike.window,
      }),
    )
    await flush()

    expect(auth.pairCalls).toBe(1)
    expect(auth.invalidateCalls).toBe(0)
    expect(connection.connectCalls).toBe(0)

    const form = root.querySelector<HTMLFormElement>('form[data-role="pairing-form"]')
    const codeInput = root.querySelector<HTMLInputElement>('input[name="pairingCode"]')
    const nameInput = root.querySelector<HTMLInputElement>('input[name="deviceName"]')
    const submit = root.querySelector<HTMLButtonElement>('button[type="submit"]')
    expect(form).not.toBeNull()
    expect(codeInput?.value).toBe('BAD-CODE')
    expect(submit?.disabled).toBe(false)
    expect(root.textContent).toContain('auth.failed')
    expect(root.textContent).toContain('pairing code rejected')

    auth.onPair = async () => {
      auth.stateValue = 'ready'
    }
    if (nameInput) nameInput.value = 'Tablet B'
    form?.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flush()

    expect(auth.pairCalls).toBe(2)
    expect(auth.pairArgs[1]).toEqual(['BAD-CODE', 'Tablet B'])
    expect(auth.invalidateCalls).toBe(1)
    expect(connection.connectCalls).toBe(1)
    expect(root.querySelector('form[data-role="pairing-form"]')).toBeNull()
  })

  it('shows the pairing form when unpaired without a code and keeps failures retryable', async () => {
    const auth = new FakeAuthClient()
    auth.stateValue = 'unpaired'
    auth.onPair = async () => {
      throw new ClientError('auth.failed', 'bad pairing code', false)
    }
    const connection = new FakeConnection()
    const windowLike = createTestWindow()
    const root = createRoot()
    track(
      await startApplication(root, {
        connectionUrl: 'wss://example.test/ws',
        authClient: auth,
        connection,
        window: windowLike.window,
      }),
    )
    await flush()
    expect(auth.initializeCalls).toBe(1)
    expect(connection.connectCalls).toBe(0)

    const form = root.querySelector<HTMLFormElement>('form[data-role="pairing-form"]')
    expect(form).not.toBeNull()
    expect(root.textContent).toContain('配对设备')

    const codeInput = root.querySelector<HTMLInputElement>('input[name="pairingCode"]')
    if (codeInput) codeInput.value = 'RETRY-CODE'
    form?.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flush()
    expect(auth.pairCalls).toBe(1)
    expect(root.querySelector('form[data-role="pairing-form"]')).not.toBeNull()
    expect(root.textContent).toContain('auth.failed')
    expect(root.querySelector<HTMLInputElement>('input[name="pairingCode"]')?.value).toBe(
      'RETRY-CODE',
    )

    auth.onPair = async () => {
      auth.stateValue = 'ready'
    }
    root
      .querySelector<HTMLFormElement>('form[data-role="pairing-form"]')
      ?.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flush()
    expect(auth.pairCalls).toBe(2)
    expect(auth.invalidateCalls).toBe(1)
    expect(connection.connectCalls).toBe(1)
  })

  it('shows the revoked startup state with a repair form', async () => {
    const { auth, root } = await start({ authState: 'revoked' })
    expect(auth.initializeCalls).toBe(1)
    expect(root.textContent).toContain('设备已被撤销')
    expect(root.querySelector('form[data-role="pairing-form"]')).not.toBeNull()
    expect(root.textContent).not.toContain('auth.revoked')
  })

  it('shows auth state error with retry', async () => {
    const auth = new FakeAuthClient()
    auth.stateValue = 'error'
    auth.onInitialize = async () => {
      throw new ClientError('client.storage_unavailable', 'local storage is blocked', false)
    }
    const connection = new FakeConnection()
    const root = createRoot()
    track(
      await startApplication(root, {
        connectionUrl: 'wss://example.test/ws',
        authClient: auth,
        connection,
        window: createTestWindow().window,
      }),
    )
    await flush()

    expect(root.textContent).toContain('认证失败')
    expect(root.textContent).toContain('client.storage_unavailable')
    expect(root.textContent).toContain('local storage is blocked')
    const retry = root.querySelector<HTMLButtonElement>('[data-action="retry-auth"]')
    expect(retry).not.toBeNull()

    auth.onInitialize = async () => {
      auth.stateValue = 'unpaired'
    }
    retry?.click()
    await flush()
    expect(auth.initializeCalls).toBe(2)
    expect(root.querySelector('form[data-role="pairing-form"]')).not.toBeNull()
  })

  it('renders startup failures as text with a retry entry', async () => {
    const auth = new FakeAuthClient()
    const windowLike = createTestWindow('', '', '/', 'http:', 'plain.test')
    const root = createRoot()
    const app = await startApplication(root, {
      authClient: auth,
      window: windowLike.window,
    })
    expect(app).toBeUndefined()
    expect(root.textContent).toContain('HTTPS')
    expect(root.querySelector('button[data-action="retry-start"]')).not.toBeNull()
    expect(root.querySelector('script')).toBeNull()

    root.querySelector<HTMLButtonElement>('[data-action="retry-start"]')?.click()
    await flush()
    expect(root.textContent).toContain('HTTPS')
  })

  it('shows a Shell mount failure with retry and mounts on the second attempt', async () => {
    const { app, connection, root } = await start()
    const original = app.shell.mount.bind(app.shell)
    let fail = true
    const mountSpy = vi
      .spyOn(app.shell, 'mount')
      .mockImplementation(async (container: HTMLElement) => {
        if (fail) {
          fail = false
          throw new Error('boom')
        }
        await original(container)
      })

    connection.emit('ready')
    await flush()
    expect(root.textContent).toContain('界面启动失败')
    expect(root.textContent).toContain('boom')
    expect(root.querySelector('.shell')).toBeNull()

    root.querySelector<HTMLButtonElement>('[data-action="retry-start"]')?.click()
    await flush()
    expect(mountSpy).toHaveBeenCalledTimes(2)
    expect(root.querySelector('.shell')).not.toBeNull()
    expect(app.shell.isMounted).toBe(true)
  })

  it('closes the connection, Shell and all listeners on pagehide/close', async () => {
    const { app, connection, windowLike, root } = await start()
    connection.emit('ready')
    await flush()
    expect(app.shell.isMounted).toBe(true)
    expect(connection.listenerCount).toBeGreaterThan(0)
    expect(windowLike.listenerCount('pagehide')).toBe(1)

    windowLike.dispatch('pagehide')
    await flush()

    expect(connection.closeCalls).toBe(1)
    expect(app.shell.isMounted).toBe(false)
    expect(connection.listenerCount).toBe(0)
    expect(windowLike.listenerCount('pagehide')).toBe(0)
    expect(windowLike.listenerCount('beforeunload')).toBe(0)
    expect(root.querySelector('.shell')).toBeNull()
  })

  it('auto-starts from #app when main is loaded in a browser document', async () => {
    vi.resetModules()
    const root = document.createElement('div')
    root.id = 'app'
    document.body.append(root)
    await import('../../src/main')
    await flush()
    // jsdom's default location is not HTTPS, so auto-start surfaces the honest
    // startup error (with retry) instead of silently doing nothing.
    expect(root.textContent).toContain('HTTPS')
    expect(root.querySelector('button[data-action="retry-start"]')).not.toBeNull()
    root.remove()
  })
})

describe('share-target #web-download handling', () => {
  const SHARED_URL = 'https://example.com/files/shared.zip?token=a%26b'
  const SHARE_HASH = `#web-download=${encodeURIComponent(SHARED_URL)}`

  function scriptedShareConnection(): ScriptedConnection {
    const connection = new ScriptedConnection()
    connection.capabilities = ['webtask.v1']
    connection.p0WorkspaceFallback = true
    connection.p0ExtensionFallback = true
    return connection
  }

  function queueFileView(connection: ScriptedConnection): void {
    connection.enqueueOutcome({
      result: { instances: [{ instanceId: 'fs-share', label: 'workspace' }] },
      streams: {},
    })
    connection.enqueueOutcome({
      result: { path: '', entries: [], nextCursor: null },
      streams: {},
    })
  }

  async function startShare(options: {
    hash?: string
    authState?: 'ready' | 'unpaired'
    initiallyReady?: boolean
    auth?: FakeAuthClient
    prepare?: (connection: ScriptedConnection) => void
  } = {}) {
    const auth = options.auth ?? new FakeAuthClient()
    auth.stateValue = options.authState ?? 'ready'
    const connection = scriptedShareConnection()
    if (options.initiallyReady === false) connection.emit('connecting')
    options.prepare?.(connection)
    const windowLike = createTestWindow(options.hash ?? '')
    const root = createRoot()
    const app = track(
      await startApplication(root, {
        connectionUrl: 'wss://example.test/ws',
        authClient: auth,
        connection,
        window: windowLike.window,
      }),
    )
    return { app, auth, connection, windowLike, root }
  }

  async function waitForUi(predicate: () => boolean, message: string): Promise<void> {
    for (let attempt = 0; attempt < 150; attempt += 1) {
      if (predicate()) return
      await new Promise((resolve) => setTimeout(resolve, 0))
    }
    throw new Error(`timed out: ${message}`)
  }

  function panelInput(root: HTMLElement): HTMLInputElement | null {
    return root.querySelector<HTMLInputElement>('[data-role="webtask-url"]')
  }

  function panel(root: HTMLElement): HTMLElement | null {
    return root.querySelector<HTMLElement>('.webtask-panel')
  }

  it('opens a file view with the 从网页取回 panel prefilled when paired/connected, then clears the hash', async () => {
    const { connection, windowLike, root } = await startShare({
      hash: SHARE_HASH,
      prepare: queueFileView,
    })

    expect(windowLike.location.hash).toBe('')
    expect(windowLike.location.search).toBe('')
    await waitForUi(() => panel(root)?.hidden === false, 'share panel did not open')

    expect(panelInput(root)?.value).toBe(SHARED_URL)
    expect(panel(root)?.querySelector('.webtask-title')?.textContent).toBe('从网页取回')
    expect(
      root.querySelector<HTMLButtonElement>('button[data-action="web-download"]')
        ?.textContent,
    ).toBe('从网页取回')
    expect(root.querySelector('.shell')).not.toBeNull()
    // The URL is prefilled only; no probe/download request is made and the URL
    // is neither persisted nor left in the address bar.
    expect(
      connection.calls.filter((call) => call.capability === 'webtask.v1'),
    ).toEqual([])
    expect(connection.calls.map((call) => call.op)).toEqual(['instances', 'list'])
    expect(storageContains(SHARED_URL)).toBe(false)
    expect(storageContains(encodeURIComponent(SHARED_URL))).toBe(false)
  })

  it('keeps the URL pending while unpaired and opens the panel only after pairing + ready', async () => {
    const auth = new FakeAuthClient()
    auth.stateValue = 'unpaired'
    const { connection, windowLike, root } = await startShare({
      hash: SHARE_HASH,
      auth,
      authState: 'unpaired',
      initiallyReady: false,
    })

    expect(windowLike.location.hash).toBe('')
    expect(root.querySelector('.shell')).toBeNull()
    expect(root.querySelector('form[data-role="pairing-form"]')).not.toBeNull()
    expect(panel(root)).toBeNull()
    expect(connection.calls).toEqual([])

    const form = root.querySelector<HTMLFormElement>('form[data-role="pairing-form"]')
    const codeInput = root.querySelector<HTMLInputElement>('input[name="pairingCode"]')
    const nameInput = root.querySelector<HTMLInputElement>('input[name="deviceName"]')
    if (codeInput) codeInput.value = 'PAIR-SHARE'
    if (nameInput) nameInput.value = 'Tablet'
    form?.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await flush()
    expect(auth.pairCalls).toBe(1)
    expect(root.textContent).toContain('连接中')
    expect(panel(root)).toBeNull()

    queueFileView(connection)
    connection.emit('ready')
    await waitForUi(() => panel(root)?.hidden === false, 'share panel did not open after ready')

    expect(panelInput(root)?.value).toBe(SHARED_URL)
    expect(connection.calls.map((call) => call.op)).toEqual(['instances', 'list'])
    expect(connection.calls.some((call) => call.capability === 'webtask.v1')).toBe(false)
  })

  it('handles hashchange after startup and opens the panel without a reload', async () => {
    const { connection, windowLike, root } = await startShare()
    await waitForUi(() => root.querySelector('.shell') !== null, 'shell did not mount')
    expect(panel(root)).toBeNull()
    expect(connection.calls).toEqual([])

    queueFileView(connection)
    windowLike.location.hash = SHARE_HASH
    windowLike.dispatch('hashchange')
    expect(windowLike.location.hash).toBe('')
    await waitForUi(() => panel(root)?.hidden === false, 'hashchange share panel did not open')

    expect(panelInput(root)?.value).toBe(SHARED_URL)
    expect(connection.calls.map((call) => call.op)).toEqual(['instances', 'list'])
    expect(storageContains(SHARED_URL)).toBe(false)
  })

  it('clears and ignores non-http(s) share fragments without opening files or sending the URL', async () => {
    for (const hash of [
      '#web-download=javascript%3Aalert(1)',
      '#web-download=file%3A%2F%2F%2Fetc%2Fpasswd',
      `#web-download=${encodeURIComponent('ftp://example.com/a')}`,
    ]) {
      const { connection, windowLike, root } = await startShare({ hash })
      expect(windowLike.location.hash).toBe('')
      await flush()
      expect(root.querySelector('.shell')).not.toBeNull()
      expect(panel(root)).toBeNull()
      expect(connection.calls).toEqual([])
    }
  })

  it('still auto-pairs when the fragment carries both #pair= and a share URL', async () => {
    const auth = new FakeAuthClient()
    const { windowLike, root } = await startShare({
      hash: `#web-download=${encodeURIComponent(SHARED_URL)}&pair=ONE-TIME`,
      auth,
      prepare: queueFileView,
    })

    await waitForUi(() => panel(root)?.hidden === false, 'share panel did not open after auto-pair')
    expect(auth.pairCalls).toBe(1)
    expect(auth.pairArgs[0]?.[0]).toBe('ONE-TIME')
    expect(windowLike.location.hash).toBe('')
    expect(panelInput(root)?.value).toBe(SHARED_URL)
    expect(storageContains('ONE-TIME')).toBe(false)
    expect(storageContains(SHARED_URL)).toBe(false)
  })
})
