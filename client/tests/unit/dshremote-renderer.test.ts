// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import type {
  RendererConnectionState,
  RendererContext,
  RendererRequestInit,
  RendererRequestOutcome,
} from '../../src/renderers'
import { DshRemoteRenderer } from '../../src/renderers/dshremote'
import { ClientError } from '../../src/protocol/errors'
import { createTestHost } from './support/fakes'

const SESSION_ID = 'session-1'
const SECOND_ID = 'session-2'

interface RequestRecord {
  capability: string
  op: string
  init: RendererRequestInit | undefined
}

type Handler = (
  capability: string,
  op: string,
  init: RendererRequestInit | undefined,
) => Promise<RendererRequestOutcome> | RendererRequestOutcome

function session(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    sessionId: SESSION_ID,
    title: 'Build release',
    updatedAt: 1_790_000_000_000,
    running: true,
    blank: false,
    agentAvailable: true,
    origin: 'subagent',
    ...overrides,
  }
}

function listResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    sessions: [
      session(),
      session({
        sessionId: SECOND_ID,
        title: 'Read docs',
        running: false,
        origin: 'session',
        blank: true,
        agentAvailable: false,
      }),
    ],
    total: 2,
    offset: 0,
    limit: 20,
    hasMore: false,
    generatedAtMs: 1_790_000_000_100,
    ...overrides,
  }
}

function snapshotResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    sessionId: SESSION_ID,
    cursor: 42,
    hasMore: true,
    messages: [
      { kind: 'user', seq: 1, time: 1_790_000_000_000, text: '修一下构建脚本' },
      {
        kind: 'assistant',
        seq: 2,
        time: 1_790_000_000_100,
        text: '我先查看构建脚本',
        toolCalls: ['bash', 'read'],
      },
      { kind: 'tool_call', seq: 3, toolName: 'bash', text: 'secret arguments must not be rendered' },
      {
        kind: 'tool_result',
        seq: 4,
        text: 'exit code 0',
        toolName: 'bash',
        isError: true,
        truncated: true,
        attachments: { images: 2, files: 1 },
      },
    ],
    omittedRecords: 2,
    truncated: false,
    generatedAtMs: 1_790_000_000_200,
    ...overrides,
  }
}

function createContext(handler: Handler, initialStatus: RendererConnectionState = 'ready') {
  let status = initialStatus
  const requests: RequestRecord[] = []
  const targets: string[] = []
  const listeners = new Set<(state: RendererConnectionState) => void>()
  const ctx: RendererContext = {
    viewId: 'view-task',
    request: async (capability, op, init) => {
      requests.push({ capability, op, init })
      return await handler(capability, op, init)
    },
    host: createTestHost(),
    connection: {
      get status() {
        return status
      },
      limits: undefined,
      onStatusChange: (fn) => {
        listeners.add(fn)
        return () => listeners.delete(fn)
      },
    },
    lifecycle: { onVisibilityChange: () => () => undefined },
    setViewTarget: (target) => {
      targets.push(target)
    },
  }
  return {
    ctx,
    requests,
    targets,
    setStatus(next: RendererConnectionState): void {
      status = next
      for (const fn of [...listeners]) fn(next)
    },
    listenerCount(): number {
      return listeners.size
    },
  }
}

const mounted: Array<{ renderer: DshRemoteRenderer; container: HTMLElement }> = []

afterEach(async () => {
  while (mounted.length > 0) {
    const item = mounted.pop()
    if (item !== undefined) {
      await item.renderer.unmount()
      item.container.remove()
    }
  }
  document.body.replaceChildren()
  vi.restoreAllMocks()
})

