// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'

import type { RendererRequestOutcome } from '../../src/renderers'
import { formatBytes, formatLocalTime } from '../../src/renderers/files/format'
import {
  FilesHarness,
  flushAsync,
  listOutcome,
  type FilesHarnessOptions,
} from './support/files-fakes'

const harnesses: FilesHarness[] = []

function setup(options: FilesHarnessOptions = {}): FilesHarness {
  const harness = new FilesHarness(options)
  harnesses.push(harness)
  return harness
}

afterEach(async () => {
  while (harnesses.length > 0) {
    const harness = harnesses.pop()
    if (harness) await harness.unmount()
  }
})

const FILE_Z = { name: 'z.txt', kind: 'file', size: 2048, mtimeMs: 1_766_000_000_000 }
const DIR_A = { name: 'adir', kind: 'dir', mtimeMs: 1_766_000_060_000 }
const LINK = { name: 'link', kind: 'symlink', mtimeMs: 1_766_000_120_000 }
const OTHER = { name: 'dev0', kind: 'other', mtimeMs: 1_766_000_180_000 }

describe('FilesRenderer mount and list rendering', () => {
  it('mounts real DOM, sends the fs.v1/list envelope and renders entries in server order', async () => {
    const harness = setup({
      target: 'src',
      request: (capability, op) => {
        expect(capability).toBe('fs.v1')
        expect(op).toBe('list')
        return listOutcome('src', [FILE_Z, DIR_A, LINK, OTHER], null)
      },
    })

    await harness.mount()

    expect(harness.requests).toHaveLength(1)
    expect(harness.requests[0]).toEqual({
      capability: 'fs.v1',
      op: 'list',
      init: { instanceId: 'fs-1', target: 'src', params: { path: 'src' } },
    })
    expect(harness.titles).toEqual([{ viewId: 'view-files', title: 'src' }])
    expect(harness.renderer.getCurrentPath()).toBe('src')
    expect(harness.viewTargets).toEqual(['src'])
    expect(harness.entryNames()).toEqual(['z.txt', 'adir', 'link', 'dev0'])

    const fileRow = harness.entryRow('z.txt')
    expect(fileRow?.querySelector('.files-entry-kind')?.textContent).toContain('文件')
    expect(fileRow?.querySelector('.files-entry-kind')?.textContent).toContain('file')
    expect(fileRow?.querySelector('.files-entry-size')?.textContent).toBe(
      formatBytes(FILE_Z.size),
    )
    expect(fileRow?.querySelector('.files-entry-mtime')?.textContent).toBe(
      formatLocalTime(FILE_Z.mtimeMs),
    )
    expect(harness.entryRow('adir')?.querySelector('.files-entry-size')).toBeNull()
    expect(
      harness.entryRow('adir')?.querySelector('.files-entry-kind')?.textContent,
    ).toContain('dir')
    expect(
      harness.entryRow('link')?.querySelector('.files-entry-kind')?.textContent,
    ).toContain('symlink')
    expect(
      harness.entryRow('dev0')?.querySelector('.files-entry-kind')?.textContent,
    ).toContain('other')

    // Toolbar controls.
    expect(harness.buttonByText('刷新')).toBeDefined()
    expect(harness.buttonByText('上一级')).toBeDefined()
    expect(harness.buttonByText('新建文件夹')).toBeDefined()
    expect(harness.buttonByText('上传')).toBeDefined()
    expect(harness.buttonByText('加载更多')).toBeUndefined()

    // Entry actions: directories/symlinks can be opened; files/symlinks can be
    // downloaded; other entries only rename/delete (never read/write).
    expect(harness.button('open', 'adir')).toBeDefined()
    expect(harness.button('open', 'link')).toBeDefined()
    expect(harness.button('open', 'z.txt')).toBeUndefined()
    expect(harness.button('download', 'z.txt')).toBeDefined()
    expect(harness.button('download', 'link')).toBeDefined()
    expect(harness.button('download', 'adir')).toBeUndefined()
    expect(harness.button('download', 'dev0')).toBeUndefined()
    for (const name of ['z.txt', 'adir', 'link', 'dev0']) {
      expect(harness.button('rename', name)).toBeDefined()
      expect(harness.button('delete', name)).toBeDefined()
    }
  })

  it('uses root for an unbound target, shows / as title and omits target from the request', async () => {
    const harness = setup({
      request: () => listOutcome('', [], null),
    })

    await harness.mount()

    expect(harness.renderer.getCurrentPath()).toBe('')
    expect(harness.title()).toBe('/')
    expect(harness.viewTargets).toEqual([''])
    const init = harness.requests[0].init
    expect(init).toBeDefined()
    expect(init?.instanceId).toBe('fs-1')
    expect(init?.params).toEqual({ path: '' })
    expect(Object.prototype.hasOwnProperty.call(init, 'target')).toBe(false)
    expect(harness.statusText()).toBe('目录为空')
    expect(harness.errorText()).toBe('')
    expect(harness.button('up')?.disabled).toBe(true)
  })

  it('shows an empty directory as a normal state', async () => {
    const harness = setup({ request: () => listOutcome('', [], null) })
    await harness.mount()
    expect(harness.entryNames()).toEqual([])
    expect(harness.statusText()).toBe('目录为空')
    expect(harness.errorText()).toBe('')
    expect(harness.container.querySelector('.files-error')?.hasAttribute('hidden')).toBe(
      true,
    )
  })

  it('paginates with nextCursor, appends without sorting, and refresh drops the cursor', async () => {
    let firstPageCalls = 0
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        expect(op).toBe('list')
        if (init?.params?.cursor === 'c1') {
          return listOutcome('src', [{ name: 'a-later', kind: 'file', size: 1, mtimeMs: 1 }], null)
        }
        firstPageCalls += 1
        if (firstPageCalls === 1) {
          return listOutcome(
            'src',
            [{ name: 'z-first', kind: 'file', size: 1, mtimeMs: 1 }],
            'c1',
          )
        }
        return listOutcome('src', [{ name: 'refreshed', kind: 'file', size: 1, mtimeMs: 1 }], null)
      },
    })

    await harness.mount()
    expect(harness.entryNames()).toEqual(['z-first'])
    expect(harness.buttonByText('加载更多')).toBeDefined()

    harness.click('load-more')
    await flushAsync()

    expect(harness.lastRequest('list')?.init?.params).toEqual({
      path: 'src',
      cursor: 'c1',
    })
    expect(harness.lastRequest('list')?.init?.instanceId).toBe('fs-1')
    expect(harness.entryNames()).toEqual(['z-first', 'a-later'])
    expect(harness.buttonByText('加载更多')).toBeUndefined()

    harness.click('refresh')
    await flushAsync()

    expect(harness.lastRequest('list')?.init?.params).toEqual({ path: 'src' })
    expect(harness.entryNames()).toEqual(['refreshed'])
  })

  it('reloads the first page when a pagination cursor is rejected', async () => {
    let firstPageCalls = 0
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        expect(op).toBe('list')
        if (init?.params?.cursor !== undefined) {
          throw { code: 'fs.invalid_cursor', message: 'stale cursor', retryable: false }
        }
        firstPageCalls += 1
        if (firstPageCalls === 1) {
          return listOutcome('src', [{ name: 'a', kind: 'file', size: 1, mtimeMs: 1 }], 'c1')
        }
        return listOutcome(
          'src',
          [
            { name: 'a', kind: 'file', size: 1, mtimeMs: 1 },
            { name: 'b', kind: 'file', size: 1, mtimeMs: 1 },
          ],
          null,
        )
      },
    })

    await harness.mount()
    harness.click('load-more')
    await flushAsync()

    const listCalls = harness.requestsOf('list')
    expect(listCalls.map((call) => call.init?.params?.cursor)).toEqual([
      undefined,
      'c1',
      undefined,
    ])
    expect(harness.entryNames()).toEqual(['a', 'b'])
    expect(harness.errorText()).toBe('')
  })
})

