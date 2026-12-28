import fs from 'node:fs'
import path from 'node:path'

export function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

export function isAlive(pid: number): boolean {
  if (!Number.isInteger(pid) || pid <= 0) return false
  try {
    process.kill(pid, 0)
    return true
  } catch {
    return false
  }
}

export async function waitForProcessExit(pid: number, timeoutMs: number): Promise<boolean> {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    if (!isAlive(pid)) return true
    await sleep(50)
  }
  return !isAlive(pid)
}

export async function stopProcess(pid: number, gracefulMs = 5000): Promise<void> {
  if (!isAlive(pid)) return
  try {
    process.kill(pid, 'SIGTERM')
  } catch {
    return
  }
  if (await waitForProcessExit(pid, gracefulMs)) return
  try {
    process.kill(-pid, 'SIGKILL')
  } catch {
    try {
      process.kill(pid, 'SIGKILL')
    } catch {
      // already gone
    }
  }
  await waitForProcessExit(pid, 2000)
}

export interface E2EPids {
  platformd?: number
  proxy?: number
  proxyWebapp?: number
}

export function readPids(file: string): E2EPids {
  try {
    const value: unknown = JSON.parse(fs.readFileSync(file, 'utf8'))
    if (typeof value !== 'object' || value === null) return {}
    const record = value as Record<string, unknown>
    return {
      ...(typeof record.platformd === 'number' ? { platformd: record.platformd } : {}),
      ...(typeof record.proxy === 'number' ? { proxy: record.proxy } : {}),
      ...(typeof record.proxyWebapp === 'number' ? { proxyWebapp: record.proxyWebapp } : {}),
    }
  } catch {
    return {}
  }
}

export function writePids(file: string, pids: E2EPids): void {
  fs.mkdirSync(path.dirname(file), { recursive: true })
  fs.writeFileSync(file, `${JSON.stringify(pids)}\n`, { mode: 0o600 })
}
