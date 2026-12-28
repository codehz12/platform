import type {
  Renderer,
  RendererConnectionState,
  RendererContext,
  ViewBinding,
} from '../types'
import {
  DshRemoteClient,
  isDshRemoteSessionId,
  type DshRemoteListResult,
  type DshRemoteMessage,
  type DshRemoteSession,
  type DshRemoteSnapshotResult,
} from '../../capabilities/dshremote/client'
import './dshremote.css'

const SOURCE_ID = 'dsh'
const DEFAULT_LIST_LIMIT = 20
const DEFAULT_SNAPSHOT_LIMIT = 20

export interface DshRemoteRendererOptions {
  /** Optional override for tests. */
  clientFactory?: (ctx: RendererContext) => DshRemoteClient
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function errorCode(error: unknown): string | undefined {
  if (isRecord(error)) {
    const code = error.code
    if (typeof code === 'string' && code.length > 0) return code
  }
  return undefined
}

function errorText(error: unknown, refresh = false): string {
  const code = errorCode(error) ?? ''
  const prefix = refresh ? '刷新失败，当前显示上次数据' : '任务视图加载失败'
  switch (code) {
    case 'dshremote.unavailable':
      return refresh
        ? '刷新失败，当前显示上次数据（dshremote.unavailable）'
        : '任务视图不可用（DSH 未就绪或连接失败）'
    case 'dshremote.unsupported':
      return refresh ? '刷新失败，当前显示上次数据（dshremote.unsupported）' : 'DSH 版本/接口不兼容'
    case 'dshremote.session_not_found':
      return '会话不存在'
    case 'dshremote.invalid_request':
      return `${prefix}（dshremote.invalid_request）`
    case 'client.protocol_error':
      return `${prefix}（client.protocol_error）`
    case 'protocol.unsupported':
    case 'capability.unavailable':
      return `任务视图不可用（${code}）`
    case 'client.connection_lost':
    case 'client.not_connected':
    case 'client.timeout':
      return `连接已断开（${code}）`
    default:
      return code.length > 0 ? `${prefix}（${code}）` : prefix
  }
}

function pad2(value: number): string {
  return value < 10 ? `0${value}` : String(value)
}

function formatClock(ms: number): string {
  const value = new Date(ms)
  return `${pad2(value.getHours())}:${pad2(value.getMinutes())}:${pad2(value.getSeconds())}`
}

function formatDateTime(ms: number): string {
  const value = new Date(ms)
  return `${value.getFullYear()}-${pad2(value.getMonth() + 1)}-${pad2(value.getDate())} ${pad2(value.getHours())}:${pad2(value.getMinutes())}`
}

function sessionTitle(session: DshRemoteSession): string {
  const title = session.title?.trim() ?? ''
  return title.length > 0 ? title : '（无标题）'
}

function connectionStateText(state: RendererConnectionState): string {
  switch (state) {
    case 'disconnected':
      return '连接已断开，当前显示的可能已过期'
    case 'connecting':
    case 'authenticating':
    case 'reconnecting':
      return '正在重新连接，当前显示的可能已过期'
    case 'blocked':
      return '连接被阻断，当前显示的可能已过期'
    default:
      return '连接已断开'
  }
}

const MESSAGE_LABELS: Record<DshRemoteMessage['kind'], string> = {
  user: '用户',
  context: '上下文',
  assistant: '助手',
  tool_call: '工具调用',
  tool_result: '工具结果',
}

/**
 * Read-only DSH semantic task view (design/client/dshremote-view.md). It uses
 * platform WSS `dshremote.v1` list/snapshot only: no iframe, no DSH cookie, no
 * DSH Web bundle, no prompt/cancel/approval controls, no timers or polling.
 */
export class DshRemoteRenderer implements Renderer {
  readonly id = 'dshremote' as const

