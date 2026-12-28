// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  CLIENT_UPDATE_BUSY_MESSAGE,
  CLIENT_UPDATE_STARTED_MESSAGE,
  CLIENT_UPDATE_UNAVAILABLE_MESSAGE,
  ClientUpdateMonitor,
  ClientUpdatePrompt,
  checkClientUpdate,
  evaluateClientUpdate,
  invokeNativeUpdate,
  parseNativeClientInfo,
  parseUpdateManifest,
  readNativeClientInfo,
  resolveNativeUpdateContext,
  resolveUpdateApkUrl,
  showClientUpdatePrompt,
  type ClientUpdate,
  type ClientUpdateKind,
  type ClientUpdateManifest,
  type NativeClientInfo,
} from '../../src/app/client-update'
import type { ClientApplication, ClientWindowLike } from '../../src/main'
import { startApplication } from '../../src/main'
import { FakeAuthClient, FakeConnection } from './support/fakes'

const TOKEN = 'page-token-secret'
const PACKAGE = 'com.platform.pwa.shell'
const SHA = 'a'.repeat(64)
const NATIVE: NativeClientInfo = {
  package: PACKAGE,
  versionName: '0.1.0',
  versionCode: 100,
}

interface ManifestOptions {
  android?: Record<string, unknown>
  top?: Record<string, unknown>
}

function validManifest(options: ManifestOptions = {}): Record<string, unknown> {
  return {
    schema: 1,
    serverVersion: '0.2.0',
    ...options.top,
    androidNative: {
      package: PACKAGE,
      latestVersionName: '0.2.0',
      latestVersionCode: 200,
      minSupportedVersionCode: 150,
      mandatory: false,
      apkUrl: 'android/platform-0.2.0-native.apk',
      sha256: SHA,
      notes: '修复若干问题',
      ...options.android,
    },
  }
}

function updateFor(
  kind: ClientUpdateKind,
  options: { android?: Record<string, unknown>; manifestOptions?: ManifestOptions } = {},
): ClientUpdate {
  const manifest = parseUpdateManifest(
    validManifest({
      ...(options.manifestOptions ?? {}),
      android: {
        ...(options.manifestOptions?.android ?? {}),
        ...(options.android ?? {}),
      },
    }),
  )
  if (!manifest) throw new Error('test manifest did not parse')
  const native: NativeClientInfo = {
    ...NATIVE,
    versionCode: kind === 'mandatory' ? 100 : 160,
  }
  const update = evaluateClientUpdate(manifest, native)
  if (!update) throw new Error('test update did not evaluate')
  return update
}

class FakeBridge {
  result: unknown = 'started'
  readonly calls: Array<{
    apkUrl: string
    sha256: string
    versionCode: number
    token: string
  }> = []

  downloadAndInstallUpdate(
    apkUrl: string,
    sha256: string,
    versionCode: number,
    token: string,
  ): string {
    this.calls.push({ apkUrl, sha256, versionCode, token })
    if (this.result instanceof Error) throw this.result
    return this.result as string
  }
}

function stubNative(bridge: unknown, token: unknown): void {
  vi.stubGlobal('PlatformNative', bridge)
  vi.stubGlobal('__platformNativeToken', token)
}

function response(value: unknown, ok = true): Response {
  return {
    ok,
    json: async () => value,
  } as unknown as Response
}

function fetchMockReturning(value: unknown): ReturnType<typeof vi.fn> {
  return vi.fn(async () => response(value))
}

async function flush(rounds = 20): Promise<void> {
  for (let index = 0; index < rounds; index += 1) await Promise.resolve()
}

function createRoot(): HTMLElement {
  const root = document.createElement('div')
  document.body.append(root)
  return root
}

function httpsWindow(): ClientWindowLike {
  return {
    location: {
      protocol: 'https:',
      host: 'example.test',
      pathname: '/',
      search: '',
      hash: '',
    },
  }
}

const trackedApps: ClientApplication[] = []

afterEach(async () => {
  for (const app of trackedApps.splice(0)) {
    try {
      await app.close()
    } catch {
      // Best-effort cleanup.
    }
  }
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  document.body.replaceChildren()
  localStorage.clear()
})

