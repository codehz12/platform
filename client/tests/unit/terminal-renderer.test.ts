// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { BrowserClipboard } from '../../src/host'
import { ClientError } from '../../src/protocol/errors'
import {
  TerminalRenderer,
  type RendererRequestOutcome,
} from '../../src/renderers'
import {
  FakeTerminalStream,
  FakeTerminalSurface,
  bytesEqual,
  createDeferred,
  createTerminalContext,
  endOf,
  flushTasks,
  frameOf,
  protoError,
  utf8,
} from './support/terminal'

function makeContainer(): HTMLElement {
  return document.createElement('div')
}

function statusText(container: HTMLElement): string | null {
  return container.querySelector('.terminal-status')?.textContent ?? null
}

describe('TerminalRenderer mount and local UI', () => {
  it('attaches with the fitted size, registers callbacks immediately, focuses and wires the title', async () => {
    const surface = new FakeTerminalSurface({ cols: 100, rows: 30 })
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const requests: Array<{ op: string; init: unknown }> = []
    const fixture = createTerminalContext({
      request: (call): RendererRequestOutcome => {
        requests.push({ op: call.op, init: call.init })
        return { result: {}, streams: { output, input } }
      },
    })
    const container = makeContainer()
    const createSurface = vi.fn((_container: HTMLElement) => surface)
    const renderer = new TerminalRenderer({ createSurface })

    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    expect(requests).toEqual([
      { op: 'attach', init: { instanceId: 'pty-1', params: { cols: 100, rows: 30, restore: 'snapshot' } } },
    ])
    // viewId is injected by the Shell into ctx.request, never put into init.
    expect(requests[0]?.init).not.toHaveProperty('viewId')
    expect(createSurface).toHaveBeenCalledTimes(1)
    const surfaceHost = createSurface.mock.calls[0]?.[0] as HTMLElement
    expect(surfaceHost.className).toBe('terminal-surface')
    expect(container.querySelector('.terminal-surface')).toBe(surfaceHost)
    expect(surface.focusCalls).toBe(1)
    expect(output.frameHandler).toBeTypeOf('function')
    expect(output.endedHandler).toBeTypeOf('function')
    expect(output.expiredHandler).toBeTypeOf('function')
    expect(input.expiredHandler).toBeTypeOf('function')
    expect(surface.inputHandler).toBeTypeOf('function')
    expect(surface.resizeHandler).toBeTypeOf('function')
    expect(surface.titleHandler).toBeTypeOf('function')

    surface.titleHandler?.('bash')
    surface.titleHandler?.('')
    expect(fixture.titles).toEqual([
      { viewId: 'view-1', title: 'bash' },
      { viewId: 'view-1', title: '终端' },
    ])

    await renderer.unmount()
    expect(fixture.requests.every((call) => call.op !== 'stop' && call.op !== 'create')).toBe(true)
  })

  it('forwards an explicit target for attach but still never sends viewId', async () => {
    const surface = new FakeTerminalSurface()
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const renderer = new TerminalRenderer({ createSurface: () => surface })

    await renderer.mount(makeContainer(), fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
      target: 'tab-9',
    })

    expect(fixture.requests[0]?.init).toEqual({
      instanceId: 'pty-1',
      target: 'tab-9',
      params: { cols: 100, rows: 30, restore: 'snapshot' },
    })
    expect(fixture.requests[0]?.init).not.toHaveProperty('viewId')
    await renderer.unmount()
  })

  it('fails mount when the request fails and cleans up surface/DOM without stopping or creating', async () => {
    const surface = new FakeTerminalSurface()
    const failure = new ClientError('client.not_connected', 'not connected')
    const fixture = createTerminalContext({
      status: 'disconnected',
      request: async () => {
        throw failure
      },
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })

    await expect(
      renderer.mount(container, fixture.ctx, {
        capability: 'pty.v1',
        instanceId: 'pty-1',
      }),
    ).rejects.toBe(failure)

    expect(fixture.requests).toHaveLength(1)
    expect(fixture.requests[0]?.op).toBe('attach')
    expect(surface.disposed).toBe(true)
    expect(container.querySelector('.terminal-view')).toBeNull()
    expect(fixture.requests.some((call) => call.op === 'create' || call.op === 'stop')).toBe(false)
  })

  it.each([
    ['output only', { output: 'output' as const }],
    ['input only', { input: 'input' as const }],
    ['neither', {}],
  ])('fails mount and cleans up when attach returns %s', async (_name, which) => {
    const surface = new FakeTerminalSurface()
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const streams: Record<string, FakeTerminalStream> = {}
    if ('output' in which) streams.output = output
    if ('input' in which) streams.input = input
    const fixture = createTerminalContext({
      request: () => ({ result: {}, streams }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })

    await expect(
      renderer.mount(container, fixture.ctx, {
        capability: 'pty.v1',
        instanceId: 'pty-1',
      }),
    ).rejects.toThrow('output/input streams')

    expect(surface.disposed).toBe(true)
    expect(output.detachCalls).toBe('output' in which ? 1 : 0)
    expect(input.detachCalls).toBe('input' in which ? 1 : 0)
    expect(container.querySelector('.terminal-view')).toBeNull()
    expect(fixture.requests.some((call) => call.op === 'create' || call.op === 'stop')).toBe(false)
  })

  it('unmount detaches both streams, disposes the surface and removes its DOM; it is idempotent', async () => {
    const surface = new FakeTerminalSurface()
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })

    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })
    expect(container.querySelector('.terminal-view')).not.toBeNull()

    await renderer.unmount()
    await renderer.unmount()

    expect(output.detachCalls).toBe(1)
    expect(input.detachCalls).toBe(1)
    expect(surface.disposed).toBe(true)
    expect(container.querySelector('.terminal-view')).toBeNull()
    expect(container.children).toHaveLength(0)
    expect(fixture.requests.map((call) => call.op)).toEqual(['attach'])
    expect(surface.focusCalls).toBeGreaterThan(0)
  })

  it('works without a real DOM container and still sends input/output through the surface seam', async () => {
    const surface = new FakeTerminalSurface()
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = {} as HTMLElement
    const createSurface = vi.fn((_container: HTMLElement) => surface)
    const renderer = new TerminalRenderer({ createSurface })

    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })
    expect(createSurface).toHaveBeenCalledWith(container)

    surface.inputHandler?.('x')
    await flushTasks()
    expect(input.writes.map((w) => bytesEqual(w, utf8('x')))).toEqual([true])

    await output.emitFrame(frameOf('delta', utf8('ok')))
    expect(surface.writes.map((w) => bytesEqual(w, utf8('ok')))).toEqual([true])

    // No status/toolbar elements exist, but state updates remain safe.
    output.emitExpired(protoError('stream.expired'))
    await flushTasks()
    await renderer.unmount()
    expect(surface.disposed).toBe(true)
  })
})