describe('FilesRenderer navigation', () => {
  it('navigates via entry names, breadcrumbs and up, and reports every path change', async () => {
    const tree: Record<string, unknown[]> = {
      '': [{ name: 'src', kind: 'dir', mtimeMs: 1 }],
      src: [{ name: 'sub', kind: 'dir', mtimeMs: 1 }],
      'src/sub': [],
    }
    const harness = setup({
      request: (_capability, op, init) => {
        expect(op).toBe('list')
        const path = String(init?.params?.path ?? '')
        return listOutcome(path, tree[path] ?? [], null)
      },
    })

    await harness.mount()
    expect(harness.title()).toBe('/')
    expect(harness.renderer.getCurrentPath()).toBe('')
    expect(harness.viewTargets).toEqual([''])

    harness.click('open', 'src')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('src')
    expect(harness.title()).toBe('src')
    expect(harness.viewTargets).toEqual(['', 'src'])
    expect(harness.lastRequest('list')?.init?.params).toEqual({ path: 'src' })
    expect(harness.button('up')?.disabled).toBe(false)

    harness.click('open', 'sub')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('src/sub')
    expect(harness.title()).toBe('src/sub')
    expect(harness.viewTargets.at(-1)).toBe('src/sub')

    // Breadcrumb segment for "src".
    harness.clickByText('src', 'navigate')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('src')
    expect(harness.title()).toBe('src')
    expect(harness.viewTargets.at(-1)).toBe('src')

    // Up to the root.
    harness.click('up')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('')
    expect(harness.title()).toBe('/')
    expect(harness.viewTargets.at(-1)).toBe('')
    expect(harness.button('up')?.disabled).toBe(true)

    // Root breadcrumb reloads the root without a path change.
    const targetCountBefore = harness.viewTargets.length
    harness.clickByText('/', 'navigate')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('')
    expect(harness.viewTargets).toHaveLength(targetCountBefore)
    expect(harness.lastRequest('list')?.init?.params).toEqual({ path: '' })
  })

  it('drops stale slow list responses so they cannot overwrite a newer path', async () => {
    let resolveSrc!: (outcome: RendererRequestOutcome) => void
    let resolveRoot!: (outcome: RendererRequestOutcome) => void
    const srcResponse = new Promise<RendererRequestOutcome>((resolve) => {
      resolveSrc = resolve
    })
    const rootResponse = new Promise<RendererRequestOutcome>((resolve) => {
      resolveRoot = resolve
    })
    const harness = setup({
      target: 'src',
      request: (_capability, _op, init) => {
        const path = String(init?.params?.path ?? '')
        return path === 'src' ? srcResponse : rootResponse
      },
    })

    const mountPromise = harness.mount()
    expect(harness.requests.map((request) => request.init?.params?.path)).toEqual(['src'])

    harness.clickByText('/', 'navigate')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('')
    expect(harness.viewTargets).toEqual(['src', ''])
    expect(harness.requests.map((request) => request.init?.params?.path)).toEqual([
      'src',
      '',
    ])

    // The slow "src" response arrives after the user moved to root.
    resolveSrc(
      listOutcome('src', [{ name: 'stale', kind: 'file', size: 1, mtimeMs: 1 }], null),
    )
    await flushAsync()
    expect(harness.entryNames()).toEqual([])
    expect(harness.renderer.getCurrentPath()).toBe('')

    resolveRoot(
      listOutcome('', [{ name: 'fresh', kind: 'file', size: 1, mtimeMs: 1 }], null),
    )
    await mountPromise
    await flushAsync()
    expect(harness.entryNames()).toEqual(['fresh'])
    expect(harness.title()).toBe('/')
  })

  it('works when the optional setViewTarget callback is absent', async () => {
    const harness = setup({
      provideSetViewTarget: false,
      request: (_capability, op, init) => {
        expect(op).toBe('list')
        const path = String(init?.params?.path ?? '')
        return listOutcome(
          path,
          path === '' ? [{ name: 'src', kind: 'dir', mtimeMs: 1 }] : [],
          null,
        )
      },
    })

    await expect(harness.mount()).resolves.toBeUndefined()
    harness.click('open', 'src')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('src')
    expect(harness.viewTargets).toEqual([])
  })
})