  private readonly clientFactory: (ctx: RendererContext) => DshRemoteClient
  private mounted = false
  private generation = 0
  private opSeq = 0
  private ctx?: RendererContext
  private client?: DshRemoteClient
  private bindingTarget?: string
  private selectedSessionId?: string
  private sessions: DshRemoteSession[] = []
  private listMeta?: Pick<DshRemoteListResult, 'total' | 'offset' | 'limit' | 'hasMore' | 'nextOffset'>
  private snapshot?: DshRemoteSnapshotResult
  private lastRefreshAtMs?: number
  private refreshing = false
  private listLoading = false
  private detailLoading = false
  private loadingMore = false
  private stale = false
  private errorMessage?: string
  private errorCode?: string
  private sourceUnavailable = false
  private invalidTarget = false
  private connectionWasReady = false
  private canPersistTarget = false

  private root?: HTMLElement
  private errorEl?: HTMLElement
  private refreshTimeEl?: HTMLElement
  private refreshButton?: HTMLButtonElement
  private listStateEl?: HTMLElement
  private sessionListEl?: HTMLElement
  private moreButton?: HTMLButtonElement
  private moreHintEl?: HTMLElement
  private detailEl?: HTMLElement
  private detailHeaderEl?: HTMLElement
  private detailStateEl?: HTMLElement
  private messagesEl?: HTMLElement
  private olderHintEl?: HTMLElement

  constructor(options: DshRemoteRendererOptions = {}) {
    this.clientFactory =
      options.clientFactory ??
      ((ctx) =>
        new DshRemoteClient({
          request: (capability, op, init) => ctx.request(capability, op, init),
        }))
  }

