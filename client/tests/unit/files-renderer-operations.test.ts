// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'

import type { RendererRequestOutcome } from '../../src/renderers'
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

function ok(): RendererRequestOutcome {
  return { result: {}, streams: {} }
}

describe('FilesRenderer local operations', () => {
  it('creates a folder with a validated single segment and refreshes on success', async () => {
    let entries: unknown[] = [{ name: 'old', kind: 'dir', mtimeMs: 1 }]
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        if (op === 'list') return listOutcome('src', entries, null)
        if (op === 'mkdir') {
          expect(init?.params).toEqual({ path: 'src/newdir' })
          entries = [...entries, { name: 'newdir', kind: 'dir', mtimeMs: 1 }]
          return ok()
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queuePrompt('newdir')

    await harness.mount()
    harness.click('mkdir')
    await flushAsync()

    expect(harness.window.promptCalls).toHaveLength(1)
    expect(harness.window.promptCalls[0].defaultValue).toBe('')
    expect(harness.requestsOf('mkdir')).toHaveLength(1)
    expect(harness.lastRequest('mkdir')?.init).toEqual({
      instanceId: 'fs-1',
      target: 'src',
      params: { path: 'src/newdir' },
    })
    expect(harness.entryNames()).toEqual(['old', 'newdir'])
    expect(harness.statusText()).toBe('共 2 项')
    expect(harness.errorText()).toBe('')
    // One list before, one list after the mkdir.
    expect(harness.requestsOf('list')).toHaveLength(2)
  })

  it('rejects invalid single-segment names for mkdir and rename without sending requests', async () => {
    let entries: unknown[] = [{ name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 }]
    const harness = setup({
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') return listOutcome('src', entries, null)
        throw new Error(`unexpected ${op}`)
      },
    })
    await harness.mount()

    for (const bad of ['..', '.', 'a/b', '../escape', 'bad\u0000name']) {
      harness.window.queuePrompt(bad)
      harness.click('mkdir')
      await flushAsync()
    }
    expect(harness.requestsOf('mkdir')).toHaveLength(0)
    expect(harness.errorText()).toContain('名称无效')

    // Same validation applies to rename.
    harness.window.queuePrompt('a/b')
    harness.click('rename', 'a.txt')
    await flushAsync()
    expect(harness.requestsOf('rename')).toHaveLength(0)
    expect(harness.errorText()).toContain('名称无效')
    expect(harness.entryNames()).toEqual(['a.txt'])
  })

  it('does nothing when prompt or the initial delete confirmation is cancelled', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [{ name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 }],
            null,
          )
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    await harness.mount()

    harness.window.queuePrompt(null)
    harness.click('mkdir')
    await flushAsync()
    expect(harness.requestsOf('mkdir')).toHaveLength(0)

    harness.window.queuePrompt(null)
    harness.click('rename', 'a.txt')
    await flushAsync()
    expect(harness.requestsOf('rename')).toHaveLength(0)

    harness.window.queueConfirm(false)
    harness.click('delete', 'a.txt')
    await flushAsync()
    expect(harness.requestsOf('remove')).toHaveLength(0)
    expect(harness.entryNames()).toEqual(['a.txt'])
    // No extra list request beyond mount.
    expect(harness.requestsOf('list')).toHaveLength(1)
  })

  it('keeps the list and shows readable errors when mkdir fails', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [{ name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 }],
            null,
          )
        }
        if (op === 'mkdir') {
          throw { code: 'fs.exists', message: 'folder exists', retryable: false }
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queuePrompt('taken')
    await harness.mount()

    harness.click('mkdir')
    await flushAsync()

    expect(harness.requestsOf('mkdir')).toHaveLength(1)
    expect(harness.entryNames()).toEqual(['a.txt'])
    expect(harness.errorText()).toContain('fs.exists')
    expect(harness.errorText()).toContain('folder exists')
    // No refresh after a failed operation.
    expect(harness.requestsOf('list')).toHaveLength(1)
  })

  it('renames within the current directory, asking to overwrite only files after fs.exists', async () => {
    let entries: unknown[] = [
      { name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 },
      { name: 'existing.txt', kind: 'file', size: 2, mtimeMs: 1 },
    ]
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        if (op === 'list') return listOutcome('src', entries, null)
        if (op === 'rename') {
          const params = init?.params ?? {}
          if (params.overwrite !== true) {
            throw { code: 'fs.exists', message: 'target exists', retryable: false }
          }
          entries = [{ name: 'existing.txt', kind: 'file', size: 1, mtimeMs: 2 }]
          return ok()
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queuePrompt('existing.txt')
    harness.window.queueConfirm(true)
    await harness.mount()

    harness.click('rename', 'a.txt')
    await flushAsync()

    const renames = harness.requestsOf('rename')
    expect(renames).toHaveLength(2)
    expect(renames[0].init?.params).toEqual({
      from: 'src/a.txt',
      to: 'src/existing.txt',
      overwrite: false,
    })
    expect(renames[1].init?.params).toEqual({
      from: 'src/a.txt',
      to: 'src/existing.txt',
      overwrite: true,
    })
    expect(harness.window.promptCalls[0].defaultValue).toBe('a.txt')
    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.window.confirmCalls[0]).toContain('覆盖')
    expect(harness.entryNames()).toEqual(['existing.txt'])
    expect(harness.errorText()).toBe('')
    expect(harness.requestsOf('list')).toHaveLength(2)
  })

  it('does not overwrite a file when the overwrite confirmation is declined', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [
              { name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 },
              { name: 'existing.txt', kind: 'file', size: 2, mtimeMs: 1 },
            ],
            null,
          )
        }
        if (op === 'rename') {
          throw { code: 'fs.exists', message: 'target exists', retryable: false }
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queuePrompt('existing.txt')
    harness.window.queueConfirm(false)
    await harness.mount()

    harness.click('rename', 'a.txt')
    await flushAsync()

    expect(harness.requestsOf('rename')).toHaveLength(1)
    expect(harness.requestsOf('rename')[0].init?.params).toMatchObject({
      overwrite: false,
    })
    expect(harness.entryNames()).toEqual(['a.txt', 'existing.txt'])
    expect(harness.requestsOf('list')).toHaveLength(1)
  })

  it('never offers overwrite confirmation when renaming a directory onto an existing target', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [
              { name: 'folder', kind: 'dir', mtimeMs: 1 },
              { name: 'taken', kind: 'dir', mtimeMs: 1 },
            ],
            null,
          )
        }
        if (op === 'rename') {
          throw { code: 'fs.exists', message: 'directory exists', retryable: false }
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queuePrompt('taken')
    await harness.mount()

    harness.click('rename', 'folder')
    await flushAsync()

    expect(harness.requestsOf('rename')).toHaveLength(1)
    expect(harness.window.confirmCalls).toHaveLength(0)
    expect(harness.errorText()).toContain('fs.exists')
    expect(harness.entryNames()).toEqual(['folder', 'taken'])
  })

  it('deletes a file after confirmation and refreshes, using no recursive flag', async () => {
    let entries: unknown[] = [
      { name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 },
      { name: 'b.txt', kind: 'file', size: 1, mtimeMs: 1 },
    ]
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        if (op === 'list') return listOutcome('src', entries, null)
        if (op === 'remove') {
          expect(init?.params).toEqual({ path: 'src/a.txt' })
          entries = entries.filter(
            (entry) => (entry as { name: string }).name !== 'a.txt',
          )
          return ok()
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queueConfirm(true)
    await harness.mount()

    harness.click('delete', 'a.txt')
    await flushAsync()

    expect(harness.window.confirmCalls).toHaveLength(1)
    expect(harness.window.confirmCalls[0]).toContain('src/a.txt')
    expect(harness.requestsOf('remove')).toHaveLength(1)
    expect(harness.entryNames()).toEqual(['b.txt'])
    expect(harness.requestsOf('list')).toHaveLength(2)
  })

  it('handles fs.not_empty by explaining the scope and allowing a confirmed recursive delete', async () => {
    let entries: unknown[] = [
      { name: 'dir', kind: 'dir', mtimeMs: 1 },
      { name: 'keep.txt', kind: 'file', size: 1, mtimeMs: 1 },
    ]
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        if (op === 'list') return listOutcome('src', entries, null)
        if (op === 'remove') {
          const params = init?.params ?? {}
          if (params.recursive !== true) {
            throw { code: 'fs.not_empty', message: 'directory not empty', retryable: false }
          }
          entries = entries.filter(
            (entry) => (entry as { name: string }).name !== 'dir',
          )
          return ok()
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queueConfirm(true)
    harness.window.queueConfirm(true)
    await harness.mount()

    harness.click('delete', 'dir')
    await flushAsync()

    const removes = harness.requestsOf('remove')
    expect(removes).toHaveLength(2)
    expect(removes[0].init?.params).toEqual({ path: 'src/dir' })
    expect(removes[1].init?.params).toEqual({ path: 'src/dir', recursive: true })
    expect(harness.window.confirmCalls).toHaveLength(2)
    expect(harness.window.confirmCalls[1]).toContain('递归')
    expect(harness.window.confirmCalls[1]).toContain('全部')
    expect(harness.entryNames()).toEqual(['keep.txt'])
    expect(harness.errorText()).toBe('')
    expect(harness.requestsOf('list')).toHaveLength(2)
  })

  it('keeps the non-empty directory and its error when the recursive delete is declined', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op, init) => {
        if (op === 'list') {
          return listOutcome('src', [{ name: 'dir', kind: 'dir', mtimeMs: 1 }], null)
        }
        if (op === 'remove') {
          expect(init?.params).toEqual({ path: 'src/dir' })
          throw { code: 'fs.not_empty', message: 'directory not empty', retryable: false }
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queueConfirm(true)
    harness.window.queueConfirm(false)
    await harness.mount()

    harness.click('delete', 'dir')
    await flushAsync()

    expect(harness.requestsOf('remove')).toHaveLength(1)
    expect(harness.window.confirmCalls).toHaveLength(2)
    expect(harness.entryNames()).toEqual(['dir'])
    expect(harness.errorText()).toContain('fs.not_empty')
    expect(harness.requestsOf('list')).toHaveLength(1)
  })

  it('keeps the list and surfaces errors for failed delete and rename retries', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [
              { name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 },
              { name: 'existing.txt', kind: 'file', size: 2, mtimeMs: 1 },
              { name: 'b.txt', kind: 'file', size: 1, mtimeMs: 1 },
            ],
            null,
          )
        }
        if (op === 'remove') {
          throw { code: 'fs.permission_denied', message: 'denied', retryable: false }
        }
        if (op === 'rename') {
          throw { code: 'fs.exists', message: 'exists', retryable: false }
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queueConfirm(true)
    harness.window.queuePrompt('existing.txt')
    await harness.mount()

    harness.click('delete', 'b.txt')
    await flushAsync()
    expect(harness.errorText()).toContain('fs.permission_denied')
    expect(harness.entryNames()).toEqual(['a.txt', 'existing.txt', 'b.txt'])
    expect(harness.requestsOf('list')).toHaveLength(1)

    // Overwrite attempt also fails with fs.exists; the error is preserved.
    harness.window.queueConfirm(true)
    harness.click('rename', 'a.txt')
    await flushAsync()
    expect(harness.requestsOf('rename')).toHaveLength(2)
    expect(harness.errorText()).toContain('fs.exists')
    expect(harness.entryNames()).toEqual(['a.txt', 'existing.txt', 'b.txt'])
    expect(harness.requestsOf('list')).toHaveLength(1)
  })

  it('treats unavailable dialogs as cancellation, never as silent confirmation', async () => {
    const harness = setup({
      window: null,
      target: 'src',
      request: (_capability, op) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [{ name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 }],
            null,
          )
        }
        throw new Error(`unexpected ${op}`)
      },
    })
    await harness.mount()

    harness.click('delete', 'a.txt')
    await flushAsync()
    expect(harness.requestsOf('remove')).toHaveLength(0)
    expect(harness.errorText()).toContain('确认对话框')

    harness.click('mkdir')
    await flushAsync()
    expect(harness.requestsOf('mkdir')).toHaveLength(0)
  })
})

describe('FilesRenderer operation request envelopes', () => {
  it('keeps instanceId at the top level and never puts it in params', async () => {
    const harness = setup({
      target: 'src',
      request: (_capability, op, _init) => {
        if (op === 'list') {
          return listOutcome(
            'src',
            [{ name: 'a.txt', kind: 'file', size: 1, mtimeMs: 1 }],
            null,
          )
        }
        if (op === 'mkdir') return ok()
        throw new Error(`unexpected ${op}`)
      },
    })
    harness.window.queuePrompt('x')
    await harness.mount()
    harness.click('mkdir')
    await flushAsync()

    const mkdir = harness.lastRequest('mkdir')?.init
    expect(mkdir?.instanceId).toBe('fs-1')
    expect(mkdir?.target).toBe('src')
    expect(mkdir?.params).toEqual({ path: 'src/x' })
    expect(Object.prototype.hasOwnProperty.call(mkdir?.params, 'instanceId')).toBe(false)
  })
})
