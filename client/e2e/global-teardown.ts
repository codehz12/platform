import { pidsFile } from './support/env'
import { readPids, stopProcess } from './support/process'

export default async function globalTeardown(): Promise<void> {
  const pids = readPids(pidsFile)
  if (pids.platformd !== undefined) await stopProcess(pids.platformd)
  if (pids.proxy !== undefined) await stopProcess(pids.proxy)
  if (pids.proxyWebapp !== undefined) await stopProcess(pids.proxyWebapp)
}