async function mountRenderer(
  handler: Handler,
  options: { target?: string; status?: RendererConnectionState } = {},
) {
  const fixture = createContext(handler, options.status ?? 'ready')
  const container = document.createElement('div')
  document.body.append(container)
  const renderer = new DshRemoteRenderer()
  await renderer.mount(container, fixture.ctx, {
    capability: 'dshremote.v1',
    instanceId: 'dsh',
    ...(options.target !== undefined ? { target: options.target } : {}),
  })
  mounted.push({ renderer, container })
  return { ...fixture, renderer, container }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for dshremote renderer')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

function errorText(container: HTMLElement): string {
  return container.querySelector<HTMLElement>('.dshremote-error')?.textContent ?? ''
}

describe('DshRemoteRenderer', () => {
  it('loads the session list without a target and renders read-only status', async () => {
    const { container, requests, targets } = await mountRenderer(async (_cap, op) => {
      if (op === 'sessions.list') return { result: listResult(), streams: {} }
      throw new Error('snapshot must not run without a target')
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    expect(requests).toEqual([
      { capability: 'dshremote.v1', op: 'sessions.list', init: { params: { limit: 20, offset: 0 } } },
    ])
    expect(targets).toEqual([])
    expect(container.querySelector('.dshremote-readonly-badge')?.textContent).toBe('只读')
    expect(container.querySelector('.dshremote-readonly-hint')?.textContent).toContain('只读')
    expect(container.querySelector<HTMLButtonElement>('[data-action="dshremote-refresh"]')?.textContent).toBe('刷新')
    expect(container.querySelector('.dshremote-sessions')?.textContent).toContain('运行中')
    expect(container.querySelector('.dshremote-sessions')?.textContent).toContain('子代理')
    expect(container.querySelector('.dshremote-sessions')?.textContent).toContain('空闲')
    expect(container.querySelector('.dshremote-sessions')?.textContent).toContain('空白')
    expect(container.querySelector('.dshremote-sessions')?.textContent).toContain('代理不可用')
    expect(container.querySelector('.dshremote-refresh-time')?.textContent).toContain('上次刷新')
    expect(container.querySelector('input, textarea')).toBeNull()
  })

  it('selects a session, persists the stable target, renders messages and can go back', async () => {
    const { container, requests, targets } = await mountRenderer(async (_cap, op, init) => {
      if (op === 'sessions.list') return { result: listResult(), streams: {} }
      if (op === 'sessions.snapshot') {
        expect(init?.params).toEqual({ sessionId: SESSION_ID, maxMessages: 20 })
        return { result: snapshotResult(), streams: {} }
      }
      throw new Error(`unexpected ${op}`)
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    container
      .querySelector<HTMLButtonElement>(`.dshremote-session[data-session-id="${SESSION_ID}"]`)
      ?.click()
    await waitFor(() => container.querySelectorAll('.dshremote-message').length === 4)
    expect(requests.map((item) => item.op)).toEqual(['sessions.list', 'sessions.snapshot'])
    expect(targets).toEqual([SESSION_ID])
    expect(container.querySelector('.dshremote-detail')?.textContent).toContain('Build release')
    expect(container.querySelector('.dshremote-message[data-kind="user"]')?.textContent).toContain(
      '修一下构建脚本',
    )
    expect(container.querySelector('.dshremote-message[data-kind="assistant"]')?.textContent).toContain(
      'bash, read',
    )
    expect(container.querySelector('.dshremote-message[data-kind="tool_result"]')?.textContent).toContain(
      '图片 2 / 文件 1',
    )
    expect(container.querySelector('.dshremote-message-truncated')?.textContent).toBe('内容已截断')
    expect(container.querySelector('.dshremote-message-error')?.textContent).toBe('错误')
    expect(container.querySelector('.dshremote-older-hint')?.textContent).toContain('还有更早记录')
    expect(container.querySelector('.dshremote-message')?.textContent).not.toContain('cursor')

    container.querySelector<HTMLButtonElement>('[data-action="dshremote-back"]')?.click()
    await waitFor(() => container.querySelector('.dshremote-messages')?.hasAttribute('hidden') === true)
    expect(targets).toEqual([SESSION_ID, ''])
    expect(container.querySelector('.dshremote-detail')?.textContent).toContain('选择左侧会话')
  })

  it('loads older session pages only on explicit click', async () => {
    let listCalls = 0
    const { container, requests } = await mountRenderer(async (_cap, op, init) => {
      if (op !== 'sessions.list') throw new Error('unexpected snapshot')
      listCalls += 1
      if (listCalls === 1) {
        return {
          result: listResult({
            total: 3,
            hasMore: true,
            nextOffset: 2,
          }),
          streams: {},
        }
      }
      expect(init?.params).toEqual({ limit: 20, offset: 2 })
      return {
        result: listResult({
          sessions: [session({ sessionId: 'session-3', title: 'Third task' })],
          total: 3,
          offset: 2,
          limit: 20,
          hasMore: false,
        }),
        streams: {},
      }
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    const more = container.querySelector<HTMLButtonElement>('[data-action="dshremote-more-sessions"]')
    expect(more?.hidden).toBe(false)
    more?.click()
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 3)
    expect(requests.map((item) => item.op)).toEqual(['sessions.list', 'sessions.list'])
    expect(container.querySelector<HTMLElement>('.dshremote-more-hint')?.hidden).toBe(true)
  })

  it('restores a valid target, and reports a missing target without stale content', async () => {
    const { container, requests } = await mountRenderer(
      async (_cap, op) => {
        if (op === 'sessions.list') return { result: listResult(), streams: {} }
        return { result: snapshotResult({ sessionId: SECOND_ID }), streams: {} }
      },
      { target: SECOND_ID },
    )
    await waitFor(() => container.querySelectorAll('.dshremote-message').length === 4)
    expect(requests.map((item) => item.op)).toEqual(['sessions.list', 'sessions.snapshot'])
    expect(requests[1]?.init?.params).toEqual({ sessionId: SECOND_ID, maxMessages: 20 })
    expect(container.querySelector('.dshremote-detail')?.textContent).toContain('Read docs')

    const missing = await mountRenderer(
      async (_cap, op) => {
        if (op === 'sessions.list') return { result: listResult(), streams: {} }
        throw new Error('snapshot must not run')
      },
      { target: 'session-missing' },
    )
    await waitFor(() => errorText(missing.container).includes('会话不存在'))
    expect(missing.requests.map((item) => item.op)).toEqual(['sessions.list'])
    expect(missing.container.querySelector('.dshremote-message')).toBeNull()
  })

  it('refreshes only on explicit click and keeps old content marked stale on failure', async () => {
    let failList = false
    const { container, requests } = await mountRenderer(async (_cap, op) => {
      if (op === 'sessions.list') {
        if (failList) throw new ClientError('dshremote.unavailable', 'gone', true)
        return { result: listResult(), streams: {} }
      }
      return { result: snapshotResult(), streams: {} }
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    container
      .querySelector<HTMLButtonElement>(`.dshremote-session[data-session-id="${SESSION_ID}"]`)
      ?.click()
    await waitFor(() => container.querySelectorAll('.dshremote-message').length === 4)
    const before = requests.length
    container.querySelector<HTMLButtonElement>('[data-action="dshremote-refresh"]')?.click()
    await waitFor(() => requests.length === before + 2)
    expect(requests.slice(before).map((item) => item.op)).toEqual([
      'sessions.list',
      'sessions.snapshot',
    ])
    await waitFor(() => container.querySelectorAll('.dshremote-message').length === 4)
    const staleBefore = container.querySelector('.dshremote-refresh-time')?.textContent
    failList = true
    container.querySelector<HTMLButtonElement>('[data-action="dshremote-refresh"]')?.click()
    await waitFor(() => errorText(container).includes('刷新失败'))
    expect(container.querySelector('.dshremote-root')?.getAttribute('data-stale')).toBe('true')
    expect(container.querySelectorAll('.dshremote-message').length).toBe(4)
    expect(container.querySelector('.dshremote-refresh-time')?.textContent).toBe(staleBefore)
    // No periodic polling.
    const after = requests.length
    await new Promise((resolve) => setTimeout(resolve, 50))
    expect(requests.length).toBe(after)
  })

  it('refreshes exactly once on reconnect and shows an error while disconnected', async () => {
    const { container, requests, setStatus } = await mountRenderer(async (_cap, op) => {
      if (op === 'sessions.list') return { result: listResult(), streams: {} }
      return { result: snapshotResult(), streams: {} }
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    container
      .querySelector<HTMLButtonElement>(`.dshremote-session[data-session-id="${SESSION_ID}"]`)
      ?.click()
    await waitFor(() => container.querySelectorAll('.dshremote-message').length === 4)
    const before = requests.length
    setStatus('reconnecting')
    await waitFor(() => errorText(container).includes('连接'))
    expect(container.querySelector('.dshremote-root')?.getAttribute('data-stale')).toBe('true')
    setStatus('ready')
    await waitFor(() => requests.length === before + 2)
    expect(requests.slice(before).map((item) => item.op)).toEqual([
      'sessions.list',
      'sessions.snapshot',
    ])
    await waitFor(() => container.querySelector('.dshremote-root')?.getAttribute('data-stale') === 'false')
  })

  it('renders unavailable and unsupported errors without raw server text', async () => {
    for (const [code, expected] of [
      ['dshremote.unavailable', '任务视图不可用'],
      ['dshremote.unsupported', 'DSH 版本/接口不兼容'],
    ] as const) {
      const { container } = await mountRenderer(async () => {
        throw new ClientError(code, 'raw-secret-message', true)
      })
      await waitFor(() => errorText(container).length > 0)
      expect(errorText(container)).toContain(expected)
      expect(errorText(container)).not.toContain('raw-secret-message')
    }
  })

  it('clears the selection when snapshot reports session_not_found', async () => {
    const { container, targets } = await mountRenderer(async (_cap, op) => {
      if (op === 'sessions.list') return { result: listResult(), streams: {} }
      throw new ClientError('dshremote.session_not_found', 'missing', false)
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    container
      .querySelector<HTMLButtonElement>(`.dshremote-session[data-session-id="${SESSION_ID}"]`)
      ?.click()
    await waitFor(() => errorText(container).includes('会话不存在'))
    expect(targets).toEqual([SESSION_ID, ''])
    expect(container.querySelector('.dshremote-session-active')).toBeNull()
    expect(container.querySelector('.dshremote-message')).toBeNull()
  })

  it('renders hostile titles/messages as text only and exposes no send/approval controls', async () => {
    const hostile = '<img src=x onerror="window.__dshremoteXss=1">'
    const { container } = await mountRenderer(async (_cap, op) => {
      if (op === 'sessions.list') {
        return {
          result: listResult({ sessions: [session({ title: hostile })] }),
          streams: {},
        }
      }
      return {
        result: snapshotResult({
          messages: [
            { kind: 'assistant', text: hostile },
            { kind: 'user', text: '<script>window.__dshremoteXss=1</script>' },
          ],
        }),
        streams: {},
      }
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 1)
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('script')).toBeNull()
    expect(container.querySelector('.dshremote-session-title')?.textContent).toBe(hostile)
    container.querySelector<HTMLButtonElement>('.dshremote-session')?.click()
    await waitFor(() => container.querySelectorAll('.dshremote-message').length === 2)
    expect(container.querySelector('.dshremote-message')?.textContent).toContain(hostile)
    expect(container.querySelector('input, textarea, select')).toBeNull()
    const actions = [...container.querySelectorAll<HTMLElement>('[data-action]')].map((el) =>
      el.getAttribute('data-action'),
    )
    expect(actions.sort()).toEqual(['dshremote-back', 'dshremote-more-sessions', 'dshremote-refresh'])
    expect((window as unknown as { __dshremoteXss?: number }).__dshremoteXss).toBeUndefined()
  })

  it('does not create timers and unsubscribes on unmount', async () => {
    const interval = vi.spyOn(globalThis, 'setInterval')
    const { container, renderer, listenerCount } = await mountRenderer(async (_cap, op) => {
      if (op === 'sessions.list') return { result: listResult(), streams: {} }
      return { result: snapshotResult(), streams: {} }
    })
    await waitFor(() => container.querySelectorAll('.dshremote-session').length === 2)
    expect(interval).not.toHaveBeenCalled()
    expect(listenerCount()).toBe(1)
    await renderer.unmount()
    mounted.pop()
    expect(listenerCount()).toBe(0)
    expect(container.querySelector('.dshremote-root')).toBeNull()
  })
})
