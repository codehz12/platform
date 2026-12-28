// @vitest-environment jsdom
import { describe, expect, it } from 'vitest'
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
  frameOf,
  protoError,
  utf8,
} from './support/terminal'

interface Pair {
  output: FakeTerminalStream
  input: FakeTerminalStream
}

function pair(idPrefix: string): Pair {
  return {
    output: new FakeTerminalStream(
      `${idPrefix}-out`,
      'server->client',
      'pty.output',
    ),
    input: new FakeTerminalStream(
      `${idPrefix}-in`,
      'client->server',
      'pty.input',
    ),
  }
}

function statusText(container: HTMLElement): string | null {
  return container.querySelector('.terminal-status')?.textContent ?? null
}

async function mountPair(options: {
  surface?: FakeTerminalSurface
  limits?: typeof DEFAULT_LIMITS
  request?: (
    call: { capability: string; op: string },
    index: number,
    current: Pair,
  ) => RendererRequestOutcome | Promise<RendererRequestOutcome>
} = {}): Promise<{
  surface: FakeTerminalSurface
  initial: Pair
  fixture: ReturnType<typeof createTerminalContext>
  renderer: TerminalRenderer
  container: HTMLElement
}> {
  const surface = options.surface ?? new FakeTerminalSurface()
  const initial = pair('one')
  const fixture = createTerminalContext({
    limits: options.limits,
    request: (call, index) => {
      if (options.request !== undefined) {
        return options.request(call, index, initial)
      }
      return { result: {}, streams: { output: initial.output, input: initial.input } }
    },
  })
  const renderer = new TerminalRenderer({ createSurface: () => surface })
  const container = document.createElement('div')
  await renderer.mount(container, fixture.ctx, {
    capability: 'pty.v1',
    instanceId: 'pty-1',
  })
  return { surface, initial, fixture, renderer, container }
}

describe('TerminalRenderer exit handling', () => {
  it.each([
    [
      'exited with an exit code',
      { reason: 'exited', exitCode: 0, signal: null },
      '进程已退出（code 0）',
    ],
    [
      'exited by signal',
      { reason: 'exited', exitCode: null, signal: 'SIGTERM' },
      '进程已退出（signal SIGTERM）',
    ],
    [
      'stopped',
      { reason: 'stopped', exitCode: null, signal: null },
      '终端已结束（stopped）',
    ],
  ])('shows "%s" as text and detaches input', async (_name, payload, expected) => {
    const { surface, initial, renderer, fixture, container } = await mountPair()
    initial.output.emitEnded(
      endOf(utf8(JSON.stringify(payload)), 'pty.exit'),
    )

    const status = container.querySelector('.terminal-status') as HTMLElement
    expect(status.textContent).toContain(expected)
    expect(status.children).toHaveLength(0)
    expect(initial.input.detachCalls).toBe(1)
    expect(fixture.requests.map((call) => call.op)).toEqual(['attach'])

    // Ended terminals do not accept more input and never auto-stop/create.
    surface.inputHandler?.('ls\n')
    await flushTasks()
    expect(initial.input.writes).toHaveLength(0)
    await renderer.unmount()
    expect(initial.input.detachCalls).toBe(1)
    expect(fixture.requests.some((call) => call.op === 'stop' || call.op === 'create')).toBe(false)
  })

  it.each([
    ['malformed JSON', utf8('{not json')],
    ['missing reason', utf8('{"exitCode":3}')],
    ['unknown reason', utf8('{"reason":"something-else"}')],
  ])('shows a generic ended state for %s', async (_name, payload) => {
    const { initial, renderer, container } = await mountPair()
    initial.output.emitEnded(endOf(payload, 'pty.exit'))
    expect(statusText(container)).toBe('终端已结束')
    await renderer.unmount()
  })

  it('shows end.error as text, never innerHTML', async () => {
    const { initial, renderer, container } = await mountPair()
    const dangerous = '<img src=x onerror="alert(1)">'
    initial.output.emitEnded(
      endOf(utf8('{}'), 'pty.exit', protoError('pty.io', dangerous)),
    )

    const status = container.querySelector('.terminal-status') as HTMLElement
    expect(status.textContent).toContain('pty.io')
    expect(status.textContent).toContain(dangerous)
    expect(status.querySelector('img')).toBeNull()
    expect(status.children).toHaveLength(0)
    expect(initial.input.detachCalls).toBe(1)
    await renderer.unmount()
  })

  it('does not write the pty.exit payload to the terminal or acknowledge it by writing', async () => {
    const { surface, initial, renderer } = await mountPair()
    const exitPayload = utf8('{"reason":"exited","exitCode":4,"signal":null}')
    await initial.output.emitFrame(frameOf('end', exitPayload, 'pty.exit'))
    // The renderer itself does not write the JSON; xterm must stay untouched.
    expect(surface.writes).toHaveLength(0)
    initial.output.emitEnded(endOf(exitPayload, 'pty.exit'))
    await renderer.unmount()
  })
})

