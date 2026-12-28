import { describe, expect, it } from 'vitest'
import {
  LAYOUT_SCHEMA_VERSION,
  type ViewDefinition,
} from '../../src/persistence'
import {
  RendererRegistryImpl,
  type RendererContext,
  type ViewBinding,
} from '../../src/renderers'
import { ViewLifecycleBus } from '../../src/app/lifecycle'
import { ViewHost } from '../../src/app/view-host'
import type { Connection } from '../../src/transport/connection'
import {
  RecordingRenderer,
  createRecordingConnection,
  createTestHost,
} from './support/fakes'

function terminalView(viewId: string): ViewDefinition {
  return {
    schemaVersion: LAYOUT_SCHEMA_VERSION,
    viewId,
    renderer: 'terminal',
    binding: { capability: 'pty.v1', instanceId: `pty-${viewId}` },
    title: '终端',
  }
}

function setup(
  createRenderer: () => RecordingRenderer = () => new RecordingRenderer(),
  onSetViewTarget?: (viewId: string, target: string) => void,
) {
  const { connection, requests } = createRecordingConnection()
  const registry = new RendererRegistryImpl()
  const created: RecordingRenderer[] = []
  registry.register({
    id: 'terminal',
    create: () => {
      const renderer = createRenderer()
      created.push(renderer)
      return renderer
    },
  })
  const lifecycle = new ViewLifecycleBus()
  const viewHost = new ViewHost({
    registry,
    host: createTestHost(),
    connection,
    lifecycle,
    ...(onSetViewTarget ? { onSetViewTarget } : {}),
  })
  return { viewHost, lifecycle, created, requests }
}

describe('ViewHost', () => {
  it('creates one renderer per view and injects a read-only context', async () => {
    const { viewHost, lifecycle, created, requests } = setup()
    const container = {} as HTMLElement

    await viewHost.mount(terminalView('view-1'), container)
    expect(viewHost.viewState('view-1')).toBe('mounted')
    expect(viewHost.has('view-1')).toBe(true)

    const renderer = created[0] as RecordingRenderer
    expect(renderer.mountArgs?.container).toBe(container)
    expect(renderer.mountArgs?.binding).toEqual({
      capability: 'pty.v1',
      instanceId: 'pty-view-1',
    })

    const ctx = renderer.mountArgs?.ctx as RendererContext
    expect(ctx.viewId).toBe('view-1')
    expect('request' in ctx.connection).toBe(false)
    expect(ctx.connection.status).toBe('ready')

    await ctx.request('pty.v1', 'resize', {
      instanceId: 'pty-view-1',
      params: { cols: 80, rows: 24 },
    })
    expect(requests).toEqual([
      {
        capability: 'pty.v1',
        op: 'resize',
        init: {
          viewId: 'view-1',
          instanceId: 'pty-view-1',
          params: { cols: 80, rows: 24 },
        },
      },
    ])

    const visibility: boolean[] = []
    const unsubscribe = ctx.lifecycle.onVisibilityChange((visible) => visibility.push(visible))
    lifecycle.setVisible(false)
    expect(visibility).toEqual([false])
    unsubscribe()
    lifecycle.setVisible(true)
    expect(visibility).toEqual([false])

    await expect(viewHost.mount(terminalView('view-1'), container)).rejects.toThrow(
      'view already mounted: view-1',
    )

    await viewHost.unmount('view-1')
    expect(renderer.unmountCalls).toBe(1)
    expect(viewHost.has('view-1')).toBe(false)
    expect(viewHost.viewState('view-1')).toBeUndefined()
  })

  it('records mount failures as error state while keeping the view closable', async () => {
    class FailingRenderer extends RecordingRenderer {
      override async mount(
        _container: HTMLElement,
        _ctx: RendererContext,
        _binding: ViewBinding,
      ): Promise<void> {
        throw new Error('mount failed')
      }
    }

    const { viewHost, created } = setup(() => new FailingRenderer())
    await expect(viewHost.mount(terminalView('view-1'), {} as HTMLElement)).rejects.toThrow(
      'mount failed',
    )
    expect(viewHost.viewState('view-1')).toBe('error')

    await viewHost.unmount('view-1')
    expect(created[0]?.unmountCalls).toBe(1)
    expect(viewHost.has('view-1')).toBe(false)
  })
})


describe('ViewHost view target hook', () => {
  it('injects optional setViewTarget per View for the Shell to persist', async () => {
    const calls: Array<[string, string]> = []
    const { viewHost, created } = setup(
      () => new RecordingRenderer(),
      (viewId, target) => calls.push([viewId, target]),
    )

    await viewHost.mount(terminalView('view-1'), {} as HTMLElement)
    const ctx = created[0]?.mountArgs?.ctx as RendererContext
    expect(ctx.setViewTarget).toBeTypeOf('function')

    ctx.setViewTarget?.('src/lib')
    expect(calls).toEqual([['view-1', 'src/lib']])

    await viewHost.mount(terminalView('view-2'), {} as HTMLElement)
    const second = created[1]?.mountArgs?.ctx as RendererContext
    second.setViewTarget?.('')
    expect(calls).toEqual([
      ['view-1', 'src/lib'],
      ['view-2', ''],
    ])
  })
})

describe('ViewHost renderer capabilities', () => {
  it('exposes welcome capabilities read-only to renderer contexts', async () => {
    const { connection } = createRecordingConnection()
    const withCapabilities: Connection = {
      ...connection,
      capabilities: ['fs.v1', 'webtask.v1'],
    }
    const registry = new RendererRegistryImpl()
    const created: RecordingRenderer[] = []
    registry.register({
      id: 'terminal',
      create: () => {
        const renderer = new RecordingRenderer()
        created.push(renderer)
        return renderer
      },
    })
    const viewHost = new ViewHost({
      registry,
      host: createTestHost(),
      connection: withCapabilities,
      lifecycle: new ViewLifecycleBus(),
    })

    await viewHost.mount(terminalView('view-caps'), {} as HTMLElement)
    const ctx = created[0]?.mountArgs?.ctx as RendererContext
    expect(ctx.connection.capabilities).toEqual(['fs.v1', 'webtask.v1'])
    // The capability snapshot does not widen the read-only surface.
    expect('request' in ctx.connection).toBe(false)
    expect('sessionId' in ctx.connection).toBe(false)

    await viewHost.unmount('view-caps')

    // An older Connection without a capability list stays supported.
    const without = createRecordingConnection().connection
    const registryWithout = new RendererRegistryImpl()
    const createdWithout: RecordingRenderer[] = []
    registryWithout.register({
      id: 'terminal',
      create: () => {
        const renderer = new RecordingRenderer()
        createdWithout.push(renderer)
        return renderer
      },
    })
    const hostWithout = new ViewHost({
      registry: registryWithout,
      host: createTestHost(),
      connection: without,
      lifecycle: new ViewLifecycleBus(),
    })
    await hostWithout.mount(terminalView('view-old'), {} as HTMLElement)
    expect(
      (createdWithout[0]?.mountArgs?.ctx as RendererContext).connection
        .capabilities,
    ).toBeUndefined()
    await hostWithout.unmount('view-old')
  })
})