  async mount(
    container: HTMLElement,
    ctx: RendererContext,
    binding: ViewBinding,
  ): Promise<void> {
    if (this.mounted) throw new Error('dshremote renderer is already mounted')
    this.mounted = true
    this.generation += 1
    const generation = this.generation
    this.ctx = ctx
    this.client = this.clientFactory(ctx)
    this.canPersistTarget = typeof ctx.setViewTarget === 'function'
    this.bindingTarget = this.validTarget(binding.target)
    this.invalidTarget =
      binding.target !== undefined && binding.target !== '' && this.bindingTarget === undefined
    this.sourceUnavailable = binding.instanceId !== SOURCE_ID
    this.connectionWasReady = ctx.connection.status === 'ready'

    const doc = container.ownerDocument
    const root = doc.createElement('div')
    root.className = 'dshremote-root'
    root.dataset.instanceId = binding.instanceId
    const header = doc.createElement('header')
    header.className = 'dshremote-header'
    const title = doc.createElement('strong')
    title.textContent = 'DSH 任务'
    const readOnly = doc.createElement('span')
    readOnly.className = 'dshremote-badge dshremote-readonly-badge'
    readOnly.textContent = '只读'
    const refreshTime = doc.createElement('span')
    refreshTime.className = 'dshremote-refresh-time'
    const refresh = doc.createElement('button')
    refresh.type = 'button'
    refresh.className = 'dshremote-refresh'
    refresh.setAttribute('data-action', 'dshremote-refresh')
    refresh.textContent = '刷新'
    refresh.addEventListener('click', () => {
      void this.refresh()
    })
    header.append(title, readOnly, refreshTime, refresh)

    const error = doc.createElement('div')
    error.className = 'dshremote-error'
    error.setAttribute('role', 'alert')
    error.hidden = true

    const body = doc.createElement('div')
    body.className = 'dshremote-body'
    const sessions = doc.createElement('aside')
    sessions.className = 'dshremote-sessions'
    const listState = doc.createElement('div')
    listState.className = 'dshremote-list-state'
    const sessionList = doc.createElement('div')
    sessionList.className = 'dshremote-session-list'
    sessionList.setAttribute('role', 'list')
    const moreHint = doc.createElement('div')
    moreHint.className = 'dshremote-more-hint'
    moreHint.hidden = true
    const moreButton = doc.createElement('button')
    moreButton.type = 'button'
    moreButton.className = 'dshremote-more-sessions'
    moreButton.setAttribute('data-action', 'dshremote-more-sessions')
    moreButton.textContent = '加载更多会话'
    moreButton.hidden = true
    moreButton.addEventListener('click', () => {
      void this.loadMoreSessions()
    })
    sessions.append(listState, sessionList, moreHint, moreButton)

    const detail = doc.createElement('section')
    detail.className = 'dshremote-detail'
    detail.tabIndex = -1
    const back = doc.createElement('button')
    back.type = 'button'
    back.className = 'dshremote-back'
    back.setAttribute('data-action', 'dshremote-back')
    back.textContent = '返回列表'
    back.addEventListener('click', () => {
      this.backToList()
    })
    const detailHeader = doc.createElement('header')
    detailHeader.className = 'dshremote-detail-header'
    const detailState = doc.createElement('div')
    detailState.className = 'dshremote-detail-state'
    const messages = doc.createElement('div')
    messages.className = 'dshremote-messages'
    messages.setAttribute('role', 'list')
    const olderHint = doc.createElement('div')
    olderHint.className = 'dshremote-older-hint'
    olderHint.hidden = true
    const readOnlyHint = doc.createElement('p')
    readOnlyHint.className = 'dshremote-readonly-hint'
    readOnlyHint.textContent = '只读视图；发送消息或审批请使用 应用 → DSH。'
    detail.append(back, detailHeader, detailState, messages, olderHint, readOnlyHint)

    body.append(sessions, detail)
    root.append(header, error, body)
    container.replaceChildren(root)

    this.root = root
    this.errorEl = error
    this.refreshTimeEl = refreshTime
    this.refreshButton = refresh
    this.listStateEl = listState
    this.sessionListEl = sessionList
    this.moreButton = moreButton
    this.moreHintEl = moreHint
    this.detailEl = detail
    this.detailHeaderEl = detailHeader
    this.detailStateEl = detailState
    this.messagesEl = messages
    this.olderHintEl = olderHint

    this.unsubscribeConnection = ctx.connection.onStatusChange((state) => {
      this.handleConnectionState(state, generation)
    })

    this.render()
    if (this.sourceUnavailable) {
      this.setError('任务源不可用（dshremote.unsupported）', 'dshremote.unsupported')
      this.render()
      return
    }
    if (ctx.connection.status !== 'ready') {
      this.stale = true
      this.setError(connectionStateText(ctx.connection.status), 'client.not_connected')
      this.render()
      return
    }
    await this.reload({ initial: true })
  }

  private unsubscribeConnection?: () => void

  private validTarget(target: string | undefined): string | undefined {
    if (target === undefined || target === '') return undefined
    return isDshRemoteSessionId(target) ? target : undefined
  }

  private staleCheck(generation: number, seq?: number): boolean {
    if (!this.mounted || generation !== this.generation) return true
    return seq !== undefined && seq !== this.opSeq
  }

  private handleConnectionState(state: RendererConnectionState, generation: number): void {
    if (this.staleCheck(generation)) return
    if (state !== 'ready') {
      this.connectionWasReady = false
      this.opSeq += 1
      this.refreshing = false
      this.listLoading = false
      this.detailLoading = false
      this.loadingMore = false
      this.stale = true
      this.setError(connectionStateText(state), 'client.not_connected')
      this.render()
      return
    }
    if (!this.connectionWasReady && this.mounted) {
      this.connectionWasReady = true
      void this.reload({ reconnect: true })
    }
  }

