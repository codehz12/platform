import { describe, expect, it } from 'vitest'
import {
  WEBTASK_CAPABILITY,
  WebtaskClient,
  describeWebtaskError,
  describeWebtaskFailure,
  formatWebtaskReason,
  isWebtaskActiveState,
  isWebtaskHttpUrl,
  isWebtaskRetryableJob,
  parseWebtaskListResult,
} from '../../src/capabilities/webtask'
import { createCapabilityClients } from '../../src/capabilities'
import { ClientError } from '../../src/protocol/errors'
import { ScriptedConnection, rejectionOf } from './support/capabilities'

const URL = 'https://example.test/files/archive.zip'

function scripted() {
  const connection = new ScriptedConnection()
  return { connection, client: new WebtaskClient(connection) }
}

function probeResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    direct: true,
    reason: 'attachment',
    status: 200,
    contentType: 'application/zip',
    filename: 'archive.zip',
    size: 1024,
    finalUrl: 'https://cdn.example.test/archive.zip',
    ...overrides,
  }
}

function statusResult(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    jobId: 'job-1',
    state: 'running',
    bytes: 512,
    total: 1024,
    path: 'downloads/archive.zip',
    error: '',
    ...overrides,
  }
}

function listJob(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    jobId: 'job-1',
    state: 'running',
    bytes: 512,
    total: 1024,
    path: 'downloads/archive.zip',
    error: '',
    createdAtMs: 1_766_000_000_000,
    finishedAtMs: 0,
    retryable: false,
    ...overrides,
  }
}

function ok(result: unknown) {
  return { result, streams: {} }
}

async function protocolFailure(run: () => Promise<unknown>): Promise<ClientError> {
  const error = await rejectionOf(run)
  expect(error).toBeInstanceOf(ClientError)
  const clientError = error as ClientError
  expect(clientError.code).toBe('client.protocol_error')
  return clientError
}

