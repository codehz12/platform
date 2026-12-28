import type {
  Renderer,
  RendererContext,
  ViewBinding,
} from '../types'
import {
  parseExtensionDocument,
  type ExtensionDeclarativeBlock,
  type ExtensionDeclarativeDocument,
} from './document'
import './extension.css'

const EXTENSION_RESOURCE_MAX_BYTES = 1024 * 1024
const DEFAULT_POLL_INTERVAL_MS = 5000
const CLIPBOARD_WRITE = 'clipboard.write'

export type ExtensionFetch = (
  input: string,
  init?: RequestInit,
) => Promise<Response>

export interface ExtensionRendererOptions {
  /** Injectable fetch for tests/embedding; defaults to globalThis.fetch. */
  fetch?: ExtensionFetch
  /** Poll extensions.list while mounted. 0 disables polling (default 5000). */
  pollIntervalMs?: number
}

type ExtensionMode = 'declarative' | 'web'

interface ExtensionDescriptor {
  extensionId: string
  pluginId: string
  name: string
  version: string
  mode: ExtensionMode
  entry: string
  resourceVersion: string
  resourcePath: string
  clientApi?: string
  clientHostApi: string[]
  capabilities: string[]
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isSafeResourcePath(value: string): boolean {
  if (!value.startsWith('/extensions/')) return false
  if (value.includes('//') || value.includes('\\')) return false
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f)) return false
  }
  return true
}

function invalidDescriptor(): never {
  throw new Error('invalid extension descriptor')
}

function stringField(record: Record<string, unknown>, key: string, nonEmpty = false): string {
  const value = record[key]
  if (typeof value !== 'string' || (nonEmpty && value.length === 0)) {
    invalidDescriptor()
  }
  return value
}

function stringArrayField(record: Record<string, unknown>, key: string): string[] {
  const value = record[key]
  if (!Array.isArray(value)) invalidDescriptor()
  for (const item of value) {
    if (typeof item !== 'string') invalidDescriptor()
  }
  return [...value]
}

function parseDescriptor(value: unknown): ExtensionDescriptor {
  if (!isRecord(value)) invalidDescriptor()
  const extensionId = stringField(value, 'extensionId', true)
  const pluginId = stringField(value, 'pluginId', true)
  const version = stringField(value, 'version', true)
  let name: string
  if (value.name === undefined) {
    name = extensionId
  } else {
    if (typeof value.name !== 'string') invalidDescriptor()
    name = value.name.length > 0 ? value.name : extensionId
  }
  const mode = stringField(value, 'mode')
  if (mode !== 'declarative' && mode !== 'web') invalidDescriptor()
  const entry = stringField(value, 'entry')
  const resourceVersion = stringField(value, 'resourceVersion')
  const resourcePath = stringField(value, 'resourcePath')
  if (!isSafeResourcePath(resourcePath)) invalidDescriptor()
  let clientApi: string | undefined
  if (value.clientApi !== undefined) {
    if (typeof value.clientApi !== 'string') invalidDescriptor()
    clientApi = value.clientApi
  }
  return {
    extensionId,
    pluginId,
    name,
    version,
    mode,
    entry,
    resourceVersion,
    resourcePath,
    ...(clientApi !== undefined ? { clientApi } : {}),
    clientHostApi: stringArrayField(value, 'clientHostApi'),
    capabilities: stringArrayField(value, 'capabilities'),
  }
}

function parseExtensionsResult(result: unknown): ExtensionDescriptor[] {
  if (!isRecord(result) || !Array.isArray(result.extensions)) invalidDescriptor()
  return result.extensions.map(parseDescriptor)
}

function errorMessage(error: unknown): string {
  if (error instanceof Error && error.message.length > 0) return error.message
  if (typeof error === 'string' && error.length > 0) return error
  return '未知错误'
}

/**
 * Extension Renderer (design/client/extensions.md, P1g frozen schema).
 *
 * Binding.instanceId is the stable extensionId (not a server instance id): an
 * Extension View does not create or own a capability instance. The renderer
 * resolves the active descriptor through platform.v1/extensions.list and
 * renders either a validated declarative tree with DOM text nodes only or a
 * sandboxed opaque-origin iframe (`sandbox="allow-scripts"` without
 * allow-same-origin). It never injects tokens, the connection object or PWA
 * storage into either extension type.
 */