  private async reload(options: { initial?: boolean; reconnect?: boolean } = {}): Promise<void> {
    const ctx = this.ctx
    if (ctx === undefined || this.sourceUnavailable) return
    if (ctx.connection.status !== 'ready') {
      this.stale = true
      this.setError(connectionStateText(ctx.connection.status), 'client.not_connected')
      this.render()
      return
    }
    if (this.refreshing) return
    const generation = this.generation
    const seq = ++this.opSeq
    this.refreshing = true
    this.listLoading = true
    if (!options.initial) this.clearError()
    this.render()

    try {
      const list = await this.client!.list(DEFAULT_LIST_LIMIT, 0)
      if (this.staleCheck(generation, seq)) return
      this.sessions = list.sessions
      this.listMeta = {
        total: list.total,
        offset: list.offset,
        limit: list.limit,
        hasMore: list.hasMore,
        ...(list.nextOffset !== undefined ? { nextOffset: list.nextOffset } : {}),
      }
      this.listLoading = false

      const candidate = this.selectedSessionId ?? this.bindingTarget
      let targetMissing = this.invalidTarget
      if (candidate !== undefined) {
        if (list.sessions.some((session) => session.sessionId === candidate)) {
          this.selectedSessionId = candidate
        } else {
          this.selectedSessionId = undefined
          this.bindingTarget = undefined
          this.invalidTarget = false
          this.snapshot = undefined
          this.persistTarget('')
          targetMissing = true
        }
      }

      if (this.selectedSessionId !== undefined) {
        this.detailLoading = true
        this.render()
        const snapshot = await this.client!.snapshot(this.selectedSessionId, DEFAULT_SNAPSHOT_LIMIT)
        if (this.staleCheck(generation, seq)) return
        this.snapshot = snapshot
        this.detailLoading = false
        this.lastRefreshAtMs = snapshot.generatedAtMs
        this.stale = false
        this.clearError()
        if (options.reconnect) this.clearError()
      } else if (targetMissing) {
        this.lastRefreshAtMs = list.generatedAtMs
        this.stale = false
        this.setError('会话不存在（dshremote.session_not_found）', 'dshremote.session_not_found')
      } else {
        this.lastRefreshAtMs = list.generatedAtMs
        this.stale = false
        this.clearError()
      }
      this.refreshing = false
      this.render()
    } catch (error) {
      if (this.staleCheck(generation, seq)) return
      this.refreshing = false
      this.listLoading = false
      this.detailLoading = false
      this.stale = true
      this.setError(errorText(error, !options.initial), errorCode(error))
      this.render()
    }
  }

  private async refresh(): Promise<void> {
    if (this.sourceUnavailable) return
    if (this.ctx?.connection.status !== 'ready') {
      this.stale = true
      this.setError('连接已断开，无法刷新', 'client.not_connected')
      this.render()
      return
    }
    if (this.refreshing) return
    await this.reload()
  }

  private async selectSession(sessionId: string): Promise<void> {
    if (!isDshRemoteSessionId(sessionId) || this.sourceUnavailable) return
    if (this.ctx?.connection.status !== 'ready') {
      this.stale = true
      this.setError('连接已断开，无法加载会话', 'client.not_connected')
      this.render()
      return
    }
    const generation = this.generation
    const seq = ++this.opSeq
    this.selectedSessionId = sessionId
    this.bindingTarget = sessionId
    this.persistTarget(sessionId)
    this.refreshing = false
    this.listLoading = false
    this.loadingMore = false
    this.detailLoading = true
    this.snapshot = undefined
    this.clearError()
    this.render()
    try {
      const snapshot = await this.client!.snapshot(sessionId, DEFAULT_SNAPSHOT_LIMIT)
      if (this.staleCheck(generation, seq)) return
      this.snapshot = snapshot
      this.detailLoading = false
      this.lastRefreshAtMs = snapshot.generatedAtMs
      this.stale = false
      this.clearError()
      this.render()
      this.focusDetail()
    } catch (error) {
      if (this.staleCheck(generation, seq)) return
      this.detailLoading = false
      this.snapshot = undefined
      const code = errorCode(error)
      if (code === 'dshremote.session_not_found') {
        this.selectedSessionId = undefined
        this.bindingTarget = undefined
        this.persistTarget('')
      }
      this.stale = true
      this.setError(errorText(error), code)
      this.render()
    }
  }

