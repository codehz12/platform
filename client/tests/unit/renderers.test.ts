import { describe, expect, it } from 'vitest'
import {
  createRendererRegistry,
  FilesRenderer,
  RendererRegistryImpl,
  TerminalRenderer,
  type RendererRequestOutcome,
  type RendererStreamHandle,
} from '../../src/renderers'
import type { RequestOutcome, StreamHandle } from '../../src/transport'

describe('renderer registry skeleton', () => {
  it('registers the two P0 built-ins and creates one instance per view', () => {
    const registry = createRendererRegistry()
    expect(registry.ids()).toEqual(['terminal', 'files', 'extension', 'webapp', 'dshremote', 'browser'])
    expect(registry.has('terminal')).toBe(true)
    expect(registry.get('files')).toBeDefined()

    const first = registry.create('terminal')
    const second = registry.create('terminal')
    expect(first).toBeInstanceOf(TerminalRenderer)
    expect(second).toBeInstanceOf(TerminalRenderer)
    expect(first).not.toBe(second)
    expect(registry.create('files')).toBeInstanceOf(FilesRenderer)
  })

  it('rejects duplicate registration and unknown renderer ids', () => {
    const registry = new RendererRegistryImpl()
    registry.register({ id: 'terminal', create: () => new TerminalRenderer() })
    expect(() =>
      registry.register({ id: 'terminal', create: () => new TerminalRenderer() }),
    ).toThrow('renderer already registered: terminal')
    expect(() => registry.create('files')).toThrow('renderer not registered: files')
    expect(registry.unregister('terminal')).toBe(true)
    expect(registry.has('terminal')).toBe(false)
  })

  it('structurally aligns renderer stream types with transport types', () => {
    const toRendererOutcome = (outcome: RequestOutcome): RendererRequestOutcome => outcome
    const toRendererStream = (handle: StreamHandle): RendererStreamHandle => handle
    expect(typeof toRendererOutcome).toBe('function')
    expect(typeof toRendererStream).toBe('function')
  })
})