describe('TerminalRenderer output frames', () => {
  async function mountWithSurface(
    surface: FakeTerminalSurface,
  ): Promise<{
    renderer: TerminalRenderer
    output: FakeTerminalStream
    input: FakeTerminalStream
    fixture: ReturnType<typeof createTerminalContext>
    container: HTMLElement
  }> {
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })
    return { renderer, output, input, fixture, container }
  }

  it('reset awaits clear before writing the payload', async () => {
    const clearGate = createDeferred<void>()
    const surface = new FakeTerminalSurface({
      clearImpl: () => clearGate.promise,
    })
    const { renderer, output } = await mountWithSurface(surface)

    let resolved = false
    const application = Promise.resolve(
      output.emitFrame(frameOf('reset', utf8('replayed'))),
    ).then(() => {
      resolved = true
    })
    expect(surface.clearCalls).toBe(1)
    expect(surface.writes).toHaveLength(0)
    expect(resolved).toBe(false)

    clearGate.resolve()
    await application
    expect(resolved).toBe(true)
    expect(surface.writes).toHaveLength(1)
    expect(bytesEqual(surface.writes[0]!, utf8('replayed'))).toBe(true)
    await renderer.unmount()
  })

  it('reset with an empty payload only clears and does not call write', async () => {
    const surface = new FakeTerminalSurface()
    const { renderer, output } = await mountWithSurface(surface)

    await output.emitFrame(frameOf('reset'))
    expect(surface.clearCalls).toBe(1)
    expect(surface.writes).toHaveLength(0)

    await renderer.unmount()
  })

  it('delta passes raw bytes to the surface and its onFrame promise waits for write completion', async () => {
    const gate = createDeferred<void>()
    const surface = new FakeTerminalSurface({
      writeImpl: () => gate.promise,
    })
    const { renderer, output } = await mountWithSurface(surface)
    const payload = utf8('hi \u0003\x1b[31mred\x1b[0m')

    let resolved = false
    const framePromise = Promise.resolve(
      output.emitFrame(frameOf('delta', payload)),
    ).then(() => {
      resolved = true
    })
    expect(surface.writes).toHaveLength(1)
    expect(bytesEqual(surface.writes[0]!, payload)).toBe(true)
    // The renderer must not resolve (and therefore must not let the
    // connection acknowledge) before the surface's write callback.
    expect(resolved).toBe(false)

    gate.resolve()
    await framePromise
    expect(resolved).toBe(true)
    await renderer.unmount()
  })

  it('applies a snapshot frame by clearing first and then writing its payload', async () => {
    const surface = new FakeTerminalSurface()
    const { renderer, output } = await mountWithSurface(surface)
    const payload = utf8('\x1b[2J\x1b[Hscreen')

    await output.emitFrame(frameOf('snapshot', payload))

    expect(surface.clearCalls).toBe(1)
    expect(surface.writes).toHaveLength(1)
    expect(bytesEqual(surface.writes[0]!, payload)).toBe(true)
    await renderer.unmount()
  })

  it('resolves end frames without writing their JSON payload to the terminal', async () => {
    const surface = new FakeTerminalSurface()
    const { renderer, output, input, container } = await mountWithSurface(surface)
    const exitJson = utf8('{"reason":"exited","exitCode":0,"signal":null}')

    await output.emitFrame(frameOf('end', exitJson, 'pty.exit'))
    expect(surface.writes).toHaveLength(0)

    output.emitEnded(endOf(exitJson, 'pty.exit'))
    expect(statusText(container)).toContain('进程已退出（code 0）')
    expect(input.detachCalls).toBe(1)
    await renderer.unmount()
  })
})

