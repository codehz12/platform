import { describe, expect, it } from 'vitest'
import { parseLayout, serializeLayout, LAYOUT_SCHEMA_VERSION } from '../../src/persistence'

describe('webapp layout persistence', () => {
  it('accepts a webapp view and strips non-layout fields such as tokens/origins', () => {
    const raw = JSON.stringify({
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-web', title: '应用', root: { type: 'view', viewId: 'view-web' } }],
      activeTabId: 'tab-web',
      views: {
        'view-web': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-web',
          renderer: 'webapp',
          title: 'DSH Web',
          binding: {
            capability: 'webapp.v1',
            instanceId: 'dsh',
            origin: 'https://app.example.test',
            token: 'must-not-persist',
            viewId: 'wa-view-1',
          },
        },
      },
    })
    const parsed = parseLayout(raw)
    expect(parsed?.views['view-web']?.renderer).toBe('webapp')
    expect(parsed?.views['view-web']?.binding).toEqual({
      capability: 'webapp.v1',
      instanceId: 'dsh',
    })
    expect(serializeLayout(parsed!)).not.toContain('must-not-persist')
    expect(serializeLayout(parsed!)).not.toContain('app.example.test')
  })
})
