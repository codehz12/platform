import { execFileSync } from 'node:child_process'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const here = path.dirname(fileURLToPath(import.meta.url))
export const clientDir = path.resolve(here, '../..')
export const repoRoot = path.resolve(clientDir, '..')

export const backendPort = Number(process.env.E2E_BACKEND_PORT ?? '18787')
export const tlsPort = Number(process.env.E2E_TLS_PORT ?? '18443')
export const origin = `https://localhost:${tlsPort}`
export const websocketOrigin = `wss://localhost:${tlsPort}`
export const webappPort = Number(process.env.E2E_WEBAPP_PORT ?? '18444')
export const webappBackendPort = Number(process.env.E2E_WEBAPP_BACKEND_PORT ?? '18790')
export const webappOrigin = `https://localhost:${webappPort}`

export const tmpDir = path.join(clientDir, 'e2e', '.tmp')
export const binDir = path.join(tmpDir, 'bin')
export const stateDir = path.join(tmpDir, 'state')
export const runtimeDir = path.join(tmpDir, 'runtime')
export const workspaceDir = path.join(tmpDir, 'workspace')
export const extraWorkspaceDir = path.join(tmpDir, 'extra-workspace')
export const pluginRepoDir = path.join(tmpDir, 'plugin-repo')
export const tlsDir = path.join(tmpDir, 'tls')
export const logDir = path.join(tmpDir, 'logs')
export const pidsFile = path.join(tmpDir, 'pids.json')

export const platformdBinary = path.join(binDir, 'platformd')
export const platformCLI = path.join(binDir, 'platform')
export const configPath = path.join(tmpDir, 'platform.toml')
export const certPath = path.join(tlsDir, 'localhost.crt')
export const keyPath = path.join(tlsDir, 'localhost.key')
export const proxyScript = path.join(here, 'tls-proxy.mjs')
export const workspaceHelloFile = path.join(workspaceDir, 'hello-e2e.txt')
export const workspaceWeirdName = 'x<img src=x onerror=alert(1)>.txt'
export const helloContent = 'hello from e2e\n'

export function runPlatform(args: string[]): string {
  return execFileSync(platformCLI, ['--runtime-dir', runtimeDir, ...args], {
    cwd: repoRoot,
    env: process.env,
    encoding: 'utf8',
  })
}

function parsePairingCode(args: string[]): string {
  const out = runPlatform(['pair', ...args])
  const line = out
    .split(/\r?\n/)
    .find((value) => value.startsWith('pairing code: '))
  if (line === undefined) {
    throw new Error('platform pair did not print a pairing code')
  }
  return line.slice('pairing code: '.length).trim()
}

export function pairingCodeFromCLI(): string {
  return parsePairingCode([])
}

export function adminPairingCodeFromCLI(): string {
  return parsePairingCode(['--admin'])
}
