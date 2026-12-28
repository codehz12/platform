import { ExtensionRenderer } from './extension'
import { FilesRenderer } from './files'
import { RendererRegistryImpl } from './registry'
import { TerminalRenderer } from './terminal'
import { WebappRenderer } from './webapp'
import { DshRemoteRenderer } from './dshremote'
import { BrowserRenderer } from './browser'
import type { RendererFactory, RendererRegistry } from './types'

export type {
  Renderer,
  RendererCapability,
  RendererConnection,
  RendererConnectionState,
  RendererContext,
  RendererEndInfo,
  RendererFactory,
  RendererId,
  RendererIncomingFrame,
  RendererLifecycle,
  RendererRegistry,
  RendererRequestInit,
  RendererRequestOutcome,
  RendererStreamHandle,
  Unsubscribe,
  ViewBinding,
  WebTransferShare,
} from './types'
export { RendererRegistryImpl } from './registry'
export { ExtensionRenderer } from './extension'
export type { ExtensionFetch, ExtensionRendererOptions } from './extension'
export { WebappRenderer } from './webapp'
export type { WebappRendererOptions } from './webapp'
export { DshRemoteRenderer } from './dshremote'
export type { DshRemoteRendererOptions } from './dshremote'
export { BrowserRenderer } from './browser'
export type { BrowserRendererOptions } from './browser'
export { FilesRenderer } from './files'
export { TerminalRenderer } from './terminal'
export type { TerminalRendererOptions } from './terminal'
export type {
  TerminalSize,
  TerminalSurface,
  TerminalSurfaceFactory,
} from './terminal'

/** P0 built-in factories: one fresh Renderer instance per View. */
export function builtinRendererFactories(): RendererFactory[] {
  return [
    { id: 'terminal', create: () => new TerminalRenderer() },
    { id: 'files', create: () => new FilesRenderer() },
    { id: 'extension', create: () => new ExtensionRenderer() },
    { id: 'webapp', create: () => new WebappRenderer() },
    { id: 'dshremote', create: () => new DshRemoteRenderer() },
    { id: 'browser', create: () => new BrowserRenderer() },
  ]
}

/** Creates the registry with the built-in terminal/files/extension/webapp/dshremote/browser Renderers. */
export function createRendererRegistry(): RendererRegistry {
  const registry = new RendererRegistryImpl()
  for (const factory of builtinRendererFactories()) {
    registry.register(factory)
  }
  return registry
}
