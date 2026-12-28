// @vitest-environment jsdom
import { afterEach, describe, expect, it } from 'vitest'

import { ClientError } from '../../src/protocol/errors'
import type { RendererRequestOutcome } from '../../src/renderers'
import {
  FilesHarness,
  flushAsync,
  listOutcome,
  type FilesHarnessOptions,
  type FilesRequestHandler,
} from './support/files-fakes'

const URL_1 = 'https://example.test/archive.zip'
const URL_2 = 'https://example.test/other.zip'
const CAPS = ['fs.v1', 'webtask.v1'] as const
const POLL_MS = 3
const JOB_ID = 'job-1'

const harnesses: FilesHarness[] = []

function setup(options: FilesHarnessOptions = {}): FilesHarness {
  const harness = new FilesHarness({
    target: 'docs',
    workspaceId: 'ws-1',
    capabilities: [...CAPS],
    webtaskPollIntervalMs: POLL_MS,
    ...options,
  })
  harnesses.push(harness)
  return harness
}

afterEach(async () => {
  while (harnesses.length > 0) {
    const harness = harnesses.pop()
    if (harness) await harness.unmount()
  }
})

/** Probe result with a successful direct-download classification. */
function probeResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    direct: true,
    reason: 'attachment',
    status: 200,
    contentType: 'application/zip',
    filename: 'archive.zip',
    size: 2048,
    finalUrl: 'https://cdn.example.test/archive.zip',
    ...overrides,
  }
}

function statusResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    jobId: JOB_ID,
    state: 'running',
    bytes: 0,
    total: 0,
    path: 'docs/archive.zip',
    error: '',
    ...overrides,
  }
}

function ok(result: unknown): RendererRequestOutcome {
  return { result, streams: {} }
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

async function waitUntil(
  predicate: () => boolean,
  message: string,
  timeoutMs = 2_000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error(`timed out: ${message}`)
    await sleep(2)
  }
}

function panel(harness: FilesHarness): HTMLElement {
  const el = harness.container.querySelector<HTMLElement>('.webtask-panel')
  if (!el) throw new Error('webtask panel not found')
  return el
}

function panelText(harness: FilesHarness, selector: string): string {
  return panel(harness).querySelector(selector)?.textContent ?? ''
}

function roleInput(harness: FilesHarness, role: string): HTMLInputElement {
  const el = panel(harness).querySelector<HTMLInputElement>(`[data-role="${role}"]`)
  if (!el) throw new Error(`webtask input ${role} not found`)
  return el
}

function setValue(input: HTMLInputElement, value: string): void {
  input.value = value
  input.dispatchEvent(new Event('input', { bubbles: true }))
}

async function openAndProbeDirect(harness: FilesHarness, url = URL_1): Promise<void> {
  harness.click('web-download')
  setValue(roleInput(harness, 'webtask-url'), url)
  harness.click('webtask-probe')
  await waitUntil(
    () => harness.requestsOf('probe').length >= 1,
    'probe request',
  )
  await waitUntil(
    () => panelText(harness, '.webtask-result').includes('可直接取回：是'),
    'direct probe result',
  )
}

function listHandler(
  entries: unknown[],
  handler: FilesRequestHandler,
): FilesRequestHandler {
  return (capability, op, init) => {
    if (capability === 'fs.v1' && op === 'list') {
      return listOutcome(String(init?.params?.path ?? ''), entries, null)
    }
    return handler(capability, op, init)
  }
}