describe('update.json strict parsing', () => {
  it('parses schema 1 with relative and absolute https APK URLs', () => {
    const relative = parseUpdateManifest(validManifest())
    expect(relative).toEqual({
      schema: 1,
      serverVersion: '0.2.0',
      androidNative: {
        package: PACKAGE,
        latestVersionName: '0.2.0',
        latestVersionCode: 200,
        minSupportedVersionCode: 150,
        mandatory: false,
        apkUrl: 'android/platform-0.2.0-native.apk',
        sha256: SHA,
        notes: '修复若干问题',
      },
    })

    const absolute = parseUpdateManifest(
      validManifest({
        android: {
          apkUrl:
            'https://github.com/example/platform/releases/download/v0.2.0/platform-0.2.0.apk',
          mandatory: undefined,
          notes: undefined,
        },
      }),
    )
    expect(absolute?.androidNative.apkUrl).toContain('https://github.com/')
    expect(absolute?.androidNative.mandatory).toBeUndefined()
    expect(absolute?.androidNative.notes).toBeUndefined()
  })

  it('accepts the broader release-script version token alphabet', () => {
    const manifest = parseUpdateManifest(
      validManifest({
        top: { serverVersion: 'v0.2.0' },
        android: { latestVersionName: 'v0.2.0-build.1' },
      }),
    )
    expect(manifest?.serverVersion).toBe('v0.2.0')
    expect(manifest?.androidNative.latestVersionName).toBe('v0.2.0-build.1')
    expect(parseNativeClientInfo({ ...NATIVE, versionName: 'v0.1.0' })).toEqual({
      ...NATIVE,
      versionName: 'v0.1.0',
    })
  })

  it('rejects malformed manifests instead of partially using them', () => {
    const base = validManifest()
    const without = (key: string): Record<string, unknown> => {
      const copy = validManifest()
      delete (copy.androidNative as Record<string, unknown>)[key]
      return copy
    }
    const cases: Array<[string, unknown]> = [
      ['not an object', 'nope'],
      ['array', []],
      ['schema 2', validManifest({ top: { schema: 2 } })],
      ['schema string', validManifest({ top: { schema: '1' } })],
      ['missing serverVersion', validManifest({ top: { serverVersion: undefined } })],
      ['bad serverVersion type', validManifest({ top: { serverVersion: 1 } })],
      ['missing androidNative', { schema: 1, serverVersion: '0.2.0' }],
      ['androidNative array', { schema: 1, serverVersion: '0.2.0', androidNative: [] }],
      ['missing package', without('package')],
      ['bad package', validManifest({ android: { package: 'com..bad' } })],
      ['missing latestVersionName', without('latestVersionName')],
      ['bad latestVersionName', validManifest({ android: { latestVersionName: 'new version' } })],
      ['missing latestVersionCode', without('latestVersionCode')],
      ['negative latestVersionCode', validManifest({ android: { latestVersionCode: -1 } })],
      ['fractional latestVersionCode', validManifest({ android: { latestVersionCode: 1.5 } })],
      ['negative min', validManifest({ android: { minSupportedVersionCode: -1 } })],
      ['min above latest', validManifest({ android: { minSupportedVersionCode: 201 } })],
      ['http apk url', validManifest({ android: { apkUrl: 'http://example.test/a.apk' } })],
      [
        'userinfo apk url',
        validManifest({ android: { apkUrl: 'https://user:pass@example.test/a.apk' } }),
      ],
      ['protocol-relative apk url', validManifest({ android: { apkUrl: '//example.test/a.apk' } })],
      ['javascript apk url', validManifest({ android: { apkUrl: 'javascript:alert(1)' } })],
      ['backslash apk url', validManifest({ android: { apkUrl: 'https:\\evil\\a.apk' } })],
      ['missing sha', without('sha256')],
      ['short sha', validManifest({ android: { sha256: 'abc' } })],
      ['non-hex sha', validManifest({ android: { sha256: 'z'.repeat(64) } })],
      ['non-boolean mandatory', validManifest({ android: { mandatory: 'yes' } })],
      ['non-string notes', validManifest({ android: { notes: 1 } })],
    ]
    for (const [name, value] of cases) {
      expect(parseUpdateManifest(value), name).toBeUndefined()
    }
    // The base reference itself stays valid.
    expect(parseUpdateManifest(base)).toBeDefined()
  })
})