describe('FilesRenderer list errors', () => {
  it('shows fs.not_found and offers a recoverable path back to the root', async () => {
    const harness = setup({
      target: 'src/gone',
      request: (_capability, op, init) => {
        expect(op).toBe('list')
        const path = String(init?.params?.path ?? '')
        if (path === '') {
          return listOutcome('', [{ name: 'src', kind: 'dir', mtimeMs: 1 }], null)
        }
        throw { code: 'fs.not_found', message: 'missing dir', retryable: false }
      },
    })

    await harness.mount()

    expect(harness.errorText()).toContain('fs.not_found')
    expect(harness.errorText()).toContain('missing dir')
    expect(harness.statusText()).toBe('加载失败')
    expect(harness.renderer.getCurrentPath()).toBe('src/gone')
    expect(harness.entryNames()).toEqual([])
    expect(harness.buttonByText('返回上级')).toBeDefined()
    expect(harness.buttonByText('回到根目录')).toBeDefined()

    harness.click('go-root')
    await flushAsync()
    expect(harness.renderer.getCurrentPath()).toBe('')
    expect(harness.title()).toBe('/')
    expect(harness.entryNames()).toEqual(['src'])
    expect(harness.errorText()).toBe('')
    expect(harness.statusText()).toBe('共 1 项')
    expect(harness.viewTargets.at(-1)).toBe('')
  })

  it('reports malformed results explicitly instead of crashing, and keeps the old list on refresh failure', async () => {
    let first = true
    const harness = setup({
      target: 'src',
      request: (_capability, _op, init) => {
        expect(init?.params?.path).toBe('src')
        if (first) {
          first = false
          return listOutcome(
            'src',
            [{ name: 'keep.txt', kind: 'file', size: 10, mtimeMs: 1 }],
            null,
          )
        }
        return { result: { path: 'src', entries: 'not-an-array', nextCursor: null }, streams: {} }
      },
    })

    await harness.mount()
    expect(harness.entryNames()).toEqual(['keep.txt'])

    harness.click('refresh')
    await flushAsync()
    expect(harness.entryNames()).toEqual(['keep.txt'])
    expect(harness.errorText()).toContain('格式异常')
    expect(harness.statusText()).toBe('加载失败')
  })

  it('rejects unsafe entry names and paths in server results', async () => {
    const harness = setup({
      target: 'src',
      request: () => listOutcome('src', [{ name: '..', kind: 'dir', mtimeMs: 1 }], null),
    })
    await expect(harness.mount()).resolves.toBeUndefined()
    expect(harness.errorText()).toContain('格式异常')
    expect(harness.entryNames()).toEqual([])

    const second = setup({
      target: 'src',
      request: () => listOutcome('/etc', [], null),
    })
    await expect(second.mount()).resolves.toBeUndefined()
    expect(second.errorText()).toContain('路径')
    expect(second.renderer.getCurrentPath()).toBe('src')
  })

  it('renders hostile server text as text, never as HTML', async () => {
    const evilName = '<img src=x onerror=alert(1)>'
    const evilMessage = '<img src=x onerror=alert(2)>'
    let first = true
    const harness = setup({
      target: 'src',
      request: (_capability, _op, init) => {
        expect(init?.params?.path).toBe('src')
        if (first) {
          first = false
          return listOutcome(
            'src',
            [{ name: evilName, kind: 'file', size: 1, mtimeMs: 1 }],
            null,
          )
        }
        throw { code: 'fs.io', message: evilMessage, retryable: true }
      },
    })

    await harness.mount()
    expect(harness.entryNames()).toEqual([evilName])
    expect(harness.container.querySelector('img')).toBeNull()
    expect(harness.container.textContent).toContain(evilName)

    harness.click('refresh')
    await flushAsync()
    expect(harness.container.querySelector('img')).toBeNull()
    expect(harness.errorText()).toContain(evilMessage)
    // The refresh failed, so the previous list is preserved.
    expect(harness.entryNames()).toEqual([evilName])
  })
})

