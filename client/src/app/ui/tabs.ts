import type { LayoutDocument } from '../../persistence'
import { collectViewIds } from './split'

/** Local tab chrome state (no server requests). */
export interface TabSummary {
  tabId: string
  title: string
  active: boolean
  viewIds: string[]
}

/** Click handlers injected by ShellUi; all operations stay client-local. */
export interface TabStripHandlers {
  activateTab(tabId: string): void
  closeTab(tabId: string): void
}

export function summarizeTabs(layout: LayoutDocument): TabSummary[] {
  return layout.tabs.map((tab) => {
    const viewIds = collectViewIds(tab.root)
    const single = viewIds.length === 1 ? layout.views[viewIds[0] as string] : undefined
    return {
      tabId: tab.tabId,
      // A single-view tab follows that View's local title (for example the
      // files Renderer's current path); split tabs keep the layout tab title.
      title: single?.title ?? tab.title,
      active: tab.tabId === layout.activeTabId,
      viewIds,
    }
  })
}

/**
 * Tab strip with local activation/close buttons. It renders only text nodes
 * (no innerHTML) and never talks to the server: closing a tab asks the Shell
 * to unmount its Views, which never stops a terminal instance.
 */
export class TabStrip {
  private list?: HTMLElement
  private handlers: Partial<TabStripHandlers>

  constructor(handlers: Partial<TabStripHandlers> = {}) {
    this.handlers = handlers
  }

  setHandlers(handlers: Partial<TabStripHandlers>): void {
    this.handlers = { ...this.handlers, ...handlers }
  }

  mount(container: HTMLElement): void {
    const list = container.ownerDocument.createElement('div')
    list.className = 'tab-strip'
    list.setAttribute('role', 'tablist')
    container.replaceChildren(list)
    this.list = list
  }

  update(tabs: readonly TabSummary[]): void {
    const list = this.list
    if (!list) return
    const document = list.ownerDocument
    const items = tabs.map((tab) => {
      const item = document.createElement('div')
      item.className = tab.active ? 'tab tab-active' : 'tab'
      item.setAttribute('data-tab-id', tab.tabId)

      const select = document.createElement('button')
      select.type = 'button'
      select.className = 'tab-select'
      select.setAttribute('role', 'tab')
      select.setAttribute('aria-selected', tab.active ? 'true' : 'false')
      select.textContent = tab.title
      select.addEventListener('click', () => {
        this.handlers.activateTab?.(tab.tabId)
      })

      const close = document.createElement('button')
      close.type = 'button'
      close.className = 'tab-close'
      close.setAttribute('aria-label', '关闭标签页')
      close.textContent = '×'
      close.addEventListener('click', (event) => {
        event.stopPropagation()
        this.handlers.closeTab?.(tab.tabId)
      })

      item.append(select, close)
      return item
    })
    list.replaceChildren(...items)
  }

  unmount(): void {
    this.list?.remove()
    this.list = undefined
  }
}