  private backToList(): void {
    this.selectedSessionId = undefined
    this.bindingTarget = undefined
    this.snapshot = undefined
    this.detailLoading = false
    this.persistTarget('')
    this.render()
    const first = this.sessionListEl?.querySelector<HTMLButtonElement>('.dshremote-session')
    first?.focus()
  }

  private async loadMoreSessions(): Promise<void> {
    const meta = this.listMeta
    if (
      this.loadingMore ||
      this.sourceUnavailable ||
      this.ctx?.connection.status !== 'ready' ||
      meta === undefined ||
      !meta.hasMore ||
      meta.nextOffset === undefined
    ) {
      return
    }
    const generation = this.generation
    const seq = ++this.opSeq
    this.loadingMore = true
    this.render()
    try {
      const list = await this.client!.list(meta.limit, meta.nextOffset)
      if (this.staleCheck(generation, seq)) return
      const seen = new Set(this.sessions.map((session) => session.sessionId))
      this.sessions = [
        ...this.sessions,
        ...list.sessions.filter((session) => !seen.has(session.sessionId)),
      ]
      this.listMeta = {
        total: list.total,
        offset: list.offset,
        limit: list.limit,
        hasMore: list.hasMore,
        ...(list.nextOffset !== undefined ? { nextOffset: list.nextOffset } : {}),
      }
      this.loadingMore = false
      this.clearError()
      this.render()
    } catch (error) {
      if (this.staleCheck(generation, seq)) return
      this.loadingMore = false
      this.stale = true
      this.setError(errorText(error, true), errorCode(error))
      this.render()
    }
  }

  private persistTarget(target: string): void {
    if (!this.canPersistTarget) return
    this.ctx?.setViewTarget?.(target)
  }

  private focusDetail(): void {
    this.detailEl?.focus()
  }

  private clearError(): void {
    this.errorMessage = undefined
    this.errorCode = undefined
  }

  private setError(message: string, code: string | undefined): void {
    this.errorMessage = message
    this.errorCode = code
  }

  private render(): void {
    if (this.root === undefined) return
    const root = this.root
    root.classList.toggle('dshremote-detail-open', this.selectedSessionId !== undefined)
    root.dataset.stale = this.stale ? 'true' : 'false'
    root.setAttribute(
      'aria-busy',
      this.refreshing || this.listLoading || this.detailLoading ? 'true' : 'false',
    )

    if (this.errorEl !== undefined) {
      this.errorEl.textContent = this.errorMessage ?? ''
      this.errorEl.hidden = this.errorMessage === undefined
      if (this.errorCode !== undefined) this.errorEl.dataset.code = this.errorCode
      else delete this.errorEl.dataset.code
    }
    if (this.refreshTimeEl !== undefined) {
      this.refreshTimeEl.textContent = this.refreshing
        ? this.lastRefreshAtMs !== undefined
          ? `正在刷新…（上次刷新 ${formatDateTime(this.lastRefreshAtMs)}）`
          : '正在刷新…'
        : this.lastRefreshAtMs !== undefined
          ? `上次刷新 ${formatDateTime(this.lastRefreshAtMs)}`
          : '尚未刷新'
    }
    if (this.refreshButton !== undefined) {
      this.refreshButton.disabled = this.refreshing || this.sourceUnavailable
    }
    if (this.sourceUnavailable) {
      if (this.listStateEl !== undefined) {
        this.listStateEl.textContent = '任务源不可用'
        this.listStateEl.hidden = false
      }
      if (this.sessionListEl !== undefined) this.sessionListEl.replaceChildren()
      return
    }
    this.renderList()
    this.renderDetail()
    if (this.snapshot !== undefined && this.messagesEl !== undefined) {
      this.messagesEl.scrollTop = this.messagesEl.scrollHeight
    }
  }

