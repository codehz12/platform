import { describe, expect, it } from 'vitest'
import {
  BrowserClient,
  BROWSER_CAPABILITY,
  BROWSER_MAX_SCREENSHOT_BYTES,
  type BrowserElement,
} from '../../src/capabilities/browser'
import { ClientError } from '../../src/protocol/errors'
import { ScriptedConnection, rejectionOf } from './support/capabilities'

const JPEG = new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02])

function element(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: 1,
    tag: 'button',
    role: 'button',
    name: '登录',
    x: 10,
    y: 20,
    width: 80,
    height: 30,
    ...overrides,
  }
}

function snapshotResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    url: 'https://example.test/',
    title: 'Example',
    width: 412,
    height: 732,
    elements: [element()],
    elementsTruncated: false,
    ...overrides,
  }
}

function snapshotOutcome(
  result: Record<string, unknown> = snapshotResult(),
  payload: Uint8Array | undefined = JPEG,
): { result: unknown; payload?: Uint8Array; streams: Record<string, never> } {
  return payload === undefined
    ? { result, streams: {} }
    : { result, payload, streams: {} }
}

function scripted() {
  const connection = new ScriptedConnection()
  return { connection, client: new BrowserClient(connection) }
}

describe('BrowserClient', () => {
  it('opens without a URL and parses metadata plus the binary screenshot', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(snapshotOutcome())
    const snapshot = await client.open()
    expect(connection.calls).toEqual([{ capability: BROWSER_CAPABILITY, op: 'open' }])
    expect(snapshot).toEqual({
      url: 'https://example.test/',
      title: 'Example',
      width: 412,
      height: 732,
      elements: [
        {
          id: 1,
          tag: 'button',
          role: 'button',
          name: '登录',
          x: 10,
          y: 20,
          width: 80,
          height: 30,
        } satisfies BrowserElement,
      ],
      elementsTruncated: false,
      screenshot: JPEG,
    })
    expect(snapshot.screenshot).toBe(JPEG)
  })

  it('sends the protocol params for every operation', async () => {
    const { connection, client } = scripted()
    for (let index = 0; index < 11; index += 1) {
      connection.enqueueOutcome(snapshotOutcome())
    }
    await client.open('https://example.test/start')
    await client.navigate('http://localhost:8080/path?q=1')
    await client.snapshot()
    await client.resize(640, 900)
    await client.click(50, 35)
    await client.type('hello')
    await client.key('Enter')
    await client.scroll(-400)
    await client.back()
    await client.forward()
    await client.reload()

    connection.enqueueOutcome({ result: { closed: true }, streams: {} })
    await expect(client.close()).resolves.toEqual({ closed: true })

    expect(connection.calls).toEqual([
      {
        capability: 'browser.v1',
        op: 'open',
        init: { params: { url: 'https://example.test/start' } },
      },
      {
        capability: 'browser.v1',
        op: 'navigate',
        init: { params: { url: 'http://localhost:8080/path?q=1' } },
      },
      { capability: 'browser.v1', op: 'snapshot' },
      { capability: 'browser.v1', op: 'resize', init: { params: { width: 640, height: 900 } } },
      { capability: 'browser.v1', op: 'click', init: { params: { x: 50, y: 35 } } },
      { capability: 'browser.v1', op: 'type', init: { params: { text: 'hello' } } },
      { capability: 'browser.v1', op: 'key', init: { params: { key: 'Enter' } } },
      { capability: 'browser.v1', op: 'scroll', init: { params: { dy: -400 } } },
      { capability: 'browser.v1', op: 'back' },
      { capability: 'browser.v1', op: 'forward' },
      { capability: 'browser.v1', op: 'reload' },
      { capability: 'browser.v1', op: 'close' },
    ])
  })

  it('accepts a payload exactly at the size limit', async () => {
    const { connection, client } = scripted()
    const payload = new Uint8Array(BROWSER_MAX_SCREENSHOT_BYTES)
    connection.enqueueOutcome(snapshotOutcome(snapshotResult(), payload))
    const snapshot = await client.snapshot()
    expect(snapshot.screenshot.byteLength).toBe(BROWSER_MAX_SCREENSHOT_BYTES)
  })

  it('rejects missing, empty, wrong-type or oversized payloads', async () => {
    const cases: Array<{ result: Record<string, unknown>; payload?: Uint8Array }> = [
      { result: snapshotResult(), payload: undefined },
      { result: snapshotResult(), payload: new Uint8Array(0) },
      {
        result: snapshotResult(),
        payload: new Uint8Array(BROWSER_MAX_SCREENSHOT_BYTES + 1),
      },
    ]
    for (const testCase of cases) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(
        testCase.payload === undefined
          ? { result: testCase.result, streams: {} }
          : { result: testCase.result, payload: testCase.payload, streams: {} },
      )
      const error = await rejectionOf(() => client.snapshot())
      expect(error).toBeInstanceOf(ClientError)
      expect((error as ClientError).code).toBe('client.protocol_error')
    }
    const { connection, client } = scripted()
    connection.enqueueOutcome({
      result: snapshotResult(),
      payload: 'not-bytes' as unknown as Uint8Array,
      streams: {},
    })
    await expect(client.snapshot()).rejects.toMatchObject({ code: 'client.protocol_error' })
  })

  it('rejects malformed snapshot metadata and unknown fields', async () => {
    const badResults: Array<Record<string, unknown>> = [
      { ...snapshotResult(), extra: true },
      snapshotResult({ url: '' }),
      snapshotResult({ url: 42 }),
      snapshotResult({ title: null }),
      snapshotResult({ width: '412' }),
      snapshotResult({ height: 0 }),
      snapshotResult({ width: 412.5 }),
      snapshotResult({ elements: 'none' }),
      snapshotResult({ elementsTruncated: 'no' }),
      snapshotResult({ elements: [element({ extra: true })] }),
      snapshotResult({ elements: [element({ id: 0 })] }),
      snapshotResult({ elements: [element({ tag: '' })] }),
      snapshotResult({ elements: [element({ role: 7 })] }),
      snapshotResult({ elements: [element({ name: 7 })] }),
      snapshotResult({ elements: [element({ x: '10' })] }),
      snapshotResult({ elements: [element({ y: Number.NaN })] }),
      snapshotResult({ elements: [element({ width: -1 })] }),
      snapshotResult({ elements: [element({ height: null })] }),
      snapshotResult({
        elements: Array.from({ length: 81 }, (_, index) => element({ id: index + 1 })),
      }),
    ]
    for (const result of badResults) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(snapshotOutcome(result))
      const error = await rejectionOf(() => client.open())
      expect(error).toBeInstanceOf(ClientError)
      expect((error as ClientError).code).toBe('client.protocol_error')
    }
  })

  it('validates close strictly', async () => {
    const bad = [
      { result: { closed: false }, streams: {} },
      { result: { closed: 'true' }, streams: {} },
      { result: { closed: true, extra: 1 }, streams: {} },
      { result: {}, streams: {} },
      { result: { closed: true }, payload: new Uint8Array(1), streams: {} },
    ]
    for (const outcome of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(outcome)
      const error = await rejectionOf(() => client.close())
      expect(error).toBeInstanceOf(ClientError)
      expect((error as ClientError).code).toBe('client.protocol_error')
    }
  })

  it('resizes the viewport and parses the returned snapshot with the shared parser', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(
      snapshotOutcome(snapshotResult({ width: 640, height: 900 }), new Uint8Array([0xff, 0xd8, 0xff])),
    )
    const snapshot = await client.resize(640, 900)
    expect(connection.calls).toEqual([
      {
        capability: BROWSER_CAPABILITY,
        op: 'resize',
        init: { params: { width: 640, height: 900 } },
      },
    ])
    expect(snapshot).toMatchObject({
      url: 'https://example.test/',
      title: 'Example',
      width: 640,
      height: 900,
    })
    expect(snapshot.screenshot).toEqual(new Uint8Array([0xff, 0xd8, 0xff]))
  })

  it('accepts resize bounds inclusively and rejects invalid sizes before sending', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(snapshotOutcome(snapshotResult({ width: 240, height: 240 })))
    connection.enqueueOutcome(snapshotOutcome(snapshotResult({ width: 1024, height: 1600 })))
    await expect(client.resize(240, 240)).resolves.toMatchObject({ width: 240, height: 240 })
    await expect(client.resize(1024, 1600)).resolves.toMatchObject({ width: 1024, height: 1600 })
    expect(connection.calls).toEqual([
      { capability: 'browser.v1', op: 'resize', init: { params: { width: 240, height: 240 } } },
      {
        capability: 'browser.v1',
        op: 'resize',
        init: { params: { width: 1024, height: 1600 } },
      },
    ])

    const invalid: Array<[unknown, unknown]> = [
      [239, 240],
      [1025, 240],
      [0, 0],
      [-1, 300],
      [300, 239],
      [300, 1601],
      [300.5, 400],
      [300, 400.5],
      [Number.NaN, 400],
      [300, Number.POSITIVE_INFINITY],
      ['300', 400],
    ]
    for (const [width, height] of invalid) {
      await expect(
        client.resize(width as number, height as number),
      ).rejects.toMatchObject({ code: 'client.protocol_error' })
    }
    expect(connection.calls).toHaveLength(2)
  })

  it('rejects malformed resize snapshots and missing screenshots', async () => {
    const bad: Array<ReturnType<typeof snapshotOutcome> | undefined> = [
      snapshotOutcome(snapshotResult({ width: '640', height: 900 })),
      snapshotOutcome(snapshotResult({ width: 640, height: 900.5 })),
      snapshotOutcome(snapshotResult({ width: 640, height: 900, extra: true })),
      { result: snapshotResult({ width: 640, height: 900 }), streams: {} },
    ]
    for (const outcome of bad) {
      const { connection, client } = scripted()
      if (outcome !== undefined) connection.enqueueOutcome(outcome)
      await expect(client.resize(640, 900)).rejects.toMatchObject({
        code: 'client.protocol_error',
      })
    }
  })

  it('validates click coordinates against the latest snapshot viewport', async () => {
    const { connection, client } = scripted()
    await expect(client.click(700, 1100)).rejects.toMatchObject({ code: 'client.protocol_error' })

    connection.enqueueOutcome(snapshotOutcome(snapshotResult({ width: 800, height: 1200 })))
    await client.resize(800, 1200)
    connection.enqueueOutcome(snapshotOutcome(snapshotResult({ width: 800, height: 1200 })))
    await expect(client.click(700, 1100)).resolves.toMatchObject({ width: 800, height: 1200 })
    expect(connection.calls.at(-1)).toEqual({
      capability: 'browser.v1',
      op: 'click',
      init: { params: { x: 700, y: 1100 } },
    })
    await expect(client.click(801, 1100)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.click(700, 1201)).rejects.toMatchObject({ code: 'client.protocol_error' })

    connection.enqueueOutcome(snapshotOutcome(snapshotResult({ width: 300, height: 400 })))
    await client.snapshot()
    await expect(client.click(700, 1100)).rejects.toMatchObject({ code: 'client.protocol_error' })
  })

  it('rejects invalid request parameters before sending anything', async () => {
    const { connection, client } = scripted()
    const invalidUrls = ['', 'javascript:alert(1)', 'file:///etc/passwd', 'data:text/html,x', 'chrome://settings', 'not a url']
    for (const url of invalidUrls) {
      await expect(client.open(url)).rejects.toMatchObject({ code: 'client.protocol_error' })
      await expect(client.navigate(url)).rejects.toMatchObject({ code: 'client.protocol_error' })
    }
    await expect(client.type(new Array(4097).fill('a').join(''))).rejects.toMatchObject({
      code: 'client.protocol_error',
    })
    await expect(client.type(7 as unknown as string)).rejects.toMatchObject({
      code: 'client.protocol_error',
    })
    await expect(client.key('F12')).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.scroll(2001)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.scroll(1.5)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.click(-1, 0)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.click(0, 733)).rejects.toMatchObject({ code: 'client.protocol_error' })
    await expect(client.click(Number.NaN, 0)).rejects.toMatchObject({
      code: 'client.protocol_error',
    })
    expect(connection.calls).toEqual([])
  })

  it('propagates server errors unchanged', async () => {
    const { connection, client } = scripted()
    const serverError = new ClientError('browser.navigation_failed', 'nav failed', true)
    connection.enqueueError(serverError)
    await expect(client.navigate('https://example.test/')).rejects.toBe(serverError)
  })
})