describe('FilesRenderer web download panel', () => {
  it('hides the 从网页取回 button unless welcome capabilities include webtask.v1', async () => {
    const without = setup({
      capabilities: ['fs.v1', 'browser.v1'],
      request: listHandler([], () => {
        throw new Error('unexpected webtask request')
      }),
    })
    await without.mount()
    const hiddenButton = without.button('web-download')
    expect(hiddenButton).toBeDefined()
    expect(hiddenButton?.hidden).toBe(true)
    // The toolbar still has the pre-existing controls.
    expect(without.button('upload')).toBeDefined()
    expect(without.button('refresh')).toBeDefined()

    // Even a programmatic click on the hidden entry does not open the panel.
    without.click('web-download')
    expect(panel(without).hidden).toBe(true)
    await without.unmount()

    const withCapability = setup({
      capabilities: [...CAPS],
      request: (capability, op, init) => {
        if (capability === 'fs.v1' && op === 'list') {
          return listOutcome(String(init?.params?.path ?? ''), [], null)
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      },
    })
    await withCapability.mount()
    expect(withCapability.button('web-download')?.hidden).toBe(false)
  })

  it('opens and closes the inline panel without persisting layout or target', async () => {
    const harness = setup({
      request: listHandler([], () => {
        throw new Error('unexpected request')
      }),
    })
    await harness.mount()
    const viewTargetsBefore = [...harness.viewTargets]
    expect(panel(harness).hidden).toBe(true)

    harness.click('web-download')
    expect(panel(harness).hidden).toBe(false)
    expect(roleInput(harness, 'webtask-url')).toBeDefined()
    expect(roleInput(harness, 'webtask-name')).toBeDefined()
    expect(harness.button('webtask-probe')?.disabled).toBe(false)
    expect(harness.button('webtask-download')?.disabled).toBe(true)
    expect(harness.button('webtask-close')).toBeDefined()
    expect(panelText(harness, '.webtask-status')).toContain('检测')
    expect(harness.viewTargets).toEqual(viewTargetsBefore)

    harness.click('webtask-close')
    expect(panel(harness).hidden).toBe(true)
    await flushAsync()
    expect(harness.viewTargets).toEqual(viewTargetsBefore)
  })

  it('probes, shows direct metadata, prefills an empty filename and enables download', async () => {
    let probeCalls = 0
    const harness = setup({
      request: (capability, op, init) => {
        if (capability === 'fs.v1' && op === 'list') {
          return listOutcome(String(init?.params?.path ?? ''), [], null)
        }
        if (capability === 'webtask.v1' && op === 'probe') {
          probeCalls += 1
          return ok(
            probeResult({
              filename: probeCalls === 1 ? 'archive.zip' : 'server-name.bin',
            }),
          )
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      },
    })
    await harness.mount()
    harness.click('web-download')
    const nameInput = roleInput(harness, 'webtask-name')
    setValue(roleInput(harness, 'webtask-url'), URL_1)
    harness.click('webtask-probe')

    await waitUntil(
      () => panelText(harness, '.webtask-result').includes('可直接取回：是'),
      'direct probe result',
    )
    expect(harness.requestsOf('probe')).toHaveLength(1)
    expect(harness.lastRequest('probe')?.init).toEqual({
      params: { url: URL_1 },
    })
    const resultText = panelText(harness, '.webtask-result')
    expect(resultText).toContain('原因：')
    expect(resultText).toContain('状态码：200')
    expect(resultText).toContain('内容类型：application/zip')
    expect(resultText).toContain('建议文件名：archive.zip')
    expect(resultText).toContain('2.00 KiB')
    expect(nameInput.value).toBe('archive.zip')
    expect(harness.button('webtask-download')?.disabled).toBe(false)
    expect(panelText(harness, '.webtask-hint')).toBe('')
    expect(panelText(harness, '.webtask-error')).toBe('')

    // A non-empty filename is never overwritten by a later probe.
    setValue(nameInput, 'mine.zip')
    setValue(roleInput(harness, 'webtask-url'), URL_2)
    await flushAsync()
    expect(panelText(harness, '.webtask-result')).toBe('')
    expect(harness.button('webtask-download')?.disabled).toBe(true)
    harness.click('webtask-probe')
    await waitUntil(() => probeCalls === 2, 'second probe')
    await waitUntil(
      () => panelText(harness, '.webtask-result').includes('可直接取回：是'),
      'second direct probe result',
    )
    expect(nameInput.value).toBe('mine.zip')
    expect(harness.button('webtask-download')?.disabled).toBe(false)
  })

  it('shows a clear client-browser fallback when the server cannot download directly', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') {
          return ok(
            probeResult({
              direct: false,
              reason: 'webtask.auth_required',
              status: 401,
              contentType: 'text/html',
              filename: 'login.html',
            }),
          )
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    harness.click('web-download')
    setValue(roleInput(harness, 'webtask-url'), URL_1)
    harness.click('webtask-probe')
    await waitUntil(
      () => panelText(harness, '.webtask-result').includes('可直接取回：否'),
      'fallback probe result',
    )

    const resultText = panelText(harness, '.webtask-result')
    expect(resultText).toContain('原因：需要登录')
    expect(resultText).toContain('状态码：401')
    expect(resultText).toContain('内容类型：text/html')
    const hint = panel(harness).querySelector<HTMLElement>('.webtask-hint')
    expect(hint?.hidden).toBe(false)
    expect(hint?.textContent).toContain('服务器无法直接取回')
    expect(hint?.textContent).toContain('客户端浏览器打开并下载后上传到工作区')
    expect(harness.button('webtask-download')?.disabled).toBe(true)
    expect(roleInput(harness, 'webtask-name').value).toBe('')
    expect(panelText(harness, '.webtask-status')).toContain('无法直接取回')
  })

  it('maps probe request errors to readable text and keeps download disabled', async () => {
    const cases: Array<[string, string]> = [
      ['webtask.auth_required', '目标需要登录'],
      ['webtask.html_page', '网页'],
      ['webtask.private_address', '公网地址'],
      ['webtask.network', '网络错误'],
    ]
    for (const [code, expected] of cases) {
      const harness = setup({
        request: listHandler([], (capability, op) => {
          if (capability === 'webtask.v1' && op === 'probe') {
            throw new ClientError(code, 'detail')
          }
          throw new Error(`unexpected request ${capability}/${op}`)
        }),
      })
      await harness.mount()
      harness.click('web-download')
      setValue(roleInput(harness, 'webtask-url'), URL_1)
      harness.click('webtask-probe')
      await waitUntil(
        () => panelText(harness, '.webtask-error').includes(expected),
        `probe error ${code}`,
      )
      expect(panelText(harness, '.webtask-error')).toContain(code)
      expect(panelText(harness, '.webtask-status')).toContain('检测失败')
      expect(harness.button('webtask-download')?.disabled).toBe(true)
      expect(harness.button('webtask-probe')?.disabled).toBe(false)
      await harness.unmount()
    }
  })

  it('invalidates a probe when the URL changes and does not download a stale result', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    expect(harness.button('webtask-download')?.disabled).toBe(false)

    setValue(roleInput(harness, 'webtask-url'), URL_2)
    expect(panelText(harness, '.webtask-result')).toBe('')
    expect(harness.button('webtask-download')?.disabled).toBe(true)
    expect(panelText(harness, '.webtask-status')).toContain('重新检测')
    // The disabled button cannot start a download with a stale probe.
    harness.click('webtask-download')
    await flushAsync()
    expect(panelText(harness, '.webtask-error')).toBe('')
    expect(harness.requestsOf('download')).toHaveLength(0)
  })

  it('downloads to the bound workspace/current path, polls progress and refreshes the listing on success', async () => {
    let listed: unknown[] = [{ name: 'old.txt', kind: 'file', size: 1, mtimeMs: 1 }]
    let releaseFirstStatus: (() => void) | undefined
    const firstStatusGate = new Promise<void>((resolve) => {
      releaseFirstStatus = resolve
    })
    let statusCalls = 0

    const harness = setup({
      request: (capability, op, init) => {
        if (capability === 'fs.v1' && op === 'list') {
          return listOutcome(String(init?.params?.path ?? ''), listed, null)
        }
        if (capability === 'webtask.v1' && op === 'probe') {
          return ok(probeResult())
        }
        if (capability === 'webtask.v1' && op === 'download') {
          const path = String(init?.params?.path ?? '')
          const name = path.split('/').pop() ?? path
          listed = [...listed, { name, kind: 'file', size: 100, mtimeMs: 2 }]
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          statusCalls += 1
          if (statusCalls === 1) {
            return firstStatusGate.then(() =>
              ok(statusResult({ state: 'running', bytes: 50, total: 100 })),
            )
          }
          return ok(statusResult({ state: 'succeeded', bytes: 100, total: 100 }))
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      },
    })
    await harness.mount()
    expect(harness.entryNames()).toEqual(['old.txt'])
    await openAndProbeDirect(harness)
    expect(roleInput(harness, 'webtask-name').value).toBe('archive.zip')

    harness.click('webtask-download')
    await waitUntil(() => harness.requestsOf('status').length >= 1, 'first status poll')
    releaseFirstStatus?.()
    await waitUntil(
      () => panelText(harness, '.webtask-progress').includes('50 B / 100 B'),
      'running progress',
    )
    expect(panelText(harness, '.webtask-progress')).toContain('50%')
    expect(panelText(harness, '.webtask-status')).toContain('取回中')

    await waitUntil(
      () => panelText(harness, '.webtask-result').includes('已取回到工作区：docs/archive.zip'),
      'download success',
    )
    await waitUntil(() => harness.entryNames().includes('archive.zip'), 'listing refresh')

    expect(harness.requestsOf('download')).toHaveLength(1)
    expect(harness.lastRequest('download')?.init?.params).toEqual({
      url: URL_1,
      workspaceId: 'ws-1',
      path: 'docs/archive.zip',
    })
    expect(harness.requestsOf('status').length).toBeGreaterThanOrEqual(2)
    for (const request of harness.requestsOf('status')) {
      expect(request.init?.params).toEqual({ jobId: JOB_ID })
    }
    expect(harness.requestsOf('list')).toHaveLength(2)
    expect(harness.lastRequest('list')?.init?.params).toEqual({ path: 'docs' })
    expect(panelText(harness, '.webtask-status')).toContain('取回完成')
    expect(panelText(harness, '.webtask-progress')).toContain('已取回 100 B')
    expect(panelText(harness, '.webtask-error')).toBe('')
    expect(harness.button('webtask-download')?.disabled).toBe(true)
    expect(roleInput(harness, 'webtask-url').disabled).toBe(false)
    // Workspace-relative path only; never a host absolute path.
    expect(panel(harness).textContent).not.toContain('/home/')
  })

  it('asks the user to rename on webtask.exists and retries with the new filename', async () => {
    let listed: unknown[] = [{ name: 'old.txt', kind: 'file', size: 1, mtimeMs: 1 }]
    let downloadCalls = 0
    const harness = setup({
      request: (capability, op, init) => {
        if (capability === 'fs.v1' && op === 'list') {
          return listOutcome(String(init?.params?.path ?? ''), listed, null)
        }
        if (capability === 'webtask.v1' && op === 'probe') {
          return ok(probeResult())
        }
        if (capability === 'webtask.v1' && op === 'download') {
          downloadCalls += 1
          if (downloadCalls === 1) {
            throw new ClientError('webtask.exists', 'target exists')
          }
          const path = String(init?.params?.path ?? '')
          listed = [
            ...listed,
            { name: path.split('/').pop() ?? path, kind: 'file', size: 100, mtimeMs: 2 },
          ]
          return ok({ jobId: 'job-rename' })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(
            statusResult({
              jobId: 'job-rename',
              state: 'succeeded',
              bytes: 100,
              total: 100,
              path: 'docs/renamed.zip',
            }),
          )
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: 'job-rename', state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      },
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    const nameInput = roleInput(harness, 'webtask-name')

    harness.click('webtask-download')
    await waitUntil(
      () => panelText(harness, '.webtask-error').includes('目标文件已存在'),
      'exists error',
    )
    expect(panelText(harness, '.webtask-error')).toContain('修改文件名')
    expect(panelText(harness, '.webtask-status')).toContain('创建失败')
    expect(harness.button('webtask-download')?.disabled).toBe(false)
    expect(harness.requestsOf('download')).toHaveLength(1)

    setValue(nameInput, 'renamed.zip')
    harness.click('webtask-download')
    await waitUntil(
      () => panelText(harness, '.webtask-result').includes('已取回到工作区：docs/renamed.zip'),
      'renamed success',
    )
    await waitUntil(() => harness.entryNames().includes('renamed.zip'), 'renamed listing')
    expect(harness.requestsOf('download')).toHaveLength(2)
    expect(harness.lastRequest('download')?.init?.params).toEqual({
      url: URL_1,
      workspaceId: 'ws-1',
      path: 'docs/renamed.zip',
    })
  })

  it('shows a readable error for a failed job and stops polling', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(
            statusResult({
              state: 'failed',
              bytes: 10,
              total: 100,
              error: 'webtask.network: connection reset',
            }),
          )
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await waitUntil(
      () => panelText(harness, '.webtask-error').includes('网络错误'),
      'failed status error',
    )
    expect(panelText(harness, '.webtask-error')).toContain('webtask.network')
    expect(panelText(harness, '.webtask-status')).toContain('取回失败')
    expect(harness.button('webtask-download')?.disabled).toBe(false)
    expect(roleInput(harness, 'webtask-url').disabled).toBe(false)
    expect(harness.requestsOf('list')).toHaveLength(1)

    const statusCount = harness.requestsOf('status').length
    await sleep(POLL_MS * 4)
    expect(harness.requestsOf('status').length).toBe(statusCount)
    expect(harness.requestsOf('list')).toHaveLength(1)
  })

  it('shows a canceled job and allows retry', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(
            statusResult({
              state: 'canceled',
              bytes: 0,
              total: 100,
              error: 'webtask.canceled',
            }),
          )
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await waitUntil(
      () => panelText(harness, '.webtask-status').includes('取回已取消'),
      'canceled status',
    )
    expect(panelText(harness, '.webtask-error')).toContain('取回已取消')
    expect(harness.button('webtask-download')?.disabled).toBe(false)
    expect(harness.requestsOf('list')).toHaveLength(1)
    await sleep(POLL_MS * 4)
    expect(harness.requestsOf('status')).toHaveLength(1)
  })

  it('validates the filename as a single segment before requesting download', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(statusResult({ state: 'canceled', error: 'webtask.canceled' }))
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    const nameInput = roleInput(harness, 'webtask-name')

    const invalid = ['', '   ', 'a/b', 'a\\b', '/abs', '.', '..', 'C:\\x']
    for (const name of invalid) {
      setValue(nameInput, name)
      harness.click('webtask-download')
      await flushAsync()
      expect(panelText(harness, '.webtask-error').length).toBeGreaterThan(0)
      expect(harness.requestsOf('download')).toHaveLength(0)
    }

    setValue(nameInput, 'clean.zip')
    harness.click('webtask-download')
    await waitUntil(
      () => harness.requestsOf('download').length === 1,
      'valid download request',
    )
    expect(harness.lastRequest('download')?.init?.params).toEqual({
      url: URL_1,
      workspaceId: 'ws-1',
      path: 'docs/clean.zip',
    })
    harness.click('webtask-close')
    await waitUntil(() => panel(harness).hidden, 'panel close')
  })

  it('refuses to start a download without a bound workspace', async () => {
    const harness = setup({
      workspaceId: undefined,
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await flushAsync()
    expect(panelText(harness, '.webtask-error')).toContain('未绑定工作区')
    expect(harness.requestsOf('download')).toHaveLength(0)
  })

  it('stops polling but leaves the active job running when the panel is closed', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(statusResult({ state: 'running', bytes: 10, total: 100 }))
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await waitUntil(() => harness.requestsOf('status').length >= 1, 'status polling')
    expect(harness.button('webtask-cancel')?.hidden).toBe(false)

    harness.click('webtask-close')
    expect(panel(harness).hidden).toBe(true)
    await flushAsync()
    // Closing the panel is local cleanup only: the job continues server-side
    // (management → tasks lists it) and there is no automatic cancel request.
    expect(harness.requestsOf('cancel')).toHaveLength(0)

    const statusCount = harness.requestsOf('status').length
    await sleep(POLL_MS * 5)
    expect(harness.requestsOf('status').length).toBe(statusCount)
  })

  it('stops polling on unmount without auto-canceling the active job', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(statusResult({ state: 'running', bytes: 10, total: 100 }))
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await waitUntil(() => harness.requestsOf('status').length >= 1, 'status polling')

    const statusCount = harness.requestsOf('status').length
    await expect(harness.unmount()).resolves.toBeUndefined()
    expect(harness.requestsOf('cancel')).toHaveLength(0)
    expect(harness.container.childNodes).toHaveLength(0)

    await sleep(POLL_MS * 5)
    expect(harness.requestsOf('status').length).toBe(statusCount)
  })

  it('explicitly cancels an active queued job from the panel and updates state/error', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(statusResult({ state: 'queued', bytes: 0, total: 100 }))
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    expect(harness.button('webtask-cancel')?.hidden).toBe(true)
    harness.click('webtask-download')
    await waitUntil(
      () =>
        harness.requestsOf('status').length >= 1 &&
        harness.button('webtask-cancel')?.hidden === false,
      'active cancel button',
    )
    expect(harness.button('webtask-cancel')?.disabled).toBe(false)
    expect(panelText(harness, '.webtask-status')).toContain('排队中')

    harness.click('webtask-cancel')
    await waitUntil(() => harness.requestsOf('cancel').length === 1, 'explicit cancel request')
    expect(harness.lastRequest('cancel')?.init?.params).toEqual({ jobId: JOB_ID })
    await waitUntil(
      () => panelText(harness, '.webtask-status').includes('取回已取消'),
      'canceled status',
    )
    expect(panelText(harness, '.webtask-error')).toContain('取回已取消')
    expect(harness.button('webtask-cancel')?.hidden).toBe(true)
    expect(harness.button('webtask-download')?.disabled).toBe(false)

    const statusCount = harness.requestsOf('status').length
    await sleep(POLL_MS * 5)
    expect(harness.requestsOf('status').length).toBe(statusCount)
  })

  it('keeps polling and reports an error when the explicit cancel request fails', async () => {
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return ok({ jobId: JOB_ID })
        }
        if (capability === 'webtask.v1' && op === 'status') {
          return ok(statusResult({ state: 'running', bytes: 10, total: 100 }))
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          throw new ClientError('webtask.network', 'cancel failed')
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await waitUntil(
      () => harness.button('webtask-cancel')?.hidden === false,
      'active cancel button',
    )
    harness.click('webtask-cancel')
    await waitUntil(
      () => panelText(harness, '.webtask-error').includes('网络错误'),
      'cancel failure error',
    )
    expect(panelText(harness, '.webtask-error')).toContain('cancel failed')
    expect(harness.button('webtask-cancel')?.hidden).toBe(false)
    expect(harness.button('webtask-cancel')?.disabled).toBe(false)
    await waitUntil(() => harness.requestsOf('status').length >= 2, 'polling continues')
  })

  it('does not auto-cancel a download response that arrives after the panel closes', async () => {
    let resolveDownload: ((outcome: RendererRequestOutcome) => void) | undefined
    const harness = setup({
      request: listHandler([], (capability, op) => {
        if (capability === 'webtask.v1' && op === 'probe') return ok(probeResult())
        if (capability === 'webtask.v1' && op === 'download') {
          return new Promise<RendererRequestOutcome>((resolve) => {
            resolveDownload = resolve
          })
        }
        if (capability === 'webtask.v1' && op === 'cancel') {
          return ok({ jobId: JOB_ID, state: 'canceled' })
        }
        throw new Error(`unexpected request ${capability}/${op}`)
      }),
    })
    await harness.mount()
    await openAndProbeDirect(harness)
    harness.click('webtask-download')
    await waitUntil(() => resolveDownload !== undefined, 'pending download request')
    harness.click('webtask-close')
    resolveDownload?.(ok({ jobId: JOB_ID }))
    await flushAsync()
    await sleep(POLL_MS * 2)
    expect(panel(harness).hidden).toBe(true)
    expect(harness.requestsOf('cancel')).toHaveLength(0)
    expect(harness.requestsOf('status')).toHaveLength(0)
  })
})