describe('native client info and version comparison', () => {
  it('strictly parses native identity', () => {
    expect(parseNativeClientInfo(NATIVE)).toEqual(NATIVE)
    const invalid: unknown[] = [
      undefined,
      null,
      [],
      { ...NATIVE, package: '' },
      { ...NATIVE, package: 'com..bad' },
      { ...NATIVE, versionName: '' },
      { ...NATIVE, versionName: 'bad version' },
      { ...NATIVE, versionCode: -1 },
      { ...NATIVE, versionCode: 1.5 },
      { ...NATIVE, versionCode: '100' },
    ]
    for (const value of invalid) {
      expect(parseNativeClientInfo(value)).toBeUndefined()
    }
  })

  it('reads native info only from the current frame', () => {
    vi.stubGlobal('__platformNativeClientInfo', undefined)
    vi.stubGlobal('top', { __platformNativeClientInfo: NATIVE })
    vi.stubGlobal('parent', { __platformNativeClientInfo: NATIVE })
    expect(readNativeClientInfo()).toBeUndefined()

    vi.stubGlobal('__platformNativeClientInfo', NATIVE)
    expect(readNativeClientInfo()).toEqual(NATIVE)
  })

  it('selects mandatory, optional and no-update states', () => {
    const manifest = parseUpdateManifest(validManifest()) as ClientUpdateManifest
    expect(evaluateClientUpdate(manifest, { ...NATIVE, versionCode: 149 })?.kind).toBe(
      'mandatory',
    )
    expect(evaluateClientUpdate(manifest, { ...NATIVE, versionCode: 150 })?.kind).toBe(
      'optional',
    )
    expect(evaluateClientUpdate(manifest, { ...NATIVE, versionCode: 199 })?.kind).toBe(
      'optional',
    )
    expect(evaluateClientUpdate(manifest, { ...NATIVE, versionCode: 200 })).toBeUndefined()
    expect(evaluateClientUpdate(manifest, { ...NATIVE, versionCode: 201 })).toBeUndefined()
    expect(
      evaluateClientUpdate(manifest, {
        ...NATIVE,
        package: 'com.example.other',
        versionCode: 1,
      }),
    ).toBeUndefined()
  })
})

describe('APK URL resolution', () => {
  it('resolves relative paths against an HTTPS page origin', () => {
    expect(
      resolveUpdateApkUrl('android/platform-0.2.0-native.apk', 'https://example.test'),
    ).toBe('https://example.test/android/platform-0.2.0-native.apk')
    expect(
      resolveUpdateApkUrl('/android/platform-0.2.0-native.apk', 'https://example.test/app/'),
    ).toBe('https://example.test/android/platform-0.2.0-native.apk')
  })

  it('keeps absolute HTTPS URLs but rejects insecure or malformed ones', () => {
    expect(
      resolveUpdateApkUrl('https://cdn.example.test/releases/app.apk?token=1', 'http://x.test'),
    ).toBe('https://cdn.example.test/releases/app.apk?token=1')
    expect(
      resolveUpdateApkUrl('android/app.apk', 'http://example.test'),
    ).toBeUndefined()
    expect(resolveUpdateApkUrl('http://example.test/app.apk')).toBeUndefined()
    expect(resolveUpdateApkUrl('https://u:p@example.test/app.apk', 'https://example.test')).toBeUndefined()
    expect(resolveUpdateApkUrl('//example.test/app.apk', 'https://example.test')).toBeUndefined()
  })
})