describe('TerminalRenderer copy and paste fallbacks', () => {
  it('copies the xterm selection through the Host API and reports success', async () => {
    const writeText = vi.fn(async () => undefined)
    const clipboard = {
      writeText,
      readText: vi.fn(async () => ''),
    }
    const surface = new FakeTerminalSurface({ selection: 'selected text' })
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      clipboard,
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    const copy = container.querySelector('.terminal-copy') as HTMLButtonElement
    expect(copy).not.toBeNull()
    copy.click()
    await flushTasks()

    expect(writeText).toHaveBeenCalledWith('selected text')
    expect(statusText(container)).toContain('已复制')
    await renderer.unmount()
  })

  it('reads the clipboard and calls surface.paste, which feeds the normal input path', async () => {
    const clipboard = {
      readText: vi.fn(async () => 'ls\n'),
      writeText: vi.fn(async () => undefined),
    }
    const surface = new FakeTerminalSurface({ pasteTriggersInput: true })
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      clipboard,
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    const paste = container.querySelector('.terminal-paste') as HTMLButtonElement
    paste.click()
    await flushTasks()

    expect(clipboard.readText).toHaveBeenCalledTimes(1)
    expect(surface.pasteCalls).toEqual(['ls\n'])
    expect(input.writes).toHaveLength(1)
    expect(bytesEqual(input.writes[0]!, utf8('ls\n'))).toBe(true)
    // Pasting must not locally echo into the terminal surface.
    expect(surface.writes).toHaveLength(0)
    await renderer.unmount()
  })

  it('shows a permission failure as text and does not insert server/browser text as HTML', async () => {
    const clipboard = new BrowserClipboard({
      clipboard: {
        writeText: async () => {
          throw new DOMException('<img src=x onerror=alert(1)>', 'NotAllowedError')
        },
      },
    })
    const surface = new FakeTerminalSurface({ selection: 'secret' })
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      clipboard,
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    ;(container.querySelector('.terminal-copy') as HTMLButtonElement).click()
    await flushTasks()

    const status = container.querySelector('.terminal-status') as HTMLElement
    expect(status.textContent).toContain('复制失败')
    expect(status.textContent).toContain('host.permission_denied')
    expect(status.querySelector('img')).toBeNull()
    expect(status.children).toHaveLength(0)
    await renderer.unmount()
  })

  it('shows a clipboard read permission failure and works without optional surface methods', async () => {
    const clipboard = new BrowserClipboard({
      clipboard: {
        readText: async () => {
          throw new DOMException('denied', 'NotAllowedError')
        },
      },
    })
    const surface = new FakeTerminalSurface()
    // Simulate a surface that only implements the required interface.
    Object.defineProperty(surface, 'getSelection', { value: undefined })
    Object.defineProperty(surface, 'paste', { value: undefined })
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      clipboard,
      request: () => ({ result: {}, streams: { output, input } }),
    })
    const container = makeContainer()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    ;(container.querySelector('.terminal-copy') as HTMLButtonElement).click()
    await flushTasks()
    expect(statusText(container)).toContain('没有可复制的文本')

    ;(container.querySelector('.terminal-paste') as HTMLButtonElement).click()
    await flushTasks()
    expect(statusText(container)).toContain('粘贴失败')
    expect(statusText(container)).toContain('host.permission_denied')
    await renderer.unmount()
  })
})