describe('FilesRenderer unmount', () => {
  it('removes DOM and listeners, never calls server stop/delete, and is idempotent', async () => {
    const harness = setup({ target: 'src', request: () => listOutcome('src', [], null) })
    await harness.mount()
    expect(harness.connection.listenerCount()).toBe(1)
    expect(harness.container.childElementCount).toBeGreaterThan(0)

    await harness.renderer.unmount()

    expect(harness.connection.listenerCount()).toBe(0)
    expect(harness.container.childNodes).toHaveLength(0)
    expect(harness.requests.map((request) => request.op)).toEqual(['list'])
    expect(harness.window.confirmCalls).toHaveLength(0)
    await expect(harness.renderer.unmount()).resolves.toBeUndefined()
    await harness.unmount()
  })

  it('ignores a list response that arrives after unmount', async () => {
    let resolveList!: (outcome: RendererRequestOutcome) => void
    const response = new Promise<RendererRequestOutcome>((resolve) => {
      resolveList = resolve
    })
    const harness = setup({ target: 'src', request: () => response })
    const mountPromise = harness.mount()

    expect(harness.requests.map((request) => request.op)).toEqual(['list'])
    await harness.renderer.unmount()
    resolveList(
      listOutcome('src', [{ name: 'late', kind: 'file', size: 1, mtimeMs: 1 }], null),
    )
    await mountPromise
    await flushAsync()

    expect(harness.container.childNodes).toHaveLength(0)
    expect(harness.entryNames()).toEqual([])
    expect(harness.renderer.getCurrentPath()).toBe('')
  })
})
