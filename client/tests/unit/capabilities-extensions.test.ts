import { describe, expect, it } from 'vitest'
import { ExtensionsClient } from '../../src/capabilities/extensions'
import { ClientError } from '../../src/protocol/errors'
import {
  ScriptedConnection,
  rejectionOf,
} from './support/capabilities'

const RESOURCE_PATH = '/extensions/dev.example.echo/1.0.0/abc123/client/extension.json'

function descriptor(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    extensionId: 'dev.example.echo',
    pluginId: 'dev.example.echo',
    name: 'Echo',
    version: '1.0.0',
    mode: 'declarative',
    entry: 'client/extension.json',
    resourceVersion: 'abc123',
    resourcePath: RESOURCE_PATH,
    clientApi: '>=1 <2',
    clientHostApi: ['clipboard.write'],
    capabilities: ['echo.v1'],
    ...overrides,
  }
}

describe('ExtensionsClient', () => {
  it('requests platform.v1/extensions.list and maps validated descriptors in server order', async () => {
    const connection = new ScriptedConnection()
    const client = new ExtensionsClient(connection)
    const second = {
      extensionId: 'dev.example.web',
      pluginId: 'dev.example.web',
      name: 'Web',
      version: '2.0.0',
      mode: 'web',
      entry: 'client/index.html',
      resourceVersion: 'def456',
      resourcePath: '/extensions/dev.example.web/2.0.0/def456/client/index.html',
      clientHostApi: [],
      capabilities: ['web.v1'],
    }
    connection.enqueueOutcome({
      result: { extensions: [descriptor(), second] },
      streams: {},
    })

    const result = await client.list()
    expect(connection.calls).toEqual([{ capability: 'platform.v1', op: 'extensions.list' }])
    expect(result.extensions).toEqual([
      {
        extensionId: 'dev.example.echo',
        pluginId: 'dev.example.echo',
        name: 'Echo',
        version: '1.0.0',
        mode: 'declarative',
        entry: 'client/extension.json',
        resourceVersion: 'abc123',
        resourcePath: RESOURCE_PATH,
        clientApi: '>=1 <2',
        clientHostApi: ['clipboard.write'],
        capabilities: ['echo.v1'],
      },
      second,
    ])
  })

  it('falls back to extensionId when name is absent or empty and permits optional clientApi', async () => {
    const connection = new ScriptedConnection()
    const client = new ExtensionsClient(connection)
    const withoutName = descriptor()
    delete withoutName.name
    delete withoutName.clientApi
    connection.enqueueOutcome({
      result: {
        extensions: [withoutName, descriptor({ name: '', extensionId: 'dev.empty', resourcePath: '/extensions/dev.empty/1/x/client/e.json' })],
      },
      streams: {},
    })
    const result = await client.list()
    expect(result.extensions[0]).toMatchObject({ name: 'dev.example.echo' })
    expect(result.extensions[0]).not.toHaveProperty('clientApi')
    expect(result.extensions[1]?.name).toBe('dev.empty')
  })

  it('rejects malformed result envelopes and descriptors with client.protocol_error', async () => {
    const cases: Array<[string, unknown]> = [
      ['missing extensions', {}],
      ['extensions not array', { extensions: 'nope' }],
      ['item not object', { extensions: [null] }],
      ['empty extensionId', { extensions: [descriptor({ extensionId: '' })] }],
      ['empty pluginId', { extensions: [descriptor({ pluginId: '' })] }],
      ['empty version', { extensions: [descriptor({ version: '' })] }],
      ['non-string name', { extensions: [descriptor({ name: 3 })] }],
      ['webview mode', { extensions: [descriptor({ mode: 'webview' })] }],
      ['native mode', { extensions: [descriptor({ mode: 'native' })] }],
      ['entry not string', { extensions: [descriptor({ entry: 5 })] }],
      ['resourceVersion not string', { extensions: [descriptor({ resourceVersion: 5 })] }],
      ['clientApi not string', { extensions: [descriptor({ clientApi: 5 })] }],
      ['clientHostApi missing', { extensions: [descriptor({ clientHostApi: undefined })] }],
      ['clientHostApi non-string item', { extensions: [descriptor({ clientHostApi: [1] })] }],
      ['capabilities not array', { extensions: [descriptor({ capabilities: 'echo.v1' })] }],
      ['capabilities non-string item', { extensions: [descriptor({ capabilities: [null] })] }],
      ['resourcePath remote url', { extensions: [descriptor({ resourcePath: 'https://evil.test/x' })] }],
      ['resourcePath protocol-relative', { extensions: [descriptor({ resourcePath: '//evil.test/x' })] }],
      ['resourcePath outside extensions', { extensions: [descriptor({ resourcePath: '/other/x' })] }],
      ['resourcePath double slash', { extensions: [descriptor({ resourcePath: '/extensions/a//b' })] }],
      ['resourcePath backslash', { extensions: [descriptor({ resourcePath: '/extensions/a\\b' })] }],
      ['resourcePath control char', { extensions: [descriptor({ resourcePath: '/extensions/a\u0000b' })] }],
      ['resourcePath c1 control', { extensions: [descriptor({ resourcePath: '/extensions/a\u0085b' })] }],
    ]
    for (const [name, result] of cases) {
      const connection = new ScriptedConnection()
      connection.enqueueOutcome({ result, streams: {} })
      const client = new ExtensionsClient(connection)
      const error = await rejectionOf(() => client.list())
      expect(error, name).toBeInstanceOf(ClientError)
      expect((error as ClientError).code, name).toBe('client.protocol_error')
    }
  })

  it('propagates server errors unchanged from the connection', async () => {
    const connection = new ScriptedConnection()
    const serverError = new ClientError('capability.unsupported', 'unsupported', false)
    connection.enqueueError(serverError)
    const client = new ExtensionsClient(connection)
    expect(await rejectionOf(() => client.list())).toBe(serverError)
  })
})