  private renderList(): void {
    const listState = this.listStateEl
    const list = this.sessionListEl
    const moreButton = this.moreButton
    const moreHint = this.moreHintEl
    if (listState === undefined || list === undefined || moreButton === undefined || moreHint === undefined) {
      return
    }
    if (this.listLoading && this.sessions.length === 0) {
      listState.textContent = '正在加载任务…'
      listState.hidden = false
    } else if (!this.listLoading && this.sessions.length === 0) {
      listState.textContent = this.errorMessage !== undefined ? '无法加载任务' : '暂无任务会话'
      listState.hidden = false
    } else {
      listState.textContent = ''
      listState.hidden = true
    }
    list.replaceChildren()
    const doc = list.ownerDocument
    for (const session of this.sessions) {
      const item = doc.createElement('div')
      item.className = 'dshremote-session-item'
      item.setAttribute('role', 'listitem')
      const button = doc.createElement('button')
      button.type = 'button'
      button.className = 'dshremote-session'
      button.setAttribute('data-session-id', session.sessionId)
      if (session.sessionId === this.selectedSessionId) {
        button.classList.add('dshremote-session-active')
        button.setAttribute('aria-current', 'true')
      }
      button.addEventListener('click', () => {
        void this.selectSession(session.sessionId)
      })
      const title = doc.createElement('span')
      title.className = 'dshremote-session-title'
      title.textContent = sessionTitle(session)
      const meta = doc.createElement('span')
      meta.className = 'dshremote-session-meta'
      const status = doc.createElement('span')
      status.className = session.running
        ? 'dshremote-status dshremote-status-running'
        : 'dshremote-status dshremote-status-idle'
      status.textContent = session.running ? '运行中' : '空闲'
      meta.append(status)
      const updated = doc.createElement('span')
      updated.className = 'dshremote-session-updated'
      updated.textContent = formatDateTime(session.updatedAt)
      meta.append(updated)
      if (session.origin === 'subagent') {
        const subagent = doc.createElement('span')
        subagent.className = 'dshremote-session-hint'
        subagent.textContent = '子代理'
        meta.append(subagent)
      }
      if (session.blank) {
        const hint = doc.createElement('span')
        hint.className = 'dshremote-session-hint'
        hint.textContent = '空白'
        meta.append(hint)
      }
      if (!session.agentAvailable) {
        const hint = doc.createElement('span')
        hint.className = 'dshremote-session-hint dshremote-session-warning'
        hint.textContent = '代理不可用'
        meta.append(hint)
      }
      button.append(title, meta)
      item.append(button)
      list.append(item)
    }
    const more = this.listMeta?.hasMore === true
    moreButton.hidden = !(more && this.listMeta?.nextOffset !== undefined)
    moreButton.disabled = this.loadingMore
    moreButton.textContent = this.loadingMore ? '正在加载…' : '加载更多会话'
    moreHint.hidden = !more || this.listMeta?.nextOffset !== undefined
    moreHint.textContent = more ? '还有更多会话' : ''
  }

  private renderDetail(): void {
    const header = this.detailHeaderEl
    const state = this.detailStateEl
    const messages = this.messagesEl
    const olderHint = this.olderHintEl
    if (header === undefined || state === undefined || messages === undefined || olderHint === undefined) {
      return
    }
    const selected = this.selectedSessionId
    const session = this.sessions.find((entry) => entry.sessionId === selected)
    header.replaceChildren()
    if (selected === undefined) {
      state.textContent = '选择左侧会话查看最新消息'
      state.hidden = false
      messages.replaceChildren()
      messages.hidden = true
      olderHint.hidden = true
      return
    }
    const doc = header.ownerDocument
    const title = doc.createElement('strong')
    title.className = 'dshremote-detail-title'
    title.textContent = session !== undefined ? sessionTitle(session) : '会话'
    const status = doc.createElement('span')
    status.className = 'dshremote-detail-status'
    status.textContent =
      session === undefined
        ? ''
        : session.running
          ? '运行中'
          : '空闲'
    header.append(title, status)
    const subagent = session?.origin === 'subagent' ? ' · 子代理' : ''
    if (subagent.length > 0) {
      const hint = doc.createElement('span')
      hint.className = 'dshremote-detail-hint'
      hint.textContent = subagent.slice(3)
      header.append(hint)
    }

    if (this.detailLoading && this.snapshot === undefined) {
      state.textContent = '正在加载消息…'
      state.hidden = false
    } else if (this.snapshot === undefined) {
      state.textContent = '暂无消息或无法加载消息'
      state.hidden = false
    } else {
      state.textContent = ''
      state.hidden = true
    }
    const snapshot = this.snapshot
    messages.hidden = snapshot === undefined
    messages.replaceChildren()
    if (snapshot !== undefined) {
      for (const message of snapshot.messages) {
        messages.append(this.renderMessage(doc, message))
      }
      olderHint.hidden = !(snapshot.hasMore || snapshot.truncated === true)
      olderHint.textContent = snapshot.hasMore
        ? '还有更早记录（当前仅显示最新窗口）'
        : snapshot.truncated === true
          ? '内容已截断'
          : ''
    } else {
      olderHint.hidden = true
    }
  }