export class ExtensionRenderer implements Renderer {
  readonly id = 'extension' as const

  private readonly fetchFn: ExtensionFetch
  private readonly pollIntervalMs: number

  private mounted = false
  private ctx?: RendererContext
  private root?: HTMLElement
  private errorEl?: HTMLElement
  private contentEl?: HTMLElement
  private iframe?: HTMLIFrameElement
  private descriptor?: ExtensionDescriptor
  private generation = 0
  private pollTimer?: ReturnType<typeof setInterval>
  private polling = false
  private messageHandler?: (event: MessageEvent) => void
  private stale = false

  constructor(options: ExtensionRendererOptions = {}) {
    this.fetchFn =
      options.fetch ??
      ((input, init) => {
        if (typeof globalThis.fetch !== 'function') {
          return Promise.reject(new Error('fetch is unavailable'))
        }
        return globalThis.fetch(input, init)
      })
    const poll = options.pollIntervalMs ?? DEFAULT_POLL_INTERVAL_MS
    this.pollIntervalMs =
      typeof poll === 'number' && Number.isFinite(poll) && poll > 0 ? poll : 0
  }

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    binding: ViewBinding,
  ): Promise<void> {
    if (this.mounted) {
      throw new Error('extension renderer is already mounted')
    }
    this.mounted = true
    this.ctx = ctx
    this.generation += 1
    this.stale = false
    this.descriptor = undefined
    const generation = this.generation

    const root = document.createElement('div')
    root.className = 'extension-renderer'
    const errorEl = document.createElement('div')
    errorEl.className = 'extension-error'
    errorEl.setAttribute('role', 'alert')
    errorEl.hidden = true
    const contentEl = document.createElement('div')
    contentEl.className = 'extension-content'
    root.append(errorEl, contentEl)
    container.replaceChildren(root)
    this.root = root
    this.errorEl = errorEl
    this.contentEl = contentEl

    try {
      await this.loadExtension(binding.instanceId, generation)
    } catch {
      if (this.isCurrent(generation)) this.showError('扩展不可用')
    }
  }

  async unmount(): Promise<void> {
    this.mounted = false
    this.generation += 1
    this.stopPolling()
    this.clearContent()
    this.root?.remove()
    this.root = undefined
    this.errorEl = undefined
    this.contentEl = undefined
    this.ctx = undefined
    this.descriptor = undefined
    this.stale = false
  }

  private isCurrent(generation: number): boolean {
    return (
      this.mounted &&
      this.generation === generation &&
      !this.stale &&
      this.ctx !== undefined
    )
  }

  private async requestExtensions(): Promise<ExtensionDescriptor[]> {
    const ctx = this.ctx
    if (ctx === undefined) throw new Error('extension renderer is not mounted')
    const outcome = await ctx.request('platform.v1', 'extensions.list')
    return parseExtensionsResult(outcome?.result)
  }

  private async loadExtension(extensionId: string, generation: number): Promise<void> {
    let descriptors: ExtensionDescriptor[]
    try {
      descriptors = await this.requestExtensions()
    } catch {
      if (this.isCurrent(generation)) this.showError('扩展不可用')
      return
    }
    if (!this.isCurrent(generation)) return
    const descriptor = descriptors.find((item) => item.extensionId === extensionId)
    if (descriptor === undefined) {
      this.showError('扩展不可用')
      return
    }
    this.descriptor = descriptor
    let loaded = false
    if (descriptor.mode === 'declarative') {
      loaded = await this.loadDeclarative(descriptor, generation)
    } else {
      loaded = this.mountWeb(descriptor, generation)
    }
    if (!loaded || !this.isCurrent(generation)) return
    this.startPolling(generation)
  }

  private async loadDeclarative(
    descriptor: ExtensionDescriptor,
    generation: number,
  ): Promise<boolean> {
    let text: string
    try {
      const response = await this.fetchFn(descriptor.resourcePath, {
        credentials: 'omit',
        cache: 'force-cache',
        referrerPolicy: 'no-referrer',
      })
      if (response === undefined || response === null || response.ok !== true) {
        throw new Error('resource response is not ok')
      }
      text = await response.text()
      if (typeof text !== 'string') throw new Error('resource text is invalid')
      const bytes = new TextEncoder().encode(text).length
      if (bytes > EXTENSION_RESOURCE_MAX_BYTES) {
        throw new Error('resource is too large')
      }
    } catch {
      if (this.isCurrent(generation)) this.showError('扩展资源加载失败')
      return false
    }
    if (!this.isCurrent(generation)) return false

    let documentModel: ExtensionDeclarativeDocument
    try {
      documentModel = parseExtensionDocument(text)
    } catch {
      if (this.isCurrent(generation)) this.showError('扩展内容无效')
      return false
    }
    if (!this.isCurrent(generation)) return false

    this.clearError()
    this.renderDeclarative(documentModel, descriptor, generation)
    if (documentModel.title !== undefined && this.ctx !== undefined) {
      this.ctx.host.view.setTitle(this.ctx.viewId, documentModel.title)
    }
    return true
  }

  private renderDeclarative(
    documentModel: ExtensionDeclarativeDocument,
    descriptor: ExtensionDescriptor,
    generation: number,
  ): void {
    const content = this.contentEl
    if (content === undefined) return
    content.replaceChildren()
    const clipboardAllowed = descriptor.clientHostApi.includes(CLIPBOARD_WRITE)

    for (const block of documentModel.blocks) {
      content.append(this.renderBlock(block, clipboardAllowed, generation))
    }
  }

  private renderBlock(
    block: ExtensionDeclarativeBlock,
    clipboardAllowed: boolean,
    generation: number,
  ): HTMLElement {
    const element = document.createElement('div')
    element.className = `extension-block extension-${block.type}`
    switch (block.type) {
      case 'heading': {
        const heading = document.createElement('h2')
        heading.className = 'extension-block extension-heading'
        heading.textContent = block.text
        return heading
      }
      case 'text': {
        const paragraph = document.createElement('p')
        paragraph.className = 'extension-block extension-text'
        paragraph.textContent = block.text
        return paragraph
      }
      case 'list': {
        const list = document.createElement('ul')
        list.className = 'extension-block extension-list'
        for (const item of block.items) {
          const li = document.createElement('li')
          li.textContent = item
          list.append(li)
        }
        return list
      }
      case 'table': {
        const table = document.createElement('table')
        table.className = 'extension-block extension-table'
        const thead = document.createElement('thead')
        const headRow = document.createElement('tr')
        for (const column of block.columns) {
          const th = document.createElement('th')
          th.textContent = column
          headRow.append(th)
        }
        thead.append(headRow)
        const tbody = document.createElement('tbody')
        for (const row of block.rows) {
          const tr = document.createElement('tr')
          for (const cell of row) {
            const td = document.createElement('td')
            td.textContent = cell
            tr.append(td)
          }
          tbody.append(tr)
        }
        table.append(thead, tbody)
        return table
      }
      case 'status': {
        const status = document.createElement('div')
        status.className = 'extension-block extension-status'
        status.dataset.tone = block.tone
        status.setAttribute('role', 'status')
        status.textContent = block.text
        return status
      }
      case 'button': {
        element.className = 'extension-block extension-button'
        const button = document.createElement('button')
        button.type = 'button'
        button.className = 'extension-button-action'
        button.textContent = block.label
        const actionStatus = document.createElement('span')
        actionStatus.className = 'extension-action-status'
        actionStatus.setAttribute('role', 'status')
        element.append(button, actionStatus)
        if (!clipboardAllowed) {
          button.disabled = true
          const hint = document.createElement('span')
          hint.className = 'extension-hint'
          hint.textContent = '客户端未授权 clipboard.write'
          element.append(hint)
        } else {
          button.addEventListener('click', () => {
            void this.copyText(block.action.text, actionStatus, generation)
          })
        }
        return element
      }
    }
  }

  private mountWeb(descriptor: ExtensionDescriptor, generation: number): boolean {
    const content = this.contentEl
    if (content === undefined) return false
    content.replaceChildren()
    const surface = document.createElement('div')
    surface.className = 'extension-surface'
    const iframe = document.createElement('iframe')
    iframe.setAttribute('sandbox', 'allow-scripts')
    iframe.setAttribute('referrerpolicy', 'no-referrer')
    iframe.title = descriptor.name
    iframe.setAttribute('src', descriptor.resourcePath)
    iframe.addEventListener('error', () => {
      if (this.isCurrent(generation) && this.iframe === iframe) {
        this.showError('扩展资源加载失败')
      }
    })
    surface.append(iframe)
    const actionStatus = document.createElement('div')
    actionStatus.className = 'extension-action-status'
    actionStatus.setAttribute('role', 'status')
    content.append(surface, actionStatus)
    this.iframe = iframe

    const handler = (event: MessageEvent): void => {
      if (!this.isCurrent(generation) || this.iframe !== iframe) return
      if (event.source !== iframe.contentWindow) return
      const data: unknown = event.data
      if (!isRecord(data) || data.type !== 'platform.extension.copyText') return
      const text = data.text
      if (typeof text !== 'string' || text.length > 8192) return
      if (!descriptor.clientHostApi.includes(CLIPBOARD_WRITE)) return
      void this.copyText(text, actionStatus, generation)
    }
    this.messageHandler = handler
    window.addEventListener('message', handler)
    return true
  }

  private async copyText(
    text: string,
    statusEl: HTMLElement,
    generation: number,
  ): Promise<void> {
    const ctx = this.ctx
    if (ctx === undefined || !this.isCurrent(generation)) return
    try {
      await ctx.host.clipboard.writeText(text)
      if (this.isCurrent(generation)) {
        statusEl.textContent = '已复制'
        statusEl.dataset.status = 'ok'
      }
    } catch (error) {
      if (this.isCurrent(generation)) {
        statusEl.textContent = `复制失败：${errorMessage(error)}`
        statusEl.dataset.status = 'error'
      }
    }
  }

  private startPolling(generation: number): void {
    if (this.pollIntervalMs <= 0 || !this.isCurrent(generation)) return
    this.stopPolling()
    this.pollTimer = setInterval(() => {
      void this.pollOnce(generation)
    }, this.pollIntervalMs)
  }

  private stopPolling(): void {
    if (this.pollTimer !== undefined) {
      clearInterval(this.pollTimer)
      this.pollTimer = undefined
    }
    this.polling = false
  }

  private async pollOnce(generation: number): Promise<void> {
    if (!this.isCurrent(generation) || this.polling) return
    const current = this.descriptor
    if (current === undefined) return
    this.polling = true
    try {
      const descriptors = await this.requestExtensions()
      if (!this.isCurrent(generation)) return
      const next = descriptors.find((item) => item.extensionId === current.extensionId)
      if (
        next === undefined ||
        next.version !== current.version ||
        next.resourcePath !== current.resourcePath
      ) {
        this.markStale(generation)
      }
    } catch {
      if (this.isCurrent(generation)) this.markStale(generation)
    } finally {
      if (this.generation === generation) this.polling = false
    }
  }

  private markStale(generation: number): void {
    if (!this.isCurrent(generation)) return
    this.stale = true
    this.descriptor = undefined
    this.stopPolling()
    this.showError('扩展已更新或不可用，请重新打开视图')
  }

  private showError(message: string): void {
    this.stopPolling()
    this.clearContent()
    if (this.errorEl !== undefined) {
      this.errorEl.textContent = message
      this.errorEl.hidden = false
    }
  }

  private clearError(): void {
    if (this.errorEl !== undefined) {
      this.errorEl.textContent = ''
      this.errorEl.hidden = true
    }
  }

  private clearContent(): void {
    if (this.messageHandler !== undefined) {
      window.removeEventListener('message', this.messageHandler)
      this.messageHandler = undefined
    }
    this.iframe = undefined
    this.contentEl?.replaceChildren()
  }
}
