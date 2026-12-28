// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { ClientError } from '../../src/protocol/errors'
import { DEFAULT_LIMITS } from '../../src/protocol/limits'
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
  protoError,
  utf8,
} from './support/terminal'

interface Fixture {
  surface: FakeTerminalSurface
  output: FakeTerminalStream
  input: FakeTerminalStream
  fixture: ReturnType<typeof createTerminalContext>
  renderer: TerminalRenderer
  container: HTMLElement
}

async function mountFixture(options: {
  maxPayload?: number
  limits?: typeof DEFAULT_LIMITS | null
  inputOptions?: {
    writeImpl?: (payload: Uint8Array) => Promise<void>
  }
  request?: (call: {
    op: string
  }, index: number) => RendererRequestOutcome | Promise<RendererRequestOutcome>
  surface?: FakeTerminalSurface
} = {}): Promise<Fixture> {
  const surface = options.surface ?? new FakeTerminalSurface()
  const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
  const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input', {
    ...(options.inputOptions?.writeImpl !== undefined
      ? { writeImpl: options.inputOptions.writeImpl }
      : {}),
  })
  const fixture = createTerminalContext({
    limits:
      options.limits === undefined
        ? options.maxPayload !== undefined
          ? { ...DEFAULT_LIMITS, maxPayload: options.maxPayload }
          : undefined
        : options.limits,
    request: (call, index) => {
      if (options.request !== undefined) return options.request(call, index)
      return { result: {}, streams: { output, input } }
    },
  })
  const container = document.createElement('div')
  const renderer = new TerminalRenderer({ createSurface: () => surface })
  await renderer.mount(container, fixture.ctx, {
    capability: 'pty.v1',
    instanceId: 'pty-1',
  })
  return { surface, output, input, fixture, renderer, container }
}

function statusText(container: HTMLElement): string | null {
  return container.querySelector('.terminal-status')?.textContent ?? null
}

afterEach(() => {
  vi.useRealTimers()
})