describe('TerminalRenderer hostterm backend', () => {
  it('attaches via hostterm.v1, accepts reset, reports hostterm.exit and detaches the attachment', async () => {
    const surface = new FakeTerminalSurface({ cols: 100, rows: 30 })
    const output = new FakeTerminalStream('out-h', 'server->client', 'hostterm.output')
    const input = new FakeTerminalStream('in-h', 'client->server', 'hostterm.input')
    const calls: Array<{ capability: string; op: string; init: unknown }> = []
    const fixture = createTerminalContext({
      request: (call): RendererRequestOutcome => {
        calls.push({ capability: call.capability, op: call.op, init: call.init })
        if (call.op === 'attach') {
          return {
            result: { cols: 100, rows: 30, attachmentId: 'ha-1' },
            streams: { output, input },
          }
        }
        if (call.op === 'detach') return { result: { detached: true }, streams: {} }
        return { result: {}, streams: {} }
      },
    })
    const container = document.createElement('div')
    const renderer = new TerminalRenderer({ createSurface: () => surface })

    await renderer.mount(container, fixture.ctx, {
      capability: 'hostterm.v1',
      instanceId: 'ht-1',
    })

    expect(calls[0]).toEqual({
      capability: 'hostterm.v1',
      op: 'attach',
      init: { instanceId: 'ht-1', params: { cols: 100, rows: 30 } },
    })
    await output.emitFrame(frameOf('reset', utf8('host redraw'), 'hostterm.output'))
    expect(surface.clearCalls).toBe(1)
    expect(bytesEqual(surface.writes[0]!, utf8('host redraw'))).toBe(true)

    output.emitEnded(endOf(utf8('{"reason":"session_ended"}'), 'hostterm.exit'))
    expect(statusText(container)).toContain('主机会话已结束')

    await renderer.unmount()
    expect(
      calls.some(
        (call) =>
          call.capability === 'hostterm.v1' &&
          call.op === 'detach' &&
          JSON.stringify(call.init) ===
            JSON.stringify({ instanceId: 'ht-1', params: { attachmentId: 'ha-1' }, timeoutMs: 2000 }),
      ),
    ).toBe(true)
    expect(output.detachCalls).toBe(1)
  })
})