describe('WebtaskClient', () => {
  it('sends probe params and parses every required result field', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(ok(probeResult()))
    await expect(client.probe(URL)).resolves.toEqual({
      direct: true,
      reason: 'attachment',
      status: 200,
      contentType: 'application/zip',
      filename: 'archive.zip',
      size: 1024,
      finalUrl: 'https://cdn.example.test/archive.zip',
    })
    expect(connection.calls).toEqual([
      {
        capability: WEBTASK_CAPABILITY,
        op: 'probe',
        init: { params: { url: URL } },
      },
    ])
  })

  it('sends download/status/cancel params and parses their results', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(ok({ jobId: 'job-1' }))
    connection.enqueueOutcome(
      ok(statusResult({ state: 'queued', bytes: 0, total: 0, error: '' })),
    )
    connection.enqueueOutcome(ok({ jobId: 'job-1', state: 'canceled' }))

    await expect(
      client.download(URL, 'ws-1', 'downloads/archive.zip'),
    ).resolves.toEqual({ jobId: 'job-1' })
    await expect(client.status('job-1')).resolves.toEqual({
      jobId: 'job-1',
      state: 'queued',
      bytes: 0,
      total: 0,
      path: 'downloads/archive.zip',
      error: '',
    })
    await expect(client.cancel('job-1')).resolves.toEqual({
      jobId: 'job-1',
      state: 'canceled',
    })

    expect(connection.calls).toEqual([
      {
        capability: 'webtask.v1',
        op: 'download',
        init: {
          params: {
            url: URL,
            workspaceId: 'ws-1',
            path: 'downloads/archive.zip',
          },
        },
      },
      {
        capability: 'webtask.v1',
        op: 'status',
        init: { params: { jobId: 'job-1' } },
      },
      {
        capability: 'webtask.v1',
        op: 'cancel',
        init: { params: { jobId: 'job-1' } },
      },
    ])
  })

  it('lists retained downloads with all fields and sends the list op', async () => {
    const { connection, client } = scripted()
    const jobs = [
      listJob(),
      listJob({
        jobId: 'job-2',
        state: 'succeeded',
        bytes: 1024,
        finishedAtMs: 1_766_000_100_000,
      }),
      listJob({
        jobId: 'job-3',
        state: 'canceled',
        error: 'webtask.canceled',
        retryable: true,
      }),
      listJob({
        jobId: 'job-4',
        state: 'failed',
        error: 'webtask.network',
        finishedAtMs: 1_766_000_200_000,
        retryable: true,
      }),
    ]
    connection.enqueueOutcome(ok({ jobs }))
    await expect(client.list()).resolves.toEqual({ jobs })
    expect(connection.calls).toEqual([
      {
        capability: WEBTASK_CAPABILITY,
        op: 'list',
        init: { params: {} },
      },
    ])
  })

  it('accepts an empty job list and exposes a strict list parser', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(ok({ jobs: [] }))
    await expect(client.list()).resolves.toEqual({ jobs: [] })
    expect(parseWebtaskListResult({ jobs: [] }, 'webtask.v1/list')).toEqual({ jobs: [] })
  })

  it('rejects malformed list results strictly', async () => {
    const required = [
      'jobId',
      'state',
      'bytes',
      'total',
      'path',
      'error',
      'createdAtMs',
      'finishedAtMs',
      'retryable',
    ]
    const badTopLevel: unknown[] = [
      null,
      [],
      {},
      { jobs: 'nope' },
      { jobs: {} },
      { jobs: [null] },
      { jobs: [listJob()], extra: true },
    ]
    for (const result of badTopLevel) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok(result))
      const error = await protocolFailure(() => client.list())
      expect(error.details?.operation).toBe('webtask.v1/list')
    }

    const badJobs: Record<string, unknown>[] = [
      listJob({ jobId: '' }),
      listJob({ jobId: 1 }),
      listJob({ state: 'paused' }),
      listJob({ bytes: -1 }),
      listJob({ bytes: '1' }),
      listJob({ total: -1 }),
      listJob({ path: 5 }),
      listJob({ error: null }),
      listJob({ createdAtMs: -1 }),
      listJob({ createdAtMs: 'yesterday' }),
      listJob({ finishedAtMs: -1 }),
      listJob({ finishedAtMs: null }),
      listJob({ retryable: 'true' }),
      listJob({ retryable: 1 }),
      listJob({ retryable: null }),
      listJob({ unexpected: true }),
    ]
    for (const key of required) {
      const missing = listJob()
      delete missing[key]
      badJobs.push(missing)
    }
    for (const job of badJobs) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok({ jobs: [job] }))
      await protocolFailure(() => client.list())
    }
  })

  it('retries a failed job, sends the retry op and parses the new job id', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(ok({ jobId: 'job-2' }))
    await expect(client.retry('job-1')).resolves.toEqual({ jobId: 'job-2' })
    expect(connection.calls).toEqual([
      {
        capability: WEBTASK_CAPABILITY,
        op: 'retry',
        init: { params: { jobId: 'job-1' } },
      },
    ])
  })

  it('rejects malformed retry results strictly', async () => {
    const bad: Record<string, unknown>[] = [
      {},
      { jobId: '' },
      { jobId: 7 },
      { jobId: 'job-2', extra: true },
    ]
    for (const result of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok(result))
      const error = await protocolFailure(() => client.retry('job-1'))
      expect(error.details?.operation).toBe('webtask.v1/retry')
    }
  })

  it('exposes the webtask client from createCapabilityClients', () => {
    const clients = createCapabilityClients(new ScriptedConnection())
    expect(clients.webtask).toBeInstanceOf(WebtaskClient)
  })

  it('rejects malformed probe results strictly', async () => {
    const bad: Record<string, unknown>[] = [
      probeResult({ direct: 'true' }),
      probeResult({ reason: 1 }),
      probeResult({ status: -1 }),
      probeResult({ status: '200' }),
      probeResult({ contentType: null }),
      probeResult({ filename: 5 }),
      probeResult({ size: -1 }),
      probeResult({ finalUrl: false }),
      probeResult({ unexpected: true }),
    ]
    const missing = probeResult()
    delete missing.finalUrl
    bad.push(missing)

    for (const result of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok(result))
      const error = await protocolFailure(() => client.probe(URL))
      expect(error.details?.operation).toBe('webtask.v1/probe')
    }
  })

  it('rejects a non-object probe result', async () => {
    const { connection, client } = scripted()
    connection.enqueueOutcome(ok(null))
    await protocolFailure(() => client.probe(URL))
  })

  it('rejects malformed download results', async () => {
    const bad: Record<string, unknown>[] = [
      {},
      { jobId: '' },
      { jobId: 7 },
      { jobId: 'job-1', extra: true },
    ]
    for (const result of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok(result))
      await protocolFailure(() => client.download(URL, 'ws-1', 'a.zip'))
    }
  })

  it('rejects malformed status results, including unknown states and job mismatches', async () => {
    const bad: Record<string, unknown>[] = [
      statusResult({ state: 'paused' }),
      statusResult({ bytes: -1 }),
      statusResult({ total: -1 }),
      statusResult({ bytes: '1' }),
      statusResult({ jobId: 'job-2' }),
      statusResult({ jobId: '' }),
      statusResult({ path: 5 }),
      statusResult({ error: null }),
      statusResult({ extra: true }),
    ]
    for (const result of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok(result))
      const error = await protocolFailure(() => client.status('job-1'))
      expect(error.details?.operation).toBe('webtask.v1/status')
    }
    const missing = statusResult()
    delete missing.total
    const { connection, client } = scripted()
    connection.enqueueOutcome(ok(missing))
    await protocolFailure(() => client.status('job-1'))
  })

  it('rejects malformed cancel results', async () => {
    const bad: Record<string, unknown>[] = [
      { jobId: 'job-1', state: 'paused' },
      { jobId: 'job-2', state: 'canceled' },
      { jobId: '', state: 'canceled' },
      { jobId: 'job-1', state: 'canceled', extra: 1 },
      { jobId: 'job-1' },
    ]
    for (const result of bad) {
      const { connection, client } = scripted()
      connection.enqueueOutcome(ok(result))
      await protocolFailure(() => client.cancel('job-1'))
    }
  })

  it('validates arguments locally before sending a request', async () => {
    const { connection, client } = scripted()
    await protocolFailure(() => client.probe('ftp://example.test/a'))
    await protocolFailure(() => client.probe('not a url'))
    await protocolFailure(() => client.download('ftp://example.test/a', 'ws-1', 'a'))
    await protocolFailure(() => client.download(URL, '', 'a'))
    await protocolFailure(() => client.download(URL, 'ws-1', ''))
    await protocolFailure(() => client.status(''))
    await protocolFailure(() => client.cancel(''))
    await protocolFailure(() => client.retry(''))
    expect(connection.calls).toEqual([])
  })

  it('accepts only http/https URLs within the length bound', () => {
    expect(isWebtaskHttpUrl('http://example.test/a')).toBe(true)
    expect(isWebtaskHttpUrl('https://example.test/a?b=1')).toBe(true)
    expect(isWebtaskHttpUrl('ftp://example.test/a')).toBe(false)
    expect(isWebtaskHttpUrl('file:///tmp/a')).toBe(false)
    expect(isWebtaskHttpUrl('')).toBe(false)
    expect(isWebtaskHttpUrl('https://example.test/' + 'a'.repeat(9000))).toBe(false)
  })

  it('maps webtask errors and probe reasons to readable Chinese text', () => {
    expect(describeWebtaskError(new ClientError('webtask.auth_required', 'login'))).toBe(
      '目标需要登录（webtask.auth_required）：login',
    )
    expect(describeWebtaskError(new ClientError('webtask.exists', 'file exists'))).toContain(
      '目标文件已存在',
    )
    expect(
      describeWebtaskError(new ClientError('webtask.not_retryable', 'old job')),
    ).toContain('不可重试')
    expect(describeWebtaskError(new Error('boom'))).toBe('boom')
    expect(describeWebtaskError(undefined)).toBe('取回失败')

    for (const reason of [
      'auth_required',
      'webtask.auth_required',
    ]) {
      expect(formatWebtaskReason(reason)).toContain('需要登录')
    }
    expect(formatWebtaskReason('html_page')).toContain('网页')
    expect(formatWebtaskReason('webtask.private_address')).toContain('私网')
    expect(formatWebtaskReason('network')).toContain('网络')
    expect(formatWebtaskReason('')).toContain('未判定')
    expect(formatWebtaskReason('some-new-reason')).toBe('some-new-reason')

    expect(describeWebtaskFailure('webtask.network: dns failed')).toBe(
      '网络错误（webtask.network）：dns failed',
    )
    expect(describeWebtaskFailure('webtask.canceled')).toBe('取回已取消（webtask.canceled）')
    expect(describeWebtaskFailure('webtask.interrupted')).toBe(
      '取回被服务重启中断，需重新发起（webtask.interrupted）',
    )
    expect(describeWebtaskFailure('plain failure')).toBe('plain failure')
    expect(describeWebtaskFailure('')).toBe('取回失败')

    expect(
      describeWebtaskError(new ClientError('webtask.interrupted', 'server restarted')),
    ).toContain('取回被服务重启中断，需重新发起')
    expect(formatWebtaskReason('webtask.interrupted')).toBe('取回被服务重启中断，需重新发起')
  })

  it('classifies active job states', () => {
    expect(isWebtaskActiveState('queued')).toBe(true)
    expect(isWebtaskActiveState('running')).toBe(true)
    expect(isWebtaskActiveState('succeeded')).toBe(false)
    expect(isWebtaskActiveState('failed')).toBe(false)
    expect(isWebtaskActiveState('canceled')).toBe(false)
  })

  it('classifies retryable jobs as failed/canceled with retryable=true only', () => {
    expect(isWebtaskRetryableJob('failed', true)).toBe(true)
    expect(isWebtaskRetryableJob('canceled', true)).toBe(true)
    expect(isWebtaskRetryableJob('failed', false)).toBe(false)
    expect(isWebtaskRetryableJob('canceled', false)).toBe(false)
    expect(isWebtaskRetryableJob('running', true)).toBe(false)
    expect(isWebtaskRetryableJob('queued', true)).toBe(false)
    expect(isWebtaskRetryableJob('succeeded', true)).toBe(false)
  })
})
