// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { DEFAULT_LIMITS } from '../../src/protocol/limits'
import type { ProtoError } from '../../src/protocol/types'
import type {
  Connection,
  ConnectionState,
  RequestInit,
  RequestOutcome,
  Unsubscribe,
} from '../../src/transport/connection'
import type { NetworkStats, PingSummary } from '../../src/transport/network'
import { RendererRegistryImpl } from '../../src/renderers'
import { LocalLayoutStore } from '../../src/app/layout-store'
import { Shell } from '../../src/app/shell'
import type { ShellUiPort } from '../../src/app/ui/shell-ui'
import { createTestHost } from './support/fakes'

class FakeShellUi implements ShellUiPort {
  updates = 0
  setHandlers(): void {}
  mount(): void {}
  update(): void {
    this.updates += 1
  }
  viewContainer(_viewId: string): HTMLElement {
    return document.createElement('div')
  }
  removeViewContainer(): void {}
  unmount(): void {}
  showNotice(): void {}
  showError(): void {}
  setViewState(): void {}
  showTerminalInstances(): void {}
  terminalInstancesOpen(): boolean {
    return false
  }
  setWorkspaces(): void {}
  setExtensions(): void {}
  showExtensions(): void {}
  setAdminAvailable(): void {}
  setManagementAccess(): void {}
}

const STATUS = {
  ready: true,
  revision: 7,
  sessionId: 'session-1',
  workspaces: [
    {
      workspaceId: 'ws-default',
      label: 'Default',
      state: 'available',
      scopes: ['fs.read'],
      default: true,
      enabled: true,
    },
  ],
  instances: { total: 1, byCapability: { 'pty.v1': 1 } },
  plugins: [],
  devices: { total: 1, admin: 1, revoked: 0 },
  jobs: { running: 0 },
}

const SERVER_STATUS = {
  connectionId: 'conn-shell',
  durationMs: 4321,
  rxBytes: 10,
  txBytes: 20,
  rxFrames: 1,
  txFrames: 2,
  requests: 3,
  streamInBytes: 4,
  streamOutBytes: 5,
  serverTimeMs: 1_790_000_000_000,
}

class NetworkShellConnection implements Connection {
  status: ConnectionState = 'disconnected'
  readonly sessionId = 'session-shell'
  readonly limits = DEFAULT_LIMITS
  readonly capabilities = ['pty.v1', 'fs.v1', 'platform.admin.v1'] as const
  readonly role = 'admin'
  readonly accessMode = 'managed'
  readonly requests: string[] = []
  readonly pingServer = vi.fn(
    async (): Promise<PingSummary> => ({
      count: 5,
      lost: 0,
      samplesMs: [10, 10, 10, 10, 10],
      min: 10,
      max: 10,
      avg: 10,
      jitterMs: 0,
    }),
  )
  private readonly statusListeners = new Set<
    (state: ConnectionState, error?: ProtoError) => void
  >()

  onStatusChange(
    fn: (state: ConnectionState, error?: ProtoError) => void,
  ): Unsubscribe {
    this.statusListeners.add(fn)
    return () => {
      this.statusListeners.delete(fn)
    }
  }

  emit(state: ConnectionState): void {
    this.status = state
    for (const listener of [...this.statusListeners]) listener(state)
  }

  async request(
    capability: string,
    op: string,
    _init?: RequestInit,
  ): Promise<RequestOutcome> {
    this.requests.push(`${capability}/${op}`)
    if (capability === 'platform.v1' && op === 'connection.status') {
      return { result: { ...SERVER_STATUS }, streams: {} }
    }
    if (capability === 'platform.admin.v1' && op === 'status.get') {
      return { result: { ...STATUS }, streams: {} }
    }
    if (capability === 'platform.admin.v1' && op === 'plugins.list') {
      return { result: { plugins: [] }, streams: {} }
    }
    if (capability === 'platform.admin.v1' && op === 'audit.list') {
      return { result: { events: [] }, streams: {} }
    }
    throw new Error(`unexpected request ${capability}/${op}`)
  }

  networkStats(): NetworkStats {
    return {
      status: this.status,
      sessionId: this.sessionId,
      connectedAt: 1_700_000_000_000,
      durationMs: 500,
      reconnectCount: 1,
      bytesIn: 11,
      bytesOut: 22,
      framesIn: 3,
      framesOut: 4,
      pingSamplesMs: [10, 20],
      pingLost: 1,
    }
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 1000): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (!predicate()) {
    if (Date.now() > deadline) throw new Error('timed out waiting for shell network panel')
    await new Promise((resolve) => setTimeout(resolve, 2))
  }
}

afterEach(() => {
  document.body.replaceChildren()
  vi.restoreAllMocks()
})

describe('Shell network provider injection', () => {
  it('passes a Connection network adapter to the management diagnostics tab', async () => {
    const connection = new NetworkShellConnection()
    const ui = new FakeShellUi()
    const shell = new Shell({
      connection,
      host: createTestHost(),
      renderers: new RendererRegistryImpl(),
      layout: new LocalLayoutStore({ newTabId: () => 'tab-1' }),
      ui,
      confirm: () => true,
    })
    const root = document.createElement('div')
    document.body.append(root)
    await shell.mount(root)
    expect(connection.requests).toEqual([])
    connection.emit('ready')

    shell.openManagement({ tab: 'diagnostics' })
    await waitFor(
      () =>
        document.querySelector<HTMLElement>('[data-role="network-section"]')?.textContent
          ?.includes('connectionId: conn-shell') === true,
    )
    const section = document.querySelector<HTMLElement>('[data-role="network-section"]')!
    expect(section.textContent).toContain('连接状态: ready')
    expect(section.textContent).toContain('会话: session-shell')
    expect(section.textContent).toContain('连接时长: 500 ms')
    expect(section.textContent).toContain('重连次数: 1')
    expect(section.textContent).toContain('本端流量: 入 11 字节 / 3 帧；出 22 字节 / 4 帧')
    expect(section.textContent).toContain('最近: 20 ms')
    expect(section.textContent).toContain('lost: 1/3')
    expect(connection.requests).toContain('platform.v1/connection.status')
    expect(
      connection.requests.filter((call) => call === 'platform.v1/connection.status'),
    ).toHaveLength(1)

    document.querySelector<HTMLButtonElement>('[data-action="network-ping"]')!.click()
    await waitFor(() => connection.pingServer.mock.calls.length === 1)
    expect(connection.pingServer).toHaveBeenCalledWith(5)
    await waitFor(
      () =>
        document.querySelector<HTMLElement>('[data-role="network-section"]')?.textContent
          ?.includes('lost: 0/5') === true,
    )
    await shell.unmount()
  })
})
