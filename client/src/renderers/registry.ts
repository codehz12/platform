import type {
  Renderer,
  RendererFactory,
  RendererId,
  RendererRegistry,
} from './types'

/**
 * In-memory Renderer registry. Registration is real round-1 logic: only the
 * Renderer implementations below the registry are placeholders.
 */
export class RendererRegistryImpl implements RendererRegistry {
  private readonly factories = new Map<RendererId, RendererFactory>()

  register(factory: RendererFactory): void {
    if (this.factories.has(factory.id)) {
      throw new Error(`renderer already registered: ${factory.id}`)
    }
    this.factories.set(factory.id, factory)
  }

  unregister(id: RendererId): boolean {
    return this.factories.delete(id)
  }

  has(id: RendererId): boolean {
    return this.factories.has(id)
  }

  get(id: RendererId): RendererFactory | undefined {
    return this.factories.get(id)
  }

  create(id: RendererId): Renderer {
    const factory = this.factories.get(id)
    if (!factory) {
      throw new Error(`renderer not registered: ${id}`)
    }
    return factory.create()
  }

  ids(): readonly RendererId[] {
    return [...this.factories.keys()]
  }
}