  private renderMessage(doc: Document, message: DshRemoteMessage): HTMLElement {
    const item = doc.createElement('article')
    item.className = 'dshremote-message'
    item.setAttribute('data-kind', message.kind)
    item.setAttribute('role', 'listitem')
    const meta = doc.createElement('div')
    meta.className = 'dshremote-message-meta'
    const label = doc.createElement('span')
    label.className = 'dshremote-message-kind'
    label.textContent = MESSAGE_LABELS[message.kind]
    meta.append(label)
    if (message.toolName !== undefined && message.toolName.length > 0) {
      const tool = doc.createElement('span')
      tool.className = 'dshremote-message-tool'
      tool.textContent = message.toolName
      meta.append(tool)
    }
    if (message.isError === true) {
      const badge = doc.createElement('span')
      badge.className = 'dshremote-message-error'
      badge.textContent = '错误'
      meta.append(badge)
    }
    if (message.time !== undefined) {
      const time = doc.createElement('span')
      time.className = 'dshremote-message-time'
      time.textContent = formatClock(message.time)
      meta.append(time)
    }
    item.append(meta)
    if (message.text !== undefined && message.text.length > 0) {
      const text = doc.createElement('div')
      text.className = 'dshremote-message-text'
      text.textContent = message.text
      item.append(text)
    }
    if (message.toolCalls !== undefined && message.toolCalls.length > 0) {
      const calls = doc.createElement('div')
      calls.className = 'dshremote-message-calls'
      calls.textContent = `工具：${message.toolCalls.join(', ')}`
      item.append(calls)
    }
    if (message.attachments !== undefined) {
      const attachments = doc.createElement('div')
      attachments.className = 'dshremote-message-attachments'
      attachments.textContent = `图片 ${message.attachments.images} / 文件 ${message.attachments.files}`
      item.append(attachments)
    }
    if (message.truncated === true) {
      const truncated = doc.createElement('div')
      truncated.className = 'dshremote-message-truncated'
      truncated.textContent = '内容已截断'
      item.append(truncated)
    }
    return item
  }

  async unmount(): Promise<void> {
    if (!this.mounted) return
    this.mounted = false
    this.generation += 1
    this.opSeq += 1
    this.unsubscribeConnection?.()
    this.unsubscribeConnection = undefined
    this.ctx = undefined
    this.client = undefined
    this.root?.remove()
    this.root = undefined
    this.errorEl = undefined
    this.refreshTimeEl = undefined
    this.refreshButton = undefined
    this.listStateEl = undefined
    this.sessionListEl = undefined
    this.moreButton = undefined
    this.moreHintEl = undefined
    this.detailEl = undefined
    this.detailHeaderEl = undefined
    this.detailStateEl = undefined
    this.messagesEl = undefined
    this.olderHintEl = undefined
    this.sessions = []
    this.listMeta = undefined
    this.snapshot = undefined
    this.lastRefreshAtMs = undefined
    this.errorMessage = undefined
    this.errorCode = undefined
  }
}
