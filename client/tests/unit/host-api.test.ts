import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  BrowserHostAPI,
  type ClipboardHost,
  type FilesHost,
  type LocalStore,
  type NotificationPayload,
} from '../../src/host'

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('BrowserHostAPI', () => {
  it('wires default browser collaborators and a default notify function', () => {
    const host = new BrowserHostAPI()

    expect(host.store).toBeDefined()
    expect(host.clipboard).toBeDefined()
    expect(host.files).toBeDefined()
    expect(host.notify).toBeTypeOf('function')
  })

  it('routes view.setTitle to the Shell callback and ignores updates without a sink', () => {
    const titles: Array<{ viewId: string; title: string }> = []
    const host = new BrowserHostAPI({
      onSetTitle: (viewId, title) => {
        titles.push({ viewId, title })
      },
    })

    host.view.setTitle('view-1', 'docs')
    expect(titles).toEqual([{ viewId: 'view-1', title: 'docs' }])

    const withoutSink = new BrowserHostAPI()
    expect(() => withoutSink.view.setTitle('view-1', 'docs')).not.toThrow()
  })

  it('keeps injected collaborators', async () => {
    const store: LocalStore = {
      get: async () => undefined,
      set: async () => undefined,
      remove: async () => undefined,
    }
    const clipboard: ClipboardHost = {
      readText: async () => '',
      writeText: async () => undefined,
    }
    const files: FilesHost = {
      pick: async () => [],
      save: async () => undefined,
    }
    const notifications: NotificationPayload[] = []
    const notify = async (payload: NotificationPayload): Promise<void> => {
      notifications.push(payload)
    }
    const host = new BrowserHostAPI({ store, clipboard, files, notify })

    expect(host.store).toBe(store)
    expect(host.clipboard).toBe(clipboard)
    expect(host.files).toBe(files)
    expect(host.notify).toBe(notify)

    await host.notify?.({ title: 'done', body: 'saved' })
    expect(notifications).toEqual([{ title: 'done', body: 'saved' }])
  })

  it('only the store writes to localStorage', async () => {
    const storage = {
      getItem: vi.fn(() => null),
      setItem: vi.fn(),
      removeItem: vi.fn(),
    }
    vi.stubGlobal('localStorage', storage)
    vi.stubGlobal('navigator', {
      clipboard: {
        readText: async () => 'clip',
        writeText: async () => undefined,
      },
    })
    class FakeNotification {
      static permission = 'granted'
      constructor(_title: string, _options?: { body?: string }) {}
    }
    vi.stubGlobal('Notification', FakeNotification)
    const anchor = {
      href: '',
      download: '',
      hidden: false,
      style: {} as Record<string, string>,
      click: vi.fn(),
      remove: vi.fn(),
    }
    const body = { appendChild: vi.fn(), removeChild: vi.fn() }
    vi.stubGlobal('document', {
      createElement: vi.fn(() => anchor),
      body,
    })
    vi.stubGlobal('URL', {
      createObjectURL: vi.fn(() => 'blob:test'),
      revokeObjectURL: vi.fn(),
    })

    const host = new BrowserHostAPI()
    await expect(host.clipboard.readText()).resolves.toBe('clip')
    await host.clipboard.writeText('clip')
    await host.notify?.({ title: 't', body: 'b' })
    await host.files.save({ name: 'a.txt', blob: {} as Blob })
    expect(anchor.click).toHaveBeenCalledTimes(1)

    expect(storage.getItem).not.toHaveBeenCalled()
    expect(storage.setItem).not.toHaveBeenCalled()
    expect(storage.removeItem).not.toHaveBeenCalled()

    await host.store.set('ns', 'k', { theme: 'dark' })
    expect(storage.setItem).toHaveBeenCalledTimes(1)
    expect(storage.setItem).toHaveBeenCalledWith(
      'platform:ns:k',
      '{"theme":"dark"}',
    )
  })

  it('binds the default BrowserNotifier as notify', async () => {
    const received: Array<{ title: string; options?: { body?: string } }> = []
    class FakeNotification {
      static permission = 'granted'
      constructor(title: string, options?: { body?: string }) {
        received.push({ title, options })
      }
    }
    vi.stubGlobal('Notification', FakeNotification)

    const host = new BrowserHostAPI()
    await host.notify?.({ title: 'bell', body: 'terminal' })

    expect(received).toEqual([
      { title: 'bell', options: { body: 'terminal' } },
    ])
  })
})
