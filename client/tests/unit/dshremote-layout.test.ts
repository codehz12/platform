import { describe, expect, it } from 'vitest'
import { parseLayout, serializeLayout, LAYOUT_SCHEMA_VERSION } from '../../src/persistence'

describe('dshremote layout persistence', () => {
  it('accepts a dshremote view with a stable target and strips message/body fields', () => {
    const raw = JSON.stringify({
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-task', title: '任务', root: { type: 'view', viewId: 'view-task' } }],
      activeTabId: 'tab-task',
      views: {
        'view-task': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-task',
          renderer: 'dshremote',
          title: 'DSH 任务',
          binding: {
            capability: 'dshremote.v1',
            instanceId: 'dsh',
            target: 'session-abc_1:2',
            messages: ['must-not-persist'],
            cursor: 99,
          },
          messages: ['also-not-layout'],
        },
      },
    })
    const parsed = parseLayout(raw)
    expect(parsed?.views['view-task']?.renderer).toBe('dshremote')
    expect(parsed?.views['view-task']?.binding).toEqual({
      capability: 'dshremote.v1',
      instanceId: 'dsh',
      target: 'session-abc_1:2',
    })
    const serialized = serializeLayout(parsed!)
    expect(serialized).not.toContain('must-not-persist')
    expect(serialized).not.toContain('also-not-layout')
    expect(serialized).not.toContain('cursor')
  })

  it('rejects dshremote targets violating the server session-id charset', () => {
    const raw = JSON.stringify({
      schemaVersion: LAYOUT_SCHEMA_VERSION,
      tabs: [{ tabId: 'tab-task', title: '任务', root: { type: 'view', viewId: 'view-task' } }],
      views: {
        'view-task': {
          schemaVersion: LAYOUT_SCHEMA_VERSION,
          viewId: 'view-task',
          renderer: 'dshremote',
          title: 'DSH 任务',
          binding: { capability: 'dshremote.v1', instanceId: 'dsh', target: 'bad target!' },
        },
      },
    })
    expect(parseLayout(raw)).toBeUndefined()
  })
})