describe('TerminalRenderer pair recovery', () => {
  it('rebuilds both streams once after an output expiry, binds the new pair and accepts its reset frame', async () => {
    const replacement = pair('two')
    const { surface, initial, fixture, renderer, container } = await mountPair({
      request: (_call, index, current) => {
        if (index === 0) {
          return { result: {}, streams: { output: current.output, input: current.input } }
        }
        return { result: {}, streams: { output: replacement.output, input: replacement.input } }
      },
    })

    initial.output.emitExpired(protoError('stream.expired'))
    // The sibling stream is detached synchronously and the user-visible state
    // switches to recovery before the async rebuild can complete.
    expect(statusText(container)).toBe('正在恢复终端')
    expect(initial.output.detachCalls).toBe(1)
    expect(initial.input.detachCalls).toBe(1)

    await flushTasks()
    expect(fixture.requests.map((call) => call.op)).toEqual(['attach', 'attach'])
    expect(fixture.requests[1]?.capability).toBe('pty.v1')
    expect(fixture.requests[1]?.init).toEqual({
      instanceId: 'pty-1',
      params: { cols: 100, rows: 30, restore: 'snapshot' },
    })
    expect(fixture.requests[1]?.init).not.toHaveProperty('viewId')
    expect(statusText(container)).toBe('')
    expect(fixture.requests.some((call) => call.op === 'stream.attach')).toBe(false)

    // The replacement pair is live: its first reset clears and then writes.
    await replacement.output.emitFrame(frameOf('reset', utf8('fresh')))
    expect(surface.clearCalls).toBe(1)
    expect(surface.writes).toHaveLength(1)
    expect(bytesEqual(surface.writes[0]!, utf8('fresh'))).toBe(true)

    // Stale handlers from the old pair must not apply/ack or rebuild anything.
    initial.output.emitExpired(protoError('stream.expired'))
    initial.input.emitExpired(protoError('stream.expired'))
    await initial.output.emitFrame(frameOf('delta', utf8('stale')))
    await flushTasks()
    expect(fixture.requests).toHaveLength(2)
    expect(surface.writes).toHaveLength(1)

    await renderer.unmount()
    expect(fixture.requests.some((call) => call.op === 'stop' || call.op === 'create')).toBe(false)
  })

  it('rebuilds the pair for an input expiry as well, using the current surface size', async () => {
    const replacement = pair('two')
    const { surface, initial, fixture, renderer } = await mountPair({
      request: (_call, index, current) => {
        if (index === 0) {
          return { result: {}, streams: { output: current.output, input: current.input } }
        }
        return { result: {}, streams: { output: replacement.output, input: replacement.input } }
      },
    })
    surface.cols = 120
    surface.rows = 40

    initial.input.emitExpired(protoError('stream.expired'))
    await flushTasks()

    expect(fixture.requests.map((call) => call.op)).toEqual(['attach', 'attach'])
    expect(fixture.requests[1]?.init).toEqual({
      instanceId: 'pty-1',
      params: { cols: 120, rows: 40, restore: 'snapshot' },
    })
    expect(initial.output.detachCalls).toBe(1)
    expect(initial.input.detachCalls).toBe(1)
    await replacement.output.emitFrame(frameOf('delta', utf8('ok')))
    expect(surface.writes).toHaveLength(1)
    await renderer.unmount()
  })

  it('coalesces simultaneous output+input expiry into exactly one rebuild', async () => {
    const replacement = pair('two')
    const { initial, fixture, renderer } = await mountPair({
      request: (_call, index, current) => {
        if (index === 0) {
          return { result: {}, streams: { output: current.output, input: current.input } }
        }
        return { result: {}, streams: { output: replacement.output, input: replacement.input } }
      },
    })

    initial.output.emitExpired(protoError('stream.expired'))
    initial.input.emitExpired(protoError('stream.expired'))
    initial.output.emitExpired(protoError('stream.expired'))
    await flushTasks()

    expect(fixture.requests.map((call) => call.op)).toEqual(['attach', 'attach'])
    expect(initial.output.detachCalls).toBe(1)
    expect(initial.input.detachCalls).toBe(1)
    await renderer.unmount()
  })

  it('does not resend old queued/unconfirmed input to the replacement stream', async () => {
    const oldGate = createDeferred<void>()
    const replacement = pair('two')
    const oldOutput = new FakeTerminalStream(
      'out-1',
      'server->client',
      'pty.output',
    )
    const oldInput = new FakeTerminalStream(
      'in-1',
      'client->server',
      'pty.input',
      { writeImpl: () => oldGate.promise },
    )
    const fixture = createTerminalContext({
      limits: { ...DEFAULT_LIMITS, maxPayload: 2 },
      request: (_call, index) => {
        if (index === 0) {
          return { result: {}, streams: { output: oldOutput, input: oldInput } }
        }
        return {
          result: {},
          streams: { output: replacement.output, input: replacement.input },
        }
      },
    })
    const surface = new FakeTerminalSurface()
    const renderer = new TerminalRenderer({ createSurface: () => surface })
    await renderer.mount(document.createElement('div'), fixture.ctx, {
      capability: 'pty.v1',
      instanceId: 'pty-1',
    })

    surface.inputHandler?.('abcde')
    expect(oldInput.writes).toHaveLength(1)
    expect(bytesEqual(oldInput.writes[0]!, utf8('ab'))).toBe(true)

    oldOutput.emitExpired(protoError('stream.expired'))
    await flushTasks()
    expect(fixture.requests).toHaveLength(2)

    oldGate.resolve()
    await flushTasks()
    expect(oldInput.writes).toHaveLength(1)
    expect(replacement.input.writes).toHaveLength(0)

    surface.inputHandler?.('z')
    await flushTasks()
    expect(replacement.input.writes).toHaveLength(1)
    expect(bytesEqual(replacement.input.writes[0]!, utf8('z'))).toBe(true)
    await renderer.unmount()
  })

  it.each([
    ['instance.stopped', '终端已结束', 'instance.stopped'],
    ['instance.not_found', '终端已失效', 'instance.not_found'],
    ['capability.unavailable', '终端能力暂不可用', 'capability.unavailable'],
    ['internal', '终端恢复失败', 'internal'],
  ])(
    'shows a clear state for recovery attach error %s and never auto-stops/retries',
    async (code, prefix, expectedCode) => {
      const { initial, fixture, renderer, container } = await mountPair({
        request: (_call, index, current) => {
          if (index === 0) {
            return { result: {}, streams: { output: current.output, input: current.input } }
          }
          return Promise.reject(new ClientError(code, `${code} message`, true))
        },
      })

      initial.output.emitExpired(protoError('stream.expired'))
      await flushTasks()
      await flushTasks()

      expect(statusText(container)).toContain(prefix)
      expect(statusText(container)).toContain(expectedCode)
      expect(fixture.requests).toHaveLength(2)
      expect(fixture.requests.map((call) => call.op)).toEqual(['attach', 'attach'])
      expect(fixture.requests.some((call) => call.op === 'stop' || call.op === 'create')).toBe(false)

      await renderer.unmount()
      expect(fixture.requests).toHaveLength(2)
    },
  )

  it('shows recovery failure when the replacement attach lacks output/input and detaches any returned stream', async () => {
    const onlyOutput = new FakeTerminalStream(
      'two-out',
      'server->client',
      'pty.output',
    )
    const { initial, fixture, renderer, container } = await mountPair({
      request: (_call, index, current): RendererRequestOutcome | Promise<RendererRequestOutcome> => {
        if (index === 0) {
          return { result: {}, streams: { output: current.output, input: current.input } }
        }
        return { result: {}, streams: { output: onlyOutput } }
      },
    })

    initial.output.emitExpired(protoError('stream.expired'))
    await flushTasks()

    expect(statusText(container)).toContain('终端恢复失败')
    expect(onlyOutput.detachCalls).toBe(1)
    expect(fixture.requests.map((call) => call.op)).toEqual(['attach', 'attach'])
    await renderer.unmount()
  })

  it('does not start a rebuild from expiry callbacks delivered after unmount', async () => {
    const { initial, fixture, renderer, surface } = await mountPair()
    await renderer.unmount()
    initial.output.emitExpired(protoError('stream.expired'))
    initial.input.emitExpired(protoError('stream.expired'))
    await flushTasks()

    expect(fixture.requests.map((call) => call.op)).toEqual(['attach'])
    expect(surface.disposed).toBe(true)
  })

  it('detaches streams returned by a recovery attach that resolves after unmount', async () => {
    const replacement = pair('two')
    const gate = createDeferred<RendererRequestOutcome>()
    const { surface, initial, fixture, renderer } = await mountPair({
      request: (_call, index, current) => {
        if (index === 0) {
          return { result: {}, streams: { output: current.output, input: current.input } }
        }
        return gate.promise
      },
    })

    initial.output.emitExpired(protoError('stream.expired'))
    await flushTasks()
    expect(fixture.requests).toHaveLength(2)

    await renderer.unmount()
    expect(surface.disposed).toBe(true)

    gate.resolve({
      result: {},
      streams: { output: replacement.output, input: replacement.input },
    })
    await flushTasks()

    expect(replacement.output.detachCalls).toBe(1)
    expect(replacement.input.detachCalls).toBe(1)
    expect(fixture.requests).toHaveLength(2)
    expect(fixture.requests.some((call) => call.op === 'stop' || call.op === 'create')).toBe(false)
  })
})
