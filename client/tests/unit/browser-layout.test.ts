import { describe, expect, it } from 'vitest'
import { parseLayout, serializeLayout, LAYOUT_SCHEMA_VERSION } from '../../src/persistence'

describe('browser layout persistence', () => {
  it('accepts a browser view with the fixed instance id and strips URL/page state', () => {
    const raw = JSON.stringify({
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-browser', title: '浏览器', root: { type: 'view', viewId: 'view-browser' } }],
      activeTabId: 'tab-browser',
      views: {
        'view-browser': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-browser',
          renderer: 'browser',
          title: '浏览器',
          binding: {
            capability: 'browser.v1',
            instanceId: 'browser',
            // Not part of the browser layout contract: URL/page state must
            // never survive a round-trip through persistence.
            target: 'https://example.test/secret',
            url: 'https://example.test/secret',
            screenshot: 'data:image/jpeg;base64,AAAA',
            elements: [{ name: 'secret' }],
          },
        },
      },
    })
    const parsed = parseLayout(raw)
    expect(parsed?.views['view-browser']?.renderer).toBe('browser')
    expect(parsed?.views['view-browser']?.binding).toEqual({
      capability: 'browser.v1',
      instanceId: 'browser',
    })
    const serialized = serializeLayout(parsed!)
    expect(serialized).not.toContain('secret')
    expect(serialized).not.toContain('https://example.test')
    expect(serialized).not.toContain('screenshot')
  })

  it('still validates the browser capability/renderer pair and non-empty instance id', () => {
    function layoutWith(renderer: string, capability: string, instanceId: string) {
      return {
        schemaVersion: LAYOUT_SCHEMA_VERSION,
        tabs: [{ tabId: 'tab', title: 'T', root: { type: 'view', viewId: 'view' } }],
        views: {
          view: {
            schemaVersion: LAYOUT_SCHEMA_VERSION,
            viewId: 'view',
            renderer,
            title: 'T',
            binding: { capability, instanceId },
          },
        },
      }
    }
    expect(parseLayout(JSON.stringify(layoutWith('browser', 'browser.v1', 'browser')))).toBeDefined()
    expect(parseLayout(JSON.stringify(layoutWith('browser', 'browser.v1', '')))).toBeUndefined()
    expect(parseLayout(JSON.stringify(layoutWith('browser', 'webapp.v1', 'browser')))).toBeDefined()
    expect(parseLayout(JSON.stringify(layoutWith('browser', 'other.v1', 'browser')))).toBeUndefined()
    expect(parseLayout(JSON.stringify(layoutWith('other', 'browser.v1', 'browser')))).toBeUndefined()
    const created = parseLayout(
      JSON.stringify(layoutWith('browser', 'browser.v1', 'custom-browser')),
    )
    expect(created?.views.view?.binding.instanceId).toBe('custom-browser')
  })
})