describe('TerminalRenderer input', () => {
  it('encodes UTF-8 (including control/escape bytes) and sends it without local echo', async () => {
    const { surface, input, renderer } = await mountFixture()
    const data = '中文\x03\x1b[A'

    surface.inputHandler?.(data)
    await flushTasks()

    expect(input.writes).toHaveLength(1)
    expect(bytesEqual(input.writes[0]!, utf8(data))).toBe(true)
    expect(surface.writes).toHaveLength(0)
    await renderer.unmount()
  })

  it('splits large input by maxPayload and awaits each write serially', async () => {
    const gates: Array<ReturnType<typeof createDeferred<void>>> = []
    const inputOptions = {
      writeImpl: (): Promise<void> => {
        const gate = createDeferred<void>()
        gates.push(gate)
        return gate.promise
      },
    }
    const { surface, input, renderer } = await mountFixture({
      maxPayload: 4,
      inputOptions,
    })

    surface.inputHandler?.('abcdefghij')
    // The pump starts synchronously and calls write for the first chunk only.
    expect(input.writes).toHaveLength(1)
    expect(bytesEqual(input.writes[0]!, utf8('abcd'))).toBe(true)
    expect(gates).toHaveLength(1)

    gates[0]!.resolve()
    await flushTasks()
    expect(input.writes).toHaveLength(2)
    expect(bytesEqual(input.writes[1]!, utf8('efgh'))).toBe(true)
    expect(gates).toHaveLength(2)

    gates[1]!.resolve()
    await flushTasks()
    expect(input.writes).toHaveLength(3)
    expect(bytesEqual(input.writes[2]!, utf8('ij'))).toBe(true)

    gates[2]!.resolve()
    await flushTasks()
    await renderer.unmount()
  })

  it('keeps multiple onData calls serial in order', async () => {
    const { surface, input, renderer } = await mountFixture()
    surface.inputHandler?.('one')
    surface.inputHandler?.('two')
    surface.inputHandler?.('three')
    await flushTasks()
    expect(input.writes.map((w) => new TextDecoder().decode(w))).toEqual([
      'one',
      'two',
      'three',
    ])
    await renderer.unmount()
  })

  it('falls back to 64 KiB when the connection has no limits', async () => {
    const { surface, input, renderer } = await mountFixture({ limits: null })
    const data = 'a'.repeat(65_537)
    surface.inputHandler?.(data)
    await flushTasks()

    expect(input.writes).toHaveLength(2)
    expect(input.writes[0]!.byteLength).toBe(65_536)
    expect(input.writes[1]!.byteLength).toBe(1)
    await renderer.unmount()
  })

  it('shows input write failures without echoing locally or leaking an unhandled rejection', async () => {
    const error = new ClientError('stream.expired', 'input stream is gone')
    const { surface, input, renderer, container } = await mountFixture({
      inputOptions: {
        writeImpl: async () => {
          throw error
        },
      },
    })

    surface.inputHandler?.('x')
    await flushTasks()

    expect(input.writes).toHaveLength(1)
    expect(surface.writes).toHaveLength(0)
    expect(statusText(container)).toContain('输入发送失败')
    expect(statusText(container)).toContain('stream.expired')
    await renderer.unmount()
  })

  it('does not write input after the terminal ended', async () => {
    const { surface, input, output, renderer } = await mountFixture()
    output.emitEnded(
      endOf(utf8('{"reason":"exited","exitCode":0,"signal":null}'), 'pty.exit'),
    )
    surface.inputHandler?.('ls\n')
    await flushTasks()

    expect(input.writes).toHaveLength(0)
    expect(surface.writes).toHaveLength(0)
    await renderer.unmount()
  })

  it('does not write input while the connection is not ready', async () => {
    const { surface, input, fixture, renderer } = await mountFixture()
    fixture.setStatus('reconnecting')
    surface.inputHandler?.('x')
    await flushTasks()
    expect(input.writes).toHaveLength(0)

    fixture.setStatus('ready')
    surface.inputHandler?.('y')
    await flushTasks()
    expect(input.writes).toHaveLength(1)
    expect(bytesEqual(input.writes[0]!, utf8('y'))).toBe(true)
    await renderer.unmount()
  })

  it('stops accepting input while recovering and uses the replacement input stream afterwards', async () => {
    const surface = new FakeTerminalSurface()
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const replacementOutput = new FakeTerminalStream(
      'out-2',
      'server->client',
      'pty.output',
    )
    const replacementInput = new FakeTerminalStream(
      'in-2',
      'client->server',
      'pty.input',
    )
    const recoveryGate = createDeferred<RendererRequestOutcome>()
    const fixture = createTerminalContext({
      request: (_call, index) => {
        if (index === 0) {
          return { result: {}, streams: { output, input } }
        }
        return recoveryGate.promise
      },
    })
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    const container = document.createElement('div')
    await renderer.mount(container, fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    output.emitExpired(protoError('stream.expired'))
    await flushTasks()
    surface.inputHandler?.('during')
    await flushTasks()
    expect(input.writes).toHaveLength(0)
    expect(replacementInput.writes).toHaveLength(0)
    expect(statusText(container)).toContain('正在恢复终端')

    recoveryGate.resolve({
      result: {},
      streams: { output: replacementOutput, input: replacementInput },
    })
    await flushTasks()

    surface.inputHandler?.('after')
    await flushTasks()
    expect(input.writes).toHaveLength(0)
    expect(replacementInput.writes).toHaveLength(1)
    expect(bytesEqual(replacementInput.writes[0]!, utf8('after'))).toBe(true)
    await renderer.unmount()
  })
})

describe('TerminalRenderer resize', () => {
  it('debounces to the last size and skips sizes already sent/attached', async () => {
    const { surface, fixture, renderer } = await mountFixture()
    vi.useFakeTimers()

    // Same as the attach size: already current, no timer/request.
    surface.resizeHandler?.({ cols: 100, rows: 30 })
    vi.advanceTimersByTime(500)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)

    surface.resizeHandler?.({ cols: 101, rows: 31 })
    surface.resizeHandler?.({ cols: 102, rows: 32 })
    vi.advanceTimersByTime(99)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)

    vi.advanceTimersByTime(1)
    let resizes = fixture.requests.filter((call) => call.op === 'resize')
    expect(resizes).toHaveLength(1)
    expect(resizes[0]?.init).toEqual({
      instanceId: 'pty-1',
      params: { cols: 102, rows: 32 },
    })

    // Same as the last size sent: no new timer/request.
    surface.resizeHandler?.({ cols: 102, rows: 32 })
    vi.advanceTimersByTime(500)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(1)

    // Back to the attach size: differs from the last size sent, so it is sent.
    surface.resizeHandler?.({ cols: 100, rows: 30 })
    vi.advanceTimersByTime(500)
    resizes = fixture.requests.filter((call) => call.op === 'resize')
    expect(resizes).toHaveLength(2)
    expect(resizes[1]?.init).toEqual({
      instanceId: 'pty-1',
      params: { cols: 100, rows: 30 },
    })

    await renderer.unmount()
  })

  it.each([
    { cols: 0, rows: 30 },
    { cols: 1, rows: 1_001 },
    { cols: 1_001, rows: 30 },
    { cols: 100, rows: 0 },
    { cols: 10.5, rows: 30 },
  ])('never sends invalid PTY sizes %o', async (size) => {
    const { surface, fixture, renderer } = await mountFixture()
    vi.useFakeTimers()

    surface.resizeHandler?.(size)
    vi.advanceTimersByTime(1_000)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)
    await renderer.unmount()
  })

  it('does not resize after end, while recovering, or while the connection is not ready', async () => {
    const output = new FakeTerminalStream('out-1', 'server->client', 'pty.output')
    const input = new FakeTerminalStream('in-1', 'client->server', 'pty.input')
    const fixture = createTerminalContext({
      request: (_call, index) => {
        if (index === 0) return { result: {}, streams: { output, input } }
        // Recovery attach stays pending for the whole test.
        return new Promise<RendererRequestOutcome>(() => undefined)
      },
    })
    const surface = new FakeTerminalSurface()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(document.createElement('div'), fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })
    vi.useFakeTimers()

    fixture.setStatus('reconnecting')
    surface.resizeHandler?.({ cols: 101, rows: 31 })
    vi.advanceTimersByTime(500)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)

    fixture.setStatus('ready')
    output.emitExpired(protoError('stream.expired'))
    await vi.advanceTimersByTimeAsync(0)
    surface.resizeHandler?.({ cols: 102, rows: 32 })
    vi.advanceTimersByTime(500)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)

    // Resolve nothing; unmount invalidates the in-flight recovery request.
    await renderer.unmount()
    expect(fixture.requests.some((call) => call.op === 'create' || call.op === 'stop')).toBe(false)
  })

  it('does not resize after the terminal ended', async () => {
    const { surface, output, fixture, renderer } = await mountFixture()
    vi.useFakeTimers()
    output.emitEnded(endOf(utf8('{"reason":"stopped","exitCode":null,"signal":null}')))

    surface.resizeHandler?.({ cols: 101, rows: 31 })
    vi.advanceTimersByTime(500)
    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)
    await renderer.unmount()
  })

  it('clears a pending resize timer on unmount', async () => {
    const { surface, fixture, renderer } = await mountFixture()
    vi.useFakeTimers()

    surface.resizeHandler?.({ cols: 101, rows: 31 })
    await renderer.unmount()
    vi.advanceTimersByTime(1_000)

    expect(fixture.requests.filter((call) => call.op === 'resize')).toHaveLength(0)
    expect(fixture.requests.map((call) => call.op)).toEqual(['attach'])
  })

  it('shows resize request errors without stopping or recreating the instance', async () => {
    const { surface, fixture, renderer, container } = await mountFixture({
      request: (call, index): RendererRequestOutcome | Promise<RendererRequestOutcome> => {
        if (index === 0) {
          return {
            result: {},
            streams: {
              output: new FakeTerminalStream('out-1', 'server->client', 'pty.output'),
              input: new FakeTerminalStream('in-1', 'client->server', 'pty.input'),
            },
          }
        }
        if (call.op === 'resize') {
          return Promise.reject(new ClientError('instance.stopped', 'instance stopped'))
        }
        return { result: {}, streams: {} }
      },
    })
    vi.useFakeTimers()

    surface.resizeHandler?.({ cols: 101, rows: 31 })
    await vi.advanceTimersByTimeAsync(100)

    expect(statusText(container)).toContain('终端尺寸调整失败')
    expect(statusText(container)).toContain('instance.stopped')
    expect(fixture.requests.map((call) => call.op)).toEqual(['attach', 'resize'])
    expect(fixture.requests.some((call) => call.op === 'create' || call.op === 'stop')).toBe(false)
    await renderer.unmount()
  })
})
