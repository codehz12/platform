import { describe, expect, it } from 'vitest'
import { AdminClient, parseAdminAuditListResult } from '../../src/capabilities/admin'
import { ClientError } from '../../src/protocol/errors'
import { ScriptedConnection, rejectionOf } from './support/capabilities'

const statusResult = {
  ready: true,
  sessionId: 's-1',
  revision: 2,
  defaultWorkspaceId: 'ws-a',
  workspaces: [
    {
      workspaceId: 'ws-a',
      label: 'Work',
      state: 'available',
      scopes: ['fs.read'],
      enabled: true,
      default: true,
      instances: { total: 1, byCapability: { 'pty.v1': 1 } },
    },
  ],
  instances: { total: 1, byCapability: { 'pty.v1': 1 } },
  plugins: [],
  devices: { total: 1, admin: 1, revoked: 0, activeConnections: 1 },
  jobs: { running: 0 },
}

const operation = {
  operationId: 'op-1',
  op: 'install',
  pluginId: 'dev.example.echo',
  version: '1.0.0',
  state: 'running',
  phase: 'download',
}

describe('AdminClient', () => {
  it('calls platform.admin.v1 with params and maps status', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    connection.enqueueOutcome({ result: statusResult, streams: {} })
    const status = await client.statusGet()
    expect(connection.calls).toEqual([
      { capability: 'platform.admin.v1', op: 'status.get', init: { params: {} } },
    ])
    expect(status).toMatchObject({ ready: true, sessionId: 's-1', revision: 2 })
    expect(status.workspaces[0]?.instances?.byCapability['pty.v1']).toBe(1)
    expect(status.devices.activeConnections).toBe(1)
  })

  it('sends only documented params for workspace and grant mutations', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    connection.enqueueOutcome({
      result: { revision: 3, workspaceId: 'ws-a', stoppedInstances: 0, reloadedPlugins: [], warnings: [] },
      streams: {},
    })
    const updated = await client.workspacesUpdate({
      workspaceId: 'ws-a',
      label: 'Renamed',
      scopes: ['fs.read', 'fs.write'],
      enabled: true,
      force: true,
    })
    expect(updated.revision).toBe(3)
    connection.enqueueOutcome({
      result: { revision: 4, workspaceId: 'ws-a', pluginId: 'fs', scopes: ['fs.read'], effectiveScopes: ['fs.read'] },
      streams: {},
    })
    const grant = await client.pluginGrantsSet({
      pluginId: 'fs',
      workspaceId: 'ws-a',
      scopes: ['fs.read'],
      force: false,
    })
    expect(grant.effectiveScopes).toEqual(['fs.read'])
    expect(connection.calls).toEqual([
      {
        capability: 'platform.admin.v1',
        op: 'workspaces.update',
        init: {
          params: {
            workspaceId: 'ws-a',
            label: 'Renamed',
            scopes: ['fs.read', 'fs.write'],
            enabled: true,
            force: true,
          },
        },
      },
      {
        capability: 'platform.admin.v1',
        op: 'pluginGrants.set',
        init: {
          params: { pluginId: 'fs', workspaceId: 'ws-a', scopes: ['fs.read'], force: false },
        },
      },
    ])
    expect('root' in (connection.calls[0]?.init?.params ?? {})).toBe(false)
  })

  it('maps plugin install/operation/jobs/devices envelopes', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    connection.enqueueOutcome({
      result: { operationId: 'op-1', operation },
      streams: {},
    })
    const started = await client.pluginsInstall({
      repoId: 'curated',
      pluginId: 'dev.example.echo',
      version: '1.0.0',
      enable: false,
    })
    expect(started.operationId).toBe('op-1')
    expect(started.operation.state).toBe('running')
    connection.enqueueOutcome({
      result: { operationId: 'op-1', operation: { ...operation, state: 'succeeded', phase: 'reconcile' } },
      streams: {},
    })
    const polled = await client.pluginsOperation('op-1')
    expect(polled.operation.state).toBe('succeeded')
    connection.enqueueOutcome({
      result: { operationId: 'op-1', operation: { ...operation, op: 'update', state: 'succeeded' } },
      streams: {},
    })
    await client.jobsGet('op-1')
    connection.enqueueOutcome({ result: { plugins: [] }, streams: {} })
    await client.pluginsAvailable('curated')
    connection.enqueueOutcome({ result: { instances: [] }, streams: {} })
    await client.instancesList({ workspaceId: 'ws-a' })
    connection.enqueueOutcome({ result: { devices: [] }, streams: {} })
    await client.devicesList(true)
    connection.enqueueOutcome({ result: { jobs: [] }, streams: {} })
    await client.jobsList()

    expect(connection.calls).toEqual([
      {
        capability: 'platform.admin.v1',
        op: 'plugins.install',
        init: {
          params: { repoId: 'curated', pluginId: 'dev.example.echo', version: '1.0.0', enable: false },
        },
      },
      {
        capability: 'platform.admin.v1',
        op: 'plugins.operation',
        init: { params: { operationId: 'op-1' } },
      },
      { capability: 'platform.admin.v1', op: 'jobs.get', init: { params: { jobId: 'op-1' } } },
      { capability: 'platform.admin.v1', op: 'plugins.available', init: { params: { repoId: 'curated' } } },
      { capability: 'platform.admin.v1', op: 'instances.list', init: { params: { workspaceId: 'ws-a' } } },
      { capability: 'platform.admin.v1', op: 'devices.list', init: { params: { includeRevoked: true } } },
      { capability: 'platform.admin.v1', op: 'jobs.list', init: { params: {} } },
    ])
  })

  it('supports all plugin mutation envelopes', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const enqueue = (): void => {
      connection.enqueueOutcome({ result: { operationId: 'op-1', operation }, streams: {} })
    }
    enqueue()
    await client.pluginsUpdate({ pluginId: 'dev.example.echo', version: '1.1.0', repoId: 'curated' })
    enqueue()
    await client.pluginsEnable({ pluginId: 'dev.example.echo', version: '1.1.0' })
    enqueue()
    await client.pluginsDisable({ pluginId: 'dev.example.echo' })
    enqueue()
    await client.pluginsRemove({ pluginId: 'dev.example.echo' })
    enqueue()
    await client.pluginsRollback({ pluginId: 'dev.example.echo', version: '1.0.0' })
    expect(connection.calls.map((call) => call.op)).toEqual([
      'plugins.update',
      'plugins.enable',
      'plugins.disable',
      'plugins.remove',
      'plugins.rollback',
    ])
    expect(connection.calls[0]?.init?.params).toEqual({
      pluginId: 'dev.example.echo',
      version: '1.1.0',
      repoId: 'curated',
    })
    expect(connection.calls[1]?.init?.params).toEqual({ pluginId: 'dev.example.echo', version: '1.1.0' })
    expect(connection.calls[2]?.init?.params).toEqual({ pluginId: 'dev.example.echo' })
    expect(connection.calls[3]?.init?.params).toEqual({ pluginId: 'dev.example.echo' })
    expect(connection.calls[4]?.init?.params).toEqual({ pluginId: 'dev.example.echo', version: '1.0.0' })
  })

  it('parses device online state and renames devices including clearing the name', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    connection.enqueueOutcome({
      result: {
        devices: [
          {
            deviceId: 'dev-1',
            name: 'Tablet',
            role: 'admin',
            effectiveRole: 'owner',
            online: true,
            lastSeenMs: 5,
          },
        ],
      },
      streams: {},
    })
    const listed = await client.devicesList()
    expect(listed.devices).toEqual([
      {
        deviceId: 'dev-1',
        name: 'Tablet',
        role: 'admin',
        effectiveRole: 'owner',
        online: true,
        lastSeenMs: 5,
      },
    ])
    connection.enqueueOutcome({ result: {}, streams: {} })
    await expect(client.devicesRename('dev-1', '')).resolves.toBeUndefined()
    connection.enqueueOutcome({ result: {}, streams: {} })
    await expect(client.devicesRename('dev-1', 'New Name')).resolves.toBeUndefined()
    expect(connection.calls).toEqual([
      { capability: 'platform.admin.v1', op: 'devices.list', init: { params: {} } },
      {
        capability: 'platform.admin.v1',
        op: 'devices.rename',
        init: { params: { deviceId: 'dev-1', name: '' } },
      },
      {
        capability: 'platform.admin.v1',
        op: 'devices.rename',
        init: { params: { deviceId: 'dev-1', name: 'New Name' } },
      },
    ])
  })

  it('lists audit events with the default limit, strict mapping and returned order', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const events = [
      {
        id: 2,
        tsMs: 200,
        op: 'devices.rename',
        source: 'remote',
        deviceId: 'dev-1',
        ok: false,
        code: 'auth.failed',
        accessMode: 'managed',
        effectiveRole: 'admin',
        targetDeviceId: 'dev-2',
        targetWorkspaceId: 'ws-a',
        targetPluginId: 'dev.example.echo',
        targetJobId: 'job-1',
      },
      {
        id: 1,
        tsMs: 100,
        op: 'workspaces.update',
        source: 'local',
        deviceId: '',
        ok: true,
        code: '',
      },
    ]
    connection.enqueueOutcome({ result: { events }, streams: {} })
    await expect(client.auditList()).resolves.toEqual({ events })
    expect(connection.calls).toEqual([
      {
        capability: 'platform.admin.v1',
        op: 'audit.list',
        init: { params: { limit: 50 } },
      },
    ])
    expect(parseAdminAuditListResult({ events })).toEqual({ events })

    connection.enqueueOutcome({ result: { events: [] }, streams: {} })
    await expect(client.auditList(10)).resolves.toEqual({ events: [] })
    expect(connection.calls[1]?.init?.params).toEqual({ limit: 10 })
  })

  it('rejects audit limits outside 1..200 or not integers without sending a request', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    for (const limit of [0, 201, -1, 1.5, Number.NaN, Number.POSITIVE_INFINITY]) {
      await expect(client.auditList(limit)).rejects.toMatchObject({
        code: 'client.protocol_error',
        details: { field: 'limit' },
      })
    }
    await expect(client.auditList('10' as unknown as number)).rejects.toMatchObject({
      code: 'client.protocol_error',
      details: { field: 'limit' },
    })
    expect(connection.calls).toEqual([])
  })

  it('rejects malformed audit results and event shapes strictly', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const event = {
      id: 1,
      tsMs: 100,
      op: 'devices.rename',
      source: 'local',
      deviceId: '',
      ok: true,
      code: '',
    }
    const badResults: unknown[] = [
      null,
      [],
      {},
      { events: 'nope' },
      { events: {} },
      { events: [null] },
      { events: [event], extra: true },
    ]
    for (const result of badResults) {
      connection.enqueueOutcome({ result, streams: {} })
      const error = await rejectionOf(() => client.auditList())
      expect(error).toMatchObject({
        code: 'client.protocol_error',
        details: { operation: 'platform.admin.v1/audit.list' },
      })
    }

    const required = ['id', 'tsMs', 'op', 'source', 'deviceId', 'ok', 'code']
    const badEvents: Array<Record<string, unknown>> = [
      { ...event, id: -1 },
      { ...event, id: 1.5 },
      { ...event, id: '1' },
      { ...event, tsMs: -1 },
      { ...event, tsMs: 1.5 },
      { ...event, tsMs: 'today' },
      { ...event, op: 1 },
      { ...event, source: null },
      { ...event, deviceId: false },
      { ...event, ok: 'true' },
      { ...event, code: 5 },
      { ...event, accessMode: 1 },
      { ...event, effectiveRole: null },
      { ...event, targetDeviceId: 1 },
      { ...event, targetWorkspaceId: null },
      { ...event, targetPluginId: {} },
      { ...event, targetJobId: false },
      { ...event, unexpected: true },
    ]
    for (const key of required) {
      const missing: Record<string, unknown> = { ...event }
      delete missing[key]
      badEvents.push(missing)
    }
    for (const badEvent of badEvents) {
      connection.enqueueOutcome({ result: { events: [badEvent] }, streams: {} })
      await expect(client.auditList()).rejects.toMatchObject({
        code: 'client.protocol_error',
        details: { operation: 'platform.admin.v1/audit.list' },
      })
    }
  })

  it('rejects malformed results as client.protocol_error', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    connection.enqueueOutcome({ result: { ready: 'yes' }, streams: {} })
    await expect(client.statusGet()).rejects.toMatchObject({ code: 'client.protocol_error' })
    connection.enqueueOutcome({
      result: { operationId: 'op-1', operation: { ...operation, state: 'bogus' } },
      streams: {},
    })
    await expect(
      client.pluginsInstall({ repoId: 'r', pluginId: 'p', version: '1.0.0' }),
    ).rejects.toBeInstanceOf(ClientError)
    connection.enqueueOutcome({
      result: { operationId: 'op-1', operation: { ...operation, state: 'bogus' } },
      streams: {},
    })
    await expect(client.pluginsInstall({ repoId: 'r', pluginId: 'p', version: '1.0.0' })).rejects.toMatchObject({
      code: 'client.protocol_error',
    })
  })

  it('rejects malformed workspaces, grants, jobs and devices shapes', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const cases: Array<() => Promise<unknown>> = []
    connection.enqueueOutcome({
      result: { revision: 1, defaultWorkspaceId: 'ws-a', workspaces: [{ workspaceId: 'ws-a', label: 'A', state: 'weird', scopes: [] }] },
      streams: {},
    })
    cases.push(() => client.workspacesList())
    connection.enqueueOutcome({ result: { revision: 1, grants: [{ pluginId: 'fs', workspaceId: 'ws-a', scopes: 'fs.read' }] }, streams: {} })
    cases.push(() => client.pluginGrantsList())
    connection.enqueueOutcome({ result: { jobs: [{ operationId: 'op-1' }] }, streams: {} })
    cases.push(() => client.jobsList())
    connection.enqueueOutcome({ result: { devices: [{ name: 'no id' }] }, streams: {} })
    cases.push(() => client.devicesList())
    connection.enqueueOutcome({
      result: { devices: [{ deviceId: 'dev-1', online: 'yes' }] },
      streams: {},
    })
    cases.push(() => client.devicesList())
    for (const call of cases) {
      await expect(call()).rejects.toMatchObject({ code: 'client.protocol_error' })
    }
  })

  it('calls pluginSettings get/update/reset with strict full settings and maps results', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const settings = {
      hostterm: { enabled: true, sources: ['tmux', 'screen'] },
      codeServer: {
        workspace: '/srv/workspace',
        syncProfile: true,
        syncExtensions: false,
        profileSource: '/srv/profile',
        extensionsSource: '',
      },
    }
    connection.enqueueOutcome({ result: { settings, restartRequired: true }, streams: {} })
    const fetched = await client.pluginSettingsGet()
    expect(fetched).toEqual({ settings, restartRequired: true })

    const changed = {
      ...settings,
      hostterm: { enabled: false, sources: ['screen'] },
      codeServer: { ...settings.codeServer, workspace: '', syncExtensions: true },
    }
    connection.enqueueOutcome({ result: { settings: changed, restartRequired: true }, streams: {} })
    const updated = await client.pluginSettingsUpdate(changed)
    expect(updated).toEqual({ settings: changed, restartRequired: true })

    connection.enqueueOutcome({ result: { settings, restartRequired: true }, streams: {} })
    const reset = await client.pluginSettingsReset()
    expect(reset).toEqual({ settings, restartRequired: true })

    expect(connection.calls).toEqual([
      { capability: 'platform.admin.v1', op: 'pluginSettings.get', init: { params: {} } },
      {
        capability: 'platform.admin.v1',
        op: 'pluginSettings.update',
        init: { params: { settings: changed } },
      },
      { capability: 'platform.admin.v1', op: 'pluginSettings.reset', init: { params: {} } },
    ])
  })

  it('rejects malformed pluginSettings results strictly', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const settings = {
      hostterm: { enabled: true, sources: ['tmux'] },
      codeServer: {
        workspace: '',
        syncProfile: false,
        syncExtensions: false,
        profileSource: '',
        extensionsSource: '',
      },
    }
    const result = { settings, restartRequired: true }
    const badResults: unknown[] = [
      null,
      [],
      {},
      { settings },
      { restartRequired: true },
      { ...result, extra: true },
      { ...result, restartRequired: 'true' },
      { settings: { ...settings, hostterm: { enabled: true, sources: [] } }, restartRequired: true },
      {
        settings: { ...settings, hostterm: { enabled: true, sources: ['tmux', 'kitty'] } },
        restartRequired: true,
      },
      {
        settings: { ...settings, hostterm: { enabled: true, sources: 'tmux' } },
        restartRequired: true,
      },
      { settings: { ...settings, hostterm: { enabled: 'true', sources: ['tmux'] } }, restartRequired: true },
      { settings: { ...settings, hostterm: { enabled: true, sources: [1] } }, restartRequired: true },
      {
        settings: { ...settings, hostterm: { enabled: true, sources: ['tmux'], mode: 'x' } },
        restartRequired: true,
      },
      { settings: { ...settings, codeServer: { ...settings.codeServer, workspace: 1 } }, restartRequired: true },
      {
        settings: { ...settings, codeServer: { ...settings.codeServer, syncProfile: 'yes' } },
        restartRequired: true,
      },
      {
        settings: { ...settings, codeServer: { ...settings.codeServer, unexpected: true } },
        restartRequired: true,
      },
      { settings: { ...settings, extra: true }, restartRequired: true },
    ]
    for (const bad of badResults) {
      connection.enqueueOutcome({ result: bad, streams: {} })
      await expect(client.pluginSettingsGet()).rejects.toMatchObject({
        code: 'client.protocol_error',
        details: { operation: 'platform.admin.v1/pluginSettings.get' },
      })
    }
    connection.enqueueOutcome({ result: { settings, restartRequired: 'no' }, streams: {} })
    await expect(client.pluginSettingsUpdate(settings)).rejects.toMatchObject({
      code: 'client.protocol_error',
      details: { operation: 'platform.admin.v1/pluginSettings.update' },
    })
    connection.enqueueOutcome({ result: { settings, restartRequired: 'no' }, streams: {} })
    await expect(client.pluginSettingsReset()).rejects.toMatchObject({
      code: 'client.protocol_error',
      details: { operation: 'platform.admin.v1/pluginSettings.reset' },
    })
  })

  it('rejects malformed pluginSettings update params without sending a request', async () => {
    const connection = new ScriptedConnection()
    const client = new AdminClient(connection)
    const settings = {
      hostterm: { enabled: true, sources: ['tmux'] },
      codeServer: {
        workspace: '',
        syncProfile: false,
        syncExtensions: false,
        profileSource: '',
        extensionsSource: '',
      },
    }
    const malformed: unknown[] = [
      null,
      {},
      { hostterm: settings.hostterm },
      { ...settings, extra: true },
      { ...settings, hostterm: { ...settings.hostterm, extra: true } },
      { ...settings, hostterm: { ...settings.hostterm, sources: [] } },
      { ...settings, hostterm: { ...settings.hostterm, sources: ['zellij'] } },
      { ...settings, hostterm: { ...settings.hostterm, sources: 'tmux' } },
      { ...settings, hostterm: { ...settings.hostterm, enabled: 'yes' } },
      { ...settings, codeServer: { ...settings.codeServer, workspace: 1 } },
      { ...settings, codeServer: { ...settings.codeServer, syncExtensions: 'yes' } },
      { ...settings, codeServer: { ...settings.codeServer, extra: true } },
    ]
    for (const bad of malformed) {
      await expect(client.pluginSettingsUpdate(bad as never)).rejects.toMatchObject({
        code: 'client.protocol_error',
        details: { operation: 'platform.admin.v1/pluginSettings.update' },
      })
    }
    expect(connection.calls).toEqual([])
  })
})