describe('update fetch', () => {
  it('does not fetch without native client info', async () => {
    const fetchMock = vi.fn()
    const result = await checkClientUpdate({
      readNativeClientInfo: () => undefined,
      fetch: fetchMock as unknown as typeof fetch,
    })
    expect(result).toBeUndefined()
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('fetches same-origin /update.json with no-store and evaluates it', async () => {
    const fetchMock = fetchMockReturning(validManifest())
    const result = await checkClientUpdate({
      readNativeClientInfo: () => ({ ...NATIVE, versionCode: 160 }),
      fetch: fetchMock as unknown as typeof fetch,
    })
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/update.json', { cache: 'no-store' })
    expect(result?.kind).toBe('optional')
    expect(result?.manifest.androidNative.latestVersionName).toBe('0.2.0')
  })

  it('silently ignores network, HTTP, JSON and schema failures', async () => {
    const readNativeClientInfo = () => NATIVE
    const rejecting = vi.fn(async () => {
      throw new Error('offline')
    })
    await expect(
      checkClientUpdate({
        readNativeClientInfo,
        fetch: rejecting as unknown as typeof fetch,
      }),
    ).resolves.toBeUndefined()

    const httpFailure = vi.fn(async () => response(validManifest(), false))
    await expect(
      checkClientUpdate({
        readNativeClientInfo,
        fetch: httpFailure as unknown as typeof fetch,
      }),
    ).resolves.toBeUndefined()

    const badJson = vi.fn(async () => ({
      ok: true,
      json: async () => {
        throw new SyntaxError('not json')
      },
    }))
    await expect(
      checkClientUpdate({
        readNativeClientInfo,
        fetch: badJson as unknown as typeof fetch,
      }),
    ).resolves.toBeUndefined()

    const malformed = fetchMockReturning(validManifest({ android: { sha256: 'bad' } }))
    await expect(
      checkClientUpdate({
        readNativeClientInfo,
        fetch: malformed as unknown as typeof fetch,
      }),
    ).resolves.toBeUndefined()

    const mismatch = fetchMockReturning(
      validManifest({ android: { package: 'com.example.other' } }),
    )
    await expect(
      checkClientUpdate({
        readNativeClientInfo,
        fetch: mismatch as unknown as typeof fetch,
      }),
    ).resolves.toBeUndefined()
  })
})

describe('native update bridge', () => {
  it('requires a current-frame bridge with downloadAndInstallUpdate and a token', () => {
    const bridge = new FakeBridge()
    vi.stubGlobal('PlatformNative', bridge)
    expect(resolveNativeUpdateContext()).toBeUndefined()

    for (const badToken of [undefined, '', 42, null]) {
      stubNative(bridge, badToken)
      expect(resolveNativeUpdateContext()).toBeUndefined()
    }

    stubNative({ downloadAndInstallUpdate: undefined }, TOKEN)
    expect(resolveNativeUpdateContext()).toBeUndefined()

    stubNative(bridge, TOKEN)
    expect(resolveNativeUpdateContext()?.token).toBe(TOKEN)
    expect(resolveNativeUpdateContext()?.bridge).toBe(bridge)

    // A save/transfer-only bridge is not an update bridge.
    stubNative(
      {
        beginTransfer: () => 'x',
        appendTransfer: () => 'ok',
        finishTransfer: () => 'ok',
        cancelTransfer: () => undefined,
        openTransferBrowser: () => 'ok',
      },
      TOKEN,
    )
    expect(resolveNativeUpdateContext()).toBeUndefined()
  })

  it('ignores bridges injected into top/parent frames', () => {
    const bridge = new FakeBridge()
    vi.stubGlobal('PlatformNative', undefined)
    vi.stubGlobal('__platformNativeToken', undefined)
    vi.stubGlobal('top', { PlatformNative: bridge, __platformNativeToken: TOKEN })
    vi.stubGlobal('parent', { PlatformNative: bridge, __platformNativeToken: TOKEN })
    expect(resolveNativeUpdateContext()).toBeUndefined()
  })

  it('calls the bridge with the absolute URL, sha, target versionCode and token', () => {
    const bridge = new FakeBridge()
    stubNative(bridge, TOKEN)
    const update = updateFor('optional', {
      android: { apkUrl: 'https://cdn.example.test/platform-0.2.0.apk' },
    })

    const outcome = invokeNativeUpdate(update, { origin: 'https://example.test' })

    expect(outcome).toEqual({
      status: 'started',
      message: CLIENT_UPDATE_STARTED_MESSAGE,
    })
    expect(bridge.calls).toEqual([
      {
        apkUrl: 'https://cdn.example.test/platform-0.2.0.apk',
        sha256: SHA,
        versionCode: 200,
        token: TOKEN,
      },
    ])
  })

  it('resolves a relative APK URL against the page origin before calling', () => {
    const bridge = new FakeBridge()
    stubNative(bridge, TOKEN)
    invokeNativeUpdate(updateFor('optional'), { origin: 'https://example.test' })
    expect(bridge.calls[0]?.apkUrl).toBe(
      'https://example.test/android/platform-0.2.0-native.apk',
    )
  })

  it('reports unavailable without a bridge, token or HTTPS origin', () => {
    const update = updateFor('optional')
    expect(invokeNativeUpdate(update, { context: null })).toEqual({
      status: 'unavailable',
      message: CLIENT_UPDATE_UNAVAILABLE_MESSAGE,
    })

    const bridge = new FakeBridge()
    stubNative(bridge, '')
    expect(invokeNativeUpdate(update, { origin: 'https://example.test' }).status).toBe(
      'unavailable',
    )
    expect(bridge.calls).toEqual([])

    stubNative(bridge, TOKEN)
    expect(invokeNativeUpdate(update, { origin: 'http://example.test' }).status).toBe(
      'unavailable',
    )
    expect(bridge.calls).toEqual([])
  })

  it('maps started, busy and bounded bridge errors', () => {
    const bridge = new FakeBridge()
    const update = updateFor('optional')
    const run = (result: unknown) => {
      bridge.result = result
      return invokeNativeUpdate(update, {
        origin: 'https://example.test',
        context: { bridge, token: TOKEN },
      })
    }

    expect(run('started')).toMatchObject({
      status: 'started',
      message: CLIENT_UPDATE_STARTED_MESSAGE,
    })
    expect(run('ERR:BUSY')).toMatchObject({
      status: 'busy',
      message: CLIENT_UPDATE_BUSY_MESSAGE,
    })
    for (const [code, expected] of [
      ['AUTH', '更新请求校验失败'],
      ['INVALID', '更新信息无效'],
      ['NETWORK', '下载更新失败'],
      ['HASH', '安装包校验失败'],
      ['VERSION', '当前版本无需更新'],
      ['INSTALL', '无法启动系统安装'],
    ] as const) {
      const outcome = run(`ERR:${code}`)
      expect(outcome.status).toBe('error')
      expect(outcome.message).toContain(expected)
      expect(outcome.message).not.toContain(TOKEN)
    }
    const unknown = run('ERR:MADE_UP')
    expect(unknown).toMatchObject({ status: 'error', code: 'MADE_UP' })
    expect(unknown.message).not.toContain('MADE_UP')
    expect(run('something else')).toEqual({
      status: 'error',
      message: '更新失败，请稍后重试',
    })
    expect(
      invokeNativeUpdate(update, {
        origin: 'https://example.test',
        context: {
          bridge: {
            downloadAndInstallUpdate: () => {
              throw new Error(`boom ${TOKEN}`)
            },
          },
          token: TOKEN,
        },
      }),
    ).toEqual({ status: 'error', message: '更新失败，请稍后重试' })
  })
})

describe('ClientUpdatePrompt', () => {
  it('renders optional update text with textContent and dismisses on 稍后', () => {
    const onDismiss = vi.fn()
    const update = updateFor('optional', {
      android: { notes: '<img src=x onerror=alert(1)>' },
    })
    const prompt = new ClientUpdatePrompt({
      document,
      update,
      origin: 'https://example.test',
      onDismiss,
    })
    prompt.mount()

    expect(document.body.querySelector('[data-role="client-update"]')).toBe(prompt.element)
    expect(prompt.element.getAttribute('data-update-kind')).toBe('optional')
    expect(prompt.element.textContent).toContain('发现新版本')
    expect(prompt.element.textContent).toContain('0.2.0')
    expect(prompt.element.querySelector('img')).toBeNull()
    expect(
      prompt.element.querySelector('[data-role="client-update-notes"]')?.textContent,
    ).toBe('<img src=x onerror=alert(1)>')

    const later = prompt.element.querySelector<HTMLButtonElement>(
      '[data-action="update-later"]',
    )
    expect(later?.textContent).toBe('稍后')
    later?.click()
    expect(onDismiss).toHaveBeenCalledTimes(1)
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()
    expect(prompt.dismiss()).toBe(false)
    expect(onDismiss).toHaveBeenCalledTimes(1)
  })

  it('disables the update action and shows install text without a bridge', () => {
    const update = updateFor('optional')
    const prompt = new ClientUpdatePrompt({ document, update })
    prompt.mount()

    const updateButton = prompt.element.querySelector<HTMLButtonElement>(
      '[data-action="update-client"]',
    )
    expect(updateButton?.textContent).toBe('更新到 0.2.0')
    expect(updateButton?.disabled).toBe(true)
    expect(prompt.element.textContent).toContain(CLIENT_UPDATE_UNAVAILABLE_MESSAGE)
  })

  it('calls the native bridge on click and maps started/busy/error status text', () => {
    const bridge = new FakeBridge()
    stubNative(bridge, TOKEN)
    const update = updateFor('optional')
    const prompt = new ClientUpdatePrompt({
      document,
      update,
      origin: 'https://example.test',
    })
    prompt.mount()
    const button = prompt.element.querySelector<HTMLButtonElement>(
      '[data-action="update-client"]',
    )
    if (!button) throw new Error('missing update button')
    expect(button.disabled).toBe(false)

    button.click()
    expect(bridge.calls).toHaveLength(1)
    expect(bridge.calls[0]?.apkUrl).toBe(
      'https://example.test/android/platform-0.2.0-native.apk',
    )
    const status = () =>
      prompt.element.querySelector('[data-role="client-update-status"]')?.textContent
    expect(status()).toBe(CLIENT_UPDATE_STARTED_MESSAGE)

    bridge.result = 'ERR:BUSY'
    button.click()
    expect(status()).toBe(CLIENT_UPDATE_BUSY_MESSAGE)

    bridge.result = 'ERR:HASH'
    button.click()
    expect(status()).toContain('安装包校验失败')
    expect(status()).not.toContain(TOKEN)
    expect(status()).not.toContain('https://')
  })

  it('keeps mandatory prompts visible without a 稍后 button', () => {
    const update = updateFor('mandatory')
    const prompt = showClientUpdatePrompt(document, update, {
      origin: 'https://example.test',
    })

    expect(prompt.element.getAttribute('data-update-kind')).toBe('mandatory')
    expect(prompt.element.textContent).toContain('当前版本低于服务器要求，请更新')
    expect(prompt.element.querySelector('[data-action="update-later"]')).toBeNull()
    expect(prompt.dismiss()).toBe(false)
    expect(prompt.element.isConnected).toBe(true)
    expect(document.body.querySelector('[data-role="client-update"]')).toBe(prompt.element)

    prompt.dispose()
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()
  })

  it('never logs the token or APK URL while invoking the bridge', () => {
    const bridge = new FakeBridge()
    stubNative(bridge, TOKEN)
    const spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((method) =>
      vi.spyOn(console, method),
    )
    const prompt = new ClientUpdatePrompt({
      document,
      update: updateFor('optional'),
      origin: 'https://example.test',
    })
    prompt.mount()
    prompt.element.querySelector<HTMLButtonElement>('[data-action="update-client"]')?.click()
    for (const spy of spies) expect(spy).not.toHaveBeenCalled()
    expect(prompt.element.textContent).not.toContain(TOKEN)
    expect(prompt.element.textContent).not.toContain('http')
  })
})

describe('ClientUpdateMonitor', () => {
  it('fetches once per page and shows the prompt after startup', async () => {
    vi.stubGlobal('__platformNativeClientInfo', NATIVE)
    const fetchMock = fetchMockReturning(validManifest())
    const monitor = new ClientUpdateMonitor({
      document,
      origin: 'https://example.test',
      fetch: fetchMock as unknown as typeof fetch,
    })

    await monitor.start()
    await monitor.check()
    document.dispatchEvent(new Event('visibilitychange'))
    await flush()

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/update.json', { cache: 'no-store' })
    expect(document.body.querySelector('[data-role="client-update"]')).not.toBeNull()

    monitor.dispose()
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()
  })

  it('waits for native info and then checks on visibility without re-prompting', async () => {
    vi.stubGlobal('__platformNativeClientInfo', undefined)
    const fetchMock = fetchMockReturning(validManifest())
    const monitor = new ClientUpdateMonitor({
      document,
      origin: 'https://example.test',
      fetch: fetchMock as unknown as typeof fetch,
    })
    monitor.attach()
    expect(fetchMock).not.toHaveBeenCalled()

    vi.stubGlobal('__platformNativeClientInfo', { ...NATIVE, versionCode: 160 })
    document.dispatchEvent(new Event('visibilitychange'))
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(document.body.querySelector('[data-role="client-update"]')).not.toBeNull()

    const later = document.body.querySelector<HTMLButtonElement>(
      '[data-action="update-later"]',
    )
    later?.click()
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()

    document.dispatchEvent(new Event('visibilitychange'))
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()
    monitor.dispose()
  })

  it('keeps a mandatory prompt after a dismiss attempt and on retriggers', async () => {
    vi.stubGlobal('__platformNativeClientInfo', NATIVE)
    const fetchMock = fetchMockReturning(validManifest())
    const monitor = new ClientUpdateMonitor({
      document,
      origin: 'https://example.test',
      fetch: fetchMock as unknown as typeof fetch,
    })
    await monitor.start()
    const prompt = document.body.querySelector<HTMLElement>(
      '[data-role="client-update"]',
    )
    expect(prompt?.getAttribute('data-update-kind')).toBe('mandatory')
    expect(prompt?.querySelector('[data-action="update-later"]')).toBeNull()

    document.dispatchEvent(new Event('visibilitychange'))
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(document.body.querySelectorAll('[data-role="client-update"]')).toHaveLength(1)
    monitor.dispose()
  })

  it('is silent when the fetch fails and still checks on visibility only once', async () => {
    vi.stubGlobal('__platformNativeClientInfo', NATIVE)
    const fetchMock = vi.fn(async () => {
      throw new Error('offline')
    })
    const monitor = new ClientUpdateMonitor({
      document,
      origin: 'https://example.test',
      fetch: fetchMock as unknown as typeof fetch,
    })

    await expect(monitor.start()).resolves.toBeUndefined()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()

    document.dispatchEvent(new Event('visibilitychange'))
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    monitor.dispose()
  })
})

describe('main application integration', () => {
  it('checks on startup for native clients, shows one prompt and cleans it on close', async () => {
    vi.stubGlobal('__platformNativeClientInfo', NATIVE)
    const fetchMock = fetchMockReturning(validManifest())
    vi.stubGlobal('fetch', fetchMock)

    const auth = new FakeAuthClient()
    auth.stateValue = 'ready'
    const connection = new FakeConnection()
    const root = createRoot()
    const app = await startApplication(root, {
      connectionUrl: 'wss://example.test/ws',
      authClient: auth,
      connection,
      window: httpsWindow(),
    })
    if (!app) throw new Error('application did not start')
    trackedApps.push(app)
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledWith('/update.json', { cache: 'no-store' })
    expect(document.body.querySelector('[data-role="client-update"]')).not.toBeNull()

    connection.emit('ready')
    await flush()
    expect(root.querySelector('.shell')).not.toBeNull()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(document.body.querySelectorAll('[data-role="client-update"]')).toHaveLength(1)

    await app.close()
    trackedApps.splice(trackedApps.indexOf(app), 1)
    expect(document.body.querySelector('[data-role="client-update"]')).toBeNull()
  })

  it('does not check for TWA/Chrome and triggers on connection ready when info appears', async () => {
    vi.stubGlobal('__platformNativeClientInfo', undefined)
    const fetchMock = fetchMockReturning(validManifest())
    vi.stubGlobal('fetch', fetchMock)

    const auth = new FakeAuthClient()
    auth.stateValue = 'ready'
    const connection = new FakeConnection()
    const root = createRoot()
    const app = await startApplication(root, {
      connectionUrl: 'wss://example.test/ws',
      authClient: auth,
      connection,
      window: httpsWindow(),
    })
    if (!app) throw new Error('application did not start')
    trackedApps.push(app)
    await flush()
    expect(fetchMock).not.toHaveBeenCalled()

    vi.stubGlobal('__platformNativeClientInfo', NATIVE)
    connection.emit('ready')
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(document.body.querySelector('[data-role="client-update"]')).not.toBeNull()

    document.dispatchEvent(new Event('visibilitychange'))
    await flush()
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})
